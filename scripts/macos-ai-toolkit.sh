#!/bin/bash
# CloudGPU 整机 Mac 的「预装 AI 工具包」
# ------------------------------------------------
# 用法（在要出租的那台 Mac 上，用商家自己的管理员账号打开「终端」，不要加 sudo）：
#   bash macos-ai-toolkit.sh            安装 / 更新全部工具（中途会问一次管理员密码）
#   bash macos-ai-toolkit.sh --check    只检查，不安装：逐项输出状态，全部就绪才返回 0
#
# 选项：
#   --check            只检查不安装（不需要管理员密码）
#   --dry-run          只打印要执行的命令，不改动这台机器
#   --force            有租约在进行（或上一个租户还没清掉）时也照样安装 / 更新
#   --update-comfyui   ComfyUI 已装好时也重新下载最新版（默认已装且签名有效就跳过）
#   --reinstall        全部重装（brew reinstall、npm 先卸再装、ComfyUI 重新下载）：
#                      agent 报某个工具被改过时用它修复
#   --rebaseline       不安装，只重新记录完整性基线：看过 agent 报的每一条残留、确认都是你自己装的或已经处理掉之后再用
#
# 做的事：
#   1. 检查：macOS 13 及以上、Apple 芯片（arm64）、不是 root、Xcode 命令行工具已装、没有租约在进行。
#   2. 安装 / 更新 Homebrew（官方安装脚本，NONINTERACTIVE），装到 /opt/homebrew。
#   3. Homebrew formula：git git-lfs node python@3.12 uv ffmpeg gh jq
#   4. Homebrew cask：claude chatgpt antigravity visual-studio-code google-chrome
#      （/Applications 里已有不是 Homebrew 装的同名 App 时保留原样，不覆盖）
#   5. npm 全局包：@anthropic-ai/claude-code @openai/codex @google/gemini-cli
#   6. ComfyUI 桌面版：官方 DMG，codesign --verify --deep --strict 和 spctl -a -vv 都通过才装进 /Applications。
#   7. /etc/paths.d/cloudgpu-homebrew：每个账号（包括之后新建的租户账号）登录后 PATH 里都有 /opt/homebrew/bin。
#   8. 权限：工具对其他账号「可读、可执行、不可写」，并用 nobody 账号实测一遍。
#   9. 写清单 /Library/Application Support/CloudGPU/toolkit.json（工具名、版本、检测时间），agent 每小时读一次。
#  10. 调 agent 记录完整性基线（sudo cloudgpu-agent -toolkit-record）：每个命令行工具安装目录的摘要、
#      每个 App 的签名身份，以及开机自启项、sudoers、全局 shell 配置等的现状。整机租户默认是管理员，
#      agent 每次退租后都拿这份基线全面比对，不一致就不上架，等你处理。需要先装好 agent。
#
# 不做的事：不下载来源不明的东西，不关 Gatekeeper，不改 SIP，不去掉任何 App 的隔离属性，
# 不碰用户账号，不替任何人登录 Claude / OpenAI / Google 账号。
# 租户的登录态都写在租户自己的家目录里，退租时 agent 删账号连家目录一起删掉。
#
# 可以重复运行：已经装好的只做更新。建议在没有租约时定期重跑一次，保持工具是新版。
# 本脚本兼容 macOS 自带的 bash 3.2：不用关联数组，不用 ${x,,}，set -u 下不展开空数组。

set -euo pipefail

BREW_PREFIX="/opt/homebrew"
BREW="${BREW_PREFIX}/bin/brew"
NPM="${BREW_PREFIX}/bin/npm"
HOMEBREW_INSTALL_URL="https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh"
COMFYUI_DMG_URL="https://download.comfy.org/mac/dmg/arm64"
# 下载跳转后只接受这两个主机（download.comfy.org 307 到 dl.todesktop.com）。
COMFYUI_HOSTS="download.comfy.org dl.todesktop.com"
COMFYUI_APP="/Applications/ComfyUI.app"
# ComfyUI 的开发者 Team ID。真机核实后填上，填了就强制比对；留空只打印，不当成已知。
COMFYUI_TEAM_ID=""
MANIFEST_DIR="/Library/Application Support/CloudGPU"
MANIFEST="${MANIFEST_DIR}/toolkit.json"
PATHS_FILE="/etc/paths.d/cloudgpu-homebrew"
CLAIM_FILE="/var/db/cloudgpu-agent/mac-claim.json"   # 有这个文件 = 有租户账号还在这台机器上
AGENT_BIN="/usr/local/cloudgpu-agent/bin/cloudgpu-agent"
INTEGRITY="${MANIFEST_DIR}/toolkit-integrity.json"   # 完整性基线，由 agent 写

