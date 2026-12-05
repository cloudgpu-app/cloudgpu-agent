#!/bin/bash
# CloudGPU agent 的 macOS 安装脚本（整机出租）
# ------------------------------------------------
# 用法（在要出租的那台 Mac 上，用管理员账号打开「终端」）：
#   curl -fsSL https://cloudgpu.app/install-macos.sh | sudo bash -s <SUPPLIER_TOKEN>
#   批量（商家后台的注册码，多台 Mac 用同一条命令）：
#   curl -fsSL https://cloudgpu.app/install-macos.sh | sudo bash -s -- --enroll <注册码> --yes --toolkit [--name "<设备名>"]
#
# 选项（顺序随意，--name 可以放在最后）：
#   --enroll <注册码>                  用批量注册码（cgek_ 开头）登记，代替供应商 token
#   --name <设备名>                    首次登记时的设备名（最多 64 个字符；之后以商家后台改的为准）
#   --yes, -y                          不问任何问题（批量安装用）；和 --toolkit 一起用时工具包脚本不读键盘
#   --toolkit                          装完 agent 后接着以你的管理员账号运行预装 AI 工具包脚本
#   --dry-run                          只打印要执行的命令，不改动这台机器（不需要 root）
#   --force                            有租约在进行（或上一个租户还没清掉）时也照样升级
#   --binary <文件>                    用本地的 agent 二进制，不下载（仍然校验 sha256）
#   --no-tenant-admin                  整机租户只给普通账号（默认是管理员；重新安装会保留现有配置里的选择）
#   --allow-virtual-for-internal-test  仅限 CloudGPU 内部测试：允许在虚拟机里安装并接单
#
# 做的事：
#   1. 检查：root、macOS 13 及以上、Apple 芯片（arm64）、不是虚拟机。
#   2. 下载 darwin/arm64 的 cloudgpu-agent，校验 sha256，对不上就拒绝安装。
#   3. 写 /etc/cloudgpu-agent/config.yaml（权限 600，runtime: macos）。agent 第一次连上后，
#      会把 token / 注册码换成这台设备自己的凭据（agent_secret），配置里的 token / 注册码随之删掉。
#   4. 装到 /usr/local/cloudgpu-agent/bin/cloudgpu-agent。
#   5. 写 LaunchDaemon /Library/LaunchDaemons/app.cloudgpu.agent.plist，以 root 运行，
#      开机自动启动，退出自动拉起。
#   6. launchctl bootstrap 启动，并等它连上 CloudGPU。
#   7. 加了 --toolkit：下载 https://cloudgpu.app/macos-ai-toolkit.sh，以运行 sudo 的那个管理员账号执行。
#      工具包失败时 agent 照样装好，脚本最后以退出码 3 结束（批量循环据此找出要补装工具包的机器）。
#
# 可以重复运行：已经装过的话原地升级（保留设备凭据 / supplier token / 注册码、agent_id 和设备名）。
# 卸载：scripts/uninstall-macos.sh（会先确认没有租户留在这台机器上）。
#
# 本脚本兼容 macOS 自带的 bash 3.2：不用关联数组，不用 ${x,,}，set -u 下不展开空数组。

set -euo pipefail

AGENT_VERSION="0.3.0"   # 发新版时和下面的 PINNED_SHA256 一起改
# 上面这个版本的 agent 能不能用设备凭据 / 批量注册码（register 带 agent-credential）。
# 0.3.0 还没发布，发布时必须包含设备凭据那批改动；要是发布的版本不含，把这里改成 0：
# 改成 0 后 --enroll、只有设备凭据的配置都会被拒绝（老 agent 读不了这种配置，装上也连不上）。
AGENT_SUPPORTS_CREDENTIAL=1
# darwin-arm64 二进制解压后的 sha256。还没发布时留空：留空就拒绝安装（未知的事实不能当成已知）。
# 发布时：shasum -a 256 cloudgpu-agent-darwin-arm64-<版本>，填到这里。
PINNED_SHA256="f08cc56e8e856a60a42b910ef4bec4e4830fbdb3d6d2a6edb714e7e0c3894198"
ARCH_TAG="darwin-arm64"
HUB_HOST="cloudgpu.app"
HUB_URL="${CLOUDGPU_HUB_URL:-wss://${HUB_HOST}/api/p2p/ws}"
TOOLKIT_URL="https://${HUB_HOST}/macos-ai-toolkit.sh"
# 和 Linux 安装脚本同一套发布地址：先走 dl.cloudgpu.app:7002（.gz），再走主域名 /releases/。
AGENT_URL_BASE="${CLOUDGPU_AGENT_URL:-https://${HUB_HOST}/releases}"
DL_DIRECT_BASE="https://dl.cloudgpu.app:7002/releases"

