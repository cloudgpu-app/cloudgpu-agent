#!/bin/bash
# CloudGPU agent 的 macOS 卸载脚本（整机出租）
# ------------------------------------------------
# 用法：
#   curl -fsSL https://cloudgpu.app/uninstall-macos.sh | sudo bash
#   sudo bash uninstall-macos.sh [--force] [--dry-run]
#
# 做的事：停掉并卸下 LaunchDaemon，删除 plist、agent 二进制、frpc、配置和状态目录。
#
# 安全底线：
#   - 状态目录 /var/db/cloudgpu-agent 里有 mac-claim.json，说明有租户账号还在这台机器上
#     （租约进行中，或上一次退租没删干净）。这时删掉状态目录，就再也没有程序记得去删那个账号，
#     所以默认拒绝卸载；确实要卸载加 --force。
#   - 本脚本从不删除任何用户账号，包括 cg 开头的租户账号。
#   - 不关闭远程登录和屏幕共享（你原来可能就开着），需要的话按结尾的提示手动关。
#
# 兼容 macOS 自带的 bash 3.2。

set -euo pipefail

LABEL="app.cloudgpu.agent"
INSTALL_DIR="/usr/local/cloudgpu-agent"
FRPC_DIR="/usr/local/lib/cloudgpu-agent"     # agent 自己下载的 frpc（internal/runtime/runtime.go）
RUN_DIR="/var/run/cloudgpu-agent"            # frpc 的临时配置
CONFIG_DIR="/etc/cloudgpu-agent"
STATE_DIR="/var/db/cloudgpu-agent"
CLAIM_FILE="${STATE_DIR}/mac-claim.json"
PLIST="/Library/LaunchDaemons/${LABEL}.plist"
LOG_FILE="/var/log/cloudgpu-agent.log"

PATH="${PATH}:/usr/bin:/bin:/usr/sbin:/sbin"
export PATH

c_red()    { printf '\033[1;31m%s\033[0m\n' "$1"; }
c_green()  { printf '\033[1;32m%s\033[0m\n' "$1"; }
c_blue()   { printf '\033[1;34m%s\033[0m\n' "$1"; }
c_yellow() { printf '\033[1;33m%s\033[0m\n' "$1"; }
bar() { printf '%s\n' "============================================================"; }
die() { c_red "错误：$1" >&2; exit 1; }

DRY_RUN=0
FORCE=0
while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY_RUN=1 ;;
    --force) FORCE=1 ;;
    -h|--help)
      echo "用法：sudo bash uninstall-macos.sh [--force] [--dry-run]"
      echo "  --force    有租户账号还在这台机器上时也卸载（不会删除那个账号）"
      echo "  --dry-run  只打印要执行的命令，不改动这台机器"
      exit 0 ;;
    *) die "未知参数：$1（--help 查看用法）" ;;
  esac
  shift
done

# 测试用：--dry-run 时 CLOUDGPU_TEST_ROOT 把「读现有文件」的位置挪到临时目录；真正卸载时忽略。
ROOT=""
if [ "$DRY_RUN" = 1 ]; then
  ROOT="${CLOUDGPU_TEST_ROOT:-}"
fi
p() { printf '%s%s' "$ROOT" "$1"; }

run() {
  if [ "$DRY_RUN" = 1 ]; then
    printf '+'
    printf ' %q' "$@"
    printf '\n'
  else
    "$@"
  fi
}

loaded() { launchctl print "system/${LABEL}" >/dev/null 2>&1; }

# 状态文件里记着的租户账号名（只用来提示，绝不拿去删）。
tenant_of() {
  sed -n 's/.*"user":"\([^"]*\)".*/\1/p' "$1" 2>/dev/null | head -n 1 || true
}

bar
c_blue "  CloudGPU Agent 卸载（macOS）"
[ "$DRY_RUN" = 1 ] && c_yellow "  --dry-run：只打印命令，不改动这台机器"
bar

