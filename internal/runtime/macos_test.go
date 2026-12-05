package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cloudgpu-app/cloudgpu-agent/internal/toolkit"
)

// fakeMac 模拟一台 Mac 的账号表，记录执行过的命令。stuck 里的账号 sysadminctl 删不掉。
type fakeMac struct {
	users map[string]bool
	stuck map[string]bool
	ran   []string
}

func newFakeMac(existing ...string) *fakeMac {
	f := &fakeMac{users: map[string]bool{}, stuck: map[string]bool{}}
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
			if f.stuck[args[1]] {
				return "some raw failure output", errors.New("exit status 1")
			}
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
	h.ps = func() (string, error) { t.Fatal("ps must not run in this test"); return "", nil }
	// 不读这台测试机的真实文件系统
	h.toolkitCheck = func(toolkit.CheckInput) toolkit.Result { return toolkit.Result{Status: toolkit.StatusOK} }
	h.readRecord = func() []byte { return nil }
	h.recordStamp = func() string { return "" }
	return h
}

// writeState 模拟上一个进程留下的状态文件。
func writeState(t *testing.T, h *macHandler, c macClaim) {
	t.Helper()
	b, _ := json.Marshal(c)
	if err := os.WriteFile(h.statePath(), b, 0o600); err != nil {
		t.Fatal(err)
	}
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

// 孤儿删不掉：Reserve 一直拒绝；之后某次重试删掉了，才重新接单。
func TestFailedOrphanCleanupBlocksReserve(t *testing.T) {
	f := newFakeMac("cgleft1")
	f.stuck["cgleft1"] = true
	h := testHandler(t, f)
	psRan := false
	h.ps = func() (string, error) { psRan = true; return " 99.0 cgleft1 /tmp/xmrig\n", nil }
	writeState(t, h, macClaim{ClaimID: "c-old", User: "cgleft1", Created: true})
	h.CleanupOrphans()

	for i := 0; i < 3; i++ {
		if _, err := h.Reserve(0); err == nil {
			t.Fatal("reserve must be refused while the orphan tenant still exists")
		} else if strings.Contains(err.Error(), "cgleft1") || strings.Contains(err.Error(), "raw failure") {
			t.Fatalf("reserve error leaks details: %v", err)
		}
	}
	st := h.MacStatus()
	if st.ClaimID == nil || *st.ClaimID != "c-old" || st.Tenant == nil || *st.Tenant != "cgleft1" ||
		!st.OrphanPending || st.ReleaseError == nil || *st.ReleaseError != CodeTenantStillExists {
		t.Fatalf("status while orphan pending: %+v", st)
	}
	// 孤儿租户的进程照样要报：它可能还在跑。
	if !psRan || len(st.Procs) != 1 || st.Procs[0].Comm != "tmp/xmrig" {
		t.Fatalf("orphan procs: %+v", st.Procs)
	}
	if !f.users["cgleft1"] {
		t.Fatal("fake should still have the tenant")
	}

	// 删除恢复正常：下一次 Reserve 先重试清理，成功后才接单。
	f.stuck["cgleft1"] = false
	psRan = false
	claim, err := h.Reserve(0)
	if err != nil {
		t.Fatalf("reserve after successful retry: %v", err)
	}
	if f.users["cgleft1"] {
		t.Fatal("orphan should be deleted by the retry")
	}
	if _, err := os.Stat(h.statePath()); !os.IsNotExist(err) {
		t.Fatal("state file must be cleared after the orphan is gone")
	}
	st = h.MacStatus()
	if st.ClaimID == nil || *st.ClaimID != claim || st.Tenant != nil || st.OrphanPending || st.ReleaseError != nil {
		t.Fatalf("status after recovery: %+v", st)
	}
	if psRan || len(st.Procs) != 0 {
		t.Fatal("no tenant yet: ps must not run and procs must be empty")
	}
}

// hub 按心跳重发 release{旧 claim}：同样会重试删除孤儿，成功后机器回到空闲。
func TestOrphanClearedByHubRelease(t *testing.T) {
	f := newFakeMac("cgleft2")
	f.stuck["cgleft2"] = true
	h := testHandler(t, f)
	writeState(t, h, macClaim{ClaimID: "c-old", User: "cgleft2", Created: true})
	h.CleanupOrphans()

	err := h.Release("c-old")
	if ReleaseCode(err) != CodeTenantStillExists {
		t.Fatalf("release of a stuck orphan: code %q err %v", ReleaseCode(err), err)
	}
	f.stuck["cgleft2"] = false
	h.ps = func() (string, error) { return "", nil }
	if err := h.Release("c-old"); err != nil {
		t.Fatal(err)
	}
	st := h.MacStatus()
	if st.ClaimID != nil || st.Tenant != nil || st.OrphanPending || st.ReleaseError != nil {
		t.Fatalf("status after hub release: %+v", st)
	}
	if _, err := h.Reserve(0); err != nil {
		t.Fatalf("reserve after orphan cleared: %v", err)
	}
}

// 状态文件在但读不出来：不知道租户是谁，当作可能还在，拒绝接单；文件处理掉之后恢复。
func TestUnreadableStateBlocksReserve(t *testing.T) {
	h := testHandler(t, newFakeMac())
	if err := os.WriteFile(h.statePath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.CleanupOrphans()
	if _, err := h.Reserve(0); err == nil {
		t.Fatal("reserve must be refused with an unreadable state file")
	}
	st := h.MacStatus()
	if !st.OrphanPending || st.ReleaseError == nil || *st.ReleaseError != CodeStateUnreadable {
		t.Fatalf("status: %+v", st)
	}
	_ = os.Remove(h.statePath())
	if _, err := h.Reserve(0); err != nil {
		t.Fatalf("reserve after state removed: %v", err)
	}
	if st := h.MacStatus(); st.OrphanPending || st.ReleaseError != nil {
		t.Fatalf("status after recovery: %+v", st)
	}
}

// 就算启动时没调 CleanupOrphans，Reserve 也会先看状态文件，不会把机器租给第二个人。
func TestReserveChecksStateWithoutStartupCleanup(t *testing.T) {
	f := newFakeMac("cgleft3")
	f.stuck["cgleft3"] = true
	h := testHandler(t, f)
	writeState(t, h, macClaim{ClaimID: "c-old", User: "cgleft3", Created: true})
	if _, err := h.Reserve(0); err == nil {
		t.Fatal("reserve must be refused while a recorded tenant still exists")
	}
}

// 正常退租失败：claim 留着，Reserve 拒绝，release_error 是固定代码，不是命令原文。
func TestFailedReleaseKeepsClaimWithCode(t *testing.T) {
	f := newFakeMac()
	f.stuck["cgorder9"] = true
	h := testHandler(t, f)
	claim, _ := h.Reserve(0)
	if _, err := h.Run(leaseSpec(claim, "cgorder9")); err == nil {
		t.Fatal("tunnel without frpc must fail")
	}
	err := h.Release(claim)
	if err == nil || ReleaseCode(err) != CodeTenantStillExists {
		t.Fatalf("release err %v code %q", err, ReleaseCode(err))
	}
	if _, err := h.Reserve(0); err == nil {
		t.Fatal("reserve must be refused while the tenant still exists")
	}
	h.ps = func() (string, error) { return "", nil }
	st := h.MacStatus()
	if st.OrphanPending || st.ClaimID == nil || *st.ClaimID != claim || st.ReleaseError == nil || *st.ReleaseError != CodeTenantStillExists {
		t.Fatalf("status: %+v", st)
	}
	b, _ := json.Marshal(st)
	if strings.Contains(string(b), "raw failure") || strings.Contains(string(b), "correct-horse") {
		t.Fatalf("status leaks command output or password: %s", b)
	}
}

func TestReleaseCode(t *testing.T) {
	if ReleaseCode(nil) != "" {
		t.Fatal("nil error must have no code")
	}
	if got := ReleaseCode(errors.New("sysadminctl said: password=hunter2")); got != CodeReleaseFailed {
		t.Fatalf("generic error code %q", got)
	}
	if got := ReleaseCode(fmt.Errorf("wrapped: %w", &codedError{CodeHomeStillExists, "x"})); got != CodeHomeStillExists {
		t.Fatalf("wrapped code %q", got)
	}
}

// 空闲时 mac 字段的确切形状：hub 靠 claim_id == null 判断空闲；不跑 ps；
// 工具包还没检查完时 toolkit 是 []、toolkitStatus 是 checking、toolkitMissing 是 []。
func TestIdleMacStatusJSON(t *testing.T) {
	h := testHandler(t, newFakeMac())
	block := make(chan struct{})
	defer close(block)
	h.toolkitCheck = func(toolkit.CheckInput) toolkit.Result { <-block; return toolkit.Result{Status: toolkit.StatusOK} }
	b, err := json.Marshal(h.MacStatus())
	if err != nil {
		t.Fatal(err)
	}
	want := `{"claim_id":null,"tenant":null,"release_error":null,"orphan_pending":false,"procs":[],"toolkit":[],"toolkitStatus":"checking","toolkitMissing":[]}`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
}

// 进程快照：只报租户自己的进程，最多 50 条按 CPU 降序，命令名只留最后两段且字符受限。
func TestMacStatusProcs(t *testing.T) {
	h := testHandler(t, newFakeMac())
	h.claim = &macClaim{ClaimID: "c1", User: "cgtenant1", Created: true}
	var ps strings.Builder
	ps.WriteString(" 99.0 merchant /Applications/Secret Project.app/Contents/MacOS/Secret\n")
	ps.WriteString(" 88.0 root /usr/sbin/merchantd\n")
	ps.WriteString(" 50.0 cgtenant10 /tmp/notthetenant\n") // 名字前缀相同也不算
	ps.WriteString(" 97,5 cgtenant1 /Users/cgtenant1/Downloads/xmrig\n")
	ps.WriteString("  NaN cgtenant1 /tmp/nan\n")
	ps.WriteString("  Inf cgtenant1 /tmp/inf\n")
	ps.WriteString(" abc cgtenant1 /tmp/bad\n")
	ps.WriteString(" 12.0 cgtenant1 /Users/cgtenant1/a/b/Google Chrome Helper (Renderer)\n")
	ps.WriteString(" 11.0 cgtenant1 /tmp/x$(rm -rf)\x1b[31m‮evil\n")
	ps.WriteString(" 10.0 cgtenant1 /opt/" + strings.Repeat("a", 100) + "/" + strings.Repeat("b", 30) + "\n")
	for i := 0; i < 70; i++ {
		ps.WriteString(" 0.1 cgtenant1 /bin/sleep\n")
	}
	h.ps = func() (string, error) { return ps.String(), nil }

	st := h.MacStatus()
	if len(st.Procs) != maxProcs {
		t.Fatalf("want %d procs, got %d", maxProcs, len(st.Procs))
	}
	if st.Procs[0].PCPU != 97.5 || st.Procs[0].Comm != "Downloads/xmrig" {
		t.Fatalf("top proc: %+v", st.Procs[0])
	}
	if st.Procs[1].Comm != "b/Google Chrome Helper _Renderer_" {
		t.Fatalf("two segments + sanitising: %q", st.Procs[1].Comm)
	}
	allowed := regexp.MustCompile(`^[A-Za-z0-9._ /-]{1,64}$`)
	for i, p := range st.Procs {
		if !allowed.MatchString(p.Comm) || strings.Count(p.Comm, "/") > 1 {
			t.Fatalf("proc %d comm %q not sanitised", i, p.Comm)
		}
		if i > 0 && p.PCPU > st.Procs[i-1].PCPU {
			t.Fatal("procs must be sorted by cpu, highest first")
		}
		for _, bad := range []string{"Secret", "merchantd", "notthetenant", "nan", "inf", "bad"} {
			if strings.Contains(p.Comm, bad) {
				t.Fatalf("proc %q must not be reported", p.Comm)
			}
		}
	}
	if _, err := json.Marshal(st); err != nil {
		t.Fatalf("status must always serialise: %v", err)
	}
}

// 心跳不等锁：开租 / 退租占着锁时，回最近一次的快照，而不是卡住。
func TestMacStatusDoesNotBlock(t *testing.T) {
	h := testHandler(t, newFakeMac())
	claim, _ := h.Reserve(0)
	h.mu.Lock()
	done := make(chan MacStatus, 1)
	go func() { done <- h.MacStatus() }()
	select {
	case st := <-done:
		if st.ClaimID == nil || *st.ClaimID != claim || st.Procs == nil {
			t.Fatalf("cached status: %+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("MacStatus blocked on the handler lock")
	}
	h.mu.Unlock()
}

func TestShortComm(t *testing.T) {
	for in, want := range map[string]string{
		"xmrig":                       "xmrig",
		"/xmrig":                      "xmrig",
		"/usr/bin/xmrig":              "bin/xmrig",
		"/a//b///c/":                  "b/c",
		"///":                         "-",
		"/x/名字":                       "x/__",
		"/" + strings.Repeat("z", 80): strings.Repeat("z", 64),
	} {
		if got := shortComm(in); got != want {
			t.Errorf("shortComm(%q) = %q, want %q", in, got, want)
		}
	}
}