LABEL="app.cloudgpu.agent"
INSTALL_DIR="/usr/local/cloudgpu-agent"
BIN_DIR="${INSTALL_DIR}/bin"
BINARY_PATH="${BIN_DIR}/cloudgpu-agent"
CONFIG_DIR="/etc/cloudgpu-agent"            # agent 默认读 /etc/cloudgpu-agent/config.yaml
CONFIG_FILE="${CONFIG_DIR}/config.yaml"
STATE_DIR="/var/db/cloudgpu-agent"          # macos 运行时的状态目录（internal/runtime/runtime.go）
CLAIM_FILE="${STATE_DIR}/mac-claim.json"    # 有这个文件 = 有租户账号还在这台机器上
PLIST="/Library/LaunchDaemons/${LABEL}.plist"
LOG_FILE="/var/log/cloudgpu-agent.log"

# sudo 会把 PATH 换成 secure_path；这里只在末尾补上系统目录，确保 sysctl、launchctl 等找得到。
PATH="${PATH}:/usr/bin:/bin:/usr/sbin:/sbin"
export PATH

# ---- 输出 --------------------------------------------------------------------
c_red()    { printf '\033[1;31m%s\033[0m\n' "$1"; }
c_green()  { printf '\033[1;32m%s\033[0m\n' "$1"; }
c_blue()   { printf '\033[1;34m%s\033[0m\n' "$1"; }
c_yellow() { printf '\033[1;33m%s\033[0m\n' "$1"; }
bar() { printf '%s\n' "============================================================"; }
die() { c_red "错误：$1" >&2; exit 1; }

usage() {
  cat <<USAGE
用法：sudo bash install-macos.sh <SUPPLIER_TOKEN> [选项]
      sudo bash install-macos.sh --enroll <注册码> [选项]
  --enroll <注册码>                  用批量注册码（cgek_ 开头）登记，代替供应商 token
  --name <设备名>                    首次登记时的设备名（最多 64 个字符）
  --yes, -y                          不问任何问题（批量安装用）
  --toolkit                          装完 agent 后接着运行预装 AI 工具包脚本（失败时退出码 3）
  --dry-run                          只打印要执行的命令，不改动这台机器
  --force                            有租约在进行时也照样升级（会中断租户）
  --binary <文件>                    用本地的 agent 二进制，不下载（仍然校验 sha256）
  --no-tenant-admin                  整机租户只给普通账号（默认是管理员）
  --allow-virtual-for-internal-test  仅限 CloudGPU 内部测试：允许在虚拟机里安装并接单
USAGE
}

# ---- 参数 --------------------------------------------------------------------
TOKEN=""
DRY_RUN=0
FORCE=0
ALLOW_VIRTUAL=0
NO_TENANT_ADMIN=0
LOCAL_BINARY=""
ENROLL_KEY=""
DEVICE_NAME=""
NAME_GIVEN=0
ASSUME_YES=0
WITH_TOOLKIT=0
while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY_RUN=1 ;;
    --enroll)
      [ $# -ge 2 ] || die "--enroll 后面要跟注册码"
      ENROLL_KEY="$2"; shift ;;
    --enroll=*) ENROLL_KEY="${1#--enroll=}" ;;
    --name)
      [ $# -ge 2 ] || die "--name 后面要跟设备名"
      DEVICE_NAME="$2"; NAME_GIVEN=1; shift ;;
    --name=*) DEVICE_NAME="${1#--name=}"; NAME_GIVEN=1 ;;
    -y|--yes) ASSUME_YES=1 ;;
    --toolkit) WITH_TOOLKIT=1 ;;
    --force) FORCE=1 ;;
    --allow-virtual-for-internal-test) ALLOW_VIRTUAL=1 ;;
    --no-tenant-admin) NO_TENANT_ADMIN=1 ;;
    --binary)
      [ $# -ge 2 ] || die "--binary 后面要跟一个文件路径"
      LOCAL_BINARY="$2"; shift ;;
    --binary=*) LOCAL_BINARY="${1#--binary=}" ;;
    -h|--help) usage; exit 0 ;;
    -*) die "未知选项：$1（--help 查看用法）" ;;
    *)
      [ -z "$TOKEN" ] || die "多余的参数：$1"
      TOKEN="$1" ;;
  esac
  shift
done

# 测试用：--dry-run 时可以用 CLOUDGPU_TEST_ROOT 把「读现有文件」的位置挪到一个临时目录。
# 只影响读（现有配置、租约状态文件），打印出来的命令仍是真实路径；真正安装时一律忽略。
ROOT=""
if [ "$DRY_RUN" = 1 ]; then
  ROOT="${CLOUDGPU_TEST_ROOT:-}"
