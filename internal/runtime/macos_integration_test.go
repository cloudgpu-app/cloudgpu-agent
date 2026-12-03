package runtime

import (
	"os"
	goruntime "runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// 真机集成测试：只在 macOS 上、并且显式设置 CGPU_MAC_IT=1 时跑（要 root）。
// 走一遍真实的「建租户 → 开 SSH/屏幕共享 → 桥接 → 删租户」，不起隧道。
// 只能在一次性的测试机/虚拟机上跑，绝不在自己的工作电脑上跑。
func TestMacRealLeaseCycle(t *testing.T) {
	if goruntime.GOOS != "darwin" || os.Getenv("CGPU_MAC_IT") != "1" {
		t.Skip("set CGPU_MAC_IT=1 on a disposable Mac to run")
	}
	h := newMacHandler(true, t.TempDir())
	claim, err := h.Reserve(0)
	if err != nil {
		t.Fatal(err)
	}
	user := "cgit" + strconv.FormatInt(time.Now().Unix()%1000000, 10)
	pass := "It-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-pass"

	if out, err := h.exec("/usr/sbin/sysadminctl", "-addUser", user, "-fullName", "Cloud Mac", "-password", pass); err != nil {
		t.Fatalf("addUser: %v %s", err, redact(out, pass))
	}
	h.claim.User, h.claim.Created = user, true
	t.Logf("created %s", user)

	if err := h.ensureServices(); err != nil {
		t.Fatalf("services: %v", err)
	}
	b := newWSBridge("tok-"+pass, map[string]string{"/vnc": "127.0.0.1:5900", "/ssh": "127.0.0.1:22"})
	port, stop, err := startBridge(b)
	if err != nil {
		t.Fatal(err)
	}
	h.claim.stopBridge = stop
	base := "ws://127.0.0.1:" + strconv.Itoa(port)

	banner := func(path, want string) {
		ws, _, err := websocket.DefaultDialer.Dial(base+path+"?t=tok-"+pass, nil)
		if err != nil {
			t.Fatalf("%s dial: %v", path, err)
		}
		defer ws.Close()
		_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
		_, data, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("%s read: %v", path, err)
		}
		if !strings.HasPrefix(string(data), want) {
			t.Fatalf("%s banner %q, want prefix %q", path, data, want)
		}
		t.Logf("%s banner: %q", path, strings.TrimSpace(string(data)))
	}
	banner("/vnc", "RFB ")
	banner("/ssh", "SSH-2.0-")

	// 租户在公共目录留个文件，看清理是否带走
	shared := "/Users/Shared/cgit-" + user
	if _, err := h.exec("/usr/bin/sudo", "-u", user, "/usr/bin/touch", shared); err != nil {
		t.Logf("touch as tenant failed (continuing): %v", err)
	}

	if err := h.Release(claim); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := h.exec("/usr/bin/id", user); err == nil {
		t.Fatal("tenant still exists")
	}
	if _, err := os.Stat("/Users/" + user); err == nil {
		t.Fatal("tenant home still exists")
	}
	if _, err := os.Stat(shared); err == nil {
		t.Fatal("tenant file in /Users/Shared survived")
	}
	t.Logf("released and verified %s is gone", user)
}
