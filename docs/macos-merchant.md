# Mac 整机出租：商家指南

这份指南写给想把一台 Mac 整机出租到 CloudGPU 的商家。安装后，这台 Mac 上会运行 `cloudgpu-agent`（以 root 身份的 LaunchDaemon），由它负责每一次出租的开通和清理。

## 1. 要求

- **Apple 芯片（M 系列）的 Mac。** Intel Mac 不支持，安装脚本会拒绝。
- **macOS 13 或更新版本。**
- **整机出租，不能是虚拟机。** 在虚拟机（包括 Parallels、UTM、Tart 等跑出来的 macOS）里安装会被拒绝。
- **一台专用的 Mac。** 其它账号里不要放个人资料。租户拿到的是一个独立账号，**默认是管理员**（见第 6 节），能用 sudo，理论上能看到、改动这台机器上的任何东西，包括你的账号。
- **一直开机、一直联网。** 接上电源，不要让它睡眠。掉线期间的租约会按掉线结束。
- **FileVault 建议关闭。** FileVault 开着时，每次重启后都要有人在这台 Mac 前输入密码解锁磁盘，agent 才会重新上线。不关的话，请接受重启后到你解锁前这台机器一直离线。查看状态：`fdesetup status`。

### 关闭睡眠

在「终端」里运行（需要管理员密码）：

```sh
sudo pmset -a sleep 0 disksleep 0
sudo pmset -a autorestart 1     # 停电恢复后自动开机
sudo pmset -a womp 1            # 允许网络唤醒
```

确认 `sleep` 一项是 0：

```sh
pmset -g | grep -E '^ *(sleep|disksleep|autorestart)'
```

显示器睡眠（`displaysleep`）不影响出租，可以保留。

### 关闭自动安装系统更新

系统自动更新会在租约中途重启机器。在「系统设置 → 通用 → 软件更新 → 自动更新」里关掉「安装 macOS 更新」，或运行：

```sh
sudo defaults write /Library/Preferences/com.apple.SoftwareUpdate AutomaticallyInstallMacOSUpdates -bool false
```

需要升级系统时，请在没有租约时手动升级。

## 2. 安装

1. 在 CloudGPU 商家后台拿到你的 supplier token：<https://cloudgpu.app/suppliers/signup>
2. 用管理员账号打开「终端」，运行：

   ```sh
   curl -fsSL https://cloudgpu.app/install-macos.sh | sudo bash -s <你的 TOKEN>
   ```

安装脚本会：

- 检查 Apple 芯片、macOS 版本、不是虚拟机；
- 下载 agent，校验 sha256，对不上就拒绝安装；
- 把 agent 装到 `/usr/local/cloudgpu-agent/bin/cloudgpu-agent`；
- 写配置 `/etc/cloudgpu-agent/config.yaml`（只有 root 能读，里面有你的 token）；
- 安装并启动 LaunchDaemon `/Library/LaunchDaemons/app.cloudgpu.agent.plist`，开机自动运行、退出自动拉起；
- 等 agent 连上 CloudGPU，然后打印接下来要做的事。

新机器要人工审核后才会接单。审核通过后，商家后台里的状态会变化。

常用命令：

```sh
sudo tail -f /var/log/cloudgpu-agent.log                 # 看日志
sudo launchctl kickstart -k system/app.cloudgpu.agent    # 重启 agent
sudo launchctl print system/app.cloudgpu.agent           # 看运行状态
```

## 3. 预装 AI 工具包（必需）

租 Mac 的客户来这里是为了直接用 AI 工具，不是在本机跑模型。所以每台出租的 Mac 都要先装好一套固定的工具，像网吧一样开机即用：

| 工具 | 安装方式 |
| --- | --- |
| Claude Code（`claude` 命令） | npm 全局包 `@anthropic-ai/claude-code` |
| Codex CLI（`codex` 命令） | npm 全局包 `@openai/codex` |
| Gemini CLI（`gemini` 命令） | npm 全局包 `@google/gemini-cli` |
| Claude 桌面版 | Homebrew cask `claude` |
| ChatGPT 桌面版 | Homebrew cask `chatgpt` |
| Google Antigravity | Homebrew cask `antigravity` |
| Visual Studio Code（含 `code` 命令） | Homebrew cask `visual-studio-code` |
| Google Chrome | Homebrew cask `google-chrome` |
| ComfyUI 桌面版 | ComfyUI 官方 DMG（签名和公证校验通过才安装） |
| git、git-lfs、Node.js、Python 3.12、uv、ffmpeg、GitHub CLI（`gh`）、jq | Homebrew formula |

