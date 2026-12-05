package runtime

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudgpu-app/cloudgpu-agent/internal/toolkit"
)

// fakeClock 可以手动拨的时钟。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// waitFor 等条件成立（后台检查是 goroutine），最多 2 秒。
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// gatedCheck 是一个可控的假检查：每次调用记下输入，等 release 放行，返回 result。
type gatedCheck struct {
	mu      sync.Mutex
	inputs  []toolkit.CheckInput
	gate    chan struct{}
	results []toolkit.Result // 第 i 次调用返回 results[min(i, len-1)]
}

func newGatedCheck(results ...toolkit.Result) *gatedCheck {
	return &gatedCheck{gate: make(chan struct{}, 100), results: results}
}

func (g *gatedCheck) check(in toolkit.CheckInput) toolkit.Result {
	g.mu.Lock()
	g.inputs = append(g.inputs, in)
	n := len(g.inputs) - 1
	g.mu.Unlock()
	<-g.gate
	if n >= len(g.results) {
		n = len(g.results) - 1
	}
	return g.results[n]
}

func (g *gatedCheck) release()   { g.gate <- struct{}{} }
func (g *gatedCheck) calls() int { g.mu.Lock(); defer g.mu.Unlock(); return len(g.inputs) }
func (g *gatedCheck) input(i int) toolkit.CheckInput {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.inputs[i]
}

func idle(h *macHandler) bool {
	h.tkMu.Lock()
	defer h.tkMu.Unlock()
	return !h.tkBusy
}

var okResult = toolkit.Result{
	Items:  []toolkit.Item{{Name: "claude-code", Version: "2.1.337"}, {Name: "comfyui", Version: ""}},
	Status: toolkit.StatusOK, Missing: []string{},
}