if [ "$DRY_RUN" != 1 ] && [ "$(id -u)" != 0 ]; then
  die "需要 root 权限运行：sudo bash uninstall-macos.sh"
fi
OS_UNAME="$(uname -s)"
[ "$OS_UNAME" = "Darwin" ] || die "这个脚本只用于 macOS（检测到 ${OS_UNAME}）。"

refuse_tenant() {
  t="$(tenant_of "$(p "$CLAIM_FILE")")"
  die "这台 Mac 上还有租户（账号：${t:-未知}；${CLAIM_FILE} 存在）。
       可能是租约正在进行，或上一次退租没删干净。现在卸载，那个账号就没有程序去清理了。
       请等租约结束、agent 清理完再卸载；商家后台显示异常请联系 suppliers@cloudgpu.app。
       确实要卸载请加 --force（不会删除那个账号，你需要自己处理）。"
}

# ---- 1. 有租户就拒绝 ---------------------------------------------------------
TENANT=""
if [ -e "$(p "$CLAIM_FILE")" ]; then
  [ "$FORCE" = 1 ] || refuse_tenant
  TENANT="$(tenant_of "$(p "$CLAIM_FILE")")"
  c_yellow "  [!] --force：状态文件存在（租户账号 ${TENANT:-未知}），仍然卸载。不会删除这个账号。"
fi

# ---- 2. 停掉 agent -----------------------------------------------------------
if [ "$DRY_RUN" = 1 ]; then
  printf '# 已加载时卸下 LaunchDaemon：\n'
  run launchctl bootout "system/${LABEL}"
elif loaded; then
  c_blue "  停止 agent"
  launchctl bootout "system/${LABEL}" 2>/dev/null || true
  i=0
  while loaded && [ $i -lt 20 ]; do sleep 1; i=$((i + 1)); done
  loaded && die "agent 停不下来（launchctl bootout system/${LABEL}），请重启 Mac 后再运行卸载。"
fi

# 第 1 步检查之后、agent 停下之前，可能刚好开了一单。agent 已停，不会再有新租约，这里再查一次：
# 有了就把 agent 拉起来（它启动时会清掉这个租户，hub 按掉线结单），然后拒绝。
if [ "$DRY_RUN" != 1 ] && [ "$FORCE" != 1 ] && [ -e "$CLAIM_FILE" ]; then
  if [ -f "$PLIST" ]; then
    launchctl bootstrap system "$PLIST" 2>/dev/null || true
  fi
  refuse_tenant
fi

# ---- 3. 删除文件 -------------------------------------------------------------
run rm -f "$PLIST"
run rm -rf "$INSTALL_DIR"
run rm -rf "$FRPC_DIR"
run rm -rf "$RUN_DIR"
run rm -rf "$CONFIG_DIR"
run rm -rf "$STATE_DIR"
c_green "  [ok] 已删除 LaunchDaemon、agent、frpc、配置和状态目录"

bar
if [ "$DRY_RUN" = 1 ]; then
  c_yellow "  --dry-run 结束，没有改动这台机器。"
else
  c_green "  卸载完成。"
fi
bar
if [ -n "$TENANT" ]; then
  c_yellow "  租户账号 ${TENANT} 可能还在这台 Mac 上，本脚本没有删除它。"
  c_yellow "  确认不再需要后，可以在「系统设置 → 用户与群组」里删除，"
  c_yellow "  或运行：sudo sysadminctl -deleteUser ${TENANT}"
fi
cat <<NEXT

  没有改动的东西：
    - 日志 ${LOG_FILE}（不需要的话：sudo rm -f ${LOG_FILE}）
    - 远程登录和屏幕共享的开关。agent 出租时会打开它们；不需要的话，
      在「系统设置 → 通用 → 共享」里关掉「远程登录」和「屏幕共享」。
    - 任何用户账号。

NEXT