# 工具清单，一行一个：名字|方式|来源|检测路径
# 名字是固定 id，agent（internal/toolkit）和后端（MacPreinstalledTool）按同一份白名单认，改这里要三处一起改。
catalog() {
  cat <<'EOF'
git|formula|git|/opt/homebrew/bin/git
git-lfs|formula|git-lfs|/opt/homebrew/bin/git-lfs
node|formula|node|/opt/homebrew/bin/node
python|formula|python@3.12|/opt/homebrew/bin/python3.12
uv|formula|uv|/opt/homebrew/bin/uv
ffmpeg|formula|ffmpeg|/opt/homebrew/bin/ffmpeg
gh|formula|gh|/opt/homebrew/bin/gh
jq|formula|jq|/opt/homebrew/bin/jq
claude-code|npm|@anthropic-ai/claude-code|/opt/homebrew/bin/claude
codex|npm|@openai/codex|/opt/homebrew/bin/codex
gemini-cli|npm|@google/gemini-cli|/opt/homebrew/bin/gemini
claude-desktop|cask|claude|/Applications/Claude.app
chatgpt|cask|chatgpt|/Applications/ChatGPT.app
antigravity|cask|antigravity|/Applications/Antigravity.app
vscode|cask|visual-studio-code|/Applications/Visual Studio Code.app
chrome|cask|google-chrome|/Applications/Google Chrome.app
comfyui|dmg|comfyui|/Applications/ComfyUI.app
EOF
}

# 工具链对其他账号要可读的目录（不含 var、etc 里别的配置：商家自己的数据库之类不能被放开）。
SHARED_DIRS="bin sbin Cellar Caskroom opt lib share include Frameworks etc/openssl@3 etc/ca-certificates"

# Homebrew 的进程内设置：不发统计、不打提示、我们自己先 update 一次就不要每条命令都 update。
export HOMEBREW_NO_ANALYTICS=1 HOMEBREW_NO_ENV_HINTS=1
PATH="${BREW_PREFIX}/bin:${BREW_PREFIX}/sbin:${PATH}:/usr/bin:/bin:/usr/sbin:/sbin"
export PATH

# ---- 输出 --------------------------------------------------------------------
c_red()    { printf '\033[1;31m%s\033[0m\n' "$1"; }
c_green()  { printf '\033[1;32m%s\033[0m\n' "$1"; }
c_blue()   { printf '\033[1;34m%s\033[0m\n' "$1"; }
c_yellow() { printf '\033[1;33m%s\033[0m\n' "$1"; }
bar() { printf '%s\n' "============================================================"; }
die() { c_red "错误：$1" >&2; exit 1; }
STEP=0
step() { STEP=$((STEP + 1)); c_blue "==> [${STEP}] $1"; }

usage() {
  cat <<USAGE
用法：bash macos-ai-toolkit.sh [选项]（用商家自己的管理员账号运行，不要加 sudo）
  --check            只检查不安装，逐项输出状态
  --dry-run          只打印要执行的命令，不改动这台机器
  --force            有租约在进行时也照样安装 / 更新（会影响正在用机器的租户）
  --update-comfyui   ComfyUI 已装好时也重新下载最新版
  --reinstall        全部重装（修复被改过的工具）
  --rebaseline       不安装，只重新记录完整性基线（确认残留都已处理之后）
USAGE
}

# ---- 参数 --------------------------------------------------------------------
MODE="install"
DRY_RUN=0
FORCE=0
UPDATE_COMFYUI=0
REINSTALL=0
while [ $# -gt 0 ]; do
  case "$1" in
    --check) MODE="check" ;;
    --rebaseline) MODE="rebaseline" ;;
    --reinstall) REINSTALL=1; UPDATE_COMFYUI=1 ;;
    --dry-run) DRY_RUN=1 ;;
    --force) FORCE=1 ;;
    --update-comfyui) UPDATE_COMFYUI=1 ;;
    -h|--help) usage; exit 0 ;;
    *) die "未知参数：$1（--help 查看用法）" ;;
  esac
  shift
done

# 测试用：只读的模式（--dry-run、--check）可以用 CLOUDGPU_TEST_ROOT 把「读现有文件」的位置挪到临时目录。
# 打印出来的命令和清单里的路径仍是真实路径；真正安装时一律忽略。
ROOT=""
if [ "$DRY_RUN" = 1 ] || [ "$MODE" = "check" ]; then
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