fi
p() { printf '%s%s' "$ROOT" "$1"; }

# run：真正执行，或者在 --dry-run 时只打印（带 shell 转义，复制出来就能跑）。
run() {
  if [ "$DRY_RUN" = 1 ]; then
    printf '+'
    printf ' %q' "$@"
    printf '\n'
  else
    "$@"
  fi
}

# write_file 路径 权限：从标准输入写文件。先写同目录下的临时文件再改名，写到一半不会留下半个文件。
# --dry-run 时打印路径和内容；内容里的 token / 注册码 / 设备凭据都换成 ***
# （三者都校验过只含字母数字 - _，可以直接放进 sed）。
SECRET=""
write_file() {
  dest="$1"; mode="$2"
  if [ "$DRY_RUN" = 1 ]; then
    printf '+ write %s (mode %s, owner root:wheel)\n' "$dest" "$mode"
    mask=""
    for v in "$TOKEN" "$ENROLL_KEY" "$SECRET"; do
      [ -n "$v" ] && mask="${mask}s/${v}/***/g; "
    done
    sed "${mask}s/^/|   /"
    return 0
  fi
  tmp="${dest}.tmp.$$"
  ( umask 077; cat >"$tmp" )
  chmod "$mode" "$tmp"
  chown root:wheel "$tmp"
  mv -f "$tmp" "$dest"
}

bar
c_blue "  CloudGPU Agent 安装（macOS 整机出租）"
[ "$DRY_RUN" = 1 ] && c_yellow "  --dry-run：只打印命令，不改动这台机器"
bar

# ---- 1. 环境检查 -------------------------------------------------------------
if [ "$DRY_RUN" != 1 ] && [ "$(id -u)" != 0 ]; then
  die "需要 root 权限运行：curl -fsSL https://${HUB_HOST}/install-macos.sh | sudo bash -s <token>"
fi

OS_UNAME="$(uname -s)"
[ "$OS_UNAME" = "Darwin" ] || die "这个脚本只用于 macOS（检测到 ${OS_UNAME}）。Linux GPU 服务器请用 https://${HUB_HOST}/install.sh"

ARCH="$(uname -m)"
if [ "$ARCH" != "arm64" ]; then
  # Apple 芯片上用 Rosetta 跑的终端也会报 x86_64：提示换成原生终端，但同样拒绝。
  if [ "$(sysctl -n hw.optional.arm64 2>/dev/null || true)" = "1" ]; then
    die "终端运行在 Rosetta（x86_64）下。请关掉「使用 Rosetta 打开」，用原生终端重新运行。"
  fi
  die "只支持 Apple 芯片（M 系列，arm64）的 Mac，检测到 ${ARCH}。Intel Mac 不能上架。"
fi
c_green "  [ok] Apple 芯片（arm64）"

OS_VERSION="$(sw_vers -productVersion 2>/dev/null || true)"
OS_MAJOR="${OS_VERSION%%.*}"
case "$OS_MAJOR" in
  ''|*[!0-9]*) die "读不到 macOS 版本（sw_vers 返回「${OS_VERSION}」）" ;;
esac
[ "$OS_MAJOR" -ge 13 ] || die "需要 macOS 13 或更新版本，当前是 ${OS_VERSION}。"
c_green "  [ok] macOS ${OS_VERSION}"

# 虚拟机判断和 agent（internal/macinfo）一致，宁严勿宽：任何一条成立就当虚拟机。
HV_PRESENT="$(sysctl -n kern.hv_vmm_present 2>/dev/null || true)"
HW_MODEL="$(sysctl -n hw.model 2>/dev/null || true)"
CPU_BRAND="$(sysctl -n machdep.cpu.brand_string 2>/dev/null || true)"
IS_VIRTUAL=0
if [ "$HV_PRESENT" = "1" ]; then IS_VIRTUAL=1; fi
case "$HW_MODEL" in VirtualMac*) IS_VIRTUAL=1 ;; esac
case "$CPU_BRAND" in *[Vv]irtual*) IS_VIRTUAL=1 ;; esac

if [ "$IS_VIRTUAL" = 1 ] && [ "$ALLOW_VIRTUAL" != 1 ]; then
  die "检测到虚拟机（hw.model=${HW_MODEL:-?}，kern.hv_vmm_present=${HV_PRESENT:-?}）。
       个人商家必须整机出租，虚拟机不能安装。"
fi
if [ "$ALLOW_VIRTUAL" = 1 ]; then
  bar
  c_red "  !!! 警告：--allow-virtual-for-internal-test 已打开 !!!"
  c_red "  !!! 配置里会写 allow_virtual: true，这台机器在虚拟机里也会接单。    !!!"
  c_red "  !!! 只用于 CloudGPU 内部测试。商家的机器绝对不要用这个选项。       !!!"
  bar
