package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/cloudgpu-app/cloudgpu-agent/internal/config"
	"github.com/cloudgpu-app/cloudgpu-agent/internal/gpu"
	"github.com/cloudgpu-app/cloudgpu-agent/internal/macinfo"
	agentrt "github.com/cloudgpu-app/cloudgpu-agent/internal/runtime"
	"github.com/gorilla/websocket"
)

// Handler is what the main loop passes in to receive commands from the hub.
// Returning an error lets the client log and, optionally, send a nack.
type Handler interface {
	OnReserve(reqID string, gpuIndex int) (claimID string, err error)
	// spec 由 hub 侧 P2PAgentAdapter.createInstance 下发：镜像、启动参数、隧道。
	OnDockerRun(reqID string, spec agentrt.RunSpec) (serviceURL string, err error)
	OnRelease(claimID string) error
	OnPrefetch(images []string, frpcURLs []string, frpcSHA256 string)
}

// Client is a long-lived connection to the CloudGPU hub. It owns the socket,
// does register + heartbeat + reconnect, and dispatches inbound commands
// to the Handler.
type Client struct {
	cfg       *config.Config
	handler   Handler
	agentID   string
	hostname  string
	conn      *websocket.Conn
	writeMu   sync.Mutex
	reconnect chan struct{}

	// ConfigPath 是配置文件路径：收到设备凭据时原子写回这里。为空则不保存、不回 credential_ack
	// （hub 下次在令牌 / 注册码连接上会重新下发）。
	ConfigPath string

	// authMu 保护 cfg 里的三种凭据（拨号读、收到 credential 时写，两边在不同 goroutine）。
	authMu sync.Mutex
}

// CapCredential：register 里声明这一项，hub 才会下发设备凭据（契约 docs/supplier-fleet-api.md，后端仓库）。
const CapCredential = "agent-credential"

// ErrCredentialRejected：用设备凭据握手被 hub 拒绝（HTTP 401）—— 设备被商家移除，或凭据失效。
var ErrCredentialRejected = errors.New("device credential rejected (HTTP 401)")

// CredentialRejectedLog 是 401 时打的那一行（契约原文）。
const CredentialRejectedLog = "设备已被移除或凭据失效，请用安装命令重新登记"

// 重连退避。测试里可以改小。
var (
	initialBackoff = 5 * time.Second
	maxBackoff     = 60 * time.Second
	// 凭据被拒 / 登记被拒这类重试也不会好的情况：10 分钟一次，不狂连。
	longBackoff = 10 * time.Minute
)

// longBackoffReasons：hub 用 close 1008 关连接时带的原因里，重连多少次都不会好的那些（要商家处理）。
// invalid-token / supplier-* / retry-later 不在这里：老路径库抖动时也可能回它们，维持原来的指数退避。
var longBackoffReasons = map[string]string{
	"device-removed":     CredentialRejectedLog,
	"invalid-credential": CredentialRejectedLog,
	"agent-mismatch":     CredentialRejectedLog,
	"upgrade-agent":      "注册码需要新版 agent，请用安装命令重新安装",
	"enroll-expired":     "注册码已过期，请在商家后台换一个注册码重新安装",
	"enroll-revoked":     "注册码已撤销，请在商家后台换一个注册码重新安装",
	"enroll-exhausted":   "注册码的台数已用完，请在商家后台换一个注册码重新安装",
	"enroll-kind":        "注册码的设备类型（Mac / GPU）和这台机器不符，请换一个注册码",
	"agent-conflict":     "这台设备登记在别的供应商名下，请原商家先在后台移除它",
}

// nextBackoff：这次断开之后等多久、下一次的基准退避是多少。纯函数，方便测试。
// 凭据被拒（401）和上面那些 close 原因：固定 10 分钟，并打一行说明（不打凭据）；其它：原来的指数退避。
func nextBackoff(err error, cur time.Duration) (wait time.Duration, next time.Duration, msg string) {
	if errors.Is(err, ErrCredentialRejected) {
		return longBackoff, cur, CredentialRejectedLog
	}
	var ce *websocket.CloseError
	if errors.As(err, &ce) && ce.Code == websocket.ClosePolicyViolation {
		if m, ok := longBackoffReasons[ce.Text]; ok {
			return longBackoff, cur, m
		}
	}
	next = cur
	if next < maxBackoff {
		next *= 2
	}
	return cur, next, ""
}

// New constructs a Client. agentID is read from cfg; if empty a new one
// will be generated on first connect.
func New(cfg *config.Config, h Handler) *Client {
	host, _ := os.Hostname()
	return &Client{
		cfg:      cfg,
		handler:  h,
		agentID:  cfg.AgentID,
		hostname: host,
	}
}

