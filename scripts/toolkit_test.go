package scripts

// macos-ai-toolkit.sh 的测试：--dry-run 只打印命令，--check 只读；CLOUDGPU_TEST_ROOT 下搭一棵假的
// /opt/homebrew 和 /Applications，假的 id、xcode-select、defaults 放在 PATH 最前面。
// 会改机器的命令（brew、npm、sudo、curl、hdiutil、codesign……）一被真的调用就留下记号，测试失败。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var toolkitDeny = []string{"brew", "npm", "sudo", "curl", "hdiutil", "ditto", "codesign", "spctl",
	"chmod", "chown", "install", "mv", "rm", "xattr", "launchctl", "csrutil", "git", "tee"}

// 清单里的固定工具名：和脚本的 catalog、agent 的 internal/toolkit、后端白名单一致。
var toolkitNames = []string{"git", "git-lfs", "node", "python", "uv", "ffmpeg", "gh", "jq",
	"claude-code", "codex", "gemini-cli", "claude-desktop", "chatgpt", "antigravity", "vscode", "chrome", "comfyui"}

type toolkitOpts struct {
	uid    string // id -u 的输出，默认 501
	noCLT  bool   // xcode-select -p 失败
	m      *machine
	extEnv map[string]string
}

func runToolkit(t *testing.T, root string, o toolkitOpts, args ...string) result {
	t.Helper()
	uid := o.uid
	if uid == "" {
		uid = "501"
	}
	clt := `echo /Library/Developer/CommandLineTools`
	if o.noCLT {
		clt = `echo "xcode-select: error: unable to get active developer directory" >&2; exit 2`
	}
	m := appleSilicon
	if o.m != nil {
		m = *o.m
	}
	env := map[string]string{"CLOUDGPU_TEST_ROOT": root}
	for k, v := range o.extEnv {
		env[k] = v
	}
	extra := map[string]string{
		"id":           `[ "$1" = "-u" ] && echo ` + uid,
		"xcode-select": clt,
		// Info.plist 的版本：测试里一律 1.2.3
		"defaults": `echo 1.2.3`,
	}
	return runScriptWith(t, "macos-ai-toolkit.sh", m, toolkitDeny, extra, env, args...)
}

// fakeTree 在 root 下搭假的安装结果。
type fakeTree struct {
	t    *testing.T
	root string
}

func (f fakeTree) file(path string, mode os.FileMode, body string) {
	f.t.Helper()
	p := filepath.Join(f.root, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil { // 不受 umask 影响
		f.t.Fatal(err)
	}
}

func (f fakeTree) link(path, target string) {
	f.t.Helper()
	p := filepath.Join(f.root, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		f.t.Fatal(err)
	}
}

// formula 装一个 Homebrew formula：Cellar/<f>/<版本>/bin/<bin>，bin/<bin> 链过去。
func (f fakeTree) formula(formula, version, bin string) {
	f.file("/opt/homebrew/Cellar/"+formula+"/"+version+"/bin/"+bin, 0o755, "#!/bin/sh\n")
	f.link("/opt/homebrew/bin/"+bin, "../Cellar/"+formula+"/"+version+"/bin/"+bin)
}

// npm 装一个全局包：lib/node_modules/<包>/package.json 和可执行文件，bin/<bin> 链过去。
func (f fakeTree) npm(pkg, version, bin, rel string) {
	f.file("/opt/homebrew/lib/node_modules/"+pkg+"/package.json", 0o644,
		"{\n  \"name\": \""+pkg+"\",\n  \"version\": \""+version+"\",\n  \"dependencies\": {\"x\": {\"version\": \"9.9.9\"}}\n}\n")
	f.file("/opt/homebrew/lib/node_modules/"+pkg+"/"+rel, 0o755, "#!/bin/sh\n")
	f.link("/opt/homebrew/bin/"+bin, "../lib/node_modules/"+pkg+"/"+rel)
}

func (f fakeTree) app(name string, viaCask string) {
	f.file("/Applications/"+name+".app/Contents/Info.plist", 0o644, "<plist/>")
	f.file("/Applications/"+name+".app/Contents/MacOS/"+name, 0o755, "#!/bin/sh\n")
	if viaCask != "" {
		f.file("/opt/homebrew/Caskroom/"+viaCask+"/1.2.3/.metadata", 0o644, "")
	}
}

// everything 装齐全部工具（codex 走 npm）。
func (f fakeTree) everything() {
	f.file("/opt/homebrew/bin/brew", 0o755, "#!/bin/sh\n")
	f.formula("git", "2.56.1", "git")
	f.formula("git-lfs", "3.8.1", "git-lfs")
	f.formula("node", "26.14.0", "node")
	f.formula("python@3.12", "3.12.16", "python3.12")
	f.formula("uv", "0.13.13", "uv")
	f.formula("ffmpeg", "9.1", "ffmpeg")
	f.formula("gh", "2.106.1", "gh")
	f.formula("jq", "1.8.2", "jq")
	f.npm("@anthropic-ai/claude-code", "2.1.337", "claude", "bin/claude.exe")
	f.npm("@openai/codex", "0.174.0", "codex", "bin/codex.js")
	f.npm("@google/gemini-cli", "0.72.0", "gemini", "bundle/gemini.js")
	f.app("Claude", "claude")
	f.app("ChatGPT", "chatgpt")
	f.app("Antigravity", "antigravity")
	f.app("Visual Studio Code", "visual-studio-code")
	f.app("Google Chrome", "google-chrome")
	f.app("ComfyUI", "")
}

// manifestFromDryRun 取出 --dry-run 打印的清单内容并解析。
func manifestFromDryRun(t *testing.T, out string) map[string]interface{} {
	t.Helper()
	i := strings.Index(out, "+ write /Library/Application Support/CloudGPU/toolkit.json")
	if i < 0 {
		t.Fatalf("no manifest in output\n%s", out)
	}
	var body strings.Builder
	for _, line := range strings.Split(out[i:], "\n")[1:] {
		if !strings.HasPrefix(line, "|   ") {
			break
		}
		body.WriteString(strings.TrimPrefix(line, "|   ") + "\n")
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(body.String()), &m); err != nil {
		t.Fatalf("manifest is not valid JSON: %v\n%s", err, body.String())
	}
	return m
}

func manifestTools(t *testing.T, m map[string]interface{}) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, raw := range m["tools"].([]interface{}) {
		e := raw.(map[string]interface{})
		out[e["name"].(string)] = e["version"].(string)
		if e["checked_at"] == "" {
			t.Fatalf("entry without checked_at: %v", e)
		}
	}
	return out
}

