#!/usr/bin/env bash
# CloudGPU agent installer
# ------------------------
# Usage (each GPU server owned by a supplier):
#   curl -fsSL https://dl.cloudgpu.app:7002/install.sh | sudo bash -s <SUPPLIER_TOKEN>
#   批量（商家后台的注册码，多台机器用同一条命令；--name 可以放在最后）：
#   curl -fsSL https://dl.cloudgpu.app:7002/install.sh | sudo bash -s -- --enroll <注册码> --yes [--name "<设备名>"]
#   （海外也可以用 https://cloudgpu.app/install.sh，两个地址是同一份文件）
#
# 选项（顺序随意）：
#   --enroll <注册码>   用批量注册码（cgek_ 开头）登记，代替供应商 token
#   --name <设备名>     首次登记时的设备名（最多 64 个字符；之后以商家后台改的为准）
#   --yes, -y           不问任何问题（批量安装用）：apt 走 noninteractive
#
# 本文件的正本在 cloudgpu-agent 仓库 scripts/install.sh；网站 public/install.sh 是发布用的拷贝，两边要一致。
#
# What this does:
#   1. Sanity-check prereqs (root, Linux x86_64, nvidia-smi present (WSL: /usr/lib/wsl/lib),
#      Docker + nvidia-container-toolkit present — offers to install them
#      if missing).
#   2. Write /etc/cloudgpu-agent/config.yaml with the token (or enroll key). The agent swaps it for
#      this device's own credential (agent_secret) after its first connection.
#   3. Download the cloudgpu-agent static binary from GitHub releases
#      into /usr/local/bin/cloudgpu-agent.
#   4. Write /etc/systemd/system/cloudgpu-agent.service.
#   5. systemctl enable --now cloudgpu-agent.service.
#   6. Check the agent's first heartbeat landed at the hub.
#
# Uninstall / pause:
#   sudo systemctl disable --now cloudgpu-agent.service
#   sudo rm -f /usr/local/bin/cloudgpu-agent /etc/systemd/system/cloudgpu-agent.service
#   sudo rm -rf /etc/cloudgpu-agent /var/cache/cloudgpu-data /var/log/cloudgpu-agent.log
#
# Safe to re-run: existing config + binary are overwritten in place. Re-running without a token /
# enroll key keeps the existing credential and agent_id (upgrade in place); re-running with the same
# token also keeps agent_id.
# No data is removed unless you explicitly uninstall.

set -euo pipefail

AGENT_VERSION="0.3.0"   # 发新版时和下面的 AGENT_SHA256 一起改
# 上面这个版本的 agent 能不能用设备凭据 / 批量注册码（register 带 agent-credential）。
# 0.2.1 不能：它只认 supplier_token，拿到只有 enroll_key / agent_secret 的配置直接起不来。
# 换成带设备凭据的版本（0.3.0 及以后）时，和 AGENT_VERSION / AGENT_SHA256 一起改成 1。
AGENT_SUPPORTS_CREDENTIAL=1
HUB_HOST="cloudgpu.app"
# Binary hosted as a static file on our own HK server via nginx /releases/.
# No GitHub repo dependency. Override with CLOUDGPU_AGENT_URL for testing.
AGENT_URL_BASE="${CLOUDGPU_AGENT_URL:-https://${HUB_HOST}/releases}"
CONFIG_DIR="/etc/cloudgpu-agent"
BINARY_PATH="/usr/local/bin/cloudgpu-agent"
SERVICE_FILE="/etc/systemd/system/cloudgpu-agent.service"
LOG_FILE="/var/log/cloudgpu-agent.log"

# ---- styling ----------------------------------------------------------------
c_red()   { printf '\033[1;31m%s\033[0m\n' "$1"; }
c_green() { printf '\033[1;32m%s\033[0m\n' "$1"; }
c_blue()  { printf '\033[1;34m%s\033[0m\n' "$1"; }
c_yellow(){ printf '\033[1;33m%s\033[0m\n' "$1"; }