// Run blocks until ctx is cancelled. Handles reconnect with exponential
// backoff on disconnects.
func (c *Client) Run(ctx context.Context) error {
	backoff := initialBackoff
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		if err := c.connectAndServe(ctx); err != nil {
			wait, next, msg := nextBackoff(err, backoff)
			if msg != "" {
				log.Printf("[hub] %s（%v）— %s 后再试", msg, err, wait)
			} else {
				log.Printf("[hub] disconnected: %v — reconnecting in %s", err, wait)
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
			backoff = next
			continue
		}
		backoff = initialBackoff
	}
}

// dialTarget：这次连哪里、带什么请求头。有设备凭据只用凭据（/a/<agent_id> + Bearer），
// 绝不退回令牌；否则供应商令牌优先，其次注册码（都放在路径最后一段，和以前一样）。
// redacted 是打日志用的地址（不含任何凭据）。
func (c *Client) dialTarget() (target string, header http.Header, redacted string, credential bool, err error) {
	u, err := url.Parse(c.cfg.HubURL)
	if err != nil {
		return "", nil, "", false, fmt.Errorf("parse hub_url: %w", err)
	}
	c.authMu.Lock()
	secret, token, enroll := c.cfg.AgentSecret, c.cfg.SupplierToken, c.cfg.EnrollKey
	c.authMu.Unlock()
	header = http.Header{}
	base := u.Path
	switch {
	case secret != "":
		u.Path = base + "/a/" + c.agentID
		header.Set("Authorization", "Bearer "+secret)
		return u.String(), header, u.Scheme + "://" + u.Host + u.Path + " (device credential)", true, nil
	case token != "":
		u.Path = base + "/" + token
		return u.String(), header, u.Scheme + "://" + u.Host + base + "/<redacted>", false, nil
	default:
		u.Path = base + "/" + enroll
		return u.String(), header, u.Scheme + "://" + u.Host + base + "/<enroll-key redacted>", false, nil
	}
}

// connectAndServe opens the websocket, sends register, and runs the read +
// heartbeat loops until the socket closes or ctx is cancelled.
func (c *Client) connectAndServe(ctx context.Context) error {
	if c.agentID == "" {
		c.agentID = fmt.Sprintf("agent-%s-%d", c.hostname, time.Now().UnixNano())
	}
	target, header, redacted, credential, err := c.dialTarget()
	if err != nil {
		return err
	}
	log.Printf("[hub] dialing %s", redacted)

	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}
	conn, resp, err := dialer.DialContext(ctx, target, header)
	if err != nil {
		if credential && resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return ErrCredentialRejected
		}
		if resp != nil {
			return fmt.Errorf("dial: %w (HTTP %d)", err, resp.StatusCode)
		}
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()
	c.conn = conn

	// Send register immediately.
	if err := c.sendRegister(); err != nil {
		return fmt.Errorf("register: %w", err)
	}
	log.Printf("[hub] connected and registered (agent_id=%s)", c.agentID)

	// Launch heartbeat + read loops. Whichever ends first kills the other.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 2)
	go func() { errc <- c.heartbeatLoop(ctx) }()
	go func() { errc <- c.readLoop(ctx) }()
	return <-errc
}

func (c *Client) sendRegister() error {
	if c.agentID == "" {
		c.agentID = fmt.Sprintf("agent-%s-%d", c.hostname, time.Now().UnixNano())
	}
	var gpus []gpu.Device
	if c.cfg.Runtime == "mock" {
		gpus = gpu.MockScan()
	} else if c.cfg.Runtime == "macos" {
		// Mac 没有 NVIDIA 卡，不跑 nvidia-smi；整机信息放在 mac 字段里。
	} else {
		scanned, err := gpu.Scan()
		if err != nil {
			log.Printf("[hub] gpu scan failed (continuing with empty list): %v", err)
		}
		gpus = scanned
	}
	if gpus == nil {
		// nil 序列化成 null，hub 那边就不写这一栏，后台看到的是「没报过」而不是「0 张」。
		gpus = []gpu.Device{}
	}
	payload := map[string]interface{}{
		"type":      "register",
		"agent_id":  c.agentID,
		"hostname":  c.hostname,
		"os":        runtime.GOOS + "-" + runtime.GOARCH,
		"cpu_cores": runtime.NumCPU(),
		"memory_gb": gpu.MemoryGB(),
		"version":   AgentVersion,
		"gpus":      gpus,
	}
	if c.cfg.Runtime == "macos" {
		info := macinfo.Scan()
		payload["mac"] = info
		payload["memory_gb"] = info.MemoryGB
	}
	c.addEnrollFields(payload)
	return c.sendJSON(payload)
}