// 全新机器：先装 Homebrew，再逐个装 formula / cask / npm，下载 ComfyUI 后先验签再放进 /Applications。
func TestToolkitFreshInstallDryRun(t *testing.T) {
	r := runToolkit(t, t.TempDir(), toolkitOpts{}, "--dry-run")
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	noSideEffects(t, r)
	mustContain(t, r,
		"+ sudo -v",
		"https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh",
		"+ NONINTERACTIVE=1 /bin/bash /tmp/homebrew-install.sh",
		"+ /opt/homebrew/bin/brew update",
		"+ /opt/homebrew/bin/brew install git\n",
		"+ /opt/homebrew/bin/brew install git-lfs\n",
		"+ /opt/homebrew/bin/brew install node\n",
		"+ /opt/homebrew/bin/brew install python@3.12\n",
		"+ /opt/homebrew/bin/brew install uv\n",
		"+ /opt/homebrew/bin/brew install ffmpeg\n",
		"+ /opt/homebrew/bin/brew install gh\n",
		"+ /opt/homebrew/bin/brew install jq\n",
		"+ /opt/homebrew/bin/brew install --cask claude\n",
		"+ /opt/homebrew/bin/brew install --cask chatgpt\n",
		"+ /opt/homebrew/bin/brew install --cask antigravity\n",
		"+ /opt/homebrew/bin/brew install --cask visual-studio-code\n",
		"+ /opt/homebrew/bin/brew install --cask google-chrome\n",
		"+ /opt/homebrew/bin/npm install -g --no-fund --no-audit @anthropic-ai/claude-code@latest",
		"+ /opt/homebrew/bin/npm install -g --no-fund --no-audit @openai/codex@latest",
		"+ /opt/homebrew/bin/npm install -g --no-fund --no-audit @google/gemini-cli@latest",
		"https://download.comfy.org/mac/dmg/arm64",
		"+ codesign --verify --deep --strict --verbose=2 /tmp/cloudgpu-toolkit/ComfyUI.app",
		"+ spctl -a -vv /tmp/cloudgpu-toolkit/ComfyUI.app",
		"source=Notarized Developer ID",
		"+ mv -f /tmp/cloudgpu-toolkit/ComfyUI.app /Applications/ComfyUI.app",
		"+ write /etc/paths.d/cloudgpu-homebrew (mode 644, owner root:wheel)\n|   /opt/homebrew/bin\n|   /opt/homebrew/sbin\n",
		"+ sudo chmod -R a+rX\\,o-w /opt/homebrew/Cellar",
		"+ sudo chmod -R a+rX\\,o-w /opt/homebrew/lib",
		"+ sudo chmod -R a+rX\\,o-w /Applications/Claude.app",
		"+ sudo chmod -R a+rX\\,o-w /Applications/ComfyUI.app",
		"+ sudo /usr/local/cloudgpu-agent/bin/cloudgpu-agent -toolkit-record\n",
		"--dry-run 结束",
	)
	// 基线在清单写完之后记录（记录的是装好之后的样子）
	if strings.Index(r.out, "-toolkit-record") < strings.Index(r.out, "+ write /Library/Application Support/CloudGPU/toolkit.json") {
		t.Error("baseline must be recorded after the manifest is written")
	}
	// 不关 Gatekeeper、不改 SIP、不去隔离属性、不碰 var（商家自己的数据）、不用 root 跑 brew
	mustNotContain(t, r, "--no-quarantine", "master-disable", "csrutil", "xattr", "/opt/homebrew/var",
		"sudo /opt/homebrew/bin/brew", "sudo /opt/homebrew/bin/npm", "cask codex", "Anthropic")
	// 验签在挪进 /Applications 之前
	verify := strings.Index(r.out, "+ codesign --verify --deep --strict --verbose=2 /tmp/cloudgpu-toolkit/ComfyUI.app")
	move := strings.Index(r.out, "+ mv -f /tmp/cloudgpu-toolkit/ComfyUI.app")
	if !(verify >= 0 && verify < move) {
		t.Errorf("ComfyUI must be verified before it is moved into /Applications (verify@%d mv@%d)", verify, move)
	}
	// 空机器上什么都还没装：清单是合法 JSON，工具表为空
	m := manifestFromDryRun(t, r.out)
	if m["schema"] != "cloudgpu_toolkit_v1" || len(manifestTools(t, m)) != 0 {
		t.Fatalf("manifest: %v", m)
	}
}

