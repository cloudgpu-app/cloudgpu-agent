package scripts

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// 设备凭据 / 批量注册码相关的安装脚本行为：--enroll、--name（可以放在最后）、--yes、Mac 的 --toolkit。

var (
	testEnrollKey = "cgek_" + strings.Repeat("0123456789ab", 4)
	testSecret    = strings.Repeat("ab", 32)
)

func writeOldConfig(t *testing.T, root, body string) {
	t.Helper()
	dir := filepath.Join(root, "etc", "cloudgpu-agent")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func ok(t *testing.T, r result) {
	t.Helper()
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	noSideEffects(t, r)
}

// 前端批量循环的形状：bash -s -- --enroll <key> --yes --toolkit --name "<host>"（--name 在最后）。
func TestMacEnrollBatchCommand(t *testing.T) {
	env := map[string]string{"SUDO_USER": "merchant"}
	r := install(t, appleSilicon, env, "--enroll", testEnrollKey, "--yes", "--toolkit", "--name", "studio 'A' #1")
	ok(t, r)
	mustContain(t, r,
		`enroll_key: "***"`,
		`name: 'studio ''A'' #1'`,
		"+ curl -fsSL --retry 3 -m 120 -o /tmp/cloudgpu-macos-ai-toolkit.sh https://cloudgpu.app/macos-ai-toolkit.sh",
		"+ sudo -u merchant -H bash /tmp/cloudgpu-macos-ai-toolkit.sh",
		"标准输入：/dev/null",
		"预装 AI 工具包已由 --toolkit 装好",
	)
	mustNotContain(t, r, testEnrollKey, "supplier_token", "agent_secret")
	// 工具包在 agent 启动之后才跑（它最后要调 agent 记基线）
	if strings.Index(r.out, "+ launchctl bootstrap") > strings.Index(r.out, "+ sudo -u merchant") {
		t.Error("toolkit must run after the agent is bootstrapped")
	}
	// 参数顺序随意，--name=、--enroll= 也认
	r2 := install(t, appleSilicon, nil, "--name=rig-2", "--enroll="+testEnrollKey, "-y")
	ok(t, r2)
	mustContain(t, r2, `enroll_key: "***"`, "name: 'rig-2'")
	mustNotContain(t, r2, "+ sudo", "/tmp/cloudgpu-macos-ai-toolkit.sh") // 没要 --toolkit
}

func TestMacEnrollRefusals(t *testing.T) {
	refused(t, install(t, appleSilicon, nil, "--enroll", "cgek_XYZ"), "注册码格式不对")
	refused(t, install(t, appleSilicon, nil, "--enroll", "abc_"+strings.Repeat("0", 48)), "注册码格式不对")
	refused(t, install(t, appleSilicon, nil, "--enroll", strings.ToUpper(testEnrollKey)), "注册码格式不对")
	refused(t, install(t, appleSilicon, nil, testToken, "--enroll", testEnrollKey), "只能给一个")
	refused(t, install(t, appleSilicon, nil, "--enroll"), "--enroll 后面要跟注册码")
}

// 设备名：去掉控制字符和两端空白；超过 64 个字符不带名字、照样安装。
func TestMacDeviceNameSanitized(t *testing.T) {
	r := install(t, appleSilicon, nil, testToken, "--name", "  rig\x01\x7f-1\t ")
	ok(t, r)
	mustContain(t, r, "name: 'rig-1'")
	long := install(t, appleSilicon, nil, testToken, "--name", strings.Repeat("x", 65))
	ok(t, long)
	mustContain(t, long, "超过 64 个字符")
	mustNotContain(t, long, "name: '")
	// 64 个中文字符不算超（按字符数，不按字节数）
	cjk := install(t, appleSilicon, nil, testToken, "--name", strings.Repeat("机", 64))
	ok(t, cjk)
	mustContain(t, cjk, "name: '"+strings.Repeat("机", 64)+"'")
}

// 已经拿到设备凭据的机器重跑安装命令（不带 token）：凭据、agent_id、设备名都保留，凭据不出现在输出里。
func TestMacReinstallKeepsCredential(t *testing.T) {
	root := t.TempDir()
	writeOldConfig(t, root, "hub_url: wss://cloudgpu.app/api/p2p/ws\nagent_id: \"agent-mac-1\"\nagent_secret: \""+testSecret+"\"\nname: 'rig ''A'''\nruntime: macos\n")
	r := install(t, appleSilicon, map[string]string{"CLOUDGPU_TEST_ROOT": root})
	ok(t, r)
	mustContain(t, r, `agent_secret: "***"`, "agent_id: agent-mac-1", "name: 'rig ''A'''")
	mustNotContain(t, r, testSecret, "supplier_token", "enroll_key")

	// 给了新 token：用 token 重新登记（同一家 hub 会重新下发凭据），旧凭据不写回，agent_id 保留（Mac 一直如此）
	r2 := install(t, appleSilicon, map[string]string{"CLOUDGPU_TEST_ROOT": root}, testToken)
	ok(t, r2)
	mustContain(t, r2, `supplier_token: "***"`, "agent_id: agent-mac-1")
	mustNotContain(t, r2, "agent_secret", testSecret)

	// 配置里还是注册码（agent 还没换到凭据）：沿用注册码
	root3 := t.TempDir()
	writeOldConfig(t, root3, "enroll_key: \""+testEnrollKey+"\"\nagent_id: agent-mac-3\n")
	r3 := install(t, appleSilicon, map[string]string{"CLOUDGPU_TEST_ROOT": root3})
	ok(t, r3)
	mustContain(t, r3, `enroll_key: "***"`, "agent_id: agent-mac-3")
}

// --toolkit 找不到普通管理员账号：agent 照样装好，最后退出码 3，提示手动补装。
func TestMacToolkitWithoutAdminUserExits3(t *testing.T) {
	r := install(t, appleSilicon, map[string]string{"SUDO_USER": "root"}, testToken, "--toolkit", "--yes")
	if r.code != 3 {
		t.Fatalf("want exit 3, got %d\n%s", r.code, r.out)
	}
	noSideEffects(t, r)
	mustContain(t, r, "+ launchctl bootstrap system "+plistPath, "找不到运行工具包的管理员账号", "bash macos-ai-toolkit.sh")
	mustNotContain(t, r, "+ sudo -u")
}

// ---- Linux install.sh -------------------------------------------------------

// linuxConfig 只跑 install.sh 的参数解析和配置生成（CLOUDGPU_TEST_CONFIG_ONLY），不需要 root、不动机器。
// 用一份把 AGENT_SUPPORTS_CREDENTIAL 改成指定值的拷贝：false 模拟打包的是不支持凭据的老 agent（0.2.1），
// true 模拟带凭据的新 agent（0.3.0 起）。不依赖脚本里当前写的是哪个值。
func linuxConfig(t *testing.T, root string, supportsCredential bool, args ...string) result {
	t.Helper()
	b, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?m)^AGENT_SUPPORTS_CREDENTIAL=[01]$`)
	if !re.Match(b) {
		t.Fatal("install.sh: AGENT_SUPPORTS_CREDENTIAL= line not found")
	}
	want := "AGENT_SUPPORTS_CREDENTIAL=0"
	if supportsCredential {
		want = "AGENT_SUPPORTS_CREDENTIAL=1"
	}
	script := filepath.Join(t.TempDir(), "install.sh")
	if err := os.WriteFile(script, re.ReplaceAll(b, []byte(want)), 0o755); err != nil {
		t.Fatal(err)
	}
	if root == "" {
		root = t.TempDir()
	}
	deny := []string{"curl", "apt-get", "systemctl", "docker", "install", "mv", "chmod", "nvidia-smi", "gpg", "sha256sum"}
	env := map[string]string{"CLOUDGPU_TEST_CONFIG_ONLY": "1", "CLOUDGPU_TEST_ROOT": root}
	return runScriptWith(t, script, machine{kernel: "Linux", arch: "x86_64"}, deny, nil, env, args...)
}

func TestLinuxTokenWithTrailingName(t *testing.T) {
	r := linuxConfig(t, "", false, testToken, "--name", "gpu-box-07")
	ok(t, r)
	mustContain(t, r, `supplier_token: "***"`, "name: 'gpu-box-07'", "+ DEBIAN_FRONTEND=\n")
	mustNotContain(t, r, testToken, "agent_id", "enroll_key")
}

func TestLinuxEnrollNeedsNewAgent(t *testing.T) {
	// 打包的 agent 不支持注册码（0.2.1）时：拒绝，而不是装一个起不来的 agent
	r := linuxConfig(t, "", false, "--enroll", testEnrollKey, "--yes")
	if r.code == 0 {
		t.Fatalf("expected refusal\n%s", r.out)
	}
	mustContain(t, r, "does not support enroll keys")
	mustNotContain(t, r, "+ write", testEnrollKey)
	noSideEffects(t, r)

	// 换上新版 agent 之后：bash -s -- --enroll <key> --yes --name "<host>"
	r2 := linuxConfig(t, "", true, "--enroll", testEnrollKey, "--yes", "--name", "host 1")
	ok(t, r2)
	mustContain(t, r2, `enroll_key: "***"`, "name: 'host 1'", "+ DEBIAN_FRONTEND=noninteractive")
	mustNotContain(t, r2, testEnrollKey, "supplier_token")
}

func TestLinuxRefusals(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"--enroll", "cgek_short"},
		{"abc\"; rm -rf /"},
		{testToken, "--enroll", testEnrollKey},
		{testToken, "--bogus"},
		{testToken, "extra"},
	} {
		r := linuxConfig(t, "", true, args...)
		if r.code == 0 {
			t.Fatalf("%v: expected refusal\n%s", args, r.out)
		}
		mustNotContain(t, r, "+ write")
		noSideEffects(t, r)
	}
}

// 重装：不给 token → 沿用现有凭据和 agent_id；同一个 token → 保留 agent_id；换了 token → 新 agent_id（和以前一样）。
func TestLinuxReinstallIdentity(t *testing.T) {
	root := t.TempDir()
	writeOldConfig(t, root, "supplier_token: \""+testToken+"\"\nagent_id: agent-gpu-1\nname: 'box'\n")
	same := linuxConfig(t, root, false, testToken)
	ok(t, same)
	mustContain(t, same, "agent_id: agent-gpu-1", "name: 'box'")
	other := linuxConfig(t, root, false, "tok_other")
	ok(t, other)
	mustNotContain(t, other, "agent_id")
	upgrade := linuxConfig(t, root, false)
	ok(t, upgrade)
	mustContain(t, upgrade, `supplier_token: "***"`, "agent_id: agent-gpu-1")

	cred := t.TempDir()
	writeOldConfig(t, cred, "agent_id: agent-gpu-2\nagent_secret: \""+testSecret+"\"\n")
	keep := linuxConfig(t, cred, true)
	ok(t, keep)
	mustContain(t, keep, `agent_secret: "***"`, "agent_id: agent-gpu-2")
	mustNotContain(t, keep, testSecret)
	// 老 agent 读不了只有凭据的配置：现在的脚本拒绝，不覆盖
	if r := linuxConfig(t, cred, false); r.code == 0 {
		t.Fatalf("old agent + credential-only config must be refused\n%s", r.out)
	}
}