bar() { printf '%s\n' "============================================================"; }

die() { c_red "ERROR: $1"; exit 1; }

bar
c_blue "  CloudGPU Agent Installer"
bar

# ---- 1. Arg + env checks ---------------------------------------------------
TOKEN=""
ENROLL_KEY=""
DEVICE_NAME=""
NAME_GIVEN=0
ASSUME_YES=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --enroll)
      [[ $# -ge 2 ]] || die "--enroll needs the enroll key"
      ENROLL_KEY="$2"; shift ;;
    --enroll=*) ENROLL_KEY="${1#--enroll=}" ;;
    --name)
      [[ $# -ge 2 ]] || die "--name needs a device name"
      DEVICE_NAME="$2"; NAME_GIVEN=1; shift ;;
    --name=*) DEVICE_NAME="${1#--name=}"; NAME_GIVEN=1 ;;
    -y|--yes) ASSUME_YES=1 ;;
    -*) die "Unknown option: $1" ;;
    *)
      [[ -z "$TOKEN" ]] || die "Unexpected argument: $1"
      TOKEN="$1" ;;
  esac
  shift
done
[[ -z "$TOKEN" || -z "$ENROLL_KEY" ]] || die "Give either a supplier token or --enroll, not both."
if [[ "$ASSUME_YES" == 1 ]]; then
  # 批量安装：apt / 依赖安装不弹任何交互
  export DEBIAN_FRONTEND=noninteractive
fi

# 测试用：CLOUDGPU_TEST_CONFIG_ONLY=1 时只解析参数、读现有配置（位置挪到 CLOUDGPU_TEST_ROOT 下），
# 打印要写的配置（凭据打码）就退出，不需要 root，也不动机器。
TEST_CONFIG_ONLY="${CLOUDGPU_TEST_CONFIG_ONLY:-0}"
ROOT=""
[[ "$TEST_CONFIG_ONLY" == 1 ]] && ROOT="${CLOUDGPU_TEST_ROOT:-}"

# 现有配置：重装 / 升级时沿用。
yaml_value() {  # yaml_value 键 文件：取顶层「键: 值」的值，去掉两端引号
  sed -n "s/^$1:[[:space:]]*//p" "$2" 2>/dev/null | head -n 1 | sed 's/^"\(.*\)"$/\1/; s/^'"'"'\(.*\)'"'"'$/\1/' || true
}
OLD_CFG="${ROOT}${CONFIG_DIR}/config.yaml"
OLD_AGENT_ID="" OLD_SECRET="" OLD_TOKEN="" OLD_ENROLL="" OLD_NAME=""
if [[ -f "$OLD_CFG" ]]; then
  OLD_AGENT_ID="$(yaml_value agent_id "$OLD_CFG")"
  OLD_SECRET="$(yaml_value agent_secret "$OLD_CFG")"
  OLD_TOKEN="$(yaml_value supplier_token "$OLD_CFG")"
  OLD_ENROLL="$(yaml_value enroll_key "$OLD_CFG")"
  OLD_NAME="$(yaml_value name "$OLD_CFG" | sed "s/''/'/g")"
fi
[[ "$OLD_AGENT_ID" =~ ^[A-Za-z0-9._-]*$ ]] || OLD_AGENT_ID=""

# 用哪种凭据：命令里给的优先；都没给就沿用现有配置（设备凭据 > token > 注册码）。
# agent_id 只在「沿用现有凭据」或「token 和现有的一样」时保留：以前每次重装都是新 agent_id，
# 换了 token / 注册码（可能换了一家供应商）还沿用旧 agent_id，会撞上旧设备的凭据被 hub 拒绝（agent-conflict）。
AUTH_KIND="" SECRET="" KEEP_AGENT_ID=""
if [[ -n "$TOKEN" ]]; then
  AUTH_KIND="token"
  [[ "$TOKEN" == "$OLD_TOKEN" ]] && KEEP_AGENT_ID="$OLD_AGENT_ID"