// 重复运行：已装的只更新；/Applications 里不是 Homebrew 装的 App 保留；codex 已由 cask 提供时不再用 npm 装。
// 清单的版本从安装位置读出来（Cellar 目录名、package.json、Info.plist），不执行工具本身。
func TestToolkitRerunUpgradesAndWritesManifest(t *testing.T) {
	root := t.TempDir()
	f := fakeTree{t, root}
	f.everything()
	// Chrome 是商家自己拖进去的，不归 Homebrew 管
	if err := os.RemoveAll(filepath.Join(root, "/opt/homebrew/Caskroom/google-chrome")); err != nil {
		t.Fatal(err)
	}
	// codex 换成 Homebrew cask 装的
	_ = os.Remove(filepath.Join(root, "/opt/homebrew/bin/codex"))
	f.file("/opt/homebrew/Caskroom/codex/0.174.0/codex-aarch64-apple-darwin", 0o755, "#!/bin/sh\n")
	f.link("/opt/homebrew/bin/codex", "../Caskroom/codex/0.174.0/codex-aarch64-apple-darwin")

	r := runToolkit(t, root, toolkitOpts{}, "--dry-run")
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	noSideEffects(t, r)
	mustContain(t, r,
		"[ok] 已安装 Homebrew",
		"+ /opt/homebrew/bin/brew upgrade git\n",
		"+ /opt/homebrew/bin/brew upgrade python@3.12\n",
		"+ /opt/homebrew/bin/brew upgrade --cask --greedy-auto-updates claude\n",
		"/Applications/Google Chrome.app 已存在（不是 Homebrew 装的），保留现有版本",
		"/opt/homebrew/bin/codex 已由别的方式安装，跳过 npm 的 @openai/codex",
		"+ /opt/homebrew/bin/npm install -g --no-fund --no-audit @anthropic-ai/claude-code@latest",
		"已安装 ComfyUI，跳过下载",
	)
	mustNotContain(t, r, "NONINTERACTIVE", "brew install git\n", "install --cask google-chrome",
		"@openai/codex@latest", "download.comfy.org")

	got := manifestTools(t, manifestFromDryRun(t, r.out))
	want := map[string]string{
		"git": "2.56.1", "git-lfs": "3.8.1", "node": "26.14.0", "python": "3.12.16", "uv": "0.13.13",
		"ffmpeg": "9.1", "gh": "2.106.1", "jq": "1.8.2",
		"claude-code": "2.1.337", "codex": "0.174.0", "gemini-cli": "0.72.0",
		"claude-desktop": "1.2.3", "chatgpt": "1.2.3", "antigravity": "1.2.3", "vscode": "1.2.3",
		"chrome": "1.2.3", "comfyui": "1.2.3",
	}
	if len(got) != len(want) {
		t.Fatalf("manifest tools: got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("manifest %s = %q, want %q", k, got[k], v)
		}
	}
	// 清单里的名字只能是固定的 id
	known := map[string]bool{}
	for _, n := range toolkitNames {
		known[n] = true
	}
	for k := range got {
		if !known[k] {
			t.Errorf("unexpected tool name %q", k)
		}
	}
}

