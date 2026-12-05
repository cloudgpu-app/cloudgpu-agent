package hub

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudgpu-app/cloudgpu-agent/internal/config"
	agentrt "github.com/cloudgpu-app/cloudgpu-agent/internal/runtime"
	"github.com/cloudgpu-app/cloudgpu-agent/internal/toolkit"
	"github.com/gorilla/websocket"
)

// fakeHandler 记录调用；macCalls 用来确认非 macos 模式根本不去取整机状态。
type fakeHandler struct {
	mac        agentrt.MacStatus
	macCalls   int
	releaseErr error
}

func (f *fakeHandler) OnReserve(string, int) (string, error)               { return "c", nil }
func (f *fakeHandler) OnDockerRun(string, agentrt.RunSpec) (string, error) { return "", nil }
func (f *fakeHandler) OnRelease(string) error                              { return f.releaseErr }
func (f *fakeHandler) OnPrefetch([]string, []string, string)               {}
func (f *fakeHandler) MacStatus() agentrt.MacStatus                        { f.macCalls++; return f.mac }

func marshal(t *testing.T, v interface{}) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// GPU（mock）模式的心跳必须和 0.2.1 逐字节一致，也不碰整机状态。
func TestGPUHeartbeatByteIdentical(t *testing.T) {
	h := &fakeHandler{}
	c := &Client{cfg: &config.Config{Runtime: "mock"}, handler: h, agentID: "agent-t"}
	got := marshal(t, c.heartbeatPayload())
	// 0.2.1 的 heartbeatLoop 对同样输入序列化出来的字节。
	want := `{"agent_id":"agent-t","gpus":[{"index":0,"model":"RTX 4090","vram_gb":24,"uuid":"GPU-mock-0","free_vram_gb":24,"utilization_pct":0,"compute_processes":0,"busy":false}],"type":"heartbeat"}`
	if got != want {
		t.Fatalf("mock heartbeat changed\ngot  %s\nwant %s", got, want)
	}
	if h.macCalls != 0 {
		t.Fatal("non-macos heartbeat must not query mac status")
	}
}

// docker 模式：字段集合不变（gpus 取决于本机 nvidia-smi，只比键）。
func TestDockerHeartbeatHasNoMac(t *testing.T) {
	h := &fakeHandler{}
	c := &Client{cfg: &config.Config{Runtime: "docker"}, handler: h, agentID: "agent-t"}
	p := c.heartbeatPayload()
	if len(p) != 3 || p["type"] != "heartbeat" || p["agent_id"] != "agent-t" || p["gpus"] == nil {
		t.Fatalf("docker heartbeat keys changed: %v", p)
	}
	if h.macCalls != 0 {
		t.Fatal("non-macos heartbeat must not query mac status")
	}
}

// macos 模式心跳的确切形状，hub 按这个解析。
func TestMacHeartbeatShape(t *testing.T) {
	claim, tenant, code := "mac-claim-1", "cgabc123", agentrt.CodeTenantStillExists
	h := &fakeHandler{mac: agentrt.MacStatus{
		ClaimID: &claim, Tenant: &tenant, ReleaseError: &code, OrphanPending: true,
		Procs:          []agentrt.MacProc{{PCPU: 97.5, Comm: "Downloads/xmrig"}},
		Toolkit:        []toolkit.Item{{Name: "claude-code", Version: "2.1.337"}, {Name: "comfyui", Version: ""}},
		ToolkitStatus:  "incomplete",
		ToolkitMissing: []string{"comfyui", "integrity", "persistence:/Library/LaunchDaemons/com.evil.plist"},
	}}
	c := &Client{cfg: &config.Config{Runtime: "macos"}, handler: h, agentID: "agent-m"}
	got := marshal(t, c.heartbeatPayload())
	want := `{"agent_id":"agent-m","gpus":[],"mac":{"claim_id":"mac-claim-1","tenant":"cgabc123","release_error":"tenant_still_exists","orphan_pending":true,"procs":[{"pcpu":97.5,"comm":"Downloads/xmrig"}],"toolkit":[{"name":"claude-code","version":"2.1.337"},{"name":"comfyui","version":""}],"toolkitStatus":"incomplete","toolkitMissing":["comfyui","integrity","persistence:/Library/LaunchDaemons/com.evil.plist"]},"type":"heartbeat"}`
	if got != want {
		t.Fatalf("mac heartbeat\ngot  %s\nwant %s", got, want)
	}
}

// release_ack：失败时带固定代码 reason，绝不带错误原文；成功时和以前一样没有 reason。
func TestReleaseAckReason(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, `{"agent_id":"agent-t","claim_id":"c9","ok":true,"req_id":"r1","type":"release_ack"}`},
		{errors.New("sysadminctl: password hunter2 for cgabc123"),
			`{"agent_id":"agent-t","claim_id":"c9","ok":false,"reason":"release_failed","req_id":"r1","type":"release_ack"}`},
	} {
		got := roundTrip(t, &fakeHandler{releaseErr: tc.err}, `{"type":"release","req_id":"r1","claim_id":"c9"}`)
		if got != tc.want {
			t.Fatalf("release_ack\ngot  %s\nwant %s", got, tc.want)
		}
		if strings.Contains(got, "hunter2") || strings.Contains(got, "cgabc123") {
			t.Fatalf("release_ack leaks error details: %s", got)
		}
	}
}

// roundTrip 起一个假 hub，让 client 处理一条消息，返回它回的那条。
func roundTrip(t *testing.T, h Handler, msg string) string {
	t.Helper()
	got := make(chan string, 1)
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, b, err := conn.ReadMessage()
		if err == nil {
			got <- strings.TrimSpace(string(b))
		}
	}))
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c := &Client{cfg: &config.Config{Runtime: "macos"}, handler: h, agentID: "agent-t", conn: conn}
	c.dispatch([]byte(msg))
	select {
	case s := <-got:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("no reply")
		return ""
	}
}

func TestAgentVersion(t *testing.T) {
	if AgentVersion != "0.3.0" {
		t.Fatalf("version %s", AgentVersion)
	}
}