elif [[ -n "$ENROLL_KEY" ]]; then
  AUTH_KIND="enroll"
elif [[ -n "$OLD_SECRET" && -n "$OLD_AGENT_ID" ]]; then
  AUTH_KIND="secret"; SECRET="$OLD_SECRET"; KEEP_AGENT_ID="$OLD_AGENT_ID"
elif [[ -n "$OLD_TOKEN" ]]; then
  AUTH_KIND="token"; TOKEN="$OLD_TOKEN"; KEEP_AGENT_ID="$OLD_AGENT_ID"
elif [[ -n "$OLD_ENROLL" ]]; then
  AUTH_KIND="enroll"; ENROLL_KEY="$OLD_ENROLL"; KEEP_AGENT_ID="$OLD_AGENT_ID"
else
  die "Usage: curl -fsSL https://dl.cloudgpu.app:7002/install.sh | sudo bash -s <SUPPLIER_TOKEN>
       or:    curl -fsSL https://dl.cloudgpu.app:7002/install.sh | sudo bash -s -- --enroll <ENROLL_KEY> --yes
       (Get your token or enroll key at https://${HUB_HOST}/suppliers/dashboard)"
fi
case "$AUTH_KIND" in
  token)  [[ "$TOKEN" =~ ^[A-Za-z0-9_-]+$ ]] || die "Bad token format: only letters, digits, - and _. Copy it from your dashboard." ;;
  enroll) [[ "$ENROLL_KEY" =~ ^cgek_[0-9a-f]{48}$ ]] || die "Bad enroll key format: expected cgek_ + 48 lowercase hex. Copy it from your dashboard." ;;
  secret) [[ "$SECRET" =~ ^[0-9a-f]{64}$ ]] || die "agent_secret in the existing config is malformed. Re-run the install command from your dashboard." ;;
esac
if [[ "$AUTH_KIND" != "token" && "$AGENT_SUPPORTS_CREDENTIAL" != 1 ]]; then
  die "This installer ships cloudgpu-agent ${AGENT_VERSION}, which does not support enroll keys / device credentials yet.
       Install with your supplier token for now, or retry later."
fi

# 设备名：去掉控制字符和两端空白；超过 64 个字符就不带（之后在商家后台改）。没给就沿用现有配置里的。
clean_name() {
  printf '%s' "$1" | LC_ALL=C tr -d '\000-\037\177' | sed 's/^[[:space:]]*//; s/[[:space:]]*$//'
}
name_chars() {  # 字符数（UTF-8）；系统没有 UTF-8 locale 时按字节数，只会偏大
  local best=${#1} n loc
  for loc in C.UTF-8 en_US.UTF-8; do
    n="$( (LC_ALL=$loc; printf '%s' "${#1}") 2>/dev/null || true)"
    [[ "$n" =~ ^[0-9]+$ ]] && (( n < best )) && best=$n
  done
  printf '%s' "$best"
}
if [[ "$NAME_GIVEN" == 1 ]]; then
  DEVICE_NAME="$(clean_name "$DEVICE_NAME")"
  if (( $(name_chars "$DEVICE_NAME") > 64 )); then
    c_yellow "  [!] Device name is longer than 64 characters; enrolling without a name (rename it on your dashboard)."
    DEVICE_NAME=""
  fi
else
  DEVICE_NAME="$(clean_name "$OLD_NAME")"
fi

# 要写的配置（第 5 步写盘）。
write_config() {
  cat <<YAML
# CloudGPU agent config. See https://${HUB_HOST}/suppliers/dashboard.
hub_url: wss://${HUB_HOST}/api/p2p/ws
YAML
  case "$AUTH_KIND" in
    secret)
      echo "# This device's own credential, issued by CloudGPU after the first enrollment."
      printf 'agent_secret: "%s"\n' "$SECRET" ;;
    enroll)
      echo "# Enroll key: the agent swaps it for this device's own credential and removes this line."
      printf 'enroll_key: "%s"\n' "$ENROLL_KEY" ;;
    *)
      printf 'supplier_token: "%s"\n' "$TOKEN" ;;
  esac
  if [[ -n "$DEVICE_NAME" ]]; then
    printf "name: '%s'\n" "$(printf '%s' "$DEVICE_NAME" | sed "s/'/''/g")"
  fi
  if [[ -n "$KEEP_AGENT_ID" ]]; then
    printf 'agent_id: %s\n' "$KEEP_AGENT_ID"
  fi
  cat <<YAML