else
  c_green "  [ok] 物理机（${HW_MODEL:-未知型号}）"
fi

# FileVault 开着时，重启后要有人在本机输入密码解锁磁盘，agent 才会启动；只提醒，不拒绝。
if command -v fdesetup >/dev/null 2>&1 && fdesetup status 2>/dev/null | grep -q "FileVault is On"; then
  c_yellow "  [!] FileVault 已开启：每次重启后要有人在这台 Mac 上解锁，agent 才会重新上线。"
fi
# 睡眠没关会掉线；只提醒，命令见 docs/macos-merchant.md。
if command -v pmset >/dev/null 2>&1; then
  SLEEP_MIN="$(pmset -g 2>/dev/null | awk '$1 == "sleep" { print $2; exit }' || true)"
  if [ -n "$SLEEP_MIN" ] && [ "$SLEEP_MIN" != "0" ]; then
    c_yellow "  [!] 系统睡眠没有关闭（sleep ${SLEEP_MIN}）。请运行：sudo pmset -a sleep 0 disksleep 0"
  fi
fi

# ---- 2. 凭据和现有配置 -------------------------------------------------------
# 重装 / 升级：命令里没给 token / 注册码，就沿用现有配置里的（设备凭据优先，其次 token，再次注册码）；
# agent_id 一律沿用，hub 才认得这是同一台机器。命令里给了新的 token / 注册码，就用新的重新登记
# （同一家的设备 hub 会重新下发凭据），旧的设备凭据不再写回。
yaml_value() {  # yaml_value 键 文件：取顶层「键: 值」的值，去掉两端引号
  # 末尾 || true：pipefail 下 head 提前关管道不能让整个脚本退出。
  sed -n "s/^$1:[[:space:]]*//p" "$2" 2>/dev/null | head -n 1 | sed 's/^"\(.*\)"$/\1/; s/^'"'"'\(.*\)'"'"'$/\1/' || true
}
OLD_AGENT_ID=""
OLD_TENANT_ADMIN=""
OLD_SECRET=""
OLD_TOKEN=""
OLD_ENROLL=""
OLD_NAME=""
if [ -f "$(p "$CONFIG_FILE")" ]; then
  OLD_AGENT_ID="$(yaml_value agent_id "$(p "$CONFIG_FILE")")"
  OLD_TENANT_ADMIN="$(yaml_value mac_tenant_admin "$(p "$CONFIG_FILE")")"
  OLD_SECRET="$(yaml_value agent_secret "$(p "$CONFIG_FILE")")"
  OLD_TOKEN="$(yaml_value supplier_token "$(p "$CONFIG_FILE")")"
  OLD_ENROLL="$(yaml_value enroll_key "$(p "$CONFIG_FILE")")"
  # 设备名是单引号写的（' 写成 ''）
  OLD_NAME="$(yaml_value name "$(p "$CONFIG_FILE")" | sed "s/''/'/g")"
fi
[ -z "$TOKEN" ] || [ -z "$ENROLL_KEY" ] || die "供应商 token 和 --enroll 注册码只能给一个。"
case "$OLD_AGENT_ID" in
  *[!A-Za-z0-9._-]*) die "现有配置里的 agent_id 含有意外字符：${OLD_AGENT_ID}。请联系 suppliers@${HUB_HOST}。" ;;
esac
AUTH_KIND=""
if [ -n "$TOKEN" ]; then
  AUTH_KIND="token"
elif [ -n "$ENROLL_KEY" ]; then
  AUTH_KIND="enroll"
elif [ -n "$OLD_SECRET" ] && [ -n "$OLD_AGENT_ID" ]; then
  AUTH_KIND="secret"; SECRET="$OLD_SECRET"
elif [ -n "$OLD_TOKEN" ]; then
  AUTH_KIND="token"; TOKEN="$OLD_TOKEN"
elif [ -n "$OLD_ENROLL" ]; then
  AUTH_KIND="enroll"; ENROLL_KEY="$OLD_ENROLL"
else
  die "用法：curl -fsSL https://${HUB_HOST}/install-macos.sh | sudo bash -s <SUPPLIER_TOKEN>
       或：  curl -fsSL https://${HUB_HOST}/install-macos.sh | sudo bash -s -- --enroll <注册码> --yes
       （token 和注册码在 https://${HUB_HOST}/suppliers/dashboard 获取）"
