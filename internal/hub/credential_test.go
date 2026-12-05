package hub

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudgpu-app/cloudgpu-agent/internal/config"
	"github.com/gorilla/websocket"
)

const testSecret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// 一次握手看到的东西
type seen struct {
	path, auth string
	register   map[string]interface{}
	acked      bool
}

// fakeHub：记录每次握手的路径和 Authorization；回一条 credential（如果给了 secret），
// 等 credential_ack 后关掉连接。reject401 = 凭据路径直接 401。
type fakeHub struct {
	t         *testing.T
	mu        sync.Mutex
	conns     []*seen
	secret    string
	reject401 bool
	hits      int32
	done      chan struct{}
}

func newFakeHub(t *testing.T) (*fakeHub, *httptest.Server) {
	h := &fakeHub{t: t, done: make(chan struct{}, 8)}
	srv := httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(srv.Close)
	return h, srv
}

func (h *fakeHub) serve(w http.ResponseWriter, r *http.Request) {
	atomic.AddInt32(&h.hits, 1)
	s := &seen{path: r.URL.Path, auth: r.Header.Get("Authorization")}
	h.mu.Lock()
	h.conns = append(h.conns, s)
	h.mu.Unlock()
	if h.reject401 && strings.Contains(r.URL.Path, "/a/") {
		w.Header().Set("WWW-Authenticate", "Bearer")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	up := websocket.Upgrader{}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() {
		conn.Close()
		h.done <- struct{}{}
	}()
	var reg map[string]interface{}
	if err := conn.ReadJSON(&reg); err != nil {
		return
	}
	h.mu.Lock()
	s.register = reg
	h.mu.Unlock()
	if h.secret == "" {
		return
	}
	_ = conn.WriteJSON(map[string]interface{}{"type": "credential", "agentId": reg["agent_id"], "secret": h.secret})
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		var m map[string]interface{}
		if err := conn.ReadJSON(&m); err != nil {
			return
		}
		if m["type"] == "credential_ack" {
			h.mu.Lock()
			s.acked = true
			h.mu.Unlock()
			return
		}
	}
}

func (h *fakeHub) last() seen {
	h.mu.Lock()
	defer h.mu.Unlock()
	return *h.conns[len(h.conns)-1]
}

func writeCfg(t *testing.T, srvURL, body string) (string, *config.Config) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	hub := "ws://" + strings.TrimPrefix(srvURL, "http://") + "/api/p2p/ws"
	full := "# 安装脚本写的注释\nhub_url: " + hub + "\nruntime: mock\nheartbeat_seconds: 60\n" + body
	if err := os.WriteFile(p, []byte(full), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	return p, c
}

func serveOnce(t *testing.T, c *Client) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return c.connectAndServe(ctx)
}

// 令牌登记 → 收到凭据 → 原子写回（0600，删令牌，留其它键和注释）→ ack → 下次走 /a/<id> + Bearer。
func TestCredentialEnrollThenReconnect(t *testing.T) {
	h, srv := newFakeHub(t)
	h.secret = testSecret
	p, cfg := writeCfg(t, srv.URL, "supplier_token: tok_abc\nname: rig-1\nagent_id: dev-1\n")
	c := New(cfg, &fakeHandler{})
	c.ConfigPath = p

	_ = serveOnce(t, c)
	first := h.last()
	if first.path != "/api/p2p/ws/tok_abc" || first.auth != "" {
		t.Fatalf("token dial: path=%q auth=%q", first.path, first.auth)
	}
	caps, _ := first.register["capabilities"].([]interface{})
	if len(caps) != 1 || caps[0] != CapCredential {
		t.Fatalf("capabilities = %v", first.register["capabilities"])
	}
	if first.register["name"] != "rig-1" {
		t.Fatalf("enroll register should carry name, got %v", first.register["name"])
	}
	if !first.acked {
		t.Fatal("credential_ack not sent")
	}

	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("config perm = %o", st.Mode().Perm())
	}
	raw, _ := os.ReadFile(p)
	txt := string(raw)
	for _, want := range []string{"agent_secret: \"" + testSecret + "\"", "agent_id: \"dev-1\"", "runtime: mock", "name: rig-1", "# 安装脚本写的注释"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("config lost %q:\n%s", want, txt)
		}
	}
	if strings.Contains(txt, "supplier_token") || strings.Contains(txt, "tok_abc") {
		t.Fatalf("supplier_token must be dropped:\n%s", txt)
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(p), ".config.yaml.tmp-*"))
	if len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	reloaded, err := config.Load(p)
	if err != nil || reloaded.AgentSecret != testSecret || reloaded.SupplierToken != "" {
		t.Fatalf("reload: %v %+v", err, reloaded)
	}

	// 第二次：凭据连接，不带令牌、不带 name
	h.secret = ""
	_ = serveOnce(t, c)
	second := h.last()
	if second.path != "/api/p2p/ws/a/dev-1" {
		t.Fatalf("credential dial path = %q", second.path)
	}
	if second.auth != "Bearer "+testSecret {
		t.Fatal("credential dial must send Authorization: Bearer <secret>")
	}
	if _, ok := second.register["name"]; ok {
		t.Fatal("name is only sent while enrolling")
	}
	if second.register["capabilities"] == nil {
		t.Fatal("capabilities always declared")
	}
}