// package.json 里的版本带奇怪字符：当成不知道（空串），不原样写进清单。
func TestToolkitManifestDropsOddVersions(t *testing.T) {
	root := t.TempDir()
	f := fakeTree{t, root}
	f.everything()
	f.file("/opt/homebrew/lib/node_modules/@google/gemini-cli/package.json", 0o644,
		"{\"name\": \"x\", \"version\": \"1.0$(touch /tmp/pwn)\"}\n")
	r := runToolkit(t, root, toolkitOpts{}, "--dry-run")
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	got := manifestTools(t, manifestFromDryRun(t, r.out))
	if v, ok := got["gemini-cli"]; !ok || v != "" {
		t.Fatalf("gemini-cli version should be empty, got %q (present=%v)", v, ok)
	}
}

// 其他账号能写的工具不算就绪，也不进清单。
func TestToolkitRejectsWorldWritableTool(t *testing.T) {
	root := t.TempDir()
	f := fakeTree{t, root}
	f.everything()
	if err := os.Chmod(filepath.Join(root, "/opt/homebrew/Cellar/jq/1.8.2/bin/jq"), 0o777); err != nil {
		t.Fatal(err)
	}
	r := runToolkit(t, root, toolkitOpts{}, "--dry-run")
	mustContain(t, r, "[失败] jq：其他账号可写（不安全）")
	if _, ok := manifestTools(t, manifestFromDryRun(t, r.out))["jq"]; ok {
		t.Fatal("world-writable jq must not be listed")
	}
}

func TestToolkitRefusesRoot(t *testing.T) {
	r := runToolkit(t, t.TempDir(), toolkitOpts{uid: "0"}, "--dry-run")
	refusedToolkit(t, r, "不要用 root / sudo 运行")
}

func TestToolkitRequiresCommandLineTools(t *testing.T) {
	r := runToolkit(t, t.TempDir(), toolkitOpts{noCLT: true}, "--dry-run")
	refusedToolkit(t, r, "xcode-select --install")
}

func TestToolkitRefusesWrongPlatform(t *testing.T) {
	intel := appleSilicon
	intel.arch, intel.arm64 = "x86_64", "0"
	rosetta := appleSilicon
	rosetta.arch = "x86_64"
	linux := appleSilicon
	linux.kernel = "Linux"
	old := appleSilicon
	old.osVersion = "12.7.4"
	for why, m := range map[string]machine{"Apple 芯片": intel, "Rosetta": rosetta, "只用于 macOS": linux, "需要 macOS 13": old} {
		m := m
		refusedToolkit(t, runToolkit(t, t.TempDir(), toolkitOpts{m: &m}, "--dry-run"), why)
		refusedToolkit(t, runToolkit(t, t.TempDir(), toolkitOpts{m: &m}, "--check"), why)
	}
}

// 有租约时不装（会替换租户正在用的程序），--force 才装。
func TestToolkitRespectsLease(t *testing.T) {
	root := t.TempDir()
	writeClaim(t, root)
	refusedToolkit(t, runToolkit(t, root, toolkitOpts{}, "--dry-run"), "有租约在进行")
	r := runToolkit(t, root, toolkitOpts{}, "--dry-run", "--force")
	if r.code != 0 {
		t.Fatalf("--force exit %d\n%s", r.code, r.out)
	}
	noSideEffects(t, r)
	mustContain(t, r, "--force：有租约状态文件", "+ sudo /usr/local/cloudgpu-agent/bin/cloudgpu-agent -toolkit-record -force")
}

// --rebaseline：不装不更新，只重新记录基线；有租约时一样拒绝。
func TestToolkitRebaseline(t *testing.T) {
	root := t.TempDir()
	f := fakeTree{t, root}
	f.everything()
	r := runToolkit(t, root, toolkitOpts{}, "--dry-run", "--rebaseline")
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	noSideEffects(t, r)
	mustContain(t, r, "重新记录完整性基线", "+ sudo /usr/local/cloudgpu-agent/bin/cloudgpu-agent -toolkit-record\n", "--dry-run 结束")
	mustNotContain(t, r, "/opt/homebrew/bin/brew", "/opt/homebrew/bin/npm", "+ write", "download.comfy.org")

	writeClaim(t, root)
	refusedToolkit(t, runToolkit(t, root, toolkitOpts{}, "--dry-run", "--rebaseline"), "有租约在进行")
}