// addEnrollFields：声明能接设备凭据；还在用令牌 / 注册码登记时，带上 --name 给的初始设备名。
func (c *Client) addEnrollFields(payload map[string]interface{}) {
	payload["capabilities"] = []string{CapCredential}
	c.authMu.Lock()
	enrolling := c.cfg.AgentSecret == ""
	name := c.cfg.Name
	c.authMu.Unlock()
	if enrolling && name != "" {
		payload["name"] = name
	}
}

// handleCredential：hub 下发的设备凭据。核对 agentId 和格式 → 原子写回配置（删掉令牌 / 注册码）→
// 改内存里的凭据 → 回 credential_ack。写不进去就不回 ack、继续用原来的令牌 / 注册码（hub 下次会重新下发）。
func (c *Client) handleCredential(generic map[string]interface{}) {
	agentID, _ := generic["agentId"].(string)
	secret, _ := generic["secret"].(string)
	if agentID == "" || agentID != c.agentID {
		log.Printf("[hub] credential for another agent_id ignored")
		return
	}
	if !validSecret(secret) {
		log.Printf("[hub] credential with unexpected format ignored")
		return
	}
	if c.ConfigPath == "" {
		log.Printf("[hub] got a device credential but no config path to save it; keeping the current token")
		return
	}
	if err := config.SaveCredential(c.ConfigPath, agentID, secret); err != nil {
		log.Printf("[hub] could not save the device credential to %s: %v — keeping the current token / enroll key", c.ConfigPath, err)
		return
	}
	c.authMu.Lock()
	c.cfg.AgentSecret = secret
	c.cfg.SupplierToken = ""
	c.cfg.EnrollKey = ""
	c.cfg.AgentID = agentID
	c.authMu.Unlock()
	log.Printf("[hub] 已保存这台设备的凭据（%s），供应商令牌 / 注册码已从配置中删除；之后用设备凭据连接", c.ConfigPath)
	if err := c.sendJSON(map[string]interface{}{"type": "credential_ack"}); err != nil {
		log.Printf("[hub] credential_ack not sent: %v", err)
	}
}

func validSecret(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

func (c *Client) heartbeatLoop(ctx context.Context) error {
	t := time.NewTicker(time.Duration(c.cfg.HeartbeatSeconds) * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if err := c.sendJSON(c.heartbeatPayload()); err != nil {
				return fmt.Errorf("heartbeat send: %w", err)
			}
		}
	}
}

// heartbeatPayload 组一条心跳。GPU / mock 模式和以前逐字节一致；
// macos 模式多一个 mac 字段（当前租约、租户、退租失败代码、孤儿、租户进程、预装工具包），hub 据此隔离、查滥用、上架展示。
func (c *Client) heartbeatPayload() map[string]interface{} {
	var gpus []gpu.Device
	if c.cfg.Runtime == "mock" {
		gpus = gpu.MockScan()
	} else if c.cfg.Runtime != "macos" {
		gpus, _ = gpu.Scan()
	}
	if gpus == nil {
		gpus = []gpu.Device{}
	}
	payload := map[string]interface{}{
		"type":     "heartbeat",
		"agent_id": c.agentID,
		"gpus":     gpus,
	}
	if c.cfg.Runtime == "macos" {
		if r, ok := c.handler.(agentrt.MacStatusReporter); ok {
			payload["mac"] = r.MacStatus()
		}
	}
	return payload
}

func (c *Client) readLoop(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		_, msg, err := c.conn.ReadMessage()
		if err != nil {
			if errors.Is(err, websocket.ErrCloseSent) {
				return err
			}
			return fmt.Errorf("read: %w", err)
		}
		// 每条命令单独跑：docker_run 第一次拉镜像要好几分钟，原来同步处理时，
		// 这期间 release / ping 全堵在后面。发送端有 writeMu，并发写是安全的。
		go c.dispatch(msg)
	}
}