# ---- 检测：版本和「其他账号能不能用」 -----------------------------------------
# resolve 路径：顺着符号链接找到真正的文件（最多 40 层）。绝对路径的链接目标也加上测试根。
resolve() {
  f="$1"; n=0
  while [ -L "$f" ] && [ "$n" -lt 40 ]; do
    t="$(readlink "$f")"
    case "$t" in
      /*) f="${ROOT}${t}" ;;
      *) f="$(dirname "$f")/${t}" ;;
    esac
    n=$((n + 1))
  done
  printf '%s' "$f"
}

# clean_version：只留 [A-Za-z0-9._+-]、最长 32 个字符；不合格就是「不知道」，返回空。
clean_version() {
  v="$1"
  case "$v" in
    ''|*[!A-Za-z0-9._+-]*) v="" ;;
  esac
  [ "${#v}" -le 32 ] || v=""
  printf '%s' "$v"
}

# cli_version 路径：从符号链接指向的位置读版本，不执行工具本身。
#   .../Cellar/<名字>/<版本>/...、.../Caskroom/<名字>/<版本>/... 取 <版本>；
#   .../lib/node_modules/<包>/... 读那个包的 package.json 里的 version。
cli_version() {
  r="$(resolve "$1")"
  v=""
  case "$r" in
    */Cellar/*/*/*|*/Caskroom/*/*/*)
      rest="${r#*/Cellar/}"
      [ "$rest" != "$r" ] || rest="${r#*/Caskroom/}"
      rest="${rest#*/}"
      v="${rest%%/*}" ;;
    */lib/node_modules/*)
      base="${r%%/lib/node_modules/*}/lib/node_modules"
      rest="${r#*/lib/node_modules/}"
      case "$rest" in
        @*) pkg="$(printf '%s' "$rest" | cut -d/ -f1-2)" ;;
        *) pkg="${rest%%/*}" ;;
      esac
      if [ -f "${base}/${pkg}/package.json" ]; then
        v="$(sed -n 's/^[[:space:]]*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "${base}/${pkg}/package.json" | head -n 1 || true)"
      fi ;;
  esac
  clean_version "$v"
}

# app_version App 路径：Info.plist 里的 CFBundleShortVersionString。
app_version() {
  clean_version "$(defaults read "$1/Contents/Info" CFBundleShortVersionString 2>/dev/null || true)"
}

# tool_present 方式 路径（已加测试根）
tool_present() {
  case "$1" in
    formula|npm) [ -e "$2" ] && [ -f "$(resolve "$2")" ] ;;
    *) [ -d "$2" ] && [ -d "$2/Contents" ] ;;
  esac
}

tool_version() {
  case "$1" in
    formula|npm) cli_version "$2" ;;
    *) app_version "$2" ;;
  esac
}

# o_bits 路径：其他人（other）的三位权限，例如 r-x。目录的粘滞位 t 也算可进入。
# ls -ld 的前十列在 macOS 和 Linux 上格式一样；这里只看权限位，不解析文件名。
# shellcheck disable=SC2012
o_bits() { ls -ldn "$1" 2>/dev/null | cut -c8-10 || true; }
o_can_enter() { case "$(o_bits "$1")" in ??x|??t) return 0 ;; *) return 1 ;; esac; }

# dirs_enterable 路径：从这个路径的上一级一直到 / （或测试根）每一级目录，其他人都要能进入。
dirs_enterable() {
  d="$(dirname "$1")"
  while [ "$d" != "/" ] && [ "$d" != "." ] && [ "$d" != "$ROOT" ]; do
    o_can_enter "$d" || return 1
    d="$(dirname "$d")"
  done
  return 0
}

# tenant_ok 方式 路径（已加测试根）：租户这种「其他账号」能读能执行、不能写。看权限位，不需要 sudo。
# 不通过时把原因放在 WHY 里。
WHY=""
tenant_ok() {
  kind="$1"; f="$2"; WHY=""
  real="$(resolve "$f")"
  if ! dirs_enterable "$f" || ! dirs_enterable "$real"; then WHY="上级目录其他账号进不去"; return 1; fi
  bits="$(o_bits "$real")"
  case "$bits" in ?w?) WHY="其他账号可写（不安全）"; return 1 ;; esac
  case "$kind" in
    formula|npm)
      case "$bits" in r?x) return 0 ;; *) WHY="其他账号不能读或不能执行"; return 1 ;; esac ;;
    *)
      case "$bits" in r?x) ;; *) WHY="App 目录其他账号不能读或不能进入"; return 1 ;; esac
      if [ -n "$(find "$real/Contents/MacOS" -type f ! -perm -o+x -print 2>/dev/null | head -n 1 || true)" ]; then
        WHY="App 里的可执行文件其他账号不能执行"; return 1
      fi
      if [ -n "$(find "$real" ! -type l -perm -o+w -print 2>/dev/null | head -n 1 || true)" ]; then
        WHY="App 里有其他账号可写的文件（不安全）"; return 1
      fi
      return 0 ;;
  esac
}

