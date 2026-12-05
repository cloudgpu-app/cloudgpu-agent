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