fi
case "$AUTH_KIND" in
  token)
    case "$TOKEN" in
      *[!A-Za-z0-9_-]*) die "token 格式不对：只能包含字母、数字、- 和 _。请从商家后台原样复制。" ;;
    esac ;;
  enroll)
    EK_HEX="${ENROLL_KEY#cgek_}"
    case "$ENROLL_KEY" in
      cgek_*) ;;
      *) die "注册码格式不对：应该是 cgek_ 开头。请从商家后台原样复制。" ;;
    esac
    case "$EK_HEX" in
      *[!0-9a-f]*) die "注册码格式不对：cgek_ 后面应该是 48 位小写十六进制。请从商家后台原样复制。" ;;
    esac
    [ "${#EK_HEX}" -eq 48 ] || die "注册码格式不对：cgek_ 后面应该是 48 位小写十六进制。请从商家后台原样复制。" ;;
  secret)
    case "$SECRET" in
      *[!0-9a-f]*) die "现有配置里的 agent_secret 格式不对。请在商家后台复制安装命令重新登记。" ;;
    esac
    [ "${#SECRET}" -eq 64 ] || die "现有配置里的 agent_secret 格式不对。请在商家后台复制安装命令重新登记。" ;;
esac
if [ "$AUTH_KIND" != "token" ] && [ "$AGENT_SUPPORTS_CREDENTIAL" != 1 ]; then
  die "这一版安装脚本带的 agent（${AGENT_VERSION}）还不支持注册码 / 设备凭据。请改用供应商 token 安装，或稍后重试。"
fi

# 设备名：命令里给了就用（去掉控制字符和两端空白；超过 64 个字符就不带，之后在商家后台改）；没给沿用现有配置里的。
clean_name() {
  printf '%s' "$1" | LC_ALL=C tr -d '\000-\037\177' | sed 's/^[[:space:]]*//; s/[[:space:]]*$//'
}
name_chars() {  # 字符数（UTF-8）；系统没有 UTF-8 locale 时按字节数，只会偏大
  best=${#1}
  for loc in en_US.UTF-8 C.UTF-8; do
    n="$( (LC_ALL=$loc; printf '%s' "${#1}") 2>/dev/null || true)"
    case "$n" in ''|*[!0-9]*) ;; *) [ "$n" -lt "$best" ] && best=$n ;; esac
  done
  printf '%s' "$best"
}
if [ "$NAME_GIVEN" = 1 ]; then
  DEVICE_NAME="$(clean_name "$DEVICE_NAME")"
  if [ "$(name_chars "$DEVICE_NAME")" -gt 64 ]; then
    c_yellow "  [!] 设备名超过 64 个字符，这次不带设备名；可以之后在商家后台改名。"
    DEVICE_NAME=""
  fi
else
  DEVICE_NAME="$(clean_name "$OLD_NAME")"
fi

# ---- 3. 有租户时不升级 -------------------------------------------------------
# 升级要重启 agent：租约中途重启，agent 启动时会把租户账号当孤儿删掉，正在用的客户就断了。
if [ -e "$(p "$CLAIM_FILE")" ]; then
  if [ "$FORCE" != 1 ]; then
    die "这台 Mac 上有租约在进行，或上一个租户账号还没清理（${CLAIM_FILE} 存在）。
       现在升级会中断租户。请等租约结束后再运行；确实要升级请加 --force。"
  fi
  c_yellow "  [!] --force：有租约状态文件，仍然升级。agent 重启后会删掉那个租户账号。"
fi

# ---- 4. 下载并校验 agent -----------------------------------------------------
AGENT_SHA256="${CLOUDGPU_AGENT_SHA256:-$PINNED_SHA256}"
AGENT_SHA256="$(printf '%s' "$AGENT_SHA256" | tr 'A-F' 'a-f')"
case "$AGENT_SHA256" in
  "") die "cloudgpu-agent ${AGENT_VERSION}（${ARCH_TAG}）还没有发布校验值，拒绝安装。请稍后重试，或联系 suppliers@${HUB_HOST}。" ;;
esac
case "$AGENT_SHA256" in
  *[!0-9a-f]*) die "sha256 校验值格式不对：${AGENT_SHA256}" ;;
esac
[ "${#AGENT_SHA256}" -eq 64 ] || die "sha256 校验值格式不对：${AGENT_SHA256}"

AGENT_FILE="cloudgpu-agent-${ARCH_TAG}-${AGENT_VERSION}"
agent_ok() {  # 文件存在、非空、sha256 对得上
  [ -s "$1" ] || return 1
  got="$(shasum -a 256 "$1" 2>/dev/null | awk '{ print $1 }')"
  [ "$got" = "$AGENT_SHA256" ]
}