# ---- 环境检查 -----------------------------------------------------------------
check_platform() {
  OS_UNAME="$(uname -s)"
  [ "$OS_UNAME" = "Darwin" ] || die "这个脚本只用于 macOS（检测到 ${OS_UNAME}）。"
  ARCH="$(uname -m)"
  if [ "$ARCH" != "arm64" ]; then
    if [ "$(sysctl -n hw.optional.arm64 2>/dev/null || true)" = "1" ]; then
      die "终端运行在 Rosetta（x86_64）下。请关掉「使用 Rosetta 打开」，用原生终端重新运行。"
    fi
    die "只支持 Apple 芯片（M 系列，arm64）的 Mac，检测到 ${ARCH}。"
  fi
  OS_VERSION="$(sw_vers -productVersion 2>/dev/null || true)"
  OS_MAJOR="${OS_VERSION%%.*}"
  case "$OS_MAJOR" in
    ''|*[!0-9]*) die "读不到 macOS 版本（sw_vers 返回「${OS_VERSION}」）" ;;
  esac
  [ "$OS_MAJOR" -ge 13 ] || die "需要 macOS 13 或更新版本，当前是 ${OS_VERSION}。"
  c_green "  [ok] Apple 芯片（arm64），macOS ${OS_VERSION}"
}

# ============================================================================
# --check：只检查
# ============================================================================
if [ "$MODE" = "check" ]; then
  bar
  c_blue "  CloudGPU 预装 AI 工具包：检查（不安装、不改动）"
  bar
  check_platform
  MISSING=0
  while IFS='|' read -r name kind src path <&3; do
    f="$(p "$path")"
    if ! tool_present "$kind" "$f"; then
      printf '  [缺]   %-15s %-14s %s（%s %s）\n' "$name" "-" "$path" "$kind" "$src"
      MISSING=$((MISSING + 1))
      continue
    fi
    ver="$(tool_version "$kind" "$f")"
    if tenant_ok "$kind" "$f"; then
      printf '  [ok]   %-15s %-14s %s\n' "$name" "${ver:-版本未知}" "$path"
    else
      printf '  [权限] %-15s %-14s %s：%s\n' "$name" "${ver:-版本未知}" "$path" "$WHY"
      MISSING=$((MISSING + 1))
    fi
  done 3<<EOF
$(catalog)
EOF
  if grep -qx "${BREW_PREFIX}/bin" "$(p "$PATHS_FILE")" 2>/dev/null; then
    printf '  [ok]   %-15s %-14s %s\n' "PATH" "-" "$PATHS_FILE"
  else
    printf '  [缺]   %-15s %-14s %s（新账号的 PATH 里没有 %s/bin）\n' "PATH" "-" "$PATHS_FILE" "$BREW_PREFIX"
    MISSING=$((MISSING + 1))
  fi
  if [ -s "$(p "$MANIFEST")" ]; then
    printf '  [ok]   %-15s %-14s %s\n' "manifest" "-" "$MANIFEST"
  else
    printf '  [缺]   %-15s %-14s %s（清单）\n' "manifest" "-" "$MANIFEST"
    MISSING=$((MISSING + 1))
  fi
  if [ -s "$(p "$INTEGRITY")" ]; then
    printf '  [ok]   %-15s %-14s %s\n' "integrity" "-" "$INTEGRITY"
  else
    printf '  [缺]   %-15s %-14s %s（完整性基线，安装时由 agent 记录）\n' "integrity" "-" "$INTEGRITY"
    MISSING=$((MISSING + 1))
  fi
  bar
  printf '  这里只看「装了没有、租户能不能用」。和基线逐项比对、找退租后的残留（要管理员密码）：\n'
  printf '    sudo %s -toolkit-verify\n' "$AGENT_BIN"
  if [ "$MISSING" = 0 ]; then
    c_green "  全部就绪。"
    exit 0
  fi
  c_yellow "  有 ${MISSING} 项没有就绪：运行 bash macos-ai-toolkit.sh（不带 --check）安装 / 修复。"
  exit 1
fi

# ============================================================================
# 安装 / 更新
# ============================================================================
bar
c_blue "  CloudGPU 预装 AI 工具包：安装 / 更新"
[ "$DRY_RUN" = 1 ] && c_yellow "  --dry-run：只打印命令，不改动这台机器"
bar

step "检查这台 Mac"
check_platform
if [ "$(id -u)" = 0 ]; then
  die "不要用 root / sudo 运行：Homebrew 不允许 root 安装。请用商家自己的管理员账号直接运行 bash macos-ai-toolkit.sh，需要管理员权限的几步脚本会自己问密码。"
fi
if ! xcode-select -p >/dev/null 2>&1; then
  die "没有找到 Xcode 命令行工具。请先运行：xcode-select --install
       在弹出的窗口里点「安装」，装完后重新运行本脚本。"
fi
c_green "  [ok] Xcode 命令行工具：$(xcode-select -p 2>/dev/null || true)"

# 需要管理员权限的几步（写 /etc/paths.d、写清单、修权限、读 agent 的状态目录）用 sudo；先问一次密码。
KEEPALIVE=""
WORK_DIR=""
cleanup() {
  [ -z "$KEEPALIVE" ] || kill "$KEEPALIVE" 2>/dev/null || true
  if [ -n "$WORK_DIR" ]; then
    [ ! -d "${WORK_DIR}/mnt" ] || hdiutil detach "${WORK_DIR}/mnt" -quiet 2>/dev/null || true
    rm -rf "$WORK_DIR"
  fi
}
trap cleanup EXIT
if [ "$DRY_RUN" = 1 ]; then
  run sudo -v