// 注册码登记：路径最后一段是注册码，收到凭据后 enroll_key 也被删掉。
func TestCredentialEnrollKey(t *testing.T) {
	h, srv := newFakeHub(t)
	h.secret = testSecret
	key := "cgek_" + strings.Repeat("ab", 24)
	p, cfg := writeCfg(t, srv.URL, "enroll_key: "+key+"\nagent_id: dev-9\n")
	c := New(cfg, &fakeHandler{})
	c.ConfigPath = p
	_ = serveOnce(t, c)
	if got := h.last().path; got != "/api/p2p/ws/"+key {
		t.Fatalf("enroll dial path = %q", got)
	}
	raw, _ := os.ReadFile(p)
	if strings.Contains(string(raw), "enroll_key") || strings.Contains(string(raw), key) {
		t.Fatalf("enroll_key must be dropped:\n%s", raw)
	}
	if !h.last().acked {
		t.Fatal("no ack")
	}
}

// 有令牌又有注册码：令牌优先；有凭据：只用凭据，绝不退回令牌。
func TestDialPriority(t *testing.T) {
	cfg := config.Defaults()
	cfg.HubURL = "wss://hub.example/api/p2p/ws"
	cfg.SupplierToken = "tok"
	cfg.EnrollKey = "cgek_x"
	c := New(&cfg, &fakeHandler{})
	c.agentID = "dev-1"
	target, hdr, red, cred, err := c.dialTarget()
	if err != nil || cred || target != "wss://hub.example/api/p2p/ws/tok" || hdr.Get("Authorization") != "" {
		t.Fatalf("token first: %q %v %v", target, cred, err)
	}
	if strings.Contains(red, "tok") {
		t.Fatalf("redacted url leaks token: %q", red)
	}
	cfg.AgentSecret = testSecret
	target, hdr, red, cred, _ = c.dialTarget()
	if !cred || target != "wss://hub.example/api/p2p/ws/a/dev-1" || hdr.Get("Authorization") != "Bearer "+testSecret {
		t.Fatalf("credential: %q %v", target, cred)
	}
	if strings.Contains(red, testSecret) {
		t.Fatal("redacted url leaks secret")
	}
}

