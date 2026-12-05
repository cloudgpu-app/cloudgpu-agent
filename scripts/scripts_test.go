// Package scripts 只放安装 / 卸载脚本的测试：用 --dry-run 跑脚本，PATH 前面放假的 uname、sysctl、sw_vers，
// 在任何系统上都能测平台检查和要执行的命令，不会真的动机器。
package scripts

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testSHA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	plistPath = "/Library/LaunchDaemons/app.cloudgpu.agent.plist"
)

// machine 是假机器的样子：uname -m、hw.model、kern.hv_vmm_present、sw_vers。
type machine struct {
	kernel, arch, model, hv, osVersion, arm64 string
}

var appleSilicon = machine{kernel: "Darwin", arch: "arm64", model: "Mac16,10", hv: "0", osVersion: "14.5", arm64: "1"}

// 这些命令在 --dry-run 下只能被打印、不能被执行；假的版本一被调用就留下记号。
var forbidden = []string{"launchctl", "sysadminctl", "curl", "plutil", "install", "xattr", "chown", "chmod", "mv", "touch", "rm", "shasum", "id", "sudo"}

type result struct {
	out    string
	code   int
	called string // 被误调用的命令
}

func runScript(t *testing.T, script string, m machine, env map[string]string, args ...string) result {
	t.Helper()
	return runScriptWith(t, script, m, forbidden, nil, env, append([]string{"--dry-run"}, args...)...)
}

// runScriptWith 是 runScript 的通用版：deny 里的命令一被调用就留下记号，extra 是额外的假命令（名字 → sh 脚本体），
// args 原样传给脚本（不自动加 --dry-run）。
func runScriptWith(t *testing.T, script string, m machine, deny []string, extra map[string]string, env map[string]string, args ...string) result {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	stubs := t.TempDir()
	marker := filepath.Join(t.TempDir(), "called")
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub("uname", `case "$1" in -s) echo `+m.kernel+`;; -m) echo `+m.arch+`;; *) echo `+m.kernel+`;; esac`)
	stub("sysctl", `case "$2" in
hw.model) echo '`+m.model+`';;
kern.hv_vmm_present) echo `+m.hv+`;;
machdep.cpu.brand_string) echo 'Apple M4';;
hw.optional.arm64) echo `+m.arm64+`;;
*) exit 1;;
esac`)
	stub("sw_vers", `echo `+m.osVersion)
	for _, name := range deny {
		stub(name, `echo "`+name+` $*" >> '`+marker+`'; exit 1`)
	}
	for name, body := range extra {
		stub(name, body)
	}

	cmd := exec.Command(bash, append([]string{script}, args...)...)
	cmd.Env = []string{"PATH=" + stubs + string(os.PathListSeparator) + os.Getenv("PATH"), "LANG=C.UTF-8"}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	r := result{out: string(out)}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		r.code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run %s: %v", script, err)
	}
	if b, err := os.ReadFile(marker); err == nil {
		r.called = string(b)
	}
	return r
}

func install(t *testing.T, m machine, env map[string]string, args ...string) result {
	t.Helper()
	if env == nil {
		env = map[string]string{}
	}
	if _, ok := env["CLOUDGPU_AGENT_SHA256"]; !ok {
		env["CLOUDGPU_AGENT_SHA256"] = testSHA
	}
	if _, ok := env["CLOUDGPU_TEST_ROOT"]; !ok {
		env["CLOUDGPU_TEST_ROOT"] = t.TempDir() // 空的根：没有现有配置、没有租约
	}
	return runScript(t, "install-macos.sh", m, env, args...)
}

func mustContain(t *testing.T, r result, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(r.out, w) {
			t.Errorf("output missing %q\n---\n%s", w, r.out)
		}
	}
}

func mustNotContain(t *testing.T, r result, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(r.out, b) {
			t.Errorf("output unexpectedly contains %q\n---\n%s", b, r.out)
		}
	}
}

func noSideEffects(t *testing.T, r result) {
	t.Helper()
	if r.called != "" {
		t.Errorf("dry-run executed commands instead of printing them:\n%s", r.called)
	}
}

func refused(t *testing.T, r result, why string) {
	t.Helper()
	if r.code == 0 {
		t.Fatalf("expected refusal (%s), got exit 0\n---\n%s", why, r.out)
	}
	mustContain(t, r, why)
	mustNotContain(t, r, "+ launchctl", "+ write")
	noSideEffects(t, r)
}