else
  c_blue "  需要管理员密码（只用于写系统目录和修权限）："
  sudo -v || die "没有拿到管理员权限。请确认当前账号是管理员。"
  # 安装可能很久，sudo 的凭据会过期：后台每 50 秒续一次，脚本退出就停。
  ( while kill -0 "$$" 2>/dev/null; do sudo -n true 2>/dev/null || true; sleep 50; done ) &
  KEEPALIVE=$!
fi

# 有租约时不装：升级会替换租户正在用的程序。
LEASE=0
if [ "$DRY_RUN" = 1 ]; then
  [ ! -e "$(p "$CLAIM_FILE")" ] || LEASE=1
elif sudo test -e "$CLAIM_FILE"; then
  LEASE=1
fi
if [ "$LEASE" = 1 ]; then
  if [ "$FORCE" != 1 ]; then
    die "这台 Mac 上有租约在进行，或上一个租户账号还没清理（${CLAIM_FILE} 存在）。
       现在安装 / 更新会替换租户正在用的程序。请等租约结束后再运行；确实要装请加 --force。"
  fi
  c_yellow "  [!] --force：有租约状态文件，仍然安装 / 更新。"
fi

FAILED=""
fail() { FAILED="${FAILED} $1"; c_red "  [失败] $1：$2"; }

# record_baseline：调 agent（root）记录完整性基线。agent 每次退租后拿它全面比对。
record_baseline() {
  if [ "$DRY_RUN" = 1 ]; then
    if [ "$FORCE" = 1 ]; then
      run sudo "$AGENT_BIN" -toolkit-record -force
    else
      run sudo "$AGENT_BIN" -toolkit-record
    fi
    return 0
  fi
  if [ ! -x "$AGENT_BIN" ]; then
    fail integrity "没有找到 agent（${AGENT_BIN}）。请先安装 agent（install-macos.sh），再重新运行本脚本记录基线。"
    return 0
  fi
  if [ "$FORCE" = 1 ]; then
    sudo "$AGENT_BIN" -toolkit-record -force || fail integrity "记录完整性基线失败"
  else
    sudo "$AGENT_BIN" -toolkit-record || fail integrity "记录完整性基线失败"
  fi
}

if [ "$MODE" = "rebaseline" ]; then
  step "重新记录完整性基线（不安装、不更新）"
  c_yellow "  只在你看过 agent 报的每一条（sudo ${AGENT_BIN} -toolkit-verify），确认都是你自己装的或已经处理掉之后再记录："
  c_yellow "  记录等于告诉 agent「现在这样是正常的」。"
  record_baseline
  bar
  if [ -n "$FAILED" ]; then
    c_red "  没有记录成功：${FAILED}"
    bar
    exit 1
  fi
  if [ "$DRY_RUN" = 1 ]; then
    c_yellow "  --dry-run 结束，没有改动这台机器。"
  else
    c_green "  完成：基线已更新，agent 会在下一次心跳时重新检查。"
  fi
  bar
  exit 0
fi

# ---- Homebrew -----------------------------------------------------------------
step "安装 / 更新 Homebrew（${BREW_PREFIX}）"
if [ -x "$(p "$BREW")" ]; then
  c_green "  [ok] 已安装 Homebrew"
elif [ "$DRY_RUN" = 1 ]; then
  run curl -fsSL --proto '=https' -o /tmp/homebrew-install.sh "$HOMEBREW_INSTALL_URL"
  printf '+ NONINTERACTIVE=1 /bin/bash /tmp/homebrew-install.sh\n'
else
  WORK_DIR="$(mktemp -d /tmp/cloudgpu-toolkit.XXXXXX)"
  curl -fsSL --proto '=https' --retry 3 -m 300 -o "${WORK_DIR}/homebrew-install.sh" "$HOMEBREW_INSTALL_URL" \
    || die "下载 Homebrew 官方安装脚本失败，请检查网络后重新运行。"
  [ -s "${WORK_DIR}/homebrew-install.sh" ] || die "Homebrew 官方安装脚本是空的，请重新运行。"
  NONINTERACTIVE=1 /bin/bash "${WORK_DIR}/homebrew-install.sh" || die "Homebrew 安装失败，请把上面的输出发给 suppliers@cloudgpu.app。"
  [ -x "$BREW" ] || die "Homebrew 安装后没有找到 ${BREW}。本脚本只支持 Apple 芯片默认的 ${BREW_PREFIX}。"
fi
run "$BREW" update
export HOMEBREW_NO_AUTO_UPDATE=1