// 凭据被拒（401）：返回 ErrCredentialRejected，Run 等 10 分钟，不狂连、不退回令牌。
func TestCredential401Backoff(t *testing.T) {
	h, srv := newFakeHub(t)
	h.reject401 = true
	_, cfg := writeCfg(t, srv.URL, "agent_id: dev-1\nagent_secret: \""+testSecret+"\"\n")
	c := New(cfg, &fakeHandler{})
	if err := serveOnce(t, c); !errors.Is(err, ErrCredentialRejected) {
		t.Fatalf("want ErrCredentialRejected, got %v", err)
	}
	wait, next, msg := nextBackoff(ErrCredentialRejected, 5*time.Second)
	if wait != 10*time.Minute || next != 5*time.Second || msg != CredentialRejectedLog {
		t.Fatalf("401 backoff: %v %v %q", wait, next, msg)
	}

	atomic.StoreInt32(&h.hits, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	_ = c.Run(ctx)
	if n := atomic.LoadInt32(&h.hits); n != 1 {
		t.Fatalf("after 401 Run must wait, got %d dials in 400ms", n)
	}
	for _, s := range h.conns {
		if !strings.Contains(s.path, "/a/") {
			t.Fatalf("must never fall back to token path: %q", s.path)
		}
	}
}

// 令牌路径的 401 不是「凭据被拒」，照旧指数退避。
func TestTokenPath401IsNotCredentialRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	_, cfg := writeCfg(t, srv.URL, "supplier_token: tok\n")
	err := serveOnce(t, New(cfg, &fakeHandler{}))
	if err == nil || errors.Is(err, ErrCredentialRejected) {
		t.Fatalf("got %v", err)
	}
	wait, next, msg := nextBackoff(err, 5*time.Second)
	if wait != 5*time.Second || next != 10*time.Second || msg != "" {
		t.Fatalf("normal backoff: %v %v %q", wait, next, msg)
	}
}

// close 1008 的原因：要商家处理的 → 10 分钟；其它（invalid-token、supplier-*、retry-later）→ 照旧。
func TestCloseReasonBackoff(t *testing.T) {
	for _, r := range []string{"device-removed", "upgrade-agent", "enroll-expired", "enroll-revoked", "enroll-exhausted", "enroll-kind", "agent-conflict", "agent-mismatch", "invalid-credential"} {
		err := &websocket.CloseError{Code: websocket.ClosePolicyViolation, Text: r}
		if w, _, m := nextBackoff(errors.Join(errors.New("read"), err), 5*time.Second); w != 10*time.Minute || m == "" {
			t.Fatalf("%s: wait %v", r, w)
		}
	}
	for _, r := range []string{"invalid-token", "supplier-disabled", "retry-later"} {
		err := &websocket.CloseError{Code: websocket.ClosePolicyViolation, Text: r}
		if w, _, m := nextBackoff(err, 5*time.Second); w != 5*time.Second || m != "" {
			t.Fatalf("%s: wait %v", r, w)
		}
	}
}

// 凭据不是给自己的 / 格式不对 / 写不进配置：不改内存、不动配置文件，继续用令牌。
func TestCredentialRejectedLocally(t *testing.T) {
	_, cfg := writeCfg(t, "http://127.0.0.1:1", "supplier_token: tok\nagent_id: dev-1\n")
	p := filepath.Join(t.TempDir(), "config.yaml")
	before := "supplier_token: tok\nagent_id: dev-1\n"
	if err := os.WriteFile(p, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(cfg, &fakeHandler{})
	c.ConfigPath = p
	cases := []map[string]interface{}{
		{"agentId": "dev-2", "secret": testSecret},
		{"agentId": "dev-1", "secret": strings.ToUpper(testSecret)},
		{"agentId": "dev-1", "secret": testSecret[:63]},
		{"agentId": "dev-1"},
	}
	for _, m := range cases {
		c.handleCredential(m)
		raw, _ := os.ReadFile(p)
		if string(raw) != before || c.cfg.AgentSecret != "" || c.cfg.SupplierToken != "tok" {
			t.Fatalf("%v must be ignored", m)
		}
	}
	// 配置目录不存在：写失败，不改内存
	c.ConfigPath = filepath.Join(t.TempDir(), "missing", "config.yaml")
	c.handleCredential(map[string]interface{}{"agentId": "dev-1", "secret": testSecret})
	if c.cfg.AgentSecret != "" || c.cfg.SupplierToken != "tok" {
		t.Fatal("save failure must keep the token")
	}
	// 没有 ConfigPath：同样不切换
	c.ConfigPath = ""
	c.handleCredential(map[string]interface{}{"agentId": "dev-1", "secret": testSecret})
	if c.cfg.AgentSecret != "" {
		t.Fatal("no config path must keep the token")
	}
}