### 怎么装

1. 先装 Xcode 命令行工具（装过可以跳过）：

   ```sh
   xcode-select --install
   ```

2. 用**你自己的管理员账号**（不是 root，也不要加 sudo；Homebrew 不允许 root 安装）在「终端」里运行：

   ```sh
   curl -fsSL https://cloudgpu.app/macos-ai-toolkit.sh -o macos-ai-toolkit.sh
   bash macos-ai-toolkit.sh
   ```

   请先下载再运行，不要用 `curl ... | bash`：安装过程中有程序会读标准输入。脚本中途会问一次管理员密码，只用于写系统目录（`/etc/paths.d`、`/Library/Application Support/CloudGPU`）、修正权限和记录完整性基线。

   **先装好 agent（第 2 节）再运行这个脚本。** 脚本最后一步会调 agent（`sudo /usr/local/cloudgpu-agent/bin/cloudgpu-agent -toolkit-record`）记录完整性基线；没有 agent 这一步会失败，这台 Mac 也不会上架。

脚本可以重复运行：已经装好的只做更新。**有租约在进行时脚本会拒绝运行**（更新会替换租户正在用的程序），请在没有租约时运行。这些 App 平时会自己检查更新，但租户账号没有权限替换 `/Applications` 里的 App，所以请定期（例如每周一次、没有租约时）重新运行一次脚本来更新。

如果某个 App 你以前已经自己装过（不是用 Homebrew 装的），脚本会保留它、不覆盖；更新它由你自己负责。

### 怎么检查

```sh
bash macos-ai-toolkit.sh --check
```

只检查、不安装，不需要管理员密码。每一项输出 `[ok]`（就绪，带版本）、`[缺]`（没装）或 `[权限]`（装了，但其他账号用不了或能改写它），全部就绪才返回 0。它只看「装了没有、租户能不能用」；和基线逐项比对、找退租后的残留，用：

```sh
sudo /usr/local/cloudgpu-agent/bin/cloudgpu-agent -toolkit-verify
```

它会把每一条发现（带真实路径）打印出来，全部通过才返回 0。

脚本会写两个文件：清单 `/Library/Application Support/CloudGPU/toolkit.json`（工具名、版本、检测时间）和完整性基线 `/Library/Application Support/CloudGPU/toolkit-integrity.json`（由 agent 写，见下面「退租后的全面检查」）。agent 启动时、没有租约时每小时、以及**每次退租后马上**做一次全面检查，把就绪的工具名和版本、检查结论随心跳报给 CloudGPU。**只有工具包全部就绪、和基线一致、没有可疑残留，这台 Mac 才会上架。** 清单之外的东西、你的账号和文件，agent 一概不报（报残留时你家目录的路径会换成 `/Users/*/…`，不带你的账号名）。

### 为什么新建的租户账号也能用

- **装在系统位置，不装在任何人的家目录里。** 命令行工具和 npm 全局包都在 `/opt/homebrew`，桌面 App 在 `/Applications`，所有账号共用一份。
- **PATH。** 脚本写 `/etc/paths.d/cloudgpu-homebrew`，macOS 在每个账号登录时都会读它，所以之后新建的 `cg` 租户账号打开终端就能直接用 `claude`、`codex`、`gemini`、`node`、`uv` 等命令。注意 `/usr/bin` 排在前面：`git` 和 `python3` 用的是系统自带的版本，Homebrew 的 Python 请用 `python3.12` 或 `uv`。
- **权限。** 脚本保证这些程序对其他账号「可读、可执行、不可写」，并用系统的 `nobody` 账号实测一遍。普通权限下租户只能用、不能改写它们；但整机租户默认是管理员，用 sudo 就能改，所以 agent 每次退租后都会拿基线全面比对（见下一节）。
- **PATH 顺序不变。** 脚本不改 `/etc/paths`，系统自带的目录排在前面，`/opt/homebrew/bin` 排在后面。

### 租户的登录态退租即删