# ---- 命令行工具（formula）-------------------------------------------------------
step "安装 / 更新命令行工具（Homebrew formula）"
while IFS='|' read -r name kind src path <&3; do
  [ "$kind" = "formula" ] || continue
  if [ -d "$(p "${BREW_PREFIX}/Cellar/${src}")" ] && [ "$REINSTALL" = 1 ]; then
    c_blue "  重装 ${src}"
    run "$BREW" reinstall "$src" || fail "$name" "brew reinstall ${src} 失败"
  elif [ -d "$(p "${BREW_PREFIX}/Cellar/${src}")" ]; then
    c_blue "  更新 ${src}"
    run "$BREW" upgrade "$src" || fail "$name" "brew upgrade ${src} 失败"
  else
    c_blue "  安装 ${src}"
    run "$BREW" install "$src" || fail "$name" "brew install ${src} 失败"
  fi
done 3<<EOF
$(catalog)
EOF

# ---- 桌面 App（cask）------------------------------------------------------------
step "安装 / 更新桌面 App（Homebrew cask）"
while IFS='|' read -r name kind src path <&3; do
  [ "$kind" = "cask" ] || continue
  if [ -d "$(p "${BREW_PREFIX}/Caskroom/${src}")" ] && [ "$REINSTALL" = 1 ]; then
    c_blue "  重装 ${src}"
    run "$BREW" reinstall --cask "$src" || fail "$name" "brew reinstall --cask ${src} 失败"
  elif [ -d "$(p "${BREW_PREFIX}/Caskroom/${src}")" ]; then
    c_blue "  更新 ${src}"
    # 这些 App 都会自己更新，brew 默认跳过；租户账号没有权限替换 /Applications 里的 App，所以由这里更新。
    run "$BREW" upgrade --cask --greedy-auto-updates "$src" || fail "$name" "brew upgrade --cask ${src} 失败"
  elif [ -d "$(p "$path")" ]; then
    c_yellow "  ${path} 已存在（不是 Homebrew 装的），保留现有版本，不覆盖。"
  else
    c_blue "  安装 ${src}"
    run "$BREW" install --cask "$src" || fail "$name" "brew install --cask ${src} 失败"
  fi
done 3<<EOF
$(catalog)
EOF