func TestInstallAcceptsAppleSilicon(t *testing.T) {
	r := install(t, appleSilicon, nil, testToken)
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	noSideEffects(t, r)
	mustContain(t, r,
		"+ curl ",
		"cloudgpu-agent-darwin-arm64-0.3.0",
		"+ verify sha256 == "+testSHA,
		"+ mv -f /usr/local/cloudgpu-agent/bin/cloudgpu-agent.new /usr/local/cloudgpu-agent/bin/cloudgpu-agent",
		"+ write /etc/cloudgpu-agent/config.yaml (mode 600",
		"runtime: macos",
		"allow_virtual: false",
		"mac_tenant_admin: true", // 整机租户默认是管理员
		"+ write "+plistPath+" (mode 644",
		"<string>app.cloudgpu.agent</string>",
		"<string>/usr/local/cloudgpu-agent/bin/cloudgpu-agent</string>",
		"<key>RunAtLoad</key>\n|   \t<true/>",
		"<key>KeepAlive</key>\n|   \t<true/>",
		"<key>ProcessType</key>\n|   \t<string>Standard</string>",
		"<key>StandardOutPath</key>\n|   \t<string>/var/log/cloudgpu-agent.log</string>",
		"<key>StandardErrorPath</key>\n|   \t<string>/var/log/cloudgpu-agent.log</string>",
		"+ launchctl bootout system/app.cloudgpu.agent",
		"+ launchctl enable system/app.cloudgpu.agent",
		"+ launchctl bootstrap system "+plistPath,
	)
	mustNotContain(t, r, testToken, "allow_virtual: true")
	// 重装时先 bootout 再 bootstrap；二进制换好以后才 bootstrap。
	bootout := strings.Index(r.out, "+ launchctl bootout")
	mvBin := strings.Index(r.out, "+ mv -f /usr/local/cloudgpu-agent/bin/")
	bootstrap := strings.Index(r.out, "+ launchctl bootstrap")
	if !(bootout < mvBin && mvBin < bootstrap) {
		t.Errorf("order wrong: bootout@%d mv@%d bootstrap@%d", bootout, mvBin, bootstrap)
	}
}

func TestInstallRefusesIntel(t *testing.T) {
	m := appleSilicon
	m.arch, m.arm64 = "x86_64", "0"
	refused(t, install(t, m, nil, testToken), "Intel Mac 不能上架")
}

func TestInstallRefusesRosetta(t *testing.T) {
	m := appleSilicon
	m.arch = "x86_64" // Apple 芯片上的 Rosetta 终端
	refused(t, install(t, m, nil, testToken), "Rosetta")
}

func TestInstallRefusesLinux(t *testing.T) {
	m := appleSilicon
	m.kernel = "Linux"
	refused(t, install(t, m, nil, testToken), "只用于 macOS")
}

func TestInstallRefusesOldMacOS(t *testing.T) {
	m := appleSilicon
	m.osVersion = "12.7.4"
	refused(t, install(t, m, nil, testToken), "需要 macOS 13")
}

func TestInstallRefusesVirtualMachine(t *testing.T) {
	byModel := appleSilicon
	byModel.model = "VirtualMac2,1"
	refused(t, install(t, byModel, nil, testToken), "检测到虚拟机")

	byHV := appleSilicon
	byHV.hv = "1"
	refused(t, install(t, byHV, nil, testToken), "检测到虚拟机")
}

func TestInstallVirtualOnlyWithInternalFlag(t *testing.T) {
	m := appleSilicon
	m.model, m.hv = "VirtualMac2,1", "1"
	r := install(t, m, nil, testToken, "--allow-virtual-for-internal-test")
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	noSideEffects(t, r)
	mustContain(t, r, "allow_virtual: true", "警告", "只用于 CloudGPU 内部测试", "+ launchctl bootstrap system "+plistPath)
}