租户在 Claude、Codex、Gemini、ChatGPT、Antigravity、Chrome 等工具里登录的账号（Claude / OpenAI / Google 账号），以及这些工具的设置、缓存、钥匙串里的凭据，都保存在**租户自己的家目录**里（例如 `~/.claude`、`~/.codex`、`~/.gemini`、`~/Library`）。退租时 agent 删除租户账号和它的家目录，这些登录态随之删除，不会留给下一个租户，也不会出现在你的账号里。

请不要用你自己的账号替租户登录这些工具，也不要把任何账号的登录态放到 `/Users/Shared` 之类的公共位置。

ComfyUI 桌面版第一次打开时会引导租户初始化（选择工作目录、准备 Python 环境和模型目录），默认放在租户自己的家目录里，退租时一起删除；租户若选在 `/private/tmp`、`/Users/Shared`，退租时 agent 也会按账号清掉。

### 退租后的全面检查（必读）

整机租户默认是管理员（第 6 节），能用 sudo 改 `/opt/homebrew`、`/Applications`、npm 全局包，也能留下开机自启的程序。所以：

1. **装好工具包时记录基线。** 脚本最后调 agent 记下：每个命令行工具（`git`、`node`、`claude`、`codex`、`gemini` 等）的整个安装目录里每个文件的内容摘要、权限和属主，以及 `/opt/homebrew/bin` 里的链接指向哪里；每个桌面 App 的签名身份和开发者 Team ID；还有下面这些位置的现状：
   - `/Library/LaunchDaemons`、`/Library/LaunchAgents`、`/Library/PrivilegedHelperTools`、`/Library/StartupItems`、`/Library/Extensions`、`/Library/Security/SecurityAgentPlugins`；
   - root 的 `LaunchAgents`、`.ssh`，crontab（`/private/var/at/tabs`）；
   - `/etc/sudoers`、`/etc/sudoers.d`、`/etc/pam.d`、`/etc/ssh`、`/etc/hosts`、`/etc/paths`、`/etc/paths.d`、全局 shell 配置（`/etc/zshrc`、`/etc/zprofile`、`/etc/zshenv`、`/etc/bashrc`、`/etc/profile`）；
   - `/usr/local/bin`、`/usr/local/sbin`、`/opt/homebrew/bin`、`/opt/homebrew/sbin` 和 Homebrew Python 的 `site-packages`（第一层）；
   - 每个非租户账号家目录里的 `Library/LaunchAgents` 和 `.ssh/authorized_keys`；
   - 本机的账号列表、admin 组成员、已安装的描述文件（configuration profiles）。

   agent 自己的二进制、配置和 LaunchDaemon 不在基线里，agent 每次启动时给它们拍快照，之后和快照比。

2. **每次退租、租户账号删掉之后马上全面检查。** 检查期间心跳报 `checking`，这台 Mac 不上架；检查完报 `ok` 或 `incomplete`。比对的是开租时 agent 记在内存里的那份基线，租户在租约期间改了磁盘上的基线文件也没用（这种情况会额外报 `integrity`）。

3. **结论是 `incomplete` 时，这台 Mac 一直不上架，直到你处理。** 先看是哪几条：

   ```sh
   sudo /usr/local/cloudgpu-agent/bin/cloudgpu-agent -toolkit-verify
   ```

   | 报的条目 | 意思 | 怎么处理 |
   | --- | --- | --- |
   | 工具名（如 `codex`、`chrome`） | 没装、租户用不了，或和基线不一致（文件被改、链接指向变了、App 签名坏了或换了开发者） | `bash macos-ai-toolkit.sh --reinstall` 全部重装，脚本最后会重新记录基线 |
   | `integrity` | 没有基线、基线读不出来，或基线文件在租约期间被改 / 删 | 处理完其它条目后 `bash macos-ai-toolkit.sh --rebaseline` |
   | `persistence:<路径>` | 上面那些位置里新出现的或内容 / 权限 / 属主变了的文件 | 打开看是什么。是你自己装的（比如 Chrome 第一次运行后装的更新服务）就留着；看不懂或不是你装的就删掉。都处理完后 `--rebaseline` |
   | `persistence:user:<名字>`、`persistence:admin:<名字>`、`persistence:profile:<id>` | 新出现的账号、新加进 admin 组的账号、新装的描述文件 | 在「系统设置 → 用户与群组 / 隐私与安全性 → 描述文件」里核对并删除，然后 `--rebaseline` |
   | `persistence:unreadable:<项>` | 这一项这次读不出来 | 看 agent 日志，必要时联系我们 |
   | `check-failed` | 检查本身出错 | 看 agent 日志；一小时后会自动重查 |

   `--rebaseline` 等于告诉 agent「现在这样是正常的」，**只在你看过每一条、确认都处理好之后再运行**。agent 发现基线文件变了会马上重新检查，不用重启。**agent 只报告，不会替你删除租户家目录以外的任何东西。**

