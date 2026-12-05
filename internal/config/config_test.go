package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mac_tenant_admin：不写默认 true，写 false 才关；写回配置时不凭空多出这一行。
func TestTenantAdminDefault(t *testing.T) {
	dir := t.TempDir()
	load := func(body string) *Config {
		t.Helper()
		p := filepath.Join(dir, "c.yaml")
		if err := os.WriteFile(p, []byte("supplier_token: x\nruntime: macos\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if !load("").TenantAdmin() {
		t.Fatal("default must be admin")
	}
	if !load("mac_tenant_admin: true\n").TenantAdmin() {
		t.Fatal("explicit true")
	}
	if load("mac_tenant_admin: false\n").TenantAdmin() {
		t.Fatal("explicit false must disable admin")
	}
	c := load("")
	p := filepath.Join(dir, "saved.yaml")
	if err := Save(p, c); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if strings.Contains(string(b), "mac_tenant_admin") {
		t.Fatalf("unset option must not be written back:\n%s", b)
	}
}

// 三种凭据任意一种都能启动；一个都没有报错；有 agent_secret 必须有 agent_id。
func TestLoadCredentialVariants(t *testing.T) {
	dir := t.TempDir()
	load := func(body string) (*Config, error) {
		t.Helper()
		p := filepath.Join(dir, "c.yaml")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(p)
	}
	for _, ok := range []string{
		"supplier_token: tok\n",
		"enroll_key: cgek_" + strings.Repeat("0", 48) + "\n",
		"agent_id: dev-1\nagent_secret: \"" + strings.Repeat("a", 64) + "\"\n",
	} {
		if _, err := load(ok); err != nil {
			t.Fatalf("%q: %v", ok, err)
		}
	}
	if _, err := load("runtime: docker\n"); err == nil {
		t.Fatal("no credential must fail")
	}
	if _, err := load("agent_secret: \"" + strings.Repeat("a", 64) + "\"\n"); err == nil {
		t.Fatal("agent_secret without agent_id must fail")
	}
	c, err := load("supplier_token: tok\nname: 'rig #1'\n")
	if err != nil || c.Name != "rig #1" {
		t.Fatalf("name: %v %+v", err, c)
	}
}

// SaveCredential：删令牌和注册码、写入凭据、保留其它键和注释；0600；覆盖已有的旧凭据；不留临时文件。
func TestSaveCredential(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	body := "# 注释\nhub_url: wss://x/api/p2p/ws\nsupplier_token: tok\nenroll_key: cgek_k\nruntime: macos\nmac_tenant_admin: false\nname: rig\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	sec := strings.Repeat("b", 64)
	if err := SaveCredential(p, "dev-1", sec); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(p)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("perm %o", st.Mode().Perm())
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.SupplierToken != "" || c.EnrollKey != "" || c.AgentSecret != sec || c.AgentID != "dev-1" {
		t.Fatalf("%+v", c)
	}
	if c.TenantAdmin() || c.Runtime != "macos" || c.Name != "rig" || c.HubURL != "wss://x/api/p2p/ws" {
		t.Fatalf("other keys lost: %+v", c)
	}
	raw, _ := os.ReadFile(p)
	if !strings.Contains(string(raw), "# 注释") {
		t.Fatalf("comment lost:\n%s", raw)
	}
	// 再下发一次（旧凭据作废）：覆盖，不重复
	sec2 := strings.Repeat("c", 64)
	if err := SaveCredential(p, "dev-1", sec2); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(p)
	if strings.Count(string(raw), "agent_secret") != 1 || strings.Contains(string(raw), sec) {
		t.Fatalf("old secret must be replaced:\n%s", raw)
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".config.yaml.tmp-*"))
	if len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	// 坏文件：报错，原文件不动
	bad := filepath.Join(dir, "bad.yaml")
	os.WriteFile(bad, []byte("- a\n- b\n"), 0o600)
	if err := SaveCredential(bad, "dev-1", sec); err == nil {
		t.Fatal("non-mapping must fail")
	}
	if b, _ := os.ReadFile(bad); string(b) != "- a\n- b\n" {
		t.Fatal("bad file modified")
	}
}