// 脚本里没有写校验值（还没发布）时拒绝安装：用一份把 PINNED_SHA256 清空的拷贝测，不依赖当前是否已发布。
func TestInstallRefusesWithoutPublishedDigest(t *testing.T) {
	b, err := os.ReadFile("install-macos.sh")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?m)^PINNED_SHA256="[0-9a-f]*"$`)
	if !re.Match(b) {
		t.Fatal("install-macos.sh: PINNED_SHA256= line not found")
	}
	script := filepath.Join(t.TempDir(), "install-macos.sh")
	if err := os.WriteFile(script, re.ReplaceAll(b, []byte(`PINNED_SHA256=""`)), 0o755); err != nil {
		t.Fatal(err)
	}
	r := runScript(t, script, appleSilicon, map[string]string{"CLOUDGPU_AGENT_SHA256": "", "CLOUDGPU_TEST_ROOT": t.TempDir()}, testToken)
	refused(t, r, "还没有发布校验值")
}

// 已发布的校验值必须是 64 位小写十六进制（发版时手填，填错会让所有 Mac 装不上）。
func TestPublishedDigestsWellFormed(t *testing.T) {
	for file, pat := range map[string]string{
		"install-macos.sh": `(?m)^PINNED_SHA256="([0-9a-f]{64})?"$`,
		"install.sh":       `(?m)^AGENT_SHA256="\$\{CLOUDGPU_AGENT_SHA256:-[0-9a-f]{64}\}"$`,
	} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(pat).Match(b) {
			t.Fatalf("%s: digest line malformed", file)
		}
	}
}

func TestInstallRefusesBadToken(t *testing.T) {
	refused(t, install(t, appleSilicon, nil, "abc\"; rm -rf /"), "token 格式不对")
	refused(t, install(t, appleSilicon, nil), "用法")
}

// 升级：不给 token 时沿用现有配置里的 token 和 agent_id；有租约状态文件时不升级，除非 --force。
func TestInstallUpgradeKeepsIdentityAndRespectsLease(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, "etc", "cloudgpu-agent")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := "hub_url: wss://cloudgpu.app/api/p2p/ws\nsupplier_token: " + testToken + "\nruntime: macos\nagent_id: agent-studio-1733300000\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"CLOUDGPU_TEST_ROOT": root}
	r := install(t, appleSilicon, env)
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	mustContain(t, r, "agent_id: agent-studio-1733300000", `supplier_token: "***"`)

	writeClaim(t, root)
	refused(t, install(t, appleSilicon, env), "有租约在进行")
	forced := install(t, appleSilicon, env, "--force")
	if forced.code != 0 {
		t.Fatalf("--force exit %d\n%s", forced.code, forced.out)
	}
	noSideEffects(t, forced)
}

// 整机租户默认是管理员；--no-tenant-admin 关掉；商家在配置里关掉过的，升级时保留 false。
func TestInstallTenantAdminOption(t *testing.T) {
	r := install(t, appleSilicon, nil, testToken, "--no-tenant-admin")
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	mustContain(t, r, "mac_tenant_admin: false")
	mustNotContain(t, r, "mac_tenant_admin: true")

	root := t.TempDir()
	cfgDir := filepath.Join(root, "etc", "cloudgpu-agent")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := "supplier_token: " + testToken + "\nruntime: macos\nmac_tenant_admin: false\nagent_id: agent-x-1\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	up := install(t, appleSilicon, map[string]string{"CLOUDGPU_TEST_ROOT": root})
	if up.code != 0 {
		t.Fatalf("exit %d\n%s", up.code, up.out)
	}
	mustContain(t, up, "mac_tenant_admin: false")
	mustNotContain(t, up, "mac_tenant_admin: true")
}

func writeClaim(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(root, "var", "db", "cloudgpu-agent")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	claim := `{"claim_id":"mac-claim-1","user":"cgtenant42","created":true}`
	if err := os.WriteFile(filepath.Join(dir, "mac-claim.json"), []byte(claim), 0o600); err != nil {
		t.Fatal(err)
	}
}

func uninstall(t *testing.T, root string, args ...string) result {
	t.Helper()
	return runScript(t, "uninstall-macos.sh", appleSilicon, map[string]string{"CLOUDGPU_TEST_ROOT": root}, args...)
}

func TestUninstallRemovesAgent(t *testing.T) {
	r := uninstall(t, t.TempDir())
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	noSideEffects(t, r)
	mustContain(t, r,
		"+ launchctl bootout system/app.cloudgpu.agent",
		"+ rm -f "+plistPath,
		"+ rm -rf /usr/local/cloudgpu-agent\n",
		"+ rm -rf /etc/cloudgpu-agent\n",
		"+ rm -rf /var/db/cloudgpu-agent\n",
	)
	mustNotContain(t, r, "+ sysadminctl", "+ dscl")
}

func TestUninstallRefusesWhileTenantExists(t *testing.T) {
	root := t.TempDir()
	writeClaim(t, root)
	r := uninstall(t, root)
	if r.code == 0 {
		t.Fatalf("expected refusal\n%s", r.out)
	}
	noSideEffects(t, r)
	mustContain(t, r, "还有租户", "cgtenant42", "--force")
	mustNotContain(t, r, "+ rm", "+ launchctl")

	// --force：照样卸载，但从不删用户账号。
	f := uninstall(t, root, "--force")
	if f.code != 0 {
		t.Fatalf("--force exit %d\n%s", f.code, f.out)
	}
	noSideEffects(t, f)
	mustContain(t, f, "+ rm -rf /var/db/cloudgpu-agent\n", "cgtenant42", "没有删除它")
	mustNotContain(t, f, "+ sysadminctl", "+ dscl")
}
