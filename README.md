# cloudgpu-agent

Supplier-side agent that connects a GPU host to the CloudGPU control plane.

## What it does

- Detects local NVIDIA GPUs via `nvidia-smi`.
- Opens an outbound WebSocket to `wss://cloudgpu.app/api/p2p/ws/<token>`.
- Reports availability every 15 seconds (heartbeat).
- Accepts reserve/docker_run/release commands from the hub.
- Atomically claims GPUs via `flock` so a race with other rental platforms
  sharing the same host is safe.
- Runs containers with `docker run --gpus device=<i>` + persistent cache
  volumes per template.
- Opens a reverse tunnel via `frpc` so the container's port is reachable
  at `https://<tunnelId>-i.cloudgpu.app` (the hub issues and registers the id).
- Pulls the container images in the background as soon as it connects, so the
  first rental does not wait on a multi-GB download.

## Install (supplier side)

```sh
curl -fsSL https://cloudgpu.app/install.sh | sudo bash -s <YOUR_SUPPLIER_TOKEN>
```

Get your token at https://cloudgpu.app/suppliers/signup.

## Install (whole-Mac rental, macOS)

Apple Silicon, macOS 13+, physical machine only (VMs are refused):

```sh
curl -fsSL https://cloudgpu.app/install-macos.sh | sudo bash -s <YOUR_SUPPLIER_TOKEN>
```

`scripts/install-macos.sh` installs the darwin/arm64 binary to
`/usr/local/cloudgpu-agent/bin/cloudgpu-agent` (sha256-verified), writes
`/etc/cloudgpu-agent/config.yaml` (mode 600, `runtime: macos`,
`allow_virtual: false`) and the root LaunchDaemon
`/Library/LaunchDaemons/app.cloudgpu.agent.plist` (logs to
`/var/log/cloudgpu-agent.log`). Re-running upgrades in place, keeping the token
and `agent_id`; it refuses while `/var/db/cloudgpu-agent/mac-claim.json` exists
(a tenant is on the machine) unless `--force`. `scripts/uninstall-macos.sh`
refuses on the same condition and never deletes user accounts. Both scripts take
`--dry-run`, which prints every command instead of running it
(`go test ./scripts/` runs them that way with stubbed `uname`/`sysctl`/`sw_vers`).
The installer refuses until `PINNED_SHA256` in the script holds the published
digest of `cloudgpu-agent-darwin-arm64-<version>` (or `CLOUDGPU_AGENT_SHA256` is set).

Whole-Mac tenants are **admins by default** (`mac_tenant_admin: true` in the
config; `false` + agent restart, or `install-macos.sh --no-tenant-admin`, makes
them standard users; reinstalling keeps the merchant's choice; a per-lease
`MAC_ADMIN=0` from the hub also opts out). Because an admin can `sudo`, the
agent re-checks the preinstalled AI toolkit right after every lease
(`scripts/macos-ai-toolkit.sh` records the baseline via
`cloudgpu-agent -toolkit-record`; `sudo cloudgpu-agent -toolkit-verify` prints
every finding) and reports `mac.toolkitStatus` = `ok` | `incomplete` |
`checking` plus `mac.toolkitMissing` in the heartbeat; the hub lists a Mac only
on `ok`. This is tamper *detection* for obvious changes, not a security
boundary: an admin tenant can change anything, including the agent. Details and
limits: the merchant guide, section 3 (「退租后的全面检查」).

Merchant guide (Chinese): [docs/macos-merchant.md](docs/macos-merchant.md).

**macOS permissions: not yet verified on real hardware.**
- Full Disk Access: TCC can deny even root access to another user's Desktop /
  Documents / Downloads. Whether `sysadminctl -deleteUser`, run by a root
  LaunchDaemon without Full Disk Access, can remove a tenant home that has files
  there is unverified. If it cannot, release reports `home_still_exists` and the
  Mac stops taking leases; the fix is to grant Full Disk Access to the agent
  binary. The binary is only ad-hoc signed, so the grant may need repeating
  after every upgrade.
- Remote Login / Screen Sharing are enabled per lease with
  `launchctl enable` + `bootstrap` of the system plists (not `systemsetup`, which
  needs Full Disk Access on macOS 13+). The agent refuses to deliver unless ports
  22 and 5900 are listening, so a failure is visible. Whether a tenant can
  authenticate to Screen Sharing by default (admin by default; standard user
  when the merchant opts out) is an open acceptance item (see the plan §6).
- `sysadminctl -addUser` without `-adminUser` gives the tenant no SecureToken;
  that matters only with FileVault on (the guide asks for FileVault off).
- No interactive TCC prompt is expected (a daemon has no UI and the bridge only
  dials loopback), but this has not been confirmed on macOS 15.

## Build from source

```sh
cd cloudgpu-agent
go build -o cloudgpu-agent ./cmd/cloudgpu-agent
```

## Run modes

The agent supports two runtime modes selected via `--runtime=` or
`runtime:` in `config.yaml`:

- **`docker`** (default) — real mode. Requires Docker + nvidia-container-toolkit
  on the host. Runs actual containers.
- **`mock`** — control-plane dry-run. Does not touch Docker or nvidia-smi
  for side effects. Reports 1× fake RTX 4090, always idle; reserve/run
  commands return fake success with a fake service URL. Used for end-to-end
  testing of the hub and scheduler without needing a real GPU.

## Tunnel (docker mode)

Nothing to configure on the supplier side. For every rental the hub sends a
`tunnel` object inside `docker_run` (server address, a per-lease proxy name,
`customDomains = <id>-i.cloudgpu.app`, frpc download URLs + sha256). The agent
downloads frpc to `/usr/local/lib/cloudgpu-agent/frpc` if it is missing,
verifies the sha256, writes `/var/run/cloudgpu-agent/frpc-<id>.toml` and waits
until frps accepts the proxy before acking. frps' auth plugin only accepts ids
the hub registered, so the shared frps token cannot publish anything else.

Container ports are published on `127.0.0.1` only; the tunnel is the only way in.

## Status

Register + heartbeat + message loop work end-to-end against the CloudGPU hub,
and the docker runtime is real (not stubbed):

- **reserve** — takes an exclusive `flock` on `/var/lock/cloudgpu-gpu-<i>.lock`,
  re-checks `nvidia-smi --query-compute-apps` so a card another platform just
  grabbed is refused, then sets the GPU compute mode to `EXCLUSIVE_PROCESS` so
  no other CUDA context can start on it while we hold the claim.
- **docker_run** — `docker run -d --gpus device=<i> --shm-size 8g -p 127.0.0.1::<port>
  [--entrypoint] [--user] -e K=V <image> [command] [args...]`, reads the host
  port back via `docker port`, and starts frpc for the hub-issued tunnel.
- **release** — kills frpc, removes its config, `docker stop` + `docker rm -f`,
  restores compute mode `DEFAULT`, and only then drops the flock.
- **heartbeat** — every 15 s, per GPU: `utilization_pct`, `compute_processes`
  (count) and `compute_process_names` (used by the hub-side watch service).

- **startup** — removes containers labelled `cloudgpu.claim` left by a
  previous process (claims live in memory; the hub has already closed those
  leases as an outage) and restores compute mode `DEFAULT`.

Known gaps: `keep_alive_minutes` is accepted but not enforced (the hub must
send an explicit release); only one port per rental is tunnelled; ARM hosts
are not supported yet.