# Host dir where per-template model weights are cached across container runs.
# Images that re-download weights on each boot (Ollama, vLLM, llama-factory,
# most image-gen/video-gen templates) are mounted from here.
cache_dir: /var/cache/cloudgpu-data
# Soft limit on disk used by the cache. Older entries evicted when exceeded.
cache_max_gb: 200
# Idle detection window. A GPU is considered idle iff both:
#   utilization < 5% for idle_window_seconds consecutive samples
#   AND no non-cloudgpu process holds a CUDA context on the device.
idle_window_seconds: 60
# How often the agent sends a heartbeat to the hub.
heartbeat_seconds: 15
YAML
}

if [[ "$TEST_CONFIG_ONLY" == 1 ]]; then
  mask=""
  for v in "$TOKEN" "$ENROLL_KEY" "$SECRET"; do
    [[ -n "$v" ]] && mask="${mask}s/${v}/***/g; "
  done
  echo "+ write ${CONFIG_DIR}/config.yaml (mode 600)"
  write_config | sed "${mask}s/^/|   /"
  echo "+ DEBIAN_FRONTEND=${DEBIAN_FRONTEND:-}"
  exit 0
fi

if [[ $EUID -ne 0 ]]; then
  die "Run with sudo: curl ... | sudo bash -s <token>"
fi

OS_UNAME="$(uname -s)"
ARCH="$(uname -m)"
[[ "$OS_UNAME" == "Linux" ]] || die "Only Linux is supported ($OS_UNAME detected)."
case "$ARCH" in
  x86_64|amd64) ARCH_TAG="linux-amd64" ;;
  aarch64|arm64) die "ARM (aarch64) hosts are not supported yet. Contact suppliers@${HUB_HOST}." ;;
  *) die "Unsupported architecture: $ARCH (need x86_64 or arm64)" ;;
esac

# ---- 2. Prereq: nvidia-smi -------------------------------------------------
# WSL 把 nvidia-smi 放在 /usr/lib/wsl/lib，不在默认 PATH 里。
if ! command -v nvidia-smi >/dev/null 2>&1 && [[ -x /usr/lib/wsl/lib/nvidia-smi ]]; then
  export PATH="$PATH:/usr/lib/wsl/lib"
fi
if ! command -v nvidia-smi >/dev/null 2>&1; then
  die "nvidia-smi not found. Install NVIDIA drivers first:
       https://${HUB_HOST}/docs/supplier-prereq#drivers"
fi
GPU_COUNT=$(nvidia-smi --query-gpu=count --format=csv,noheader 2>/dev/null | head -1 || echo "0")
if [[ -z "$GPU_COUNT" || "$GPU_COUNT" == "0" ]]; then
  # Older nvidia-smi versions don't support --query-gpu=count; fall back to listing.
  GPU_COUNT=$(nvidia-smi -L 2>/dev/null | wc -l)
fi
[[ "$GPU_COUNT" -gt 0 ]] || die "nvidia-smi reports 0 GPUs. Is the driver loaded? (modprobe nvidia)"
c_green "  [ok] nvidia-smi present, ${GPU_COUNT} GPU(s) detected"

# ---- 3. Prereq: Docker -----------------------------------------------------
if ! command -v docker >/dev/null 2>&1; then
  c_yellow "  [!] Docker not installed. Installing docker-ce..."
  # Minimal official installer, idempotent.
  curl -fsSL https://get.docker.com | sh
  systemctl enable --now docker