# ---- npm 全局包 -------------------------------------------------------------------
step "安装 / 更新 npm 全局包（装在 ${BREW_PREFIX}/lib/node_modules）"
while IFS='|' read -r name kind src path <&3; do
  [ "$kind" = "npm" ] || continue
  f="$(p "$path")"
  if [ -e "$f" ] || [ -L "$f" ]; then
    case "$(resolve "$f")" in
      */lib/node_modules/*) ;;
      *)
        # 同名命令不是 npm 装的（例如 codex 的 Homebrew cask）：不覆盖，沿用它。
        c_yellow "  ${path} 已由别的方式安装，跳过 npm 的 ${src}。"
        continue ;;
    esac
  fi
  if [ "$REINSTALL" = 1 ] && { [ -e "$f" ] || [ -L "$f" ]; }; then
    # 同一版本 npm install 不会重写文件：先卸再装，才能修复被改过的文件。
    c_blue "  重装 ${src}"
    run "$NPM" uninstall -g --no-fund --no-audit "$src" || fail "$name" "npm uninstall -g ${src} 失败"
  else
    c_blue "  安装 / 更新 ${src}"
  fi
  run "$NPM" install -g --no-fund --no-audit "${src}@latest" || fail "$name" "npm install -g ${src} 失败"
done 3<<EOF
$(catalog)
EOF

# ---- ComfyUI 桌面版 -------------------------------------------------------------
# verify_app App：签名完整（codesign --deep --strict）且 Gatekeeper 评估通过（公证过的开发者签名）。
verify_app() {
  if [ "$DRY_RUN" = 1 ]; then
    run codesign --verify --deep --strict --verbose=2 "$1"
    run spctl -a -vv "$1"
    printf '+ require spctl: accepted, source=Notarized Developer ID\n'
    return 0
  fi
  if ! codesign --verify --deep --strict --verbose=2 "$1" >/dev/null 2>&1; then
    c_red "  codesign 校验不通过：$1"; return 1
  fi
  assess="$(spctl -a -vv "$1" 2>&1 || true)"
  case "$assess" in
    *": accepted"*"source=Notarized Developer ID"*) ;;
    *) c_red "  Gatekeeper 评估不通过：$1"; printf '%s\n' "$assess" | sed 's/^/    /'; return 1 ;;
  esac
  team="$(codesign -dv "$1" 2>&1 | sed -n 's/^TeamIdentifier=//p' | head -n 1 || true)"
  if [ -n "$COMFYUI_TEAM_ID" ] && [ "$team" != "$COMFYUI_TEAM_ID" ]; then
    c_red "  开发者 Team ID 是「${team}」，和固定值 ${COMFYUI_TEAM_ID} 不一致：$1"; return 1
  fi
  c_green "  [ok] 签名有效、已公证（TeamIdentifier=${team:-?}）"
}

install_comfyui() {
  if [ -d "$(p "$COMFYUI_APP")" ] && [ "$UPDATE_COMFYUI" != 1 ]; then
    if verify_app "$COMFYUI_APP"; then
      c_green "  [ok] 已安装 ComfyUI，跳过下载（要更新加 --update-comfyui）"
      return 0
    fi
    c_yellow "  现有的 ${COMFYUI_APP} 校验不通过，重新下载。"
  fi
  if [ "$DRY_RUN" = 1 ]; then
    run curl -fL --proto '=https' --proto-redir '=https' --retry 3 -o /tmp/cloudgpu-toolkit/ComfyUI.dmg "$COMFYUI_DMG_URL"
    printf '+ require final download host in: %s\n' "$COMFYUI_HOSTS"
    run hdiutil attach -nobrowse -readonly -noautoopen -mountpoint /tmp/cloudgpu-toolkit/mnt /tmp/cloudgpu-toolkit/ComfyUI.dmg
    run ditto /tmp/cloudgpu-toolkit/mnt/ComfyUI.app /tmp/cloudgpu-toolkit/ComfyUI.app
    run hdiutil detach /tmp/cloudgpu-toolkit/mnt
    verify_app /tmp/cloudgpu-toolkit/ComfyUI.app
    run mv -f /tmp/cloudgpu-toolkit/ComfyUI.app "$COMFYUI_APP"
    verify_app "$COMFYUI_APP"
    return 0
  fi
  [ -n "$WORK_DIR" ] || WORK_DIR="$(mktemp -d /tmp/cloudgpu-toolkit.XXXXXX)"
  dmg="${WORK_DIR}/ComfyUI.dmg"
  c_blue "  下载 ComfyUI 官方 DMG"
  final="$(curl -fL --proto '=https' --proto-redir '=https' --retry 3 -m 3600 -o "$dmg" -w '%{url_effective}' "$COMFYUI_DMG_URL")" \
    || { fail comfyui "下载失败"; return 0; }
  host="${final#https://}"; host="${host%%/*}"
  case " ${COMFYUI_HOSTS} " in
    *" ${host} "*) ;;
    *) fail comfyui "下载跳到了意外的主机 ${host}，已丢弃"; return 0 ;;
  esac
  mkdir -p "${WORK_DIR}/mnt"
  if ! hdiutil attach -nobrowse -readonly -noautoopen -mountpoint "${WORK_DIR}/mnt" "$dmg" >/dev/null; then
    fail comfyui "DMG 打不开"; return 0
  fi
  if [ ! -d "${WORK_DIR}/mnt/ComfyUI.app" ]; then
    hdiutil detach "${WORK_DIR}/mnt" -quiet || true
    fail comfyui "DMG 里没有 ComfyUI.app"; return 0
  fi
  ditto "${WORK_DIR}/mnt/ComfyUI.app" "${WORK_DIR}/ComfyUI.app"
  hdiutil detach "${WORK_DIR}/mnt" -quiet || true
  if ! verify_app "${WORK_DIR}/ComfyUI.app"; then
    fail comfyui "签名校验不通过，没有安装"; return 0
  fi
  # 先把新版放到 /Applications 旁边，再替换旧版：任何一步失败，旧版都还在。
  rm -rf "${COMFYUI_APP}.new"
  ditto "${WORK_DIR}/ComfyUI.app" "${COMFYUI_APP}.new"
  if [ -d "$COMFYUI_APP" ]; then
    mv "$COMFYUI_APP" "${WORK_DIR}/ComfyUI.app.old"
  fi
  mv "${COMFYUI_APP}.new" "$COMFYUI_APP"
  verify_app "$COMFYUI_APP" || fail comfyui "装好后签名校验不通过"
}
step "安装 ComfyUI 桌面版（官方 DMG，校验签名后才安装）"
install_comfyui

# ---- PATH -------------------------------------------------------------------------
step "让所有账号（包括之后新建的租户账号）的 PATH 里都有 ${BREW_PREFIX}/bin"
# macOS 的 path_helper 在每个登录 shell 启动时读 /etc/paths.d，新建的账号也一样。
if [ "$DRY_RUN" = 1 ]; then
  printf '+ write %s (mode 644, owner root:wheel)\n|   %s/bin\n|   %s/sbin\n' "$PATHS_FILE" "$BREW_PREFIX" "$BREW_PREFIX"
else
  [ -n "$WORK_DIR" ] || WORK_DIR="$(mktemp -d /tmp/cloudgpu-toolkit.XXXXXX)"
  printf '%s/bin\n%s/sbin\n' "$BREW_PREFIX" "$BREW_PREFIX" >"${WORK_DIR}/paths"
  sudo install -m 644 -o root -g wheel "${WORK_DIR}/paths" "$PATHS_FILE"
fi
c_green "  [ok] ${PATHS_FILE}"

# ---- 权限 -------------------------------------------------------------------------
step "确认租户账号对这些程序可读、可执行、不可写"
# a+rX：其他人可读，目录和本来就可执行的文件其他人可进入 / 执行；o-w：其他人不可写。不改属主属组。
# 只在发现不合格的文件时才改（正常安装出来的权限本来就对，不做无用的改动）。
needs_fix() {
  [ -n "$(find "$1" ! -type l \( ! -perm -o+r -o -perm -o+w -o \( -type d ! -perm -o+x \) -o \( -type f -perm -u+x ! -perm -o+x \) \) -print 2>/dev/null | head -n 1 || true)" ]
}
fix_perms() {
  if [ "$DRY_RUN" = 1 ]; then
    run sudo chmod -R a+rX,o-w "$1"
  elif [ -e "$1" ] && needs_fix "$1"; then
    c_yellow "  修正权限：$1"
    sudo chmod -R a+rX,o-w "$1"
  fi
}
for d in $SHARED_DIRS; do
  [ "$DRY_RUN" = 1 ] || [ -e "${BREW_PREFIX}/${d}" ] || continue
  fix_perms "${BREW_PREFIX}/${d}"
done
while IFS='|' read -r name kind src path <&3; do
  case "$kind" in cask|dmg) ;; *) continue ;; esac
  [ "$DRY_RUN" = 1 ] || [ -d "$path" ] || continue
  fix_perms "$path"
done 3<<EOF
$(catalog)
EOF

# ---- 核实并写清单 ---------------------------------------------------------------
step "逐项核实，并写清单 ${MANIFEST}"
NOW="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
ENTRIES=""
while IFS='|' read -r name kind src path <&3; do
  f="$(p "$path")"
  if ! tool_present "$kind" "$f"; then
    [ "$DRY_RUN" = 1 ] || fail "$name" "装完后没有找到 ${path}"
    continue
  fi
  if ! tenant_ok "$kind" "$f"; then
    fail "$name" "$WHY"
    continue
  fi
  # 用 nobody（不属于任何组的系统账号）实测一遍：它能用，新建的普通租户账号就能用。
  if [ "$DRY_RUN" != 1 ]; then
    case "$kind" in
      formula|npm) probe="$path"; flag="-x" ;;
      *) probe="${path}/Contents/Info.plist"; flag="-r" ;;
    esac
    if ! sudo -u nobody /bin/test "$flag" "$probe"; then
      fail "$name" "nobody 账号读不到 ${probe}"
      continue
    fi
  fi
  ver="$(tool_version "$kind" "$f")"
  printf '  [ok]   %-15s %s\n' "$name" "${ver:-版本未知}"
  [ -z "$ENTRIES" ] || ENTRIES="${ENTRIES},"
  ENTRIES="${ENTRIES}
    {\"name\": \"${name}\", \"version\": \"${ver}\", \"checked_at\": \"${NOW}\"}"
done 3<<EOF
$(catalog)
EOF

MANIFEST_BODY="{
  \"schema\": \"cloudgpu_toolkit_v1\",
  \"checked_at\": \"${NOW}\",
  \"tools\": [${ENTRIES}
  ]
}"
if [ "$DRY_RUN" = 1 ]; then
  printf '+ write %s (mode 644, owner root:wheel)\n' "$MANIFEST"
  printf '%s\n' "$MANIFEST_BODY" | sed 's/^/|   /'
else
  printf '%s\n' "$MANIFEST_BODY" >"${WORK_DIR}/toolkit.json"
  sudo install -d -m 755 -o root -g wheel "$MANIFEST_DIR"
  sudo install -m 644 -o root -g wheel "${WORK_DIR}/toolkit.json" "$MANIFEST"
fi
c_green "  [ok] 清单已写入（agent 启动时和之后每小时读一次，上报给 CloudGPU 展示在货架上）"

step "记录完整性基线（agent 每次退租后拿它全面比对）"
record_baseline

bar
if [ "$DRY_RUN" = 1 ]; then
  c_yellow "  --dry-run 结束，没有改动这台机器。"
elif [ -n "$FAILED" ]; then
  c_red "  以下几项没有就绪：${FAILED}"
  c_red "  清单里只写了已就绪的工具。请处理上面的错误后重新运行；一直失败请联系 suppliers@cloudgpu.app。"
  bar
  exit 1
else
  c_green "  完成：工具包已就绪，所有账号都能用。"
fi
bar
cat <<NEXT

  检查：bash macos-ai-toolkit.sh --check
  全面比对和残留检查：sudo ${AGENT_BIN} -toolkit-verify
  更新：没有租约时重新运行 bash macos-ai-toolkit.sh（建议定期运行；运行完会自动重新记录基线）
  修复被改过的工具：bash macos-ai-toolkit.sh --reinstall
  看过并处理完残留后：bash macos-ai-toolkit.sh --rebaseline
  租户在这些工具里登录的账号（Claude、OpenAI、Google 等）都保存在租户自己的家目录里，
  退租时 agent 删除租户账号和家目录，登录态随之删除。

NEXT
