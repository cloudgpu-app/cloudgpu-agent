package runtime

import (
	"bufio"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// 起一个本地 TCP 回显服务当作「VNC」，验证桥能双向转发、token 不对时拒绝。
func TestBridgeForwardsAndRequiresToken(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, _ := bufio.NewReader(c).ReadString('\n')
				_, _ = c.Write([]byte("echo:" + line))
			}(c)
		}
	}()

	b := newWSBridge("secret-token", map[string]string{"/vnc": echo.Addr().String()})
	port, stop, err := startBridge(b)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	base := "ws://127.0.0.1:" + strconv.Itoa(port)

	// token 错：403
	_, resp, err := websocket.DefaultDialer.Dial(base+"/vnc?t=wrong", nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong token should be 403, got err=%v resp=%v", err, resp)
	}
	// 没登记的路径：404
	_, resp, err = websocket.DefaultDialer.Dial(base+"/other?t=secret-token", nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path should be 404, got err=%v", err)
	}
	// 正确：双向转发
	ws, _, err := websocket.DefaultDialer.Dial(base+"/vnc?t=secret-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if err := ws.WriteMessage(websocket.BinaryMessage, []byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	_, data, err := ws.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "echo:hello") {
		t.Fatalf("got %q", data)
	}
}