4. **你自己更新工具后也要重新记录。** 重新运行 `bash macos-ai-toolkit.sh` 会自动重新记录；如果你手动 `brew upgrade`、装了新的开机自启程序、改了上面那些系统文件，或者 macOS 升级后多了系统账号，下一次检查会报 `incomplete`，看过之后 `--rebaseline` 即可。

**做不到的事（如实告诉你）：**

- **这是「发现明显改动」，不是安全边界。** 管理员租户用 sudo 能改任何东西，包括 agent 本身和它的基线；有心的租户可以做到不被发现。真正放心的办法只有抹掉重装 macOS。
- **租户用 sudo 启动、以 root 身份运行的进程，退租后可能还在。** agent 退租时只能杀掉租户账号自己的进程，也查不全 root 进程。怀疑时请重启这台 Mac（重启前确认没有租约）。
- **不在检查范围里的：** 登录项和后台项目（系统设置 → 通用 → 登录项）、系统设置里的各种开关（共享、防火墙、FileVault、自动登录、软件更新、节能等）、钥匙串、你家目录里除 `Library/LaunchAgents` 和 `.ssh/authorized_keys` 以外的文件（比如 `~/.zshrc`）、命令行工具依赖的其它 Homebrew 包（比如 `ffmpeg` 用到的库）、Python 的 `__pycache__` 缓存、固件和恢复系统。
- **Homebrew 默认让 admin 组能写 `/opt/homebrew` 下的部分目录，`/Applications` 也是 admin 组可写：** 管理员租户不用 sudo 就能改、删这些工具，同样只能靠退租后的检查发现。
- **agent 重启过（断电、升级）时，内存里那份开租时的基线就没了**，退租后只能和磁盘上的基线比。
- **租户在你的账号里留下的东西：** 管理员租户能用 sudo 进你的家目录。agent 只看 `Library/LaunchAgents` 和 `.ssh/authorized_keys`；请不要在这台 Mac 上放任何私人资料（第 1 节）。
- 下面这些还没在真机上逐一核实：`profiles list -all` 的输出格式、各 App 的 `codesign --verify --deep` 在租户用过之后是否仍然通过（App 自己写缓存进安装目录会导致失败）、root 读商家家目录 `Library/LaunchAgents` 是否会被隐私保护拦住。发现误报请把 `-toolkit-verify` 的输出发给 suppliers@cloudgpu.app。

## 4. 升级

重新运行同一条安装命令即可，原地升级。不带 token 也行，会沿用现有配置里的 token 和机器 id：

```sh
curl -fsSL https://cloudgpu.app/install-macos.sh | sudo bash
```

**有租约正在进行时，安装脚本会拒绝升级**：升级要重启 agent，重启会中断租户。请等租约结束后再升级。

## 5. 卸载

```sh
curl -fsSL https://cloudgpu.app/uninstall-macos.sh | sudo bash
```

卸载会停掉 agent，删除 LaunchDaemon、agent、配置和状态目录 `/var/db/cloudgpu-agent`。

- **有租户账号还在这台机器上时（`/var/db/cloudgpu-agent/mac-claim.json` 存在），卸载脚本会拒绝。** 这个文件是 agent 记着「哪个租户账号要删」的唯一记录，删了它就没有程序去清理那个账号了。请等租约结束、agent 清理完再卸载。
- 确实要强制卸载，加 `--force`：`sudo bash uninstall-macos.sh --force`。脚本会告诉你那个租户账号的名字，但**不会删除任何用户账号**，需要你自己确认后在「系统设置 → 用户与群组」里处理。
- 卸载不会关闭远程登录和屏幕共享（你原来可能就开着）。不需要的话，在「系统设置 → 通用 → 共享」里关掉。
- 日志 `/var/log/cloudgpu-agent.log` 会保留，不需要可以手动删除。