if [ "$DRY_RUN" = 1 ]; then
  if [ -n "$LOCAL_BINARY" ]; then
    printf '+ verify sha256 %s == %s\n' "$LOCAL_BINARY" "$AGENT_SHA256"
  else
    run curl -fsSL --noproxy '*' --retry 2 -m 300 -o /tmp/cloudgpu-agent.gz "${DL_DIRECT_BASE}/${AGENT_FILE}.gz"
    run curl -fsSL --retry 3 -m 300 -o /tmp/cloudgpu-agent "${AGENT_URL_BASE}/${AGENT_FILE}"
    printf '+ verify sha256 == %s（对不上就拒绝安装）\n' "$AGENT_SHA256"
  fi
  TMP_BIN="/tmp/cloudgpu-agent"
else
  WORK_DIR="$(mktemp -d /tmp/cloudgpu-agent.XXXXXX)"
  trap 'rm -rf "$WORK_DIR"' EXIT
  TMP_BIN="${WORK_DIR}/cloudgpu-agent"
  if [ -n "$LOCAL_BINARY" ]; then
    [ -f "$LOCAL_BINARY" ] || die "找不到文件：${LOCAL_BINARY}"
    cp "$LOCAL_BINARY" "$TMP_BIN"
    agent_ok "$TMP_BIN" || die "${LOCAL_BINARY} 的 sha256 和发布值对不上，拒绝安装。"
  else
    c_blue "  下载 cloudgpu-agent ${AGENT_VERSION}（${ARCH_TAG}）"
    ( curl -fsSL --noproxy '*' --retry 2 -m 300 -o "${TMP_BIN}.gz" "${DL_DIRECT_BASE}/${AGENT_FILE}.gz" \
        && gunzip -c "${TMP_BIN}.gz" >"$TMP_BIN" ) 2>/dev/null || true
    rm -f "${TMP_BIN}.gz"
    if ! agent_ok "$TMP_BIN"; then
      curl -fsSL --retry 3 -m 300 -o "$TMP_BIN" "${AGENT_URL_BASE}/${AGENT_FILE}" 2>/dev/null || true
    fi
    if ! agent_ok "$TMP_BIN"; then
      die "下载 cloudgpu-agent 失败，或 sha256 校验不通过，已拒绝安装。
       请检查网络后重新运行同一条命令；一直失败请联系 suppliers@${HUB_HOST}。"
    fi
  fi
  c_green "  [ok] sha256 校验通过"
fi

# ---- 5. 停掉旧的 agent（重装 / 升级）-----------------------------------------
loaded() { launchctl print "system/${LABEL}" >/dev/null 2>&1; }
if [ "$DRY_RUN" = 1 ]; then
  printf '# 已加载时先卸下旧的 LaunchDaemon：\n'
  run launchctl bootout "system/${LABEL}"
elif loaded; then
  c_blue "  停止正在运行的旧 agent"
  launchctl bootout "system/${LABEL}" 2>/dev/null || true
  i=0
  while loaded && [ $i -lt 20 ]; do sleep 1; i=$((i + 1)); done
  loaded && die "旧的 agent 停不下来（launchctl bootout system/${LABEL}），请重启 Mac 后再运行。"
fi

# ---- 6. 安装二进制 -----------------------------------------------------------
run install -d -m 755 -o root -g wheel "$INSTALL_DIR" "$BIN_DIR"
run install -m 755 -o root -g wheel "$TMP_BIN" "${BINARY_PATH}.new"
# curl 下载的文件没有隔离属性；用 --binary 从浏览器下载的文件可能有，去掉它（没有也不报错）。
if [ "$DRY_RUN" = 1 ]; then
  run xattr -d com.apple.quarantine "${BINARY_PATH}.new"
else
  xattr -d com.apple.quarantine "${BINARY_PATH}.new" 2>/dev/null || true
fi
run mv -f "${BINARY_PATH}.new" "$BINARY_PATH"
c_green "  [ok] agent 已安装到 ${BINARY_PATH}"

# ---- 7. 写配置 ---------------------------------------------------------------
run install -d -m 700 -o root -g wheel "$CONFIG_DIR"
VIRT_VALUE="false"
[ "$ALLOW_VIRTUAL" = 1 ] && VIRT_VALUE="true"
# 整机租户默认是管理员。商家关掉过（现有配置里是 false）就一直保留，升级不会悄悄改回去。
ADMIN_VALUE="true"
if [ "$NO_TENANT_ADMIN" = 1 ] || [ "$OLD_TENANT_ADMIN" = "false" ]; then
  ADMIN_VALUE="false"