fi
c_green "  [ok] Docker present ($(docker --version | awk '{print $3}' | tr -d ','))"

# ---- 4. Prereq: nvidia-container-toolkit -----------------------------------
if ! docker info 2>/dev/null | grep -qi nvidia; then
  c_yellow "  [!] nvidia-container-toolkit not configured. Installing..."
  distribution=$(. /etc/os-release; echo "$ID$VERSION_ID")
  curl -fsSL https://nvidia.github.io/libnvidia-container/gpgkey \
      | gpg --batch --yes --dearmor -o /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg || true
  curl -fsSL "https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list" \
      | sed 's#deb https://#deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://#g' \
      > /etc/apt/sources.list.d/nvidia-container-toolkit.list
  # 新装的 Ubuntu 开机后 unattended-upgrades 会占着 dpkg 锁好几分钟（2026-10-23 真机实测），
  # 不等锁就直接失败；最多等 10 分钟。
  apt-get -o DPkg::Lock::Timeout=600 update -qq
  apt-get -o DPkg::Lock::Timeout=600 install -y -qq nvidia-container-toolkit \
    || die "Could not install nvidia-container-toolkit (apt failed). Re-run this installer in a few minutes."
  nvidia-ctk runtime configure --runtime=docker
  systemctl restart docker
fi
c_green "  [ok] nvidia-container-toolkit configured"

# ---- 5. Write config -------------------------------------------------------
mkdir -p "$CONFIG_DIR"
# 先写同目录临时文件（umask 077 → 0600，只有 root 能读凭据）再改名：写到一半不会留下半个配置。
CFG_TMP="$CONFIG_DIR/.config.yaml.tmp.$$"
( umask 077; write_config > "$CFG_TMP" )
chmod 600 "$CFG_TMP"
mv -f "$CFG_TMP" "$CONFIG_DIR/config.yaml"
mkdir -p /var/cache/cloudgpu-data
c_green "  [ok] config written to $CONFIG_DIR/config.yaml"

# ---- 6. Download agent binary ----------------------------------------------
# 文件名带版本号：先把新版本的文件放上去，再上线这个脚本，换版本的那一刻不会有人校验失败。
AGENT_FILE="cloudgpu-agent-${ARCH_TAG}-${AGENT_VERSION}"
DL_URL="${AGENT_URL_BASE}/${AGENT_FILE}"

# 发新版 agent 时同步改这里和上面的 AGENT_VERSION（sha256sum 解压后的二进制）。
AGENT_SHA256="${CLOUDGPU_AGENT_SHA256:-0e7c81dc13c0db9c25f20adc99e01d9975b23c85df2d83390e94457072fc1c40}"
# 国内机房到 Cloudflare 的 TLS 时好时坏（2026-10-23 实测：一次 10 秒下完、一次 60 秒断掉），
# 所以先走 dl.cloudgpu.app:7002（HTTPS、直连源站、不经过 Cloudflare），再走主域名，最后走明文直连；
# 每一条都校验 sha256，明文下载也无妨。
DL_DIRECT_URL="https://dl.cloudgpu.app:7002/releases/${AGENT_FILE}.gz"
DIRECT_BASE="http://43.161.242.247:7001/releases"
agent_ok() { [[ -s "$1" ]] && echo "$AGENT_SHA256  $1" | sha256sum -c --status 2>/dev/null; }
c_blue "  Downloading cloudgpu-agent ${AGENT_VERSION}"
TMP_BIN=$(mktemp)
( curl -fsSL --noproxy '*' --retry 2 -m 300 -o "$TMP_BIN.gz" "$DL_DIRECT_URL" && gunzip -c "$TMP_BIN.gz" > "$TMP_BIN" ) 2>/dev/null || true
rm -f "$TMP_BIN.gz"
if ! agent_ok "$TMP_BIN"; then
  curl -fsSL --retry 3 --retry-all-errors -m 180 -o "$TMP_BIN" "$DL_URL" 2>/dev/null || true