// dispatch parses an inbound message and routes it to the handler. The
// handler's return value is packaged into an ack message and sent back on
// the same socket.
func (c *Client) dispatch(raw []byte) {
	var generic map[string]interface{}
	if err := json.Unmarshal(raw, &generic); err != nil {
		log.Printf("[hub] bad message: %v", err)
		return
	}
	t, _ := generic["type"].(string)
	reqID, _ := generic["req_id"].(string)
	switch t {
	case "reserve":
		idx, _ := generic["gpu_index"].(float64)
		claimID, err := c.handler.OnReserve(reqID, int(idx))
		ack := map[string]interface{}{
			"type":     "reserve_ack",
			"req_id":   reqID,
			"agent_id": c.agentID,
			"ok":       err == nil,
		}
		if err != nil {
			ack["reason"] = err.Error()
		} else {
			ack["claim_id"] = claimID
		}
		_ = c.sendJSON(ack)

	case "docker_run":
		spec := agentrt.RunSpec{KeepAliveMinutes: 60}
		spec.ClaimID, _ = generic["claim_id"].(string)
		spec.Image, _ = generic["image"].(string)
		spec.Entrypoint, _ = generic["entrypoint"].(string)
		spec.User, _ = generic["user"].(string)
		// hub 会带 command(string) + args([]string)，以前直接被丢掉了，
		// 结果模板自定义的启动命令在 P2P 卡上根本没生效。
		spec.Command, _ = generic["command"].(string)
		spec.Args = toStringList(generic["args"])
		spec.Ports = toIntList(generic["ports"])
		spec.Env = toStringMap(generic["env"])
		if v, ok := generic["keep_alive_minutes"].(float64); ok {
			spec.KeepAliveMinutes = int(v)
		}
		if raw, ok := generic["tunnel"]; ok && raw != nil {
			b, _ := json.Marshal(raw)
			var t agentrt.Tunnel
			if err := json.Unmarshal(b, &t); err == nil {
				spec.Tunnel = &t
			}
		}
		if raw, ok := generic["ssh_tunnel"]; ok && raw != nil {
			b, _ := json.Marshal(raw)
			var t agentrt.Tunnel
			if err := json.Unmarshal(b, &t); err == nil {
				spec.SSHTunnel = &t
			}
		}
		url, err := c.handler.OnDockerRun(reqID, spec)
		ack := map[string]interface{}{
			"type":     "run_ack",
			"req_id":   reqID,
			"agent_id": c.agentID,
		}
		if err != nil {
			ack["status"] = "failed"
			ack["reason"] = err.Error()
		} else {
			ack["status"] = "running"
			ack["service_url"] = url
			if s, ok := c.handler.(interface{ SSHURL(string) string }); ok {
				if ssh := s.SSHURL(spec.ClaimID); ssh != "" {
					ack["ssh_url"] = ssh
				}
			}
		}
		_ = c.sendJSON(ack)

	case "release":
		claimID, _ := generic["claim_id"].(string)
		err := c.handler.OnRelease(claimID)
		// req_id 必须回传：hub 靠它把应答和请求对上（pendingReplies）。
		// 不回传的话每一次释放都会干等到 30 秒超时，而 hub 那边照样
		// 报「销毁成功」—— 供给方的卡槽还占着，我们以为它空了。
		// reserve_ack / run_ack 一直是回传的，只有这一条漏了。
		ack := map[string]interface{}{
			"type":     "release_ack",
			"req_id":   reqID,
			"claim_id": claimID,
			"agent_id": c.agentID,
			"ok":       err == nil,
		}
		if err != nil {
			// 只回固定代码：错误原文里有账号名和命令输出，不出本机。
			ack["reason"] = agentrt.ReleaseCode(err)
		}
		_ = c.sendJSON(ack)

	case "prefetch":
		sha, _ := generic["frpc_sha256"].(string)
		c.handler.OnPrefetch(toStringList(generic["images"]), toStringList(generic["frpc_urls"]), sha)

	case "credential":
		c.handleCredential(generic)

	case "ping":
		_ = c.sendJSON(map[string]interface{}{"type": "pong", "agent_id": c.agentID})

	default:
		log.Printf("[hub] ignoring unknown message type %q", t)
	}
}

// sendJSON serialises v and writes it to the socket. Synchronised because
// gorilla/websocket forbids concurrent writers on the same connection.
func (c *Client) sendJSON(v interface{}) error {
	if c.conn == nil {
		return errors.New("not connected")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.conn.WriteJSON(v)
}

// AgentID returns the id we registered with (generated on first connect).
func (c *Client) AgentID() string { return c.agentID }

func toIntList(v interface{}) []int {
	if v == nil {
		return nil
	}
	list, ok := v.([]interface{})
	if !ok {
		return nil
	}
	out := make([]int, 0, len(list))
	for _, x := range list {
		if f, ok := x.(float64); ok {
			out = append(out, int(f))
		}
	}
	return out
}

// toStringList 把 JSON 数组转成 []string，非字符串元素跳过。
func toStringList(v interface{}) []string {
	if v == nil {
		return nil
	}
	list, ok := v.([]interface{})
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func toStringMap(v interface{}) map[string]string {
	if v == nil {
		return nil
	}
	m, ok := v.(map[string]interface{})
	if !ok {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		if s, ok := val.(string); ok {
			out[k] = s
		}
	}
	return out
}

// AgentVersion is injected at build time via -ldflags -X. The default
// placeholder value is used in development builds.
var AgentVersion = "0.3.0"