fi
{
  printf '# CloudGPU agent 配置（macOS 整机出租），由 install-macos.sh 生成；重新安装会覆盖。\n'
  printf 'hub_url: %s\n' "$HUB_URL"
  case "$AUTH_KIND" in
    secret)
      printf '# 这台设备自己的凭据（agent 首次登记后由 CloudGPU 下发）。\n'
      printf 'agent_secret: "%s"\n' "$SECRET" ;;
    enroll)
      printf '# 批量注册码：agent 第一次连上后换成这台设备自己的凭据，这一行会被删掉。\n'
      printf 'enroll_key: "%s"\n' "$ENROLL_KEY" ;;
    *)
      printf 'supplier_token: "%s"\n' "$TOKEN" ;;
  esac
  if [ -n "$DEVICE_NAME" ]; then
    printf "name: '%s'\n" "$(printf '%s' "$DEVICE_NAME" | sed "s/'/''/g")"
  fi
  printf 'runtime: macos\n'
  printf '# 个人商家必须整机出租；只有 CloudGPU 内部测试才会是 true。\n'
  printf 'allow_virtual: %s\n' "$VIRT_VALUE"
  printf '# 整机租户是不是管理员（默认 true）。改成 false 并重启 agent，之后的租户只是普通账号。\n'
  printf 'mac_tenant_admin: %s\n' "$ADMIN_VALUE"
  printf 'heartbeat_seconds: 15\n'
  if [ -n "$OLD_AGENT_ID" ]; then
    printf 'agent_id: %s\n' "$OLD_AGENT_ID"
  fi
} | write_file "$CONFIG_FILE" 600
c_green "  [ok] 配置已写入 ${CONFIG_FILE}（权限 600，runtime: macos，allow_virtual: ${VIRT_VALUE}，mac_tenant_admin: ${ADMIN_VALUE}）"

# 日志里有租约信息：先建好并设成只有 root 能读，launchd 会接着往里追加，不改权限。
if [ "$DRY_RUN" = 1 ] || [ ! -e "$LOG_FILE" ]; then
  run touch "$LOG_FILE"
fi
run chown root:wheel "$LOG_FILE"
run chmod 600 "$LOG_FILE"

# ---- 8. LaunchDaemon ---------------------------------------------------------
write_file "$PLIST" 644 <<PLISTEOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>${LABEL}</string>
	<key>ProgramArguments</key>
	<array>
		<string>${BINARY_PATH}</string>
		<string>--config</string>
		<string>${CONFIG_FILE}</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>10</integer>
	<key>ProcessType</key>
	<string>Standard</string>
	<key>StandardOutPath</key>
	<string>${LOG_FILE}</string>
	<key>StandardErrorPath</key>
	<string>${LOG_FILE}</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>/usr/bin:/bin:/usr/sbin:/sbin</string>
	</dict>
</dict>
</plist>
PLISTEOF
run plutil -lint "$PLIST"

LOG_START=0
if [ "$DRY_RUN" != 1 ] && [ -f "$LOG_FILE" ]; then
  LOG_START="$(wc -c <"$LOG_FILE" | tr -d ' ')"
fi
# 以前被 launchctl disable 过的话 bootstrap 会失败，先 enable。
run launchctl enable "system/${LABEL}"
if [ "$DRY_RUN" = 1 ]; then
  run launchctl bootstrap system "$PLIST"
else
  # 刚 bootout 完立刻 bootstrap 偶尔报 5: Input/output error，重试几次。
  ok=0
  for i in 1 2 3 4 5; do
    if launchctl bootstrap system "$PLIST" 2>/dev/null; then ok=1; break; fi
    if loaded; then ok=1; break; fi
    sleep 2
  done
  [ $ok = 1 ] || die "launchctl bootstrap system ${PLIST} 失败。请把 sudo tail -n 50 ${LOG_FILE} 的输出发给 suppliers@${HUB_HOST}。"
fi
c_green "  [ok] LaunchDaemon ${LABEL} 已安装并启动（开机自动运行）"

# ---- 9. 等它连上 hub ---------------------------------------------------------
CONNECTED=0
if [ "$DRY_RUN" != 1 ]; then
  for i in $(seq 1 20); do
    if tail -c +$((LOG_START + 1)) "$LOG_FILE" 2>/dev/null | grep -q "connected and registered"; then
      CONNECTED=1; break
    fi
    sleep 1
  done
fi

bar
if [ "$DRY_RUN" = 1 ]; then
  c_yellow "  --dry-run 结束，没有改动这台机器。"
elif [ $CONNECTED = 1 ]; then
  c_green "  完成：agent 已连上 CloudGPU。"
  c_green "  新机器要人工审核后才会接单，审核通过后商家后台的状态会变化。"
else
  c_yellow "  agent 已在运行，但还没有连上 CloudGPU。"
  c_yellow "  请查看日志：sudo tail -n 50 ${LOG_FILE}"
fi
bar