// 心跳不等检查：检查卡住时心跳照常返回（状态 checking）；同一时间只跑一次检查；
// 结果缓存一小时，过期后由心跳在后台触发下一次；心跳拿到的是拷贝。
func TestToolkitCheckIsCachedAndNeverBlocksHeartbeat(t *testing.T) {
	h := testHandler(t, newFakeMac())
	clock := &fakeClock{t: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}
	h.now = clock.now
	g := newGatedCheck(okResult)
	h.toolkitCheck = g.check

	h.RefreshToolkit()
	waitFor(t, "first check to start", func() bool { return g.calls() == 1 })
	done := make(chan MacStatus, 1)
	go func() { done <- h.MacStatus() }()
	select {
	case st := <-done:
		if st.Toolkit == nil || len(st.Toolkit) != 0 || st.ToolkitStatus != "checking" || st.ToolkitMissing == nil {
			t.Fatalf("status before first check finished: %+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("MacStatus blocked on the toolkit check")
	}
	for i := 0; i < 5; i++ {
		h.MacStatus()
	}
	if g.calls() != 1 {
		t.Fatalf("concurrent checks started: %d", g.calls())
	}

	g.release()
	waitFor(t, "result in heartbeat", func() bool { return h.MacStatus().ToolkitStatus == "ok" })
	b, _ := json.Marshal(h.MacStatus())
	want := `"toolkit":[{"name":"claude-code","version":"2.1.337"},{"name":"comfyui","version":""}],"toolkitStatus":"ok","toolkitMissing":[]`
	if !strings.Contains(string(b), want) {
		t.Fatalf("heartbeat json %s\nwant to contain %s", b, want)
	}

	clock.add(59 * time.Minute)
	h.MacStatus()
	time.Sleep(20 * time.Millisecond)
	if g.calls() != 1 {
		t.Fatalf("rechecked before an hour passed: %d", g.calls())
	}
	// 过了一小时：心跳在后台触发下一次；检查期间仍报上一次的结果，不闪成 checking
	clock.add(2 * time.Minute)
	h.MacStatus()
	waitFor(t, "hourly recheck", func() bool { return g.calls() == 2 })
	if st := h.MacStatus(); st.ToolkitStatus != "ok" {
		t.Fatalf("hourly recheck must not flip status to checking: %s", st.ToolkitStatus)
	}
	g.release()
	waitFor(t, "hourly recheck done", func() bool { return idle(h) })

	st := h.MacStatus()
	st.Toolkit[0].Name = "tampered"
	if h.MacStatus().Toolkit[0].Name != "claude-code" {
		t.Fatal("snapshot must be a copy")
	}
}

// 开租 / 退租占着锁时（心跳走快照那条路），也带着工具包和状态。
func TestToolkitInStatusWhileHandlerBusy(t *testing.T) {
	h := testHandler(t, newFakeMac())
	h.toolkitCheck = func(toolkit.CheckInput) toolkit.Result {
		return toolkit.Result{Items: []toolkit.Item{{Name: "git", Version: "2.56.1"}}, Status: "incomplete", Missing: []string{"jq"}}
	}
	h.RefreshToolkit()
	waitFor(t, "check", func() bool { return h.MacStatus().ToolkitStatus == "incomplete" })
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.MacStatus()
	if len(st.Toolkit) != 1 || st.Toolkit[0].Name != "git" || st.ToolkitStatus != "incomplete" ||
		len(st.ToolkitMissing) != 1 || st.ToolkitMissing[0] != "jq" {
		t.Fatalf("toolkit while busy: %+v", st)
	}
}

// 检查 panic：不拖垮 agent，状态是 incomplete（不沿用上一次的 ok），之后还能再检查。
func TestToolkitCheckPanicIsIncomplete(t *testing.T) {
	h := testHandler(t, newFakeMac())
	clock := &fakeClock{t: time.Now()}
	h.now = clock.now
	var mu sync.Mutex
	calls := 0
	h.toolkitCheck = func(toolkit.CheckInput) toolkit.Result {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 2 {
			panic("boom")
		}
		return okResult
	}
	h.RefreshToolkit()
	waitFor(t, "first check", func() bool { return h.MacStatus().ToolkitStatus == "ok" })
	clock.add(toolkitInterval)
	h.MacStatus()
	waitFor(t, "panicked check", func() bool { return h.MacStatus().ToolkitStatus == "incomplete" })
	st := h.MacStatus()
	if len(st.ToolkitMissing) != 1 || st.ToolkitMissing[0] != "check-failed" || len(st.Toolkit) != 2 {
		t.Fatalf("after panic: %+v", st)
	}
	clock.add(toolkitInterval)
	h.MacStatus()
	waitFor(t, "retry after an hour", func() bool { return h.MacStatus().ToolkitStatus == "ok" })
}

// 退租（租户账号删掉）后马上全面检查：Release 一返回心跳就报 checking，检查完报结果；
// 检查拿开租时钉住的基线比对，磁盘上的基线在租约期间被改过就标出来。
func TestToolkitRecheckAfterRelease(t *testing.T) {
	f := newFakeMac("cgtenant1")
	h := testHandler(t, f)
	h.ps = func() (string, error) { return "", nil } // 租约期间心跳会采租户进程
	clock := &fakeClock{t: time.Now()}
	h.now = clock.now
	disk := []byte(`{"merchant":1}`)
	var diskMu sync.Mutex
	h.readRecord = func() []byte { diskMu.Lock(); defer diskMu.Unlock(); return append([]byte(nil), disk...) }
	setDisk := func(b string) { diskMu.Lock(); disk = []byte(b); diskMu.Unlock() }

	tampered := toolkit.Result{Items: okResult.Items[:1], Status: "incomplete", Missing: []string{"comfyui", "integrity", "persistence:/Library/LaunchDaemons/x.plist"}}
	g := newGatedCheck(okResult, tampered, okResult)
	h.toolkitCheck = g.check
	h.RefreshToolkit()
	g.release()
	waitFor(t, "initial ok", func() bool { return h.MacStatus().ToolkitStatus == "ok" && idle(h) })

	// 开租：钉住基线；租约期间心跳不触发检查，哪怕过了一小时
	h.mu.Lock()
	h.claim = &macClaim{ClaimID: "c1", User: "cgtenant1", Created: true}
	h.toolkitPin()
	h.cacheStatusLocked()
	h.mu.Unlock()
	setDisk(`{"forged by tenant":1}`)
	clock.add(2 * toolkitInterval)
	h.MacStatus()
	time.Sleep(20 * time.Millisecond)
	if g.calls() != 1 {
		t.Fatalf("no checks while leased, got %d", g.calls())
	}

	if err := h.Release("c1"); err != nil {
		t.Fatal(err)
	}
	if st := h.MacStatus(); st.ClaimID != nil || st.ToolkitStatus != "checking" || len(st.ToolkitMissing) != 0 {
		t.Fatalf("right after release: %+v", st)
	}
	waitFor(t, "post-lease check to start", func() bool { return g.calls() == 2 })
	in := g.input(1)
	if string(in.Record) != `{"merchant":1}` || !in.RecordTampered {
		t.Fatalf("post-lease check must use the pinned record and flag tampering: %q tampered=%v", in.Record, in.RecordTampered)
	}
	g.release()
	waitFor(t, "post-lease result", func() bool { return h.MacStatus().ToolkitStatus == "incomplete" })
	b, _ := json.Marshal(h.MacStatus())
	if !strings.Contains(string(b), `"toolkitStatus":"incomplete","toolkitMissing":["comfyui","integrity","persistence:/Library/LaunchDaemons/x.plist"]`) {
		t.Fatalf("heartbeat %s", b)
	}

	// 退租后商家重新记录了基线（磁盘上的变了）：改用新的，不再报 integrity
	setDisk(`{"merchant":2}`)
	clock.add(toolkitInterval)
	h.MacStatus()
	waitFor(t, "recheck after merchant re-recorded", func() bool { return g.calls() == 3 })
	if in := g.input(2); string(in.Record) != `{"merchant":2}` || in.RecordTampered {
		t.Fatalf("after re-record: %q tampered=%v", in.Record, in.RecordTampered)
	}
	g.release()
	waitFor(t, "ok again", func() bool { return h.MacStatus().ToolkitStatus == "ok" })
}

// 退租时正好有一次普通检查在跑（它是退租之前开始的，不算数）：心跳一直报 checking，
// 直到退租之后开始的那一次检查做完。
func TestToolkitAfterLeaseQueuesBehindRunningCheck(t *testing.T) {
	f := newFakeMac("cgtenant1")
	h := testHandler(t, f)
	g := newGatedCheck(okResult, okResult, toolkit.Result{Status: "incomplete", Missing: []string{"persistence:user:backdoor"}})
	h.toolkitCheck = g.check
	h.RefreshToolkit()
	g.release()
	waitFor(t, "initial ok", func() bool { return h.MacStatus().ToolkitStatus == "ok" && idle(h) })

	h.RefreshToolkit() // 普通检查，卡住
	waitFor(t, "running check", func() bool { return g.calls() == 2 })
	h.claim = &macClaim{ClaimID: "c1", User: "cgtenant1", Created: true}
	if err := h.Release("c1"); err != nil {
		t.Fatal(err)
	}
	if st := h.MacStatus(); st.ToolkitStatus != "checking" {
		t.Fatalf("after release: %s", st.ToolkitStatus)
	}
	g.release() // 退租之前开始的那次做完了：结果 ok，但不能报 ok
	waitFor(t, "queued post-lease check", func() bool { return g.calls() == 3 })
	if st := h.MacStatus(); st.ToolkitStatus != "checking" {
		t.Fatalf("stale pre-release result must not end checking: %s", st.ToolkitStatus)
	}
	g.release()
	waitFor(t, "post-lease result", func() bool { return h.MacStatus().ToolkitStatus == "incomplete" })
	if m := h.MacStatus().ToolkitMissing; len(m) != 1 || m[0] != "persistence:user:backdoor" {
		t.Fatalf("missing %v", m)
	}
}

// 删租户失败：不检查（机器本来就不空闲），也不报 checking 以外的新结论。
func TestNoPostLeaseCheckWhenTenantNotDeleted(t *testing.T) {
	f := newFakeMac("cgstuck01")
	f.stuck["cgstuck01"] = true
	h := testHandler(t, f)
	g := newGatedCheck(okResult)
	h.toolkitCheck = g.check
	h.RefreshToolkit()
	g.release()
	waitFor(t, "initial ok", func() bool { return h.MacStatus().ToolkitStatus == "ok" && idle(h) })
	h.claim = &macClaim{ClaimID: "c1", User: "cgstuck01", Created: true}
	if err := h.Release("c1"); err == nil {
		t.Fatal("release of a stuck tenant must fail")
	}
	time.Sleep(20 * time.Millisecond)
	if g.calls() != 1 {
		t.Fatalf("no post-lease check while the tenant still exists: %d", g.calls())
	}
}

// 启动时清掉上一个进程留下的租户：也算退租，先报 checking，再按磁盘上的基线全面检查。
func TestOrphanCleanupTriggersCheck(t *testing.T) {
	f := newFakeMac("cgorphan1")
	h := testHandler(t, f)
	writeState(t, h, macClaim{ClaimID: "old", User: "cgorphan1", Created: true})
	g := newGatedCheck(okResult)
	h.toolkitCheck = g.check
	h.CleanupOrphans()
	if st := h.MacStatus(); st.ToolkitStatus != "checking" {
		t.Fatalf("after orphan cleanup: %s", st.ToolkitStatus)
	}
	waitFor(t, "check", func() bool { return g.calls() == 1 })
	if in := g.input(0); in.RecordTampered {
		t.Fatal("no pin from a previous process: must not claim tampering")
	}
	g.release()
	waitFor(t, "ok", func() bool { return h.MacStatus().ToolkitStatus == "ok" })
}

// 商家重新记录基线 / 重跑脚本（文件指纹变了）：不等一小时，下一次心跳就重查。
func TestRecordChangeTriggersRecheck(t *testing.T) {
	h := testHandler(t, newFakeMac())
	var mu sync.Mutex
	stamp := "a"
	h.recordStamp = func() string { mu.Lock(); defer mu.Unlock(); return stamp }
	g := newGatedCheck(okResult)
	h.toolkitCheck = g.check
	h.RefreshToolkit()
	g.release()
	waitFor(t, "first", func() bool { return h.MacStatus().ToolkitStatus == "ok" && idle(h) })
	h.MacStatus()
	time.Sleep(20 * time.Millisecond)
	if g.calls() != 1 {
		t.Fatalf("unchanged stamp must not recheck: %d", g.calls())
	}
	mu.Lock()
	stamp = "b"
	mu.Unlock()
	h.MacStatus()
	waitFor(t, "recheck", func() bool { return g.calls() == 2 })
	g.release()
}

// 整机租户默认是管理员；商家在配置里关掉，或 hub 这一单下发 MAC_ADMIN=0，就建普通账号。
func TestTenantAdminDefaultAndOptOut(t *testing.T) {
	cases := []struct {
		name     string
		merchant bool
		env      string
		want     bool
	}{
		{"default", true, "", true},
		{"hub says 1", true, "1", true},
		{"hub opts out", true, "0", false},
		{"merchant opts out", false, "", false},
		{"merchant wins over hub", false, "1", false},
	}
	for _, c := range cases {
		f := newFakeMac()
		h := testHandler(t, f)
		h.tenantAdmin = c.merchant
		claim, err := h.Reserve(0)
		if err != nil {
			t.Fatal(err)
		}
		spec := leaseSpec(claim, "cgadmin01")
		if c.env != "" {
			spec.Env["MAC_ADMIN"] = c.env
		}
		_, _ = h.Run(spec) // 隧道一定失败（见 leaseSpec），只看建账号的参数
		var add string
		for _, r := range f.ran {
			if strings.Contains(r, "-addUser") {
				add = r
			}
		}
		if add == "" {
			t.Fatalf("%s: account not created: %v", c.name, f.ran)
		}
		if got := strings.HasSuffix(add, " -admin"); got != c.want {
			t.Errorf("%s: admin=%v, want %v (%s)", c.name, got, c.want, strings.Replace(add, "correct-horse-battery", "***", 1))
		}
	}
}

// newMacHandler（旧入口）也默认给管理员。
func TestNewMacHandlerDefaultsToAdmin(t *testing.T) {
	if !newMacHandler(false, t.TempDir()).tenantAdmin {
		t.Fatal("whole-Mac tenants are admins by default")
	}
	if newMacHandlerOpts(MacOptions{TenantAdmin: false}, t.TempDir()).tenantAdmin {
		t.Fatal("merchant opt-out ignored")
	}
}