fi
if ! agent_ok "$TMP_BIN"; then
  c_yellow "  [!] retrying over the direct mirror (slower, a few minutes)"
  ( curl -fsSL --noproxy '*' -m 600 -o "$TMP_BIN.gz" "$DIRECT_BASE/${AGENT_FILE}.gz" && gunzip -c "$TMP_BIN.gz" > "$TMP_BIN" ) 2>/dev/null || true
  rm -f "$TMP_BIN.gz"
fi
if ! agent_ok "$TMP_BIN"; then
  curl -fsSL --noproxy '*' -m 900 -o "$TMP_BIN" "$DIRECT_BASE/${AGENT_FILE}" 2>/dev/null || true
fi
if ! agent_ok "$TMP_BIN"; then
  rm -f "$TMP_BIN"
  die "Failed to download the cloudgpu-agent binary (or its checksum did not match).
       Check your network. Retry the same install command.
       If this persists, report to suppliers@${HUB_HOST}."
fi

# Move into place
install -m 0755 "$TMP_BIN" "$BINARY_PATH"
# 隧道客户端（frpc）和容器镜像不在这里装：agent 连上之后会在后台下载，安装不用干等。
rm -f "$TMP_BIN"
c_green "  [ok] binary installed at $BINARY_PATH"

# ---- 7. Write systemd unit -------------------------------------------------
cat > "$SERVICE_FILE" <<UNIT
[Unit]
Description=CloudGPU Supplier Agent
After=network-online.target docker.service
Wants=network-online.target

[Service]
Type=simple
ExecStart=${BINARY_PATH} --config ${CONFIG_DIR}/config.yaml
Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/usr/lib/wsl/lib
Restart=always
RestartSec=10
StandardOutput=append:${LOG_FILE}
StandardError=append:${LOG_FILE}
# The agent needs to call docker, so run as root for now.
User=root

[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
LOG_START=$(stat -c%s "$LOG_FILE" 2>/dev/null || echo 0)
systemctl enable --now cloudgpu-agent.service
# 重装时先停掉旧进程，新二进制才会生效
systemctl restart cloudgpu-agent.service
c_green "  [ok] systemd unit installed and started"

# ---- 8. Verify first heartbeat ---------------------------------------------
sleep 3
if systemctl is-active --quiet cloudgpu-agent.service; then
  c_green "  [ok] cloudgpu-agent.service is active"
else
  c_red  "  [!] cloudgpu-agent.service failed to start. Check logs:"
  c_red  "      sudo journalctl -u cloudgpu-agent.service -n 100"
  c_red  "      sudo tail -n 100 $LOG_FILE"
  exit 1
fi
# 等它真的连上 hub（日志里有 connected and registered），否则告诉供给方去看日志，而不是说「已上线」。
CONNECTED=0
for i in $(seq 1 20); do
  if tail -c +$((LOG_START + 1)) "$LOG_FILE" 2>/dev/null | grep -q "connected and registered"; then CONNECTED=1; break; fi
  sleep 1
done
bar
if [[ $CONNECTED -eq 1 ]]; then
  c_green "  Done. The agent is connected to CloudGPU."
  c_green "  It is now downloading the container images in the background (about 8 GB)."
  c_green "  New machines are reviewed by hand before they take customers;"
  c_green "  the status on your dashboard changes when yours is approved."
else
  c_yellow "  The agent is running but has not reached the CloudGPU hub yet."
  c_yellow "  Check: sudo tail -n 50 $LOG_FILE"
fi
bar
echo
echo "  Dashboard:  https://${HUB_HOST}/suppliers/dashboard"
echo "  Logs:       sudo tail -f $LOG_FILE"
echo "  Stop:       sudo systemctl stop cloudgpu-agent"
echo "  Restart:    sudo systemctl restart cloudgpu-agent"
echo
