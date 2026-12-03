package runtime

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeMac 模拟一台 Mac 的账号表，记录执行过的命令。
type fakeMac struct {
	users map[string]bool
	ran   []string
}

func newFakeMac(existing ...string) *fakeMac {
	f := &fakeMac{users: map[string]bool{}}
	for _, u := range existing {
		f.users[u] = true
	}
	return f
}

func (f *fakeMac) exec(name string, args ...string) (string, error) {
	f.ran = append(f.ran, name+" "+strings.Join(args, " "))
	switch filepath.Base(name) {
	case "id":
		if args[0] == "-u" {
			if f.users[args[1]] {
				return "502", nil
			}
			return "", errors.New("no such user")
		}
		if f.users[args[0]] {
			return "uid=501", nil
		}
		return "", errors.New("no such user")
	case "sysadminctl":
		if args[0] == "-addUser" {
			f.users[args[1]] = true
		}
		if args[0] == "-deleteUser" {
			delete(f.users, args[1])
		}
	}
	return "", nil
}

func (f *fakeMac) deleted(user string) bool {
	for _, c := range f.ran {
		if strings.Contains(c, "-deleteUser "+user) {
			return true
		}
	}
	return false
}

func testHandler(t *testing.T, f *fakeMac) *macHandler {
	h := newMacHandler(true, t.TempDir())
	h.exec = f.exec
	h.listening = func(string) bool { return true }
	return h
}

func leaseSpec(claim, user string) RunSpec {
	return RunSpec{
		ClaimID: claim,
		Env: map[string]string{
			"MAC_USER": user, "MAC_PASSWORD": "correct-horse-battery", "BRIDGE_TOKEN": strings.Repeat("t", 32),
		},
		// 故意不给 frpc 下载地址：隧道一定失败，用来检验失败时的回滚。
		Tunnel: &Tunnel{ProxyName: "p", CustomDomain: "x-i.cloudgpu.app", ServerAddr: "127.0.0.1"},
	}
}

// 名字不符合 cg 前缀规则的一律拒绝，连账号都不碰。
func TestRefusesForeignTenantNames(t *testing.T) {
	for _, name := range []string{"agent", "haoyang", "root", "cg", "cgAB12", "cg../x", "cg-abc"} {
		f := newFakeMac("agent", "haoyang")
		h := testHandler(t, f)
		claim, _ := h.Reserve(0)
		if _, err := h.Run(leaseSpec(claim, name)); err == nil {
			t.Fatalf("name %q should be refused", name)
		}
		for _, c := range f.ran {
			if strings.Contains(c, "sysadminctl") {
				t.Fatalf("name %q: sysadminctl must not run, ran %q", name, c)
			}
		}
	}
}

// 同名账号已存在（不是我们建的）：拒绝开租，也绝不删它。
func TestNeverTakesOverExistingAccount(t *testing.T) {
	f := newFakeMac("cgexisting")
	h := testHandler(t, f)
	claim, _ := h.Reserve(0)
	if _, err := h.Run(leaseSpec(claim, "cgexisting")); err == nil {
		t.Fatal("existing account must be refused")
	}
	if !f.users["cgexisting"] || f.deleted("cgexisting") {
		t.Fatal("existing account must be left untouched")
	}
	if err := h.Release(claim); err != nil {
		t.Fatal(err)
	}
	if f.deleted("cgexisting") {
		t.Fatal("release must not delete an account we did not create")
	}
}

// 开租中途失败（这里是隧道起不来）：刚建的租户要被删掉，不留残账号。
func TestFailedLeaseRollsBackTenant(t *testing.T) {
	f := newFakeMac("agent")
	h := testHandler(t, f)
	claim, _ := h.Reserve(0)
	if _, err := h.Run(leaseSpec(claim, "cgorder123")); err == nil {
		t.Fatal("tunnel without frpc must fail")
	}
	if f.users["cgorder123"] {
		t.Fatal("tenant must be removed after a failed lease")
	}
	if !f.users["agent"] || f.deleted("agent") {
		t.Fatal("other accounts must never be touched")
	}
	if _, err := os.Stat(h.statePath()); !os.IsNotExist(err) {
		t.Fatal("state file must be cleared after rollback")
	}
}

// 整机一次只租给一个人。
func TestOneLeaseAtATime(t *testing.T) {
	h := testHandler(t, newFakeMac())
	if _, err := h.Reserve(0); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Reserve(0); err == nil {
		t.Fatal("second reserve must fail while rented")
	}
}

// 重启后清孤儿：只删状态文件里记着且是我们建的账号。
func TestCleanupOrphansOnlyOwnTenant(t *testing.T) {
	f := newFakeMac("cgleft1", "cgnotours")
	h := testHandler(t, f)
	write := func(c macClaim) {
		b, _ := json.Marshal(c)
		if err := os.WriteFile(h.statePath(), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(macClaim{ClaimID: "c1", User: "cgnotours", Created: false})
	h.CleanupOrphans()
	if f.deleted("cgnotours") {
		t.Fatal("must not delete an account not created by us")
	}
	write(macClaim{ClaimID: "c2", User: "cgleft1", Created: true})
	h.CleanupOrphans()
	if f.users["cgleft1"] {
		t.Fatal("orphan tenant should be deleted")
	}
	write(macClaim{ClaimID: "c3", User: "haoyang", Created: true}) // 状态文件被篡改也删不到别人
	h.CleanupOrphans()
	if f.deleted("haoyang") {
		t.Fatal("non-cg names must never be deleted")
	}
}

func TestPasswordRedacted(t *testing.T) {
	if got := redact("error for pw s3cret-pass", "s3cret-pass"); strings.Contains(got, "s3cret") {
		t.Fatalf("not redacted: %s", got)
	}
}