// --reinstall：已装的一律重装（npm 先卸再装），ComfyUI 重新下载，最后重新记录基线。
func TestToolkitReinstall(t *testing.T) {
	root := t.TempDir()
	f := fakeTree{t, root}
	f.everything()
	r := runToolkit(t, root, toolkitOpts{}, "--dry-run", "--reinstall")
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	noSideEffects(t, r)
	mustContain(t, r,
		"+ /opt/homebrew/bin/brew reinstall git\n",
		"+ /opt/homebrew/bin/brew reinstall python@3.12\n",
		"+ /opt/homebrew/bin/brew reinstall --cask claude\n",
		"+ /opt/homebrew/bin/npm uninstall -g --no-fund --no-audit @anthropic-ai/claude-code\n",
		"+ /opt/homebrew/bin/npm install -g --no-fund --no-audit @anthropic-ai/claude-code@latest",
		"https://download.comfy.org/mac/dmg/arm64",
		"+ sudo /usr/local/cloudgpu-agent/bin/cloudgpu-agent -toolkit-record\n",
	)
	mustNotContain(t, r, "brew upgrade", "跳过下载")
}

func refusedToolkit(t *testing.T, r result, why string) {
	t.Helper()
	if r.code == 0 {
		t.Fatalf("expected refusal (%s), got exit 0\n---\n%s", why, r.out)
	}
	mustContain(t, r, why)
	mustNotContain(t, r, "+ /opt/homebrew/bin/brew", "+ /opt/homebrew/bin/npm", "+ write")
	noSideEffects(t, r)
}

// --check：只读，逐项报状态；缺什么、权限哪里不对都列出来，全部就绪才返回 0。
func TestToolkitCheck(t *testing.T) {
	root := t.TempDir()
	f := fakeTree{t, root}
	f.formula("git", "2.56.1", "git")
	f.npm("@anthropic-ai/claude-code", "2.1.337", "claude", "bin/claude.exe")
	f.app("Claude", "claude")
	// ChatGPT 里有个可执行文件其他账号不能执行
	f.app("ChatGPT", "chatgpt")
	if err := os.Chmod(filepath.Join(root, "/Applications/ChatGPT.app/Contents/MacOS/ChatGPT"), 0o750); err != nil {
		t.Fatal(err)
	}

	r := runToolkit(t, root, toolkitOpts{uid: "0"}, "--check") // --check 用 root 跑也可以，只读
	if r.code == 0 {
		t.Fatalf("incomplete toolkit must not pass --check\n%s", r.out)
	}
	noSideEffects(t, r)
	mustContain(t, r,
		"[ok]   git             2.56.1",
		"[ok]   claude-code     2.1.337",
		"[ok]   claude-desktop  1.2.3",
		"[权限] chatgpt",
		"App 里的可执行文件其他账号不能执行",
		"[缺]   node",
		"[缺]   comfyui",
		"[缺]   PATH",
		"[缺]   manifest",
		"[缺]   integrity",
		"sudo /usr/local/cloudgpu-agent/bin/cloudgpu-agent -toolkit-verify",
	)
	mustNotContain(t, r, "+ ", "brew update")

	// 装齐、PATH 文件和清单都在：通过
	root2 := t.TempDir()
	f2 := fakeTree{t, root2}
	f2.everything()
	f2.file("/etc/paths.d/cloudgpu-homebrew", 0o644, "/opt/homebrew/bin\n/opt/homebrew/sbin\n")
	f2.file("/Library/Application Support/CloudGPU/toolkit.json", 0o644, `{"schema":"cloudgpu_toolkit_v1","tools":[]}`)
	f2.file("/Library/Application Support/CloudGPU/toolkit-integrity.json", 0o644, `{"schema":"cloudgpu_toolkit_integrity_v1"}`)
	ok := runToolkit(t, root2, toolkitOpts{}, "--check")
	if ok.code != 0 {
		t.Fatalf("complete toolkit should pass --check: exit %d\n%s", ok.code, ok.out)
	}
	noSideEffects(t, ok)
	mustContain(t, ok, "全部就绪", "[ok]   comfyui", "[ok]   python          3.12.16")
	for _, n := range toolkitNames {
		if !strings.Contains(ok.out, "[ok]   "+n+" ") {
			t.Errorf("--check output missing ok line for %s", n)
		}
	}
}
