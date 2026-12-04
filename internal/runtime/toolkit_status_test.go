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

// waitFor 等条件成立（后台检测是 goroutine），最多 2 秒。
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

// 心跳不等工具包检测：检测卡住时心跳照常返回（上一次的结果）；同一时间只跑一次检测；
// 结果缓存一小时，过期后由心跳在后台触发下一次。
func TestToolkitScanIsCachedAndNeverBlocksHeartbeat(t *testing.T) {
	h := testHandler(t, newFakeMac())
	clock := &fakeClock{t: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)}
	h.now = clock.now

	var mu sync.Mutex
	scans := 0
	release := make(chan struct{})
	result := []toolkit.Item{{Name: "claude-code", Version: "2.1.337"}, {Name: "comfyui", Version: ""}}
	h.toolkitScan = func() []toolkit.Item {
		mu.Lock()
		scans++
		mu.Unlock()
		<-release
		return result
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return scans }

	// 启动时触发一次；检测卡着，心跳照样马上返回，toolkit 是 []（不是 null）
	h.RefreshToolkit()
	waitFor(t, "first scan to start", func() bool { return count() == 1 })
	done := make(chan MacStatus, 1)
	go func() { done <- h.MacStatus() }()
	select {
	case st := <-done:
		if st.Toolkit == nil || len(st.Toolkit) != 0 {
			t.Fatalf("toolkit before first scan finished: %#v", st.Toolkit)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("MacStatus blocked on the toolkit scan")
	}
	// 检测还没完：再来几次心跳也不会起第二个检测
	for i := 0; i < 5; i++ {
		h.MacStatus()
	}
	if count() != 1 {
		t.Fatalf("concurrent scans started: %d", count())
	}

	close(release)
	waitFor(t, "scan result in heartbeat", func() bool { return len(h.MacStatus().Toolkit) == 2 })
	b, _ := json.Marshal(h.MacStatus())
	want := `"toolkit":[{"name":"claude-code","version":"2.1.337"},{"name":"comfyui","version":""}]`
	if !strings.Contains(string(b), want) {
		t.Fatalf("heartbeat json %s\nwant to contain %s", b, want)
	}

	// 一小时内不重新检测
	clock.add(59 * time.Minute)
	h.MacStatus()
	time.Sleep(20 * time.Millisecond)
	if count() != 1 {
		t.Fatalf("rescanned before an hour passed: %d", count())
	}
	// 过了一小时：心跳在后台触发下一次
	clock.add(2 * time.Minute)
	h.MacStatus()
	waitFor(t, "hourly rescan", func() bool { return count() == 2 })

	// 心跳拿的是拷贝：改返回值不影响缓存
	st := h.MacStatus()
	st.Toolkit[0].Name = "tampered"
	if h.MacStatus().Toolkit[0].Name != "claude-code" {
		t.Fatal("snapshot must be a copy")
	}
}

// 开租 / 退租占着锁时（心跳走快照那条路），也带着工具包。
func TestToolkitInStatusWhileHandlerBusy(t *testing.T) {
	h := testHandler(t, newFakeMac())
	h.toolkitScan = func() []toolkit.Item { return []toolkit.Item{{Name: "git", Version: "2.56.1"}} }
	h.RefreshToolkit()
	waitFor(t, "scan", func() bool { return len(h.MacStatus().Toolkit) == 1 })
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.MacStatus()
	if len(st.Toolkit) != 1 || st.Toolkit[0].Name != "git" {
		t.Fatalf("toolkit while busy: %#v", st.Toolkit)
	}
}

// 检测 panic 不能拖垮 agent：心跳照常，之后还能再检测。
func TestToolkitScanPanicIsContained(t *testing.T) {
	h := testHandler(t, newFakeMac())
	clock := &fakeClock{t: time.Now()}
	h.now = clock.now
	var mu sync.Mutex
	calls := 0
	h.toolkitScan = func() []toolkit.Item {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			panic("boom")
		}
		return []toolkit.Item{{Name: "jq", Version: "1.8.2"}}
	}
	h.RefreshToolkit()
	waitFor(t, "panicked scan to finish", func() bool {
		h.tkMu.Lock()
		defer h.tkMu.Unlock()
		return !h.tkAt.IsZero() && !h.tkBusy
	})
	if st := h.MacStatus(); st.Toolkit == nil || len(st.Toolkit) != 0 {
		t.Fatalf("toolkit after panic: %#v", st.Toolkit)
	}
	clock.add(toolkitInterval)
	h.MacStatus()
	waitFor(t, "retry after an hour", func() bool { return len(h.MacStatus().Toolkit) == 1 })
}