# ---- 10. 预装 AI 工具包（--toolkit）-----------------------------------------
# 工具包要以商家自己的管理员账号运行（它拒绝 root，中途自己 sudo -v 问一次密码，最后调 agent 记基线）。
# 账号取运行 sudo 的那个人（SUDO_USER），没有就取当前登录在屏幕前的用户；都不是普通账号就不跑。
# 不改 sudoers、不替商家输密码。失败不影响 agent，脚本最后退出码 3。
TOOLKIT_STATE=""   # ""=没要求  ok  failed
if [ "$WITH_TOOLKIT" = 1 ]; then
  TK_USER="${SUDO_USER:-}"
  if [ -z "$TK_USER" ] || [ "$TK_USER" = root ]; then
    TK_USER="$(stat -f%Su /dev/console 2>/dev/null || true)"
  fi
  case "$TK_USER" in
    ''|root|loginwindow|_*) TK_USER="" ;;
    *[!A-Za-z0-9._-]*) TK_USER="" ;;
  esac
  # --yes：工具包不读键盘（批量 SSH 没有终端）；否则从终端读（curl | bash 时标准输入是脚本本身）。
  TK_IN="/dev/null"
  if [ "$ASSUME_YES" != 1 ] && { : </dev/tty; } 2>/dev/null; then
    TK_IN="/dev/tty"
  fi
  if [ -z "$TK_USER" ]; then
    c_yellow "  [!] 找不到运行工具包的管理员账号（请用自己的管理员账号运行 sudo，不要直接用 root）。"
    TOOLKIT_STATE="failed"
  elif [ "$DRY_RUN" = 1 ]; then
    run curl -fsSL --retry 3 -m 120 -o /tmp/cloudgpu-macos-ai-toolkit.sh "$TOOLKIT_URL"
    run sudo -u "$TK_USER" -H bash /tmp/cloudgpu-macos-ai-toolkit.sh
    printf '#   （标准输入：%s）\n' "$TK_IN"
    TOOLKIT_STATE="ok"
  else
    c_blue "  以 ${TK_USER} 运行预装 AI 工具包（会问一次 ${TK_USER} 的管理员密码）"
    TK_FILE="$(mktemp /tmp/cloudgpu-macos-ai-toolkit.XXXXXX)"
    if curl -fsSL --retry 3 -m 120 -o "$TK_FILE" "$TOOLKIT_URL" && [ -s "$TK_FILE" ]; then
      chmod 644 "$TK_FILE"
      if sudo -u "$TK_USER" -H bash "$TK_FILE" <"$TK_IN"; then
        TOOLKIT_STATE="ok"
      else
        TOOLKIT_STATE="failed"
      fi
    else
      c_yellow "  [!] 下载 ${TOOLKIT_URL} 失败。"
      TOOLKIT_STATE="failed"
    fi
    rm -f "$TK_FILE"
  fi
  if [ "$TOOLKIT_STATE" = ok ]; then
    c_green "  [ok] 预装 AI 工具包"
  else
    c_yellow "  [!] 预装 AI 工具包没有装好；agent 已经装好在运行。请按下面第 5 步手动补装。"
  fi
  bar
fi
if [ "$TOOLKIT_STATE" = ok ]; then
  TOOLKIT_STEP="5. 预装 AI 工具包已由 --toolkit 装好；之后要更新时再运行一次 macos-ai-toolkit.sh。"
else
  TOOLKIT_STEP="5. 安装预装 AI 工具包（必需）：用你自己的管理员账号、不加 sudo 运行
         curl -fsSL ${TOOLKIT_URL} -o macos-ai-toolkit.sh
         bash macos-ai-toolkit.sh"
fi

cat <<NEXT

  接下来请你手动完成（详见 docs/macos-merchant.md）：
    1. 关闭睡眠：sudo pmset -a sleep 0 disksleep 0
       并在「系统设置 → 通用 → 软件更新 → 自动更新」里关掉自动安装 macOS 更新。
    2. 远程登录（SSH）和屏幕共享由 agent 在每次出租时自动打开，你不用手动开。
    3. 如果之后日志里出现 home_still_exists / tenant_still_exists，
       请在「系统设置 → 隐私与安全性 → 完全磁盘访问权限」里添加 ${BINARY_PATH}。
    4. 不要登录 cg 开头的租户账号，也不要删除 ${STATE_DIR}。
    ${TOOLKIT_STEP}

  商家后台：https://${HUB_HOST}/suppliers/dashboard
  日志：    sudo tail -f ${LOG_FILE}
  重启：    sudo launchctl kickstart -k system/${LABEL}
  升级：    重新运行同一条安装命令（不带 token 也行，会沿用现有配置）
  卸载：    curl -fsSL https://${HUB_HOST}/uninstall-macos.sh | sudo bash

NEXT
if [ "$TOOLKIT_STATE" = failed ]; then
  exit 3
fi