## 6. agent 会对这台 Mac 做什么

每一次出租：

1. **新建一个临时的租户账号**，名字是 `cg` 开头加一串小写字母数字（例如 `cgab12cd`）。**默认是管理员**：整机出租的客户要能自己装软件、改设置。不想给管理员权限，在 `/etc/cloudgpu-agent/config.yaml` 里写

   ```yaml
   mac_tenant_admin: false
   ```

   然后重启 agent（`sudo launchctl kickstart -k system/app.cloudgpu.agent`），之后的租户就是普通账号（安装时也可以加 `--no-tenant-admin`）。重新安装 / 升级 agent 会保留你的选择。
2. **打开远程登录（SSH）和屏幕共享**（系统自带的服务）。你不用手动打开。
3. 通过 CloudGPU 的加密通道把这两个服务提供给租户，不需要你在路由器上开端口。
4. 租约结束后：断开连接，结束这个账号的所有进程，**删除这个账号和它的家目录**，清理它在 `/private/tmp`、`/private/var/tmp`、`/Users/Shared` 里留下的文件，并核实账号确实没了。
5. **账号删掉后马上全面检查预装工具包和可疑残留**（第 3 节「退租后的全面检查」），通过之前这台 Mac 不上架。

agent 只会删除自己建的、记录在 `/var/db/cloudgpu-agent/mac-claim.json` 里的、名字符合 `cg` 规则的账号。你自己的账号和其它账号它不会碰。

如果删除失败（比如 agent 中途被关掉、机器掉线），这台 Mac 会停止接新单，agent 下次启动或收到 CloudGPU 的指令时会再删一次，直到删干净为止。

## 7. 你需要手动做的事和系统权限

下面这些我们**还没有在每个 macOS 版本的真机上全部核实**，如实写在这里：

- **完全磁盘访问权限（可能需要）。** agent 以 root 运行，但 macOS 的隐私保护（TCC）对 root 也会拦截访问其他用户的「桌面」「文稿」「下载」等文件夹。删除租户家目录时如果被拦住，日志里会出现 `home_still_exists` 或 `tenant_still_exists`，这台机器也会停止接单。遇到这种情况：
  1. 打开「系统设置 → 隐私与安全性 → 完全磁盘访问权限」；
  2. 点「+」，按 `⌘⇧G` 输入 `/usr/local/cloudgpu-agent/bin/cloudgpu-agent`，添加并打开开关；
  3. 运行 `sudo launchctl kickstart -k system/app.cloudgpu.agent` 重启 agent。

  macOS 按程序的签名记住这个授权；agent 目前没有开发者证书签名，**每次升级后这个授权可能失效，需要重新添加一次**。
- **屏幕共享的访问对象。** 「系统设置 → 通用 → 共享 → 屏幕共享」里如果设置成「仅这些用户」，租户可能连不上。若审核或验收时发现租户无法使用屏幕共享，请改成「所有用户」。
- **系统弹窗。** 安装和出租过程中，我们预期 macOS 不会弹出需要你点击的授权窗口（agent 是后台服务，只连本机的 SSH 和屏幕共享端口）。如果你看到了与 `cloudgpu-agent` 有关的弹窗，请截图发给 suppliers@cloudgpu.app。

## 8. 不要做的事

- **不要登录租户账号**（任何 `cg` 开头的账号），也不要修改、删除它。账号由 agent 管理，租约结束后自动删除。
- **不要删除 `/var/db/cloudgpu-agent`**，也不要手动删除 agent 建的账号。
- **不要在租约期间重启、睡眠、断网或关掉 agent。** 这会中断租户的使用。
- **不要在这台 Mac 上运行会冲突的服务**：其它远程桌面或屏幕共享软件、占用 22 或 5900 端口的程序、其它出租平台的 agent、会自动重启或注销用户的管理工具。
- **不要把这台 Mac 同时放在虚拟机平台或其它整机出租平台上。**
- **不要修改 `/etc/cloudgpu-agent/config.yaml` 里的 `allow_virtual`。** 它必须是 `false`。改 `mac_tenant_admin` 之后请重启 agent。
- **不要在有租约时运行 `--rebaseline`**（脚本也会拒绝），也不要在没看过检查结果时运行它。

有问题请联系 suppliers@cloudgpu.app。
