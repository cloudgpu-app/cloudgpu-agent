package runtime

import (
	"crypto/subtle"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// wsBridge 把 WebSocket 转成本机 TCP：/vnc → 127.0.0.1:5900（浏览器里的 noVNC），
// /ssh → 127.0.0.1:22（客户用 websocket 代理命令连 SSH，不用另开公网端口）。
//
// 隧道地址是公网可达的，所以每个连接都要带本次租约的 token（?t=），对不上直接 403，
// 免得任何人都能摸到 macOS 的登录框去撞密码。
type wsBridge struct {
	token   string
	targets map[string]string // 路径 → 本机地址
	mu      sync.Mutex
	conns   map[*websocket.Conn]struct{}
}

func newWSBridge(token string, targets map[string]string) *wsBridge {
	return &wsBridge{token: token, targets: targets, conns: map[*websocket.Conn]struct{}{}}
}

var bridgeUpgrader = websocket.Upgrader{
	ReadBufferSize:  64 << 10,
	WriteBufferSize: 64 << 10,
	// 网页在 cloudgpu.app，隧道在 *-i.cloudgpu.app，跨源是正常的；鉴权靠 token 不靠 Origin。
	CheckOrigin:  func(*http.Request) bool { return true },
	Subprotocols: []string{"binary"},
}

func (b *wsBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		_, _ = io.WriteString(w, "ok\n")
		return
	}
	target, ok := b.targets[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	got := r.URL.Query().Get("t")
	if b.token == "" || subtle.ConstantTimeCompare([]byte(got), []byte(b.token)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	upstream, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		http.Error(w, "service not ready", http.StatusBadGateway)
		return
	}
	ws, err := bridgeUpgrader.Upgrade(w, r, nil)
	if err != nil {
		_ = upstream.Close()
		return
	}
	b.track(ws, true)
	defer b.track(ws, false)
	pipeWS(ws, upstream)
}

func (b *wsBridge) track(ws *websocket.Conn, add bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if add {
		b.conns[ws] = struct{}{}
	} else {
		delete(b.conns, ws)
	}
}

// CloseAll 退租时断开所有还连着的客户端。
func (b *wsBridge) CloseAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for c := range b.conns {
		_ = c.Close()
	}
}

// pipeWS 双向拷贝，任何一边断了两边都关。
func pipeWS(ws *websocket.Conn, conn net.Conn) {
	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, 32<<10)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				if werr := ws.WriteMessage(websocket.BinaryMessage, buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		for {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if _, err := conn.Write(data); err != nil {
				return
			}
		}
	}()
	<-done
	_ = ws.Close()
	_ = conn.Close()
	<-done
}

// startBridge 在 127.0.0.1 随机端口起桥，返回端口和关闭函数。
func startBridge(b *wsBridge) (int, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, nil, err
	}
	srv := &http.Server{Handler: b, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("[runtime/macos] bridge stopped: %v", err)
		}
	}()
	stop := func() {
		b.CloseAll()
		_ = srv.Close()
	}
	return ln.Addr().(*net.TCPAddr).Port, stop, nil
}
