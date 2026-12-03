package runtime

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudgpu-app/cloudgpu-agent/internal/macinfo"
)

// macHandler 整机出租一台 Mac：一次只有一个租约。
//
// 开租：建一个专属的租户账号（名字固定 cg 前缀），确保 SSH 和屏幕共享开着，
// 起 WebSocket 桥（/vnc 给网页远程桌面，/ssh 给 SSH over WebSocket），用 frpc 挂到公网；
// hub 下发了 SSH 隧道时，再把 22 端口挂成 tcp://<主机>:<端口>。
// 退租：断开连接、关隧道、杀掉租户进程、删除租户账号和家目录、清理它在公共目录留下的文件，
// 并核实账号确实没了。
//
// 安全底线：只删自己建的、记在状态文件里的、名字符合 cg 前缀规则的账号。
// 任何别的名字（包括商家自己的账号、NoMac 的 agent 账号）一律拒绝，后端出 bug 也删不到它们。
type macHandler struct {
	mu        sync.Mutex
	allowVirt bool
	stateDir  string
	claim     *macClaim
	exec      func(name string, args ...string) (string, error)
	listening func(addr string) bool
}

type macClaim struct {
	ClaimID string `json:"claim_id"`
	User    string `json:"user"`
	Created bool   `json:"created"` // 账号是不是我们这次建的；只有 true 才会删

	stopBridge func()
	tunnels    []*exec.Cmd
	cfgPaths   []string
	sshURL     string
}

// 租户账号名：cg + 3~20 位小写字母数字。sysadminctl 和 dscl 都认这种名字。
var tenantName = regexp.MustCompile(`^cg[a-z0-9]{3,20}$`)

func newMacHandler(allowVirtual bool, stateDir string) *macHandler {
	return &macHandler{
		allowVirt: allowVirtual,
		stateDir:  stateDir,
		exec: func(name string, args ...string) (string, error) {
			out, err := exec.Command(name, args...).CombinedOutput()
			return strings.TrimSpace(string(out)), err
		},
		listening: func(addr string) bool {
			c, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				return false
			}
			_ = c.Close()
			return true
		},
	}
}

func (m *macHandler) statePath() string { return filepath.Join(m.stateDir, "mac-claim.json") }

func (m *macHandler) Reserve(_ int) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.claim != nil {
		return "", fmt.Errorf("machine already rented (claim %s)", m.claim.ClaimID)
	}
	if !m.allowVirt && macinfo.Scan().Virtual {
		// 个人商家必须整机出租。虚拟机只在明确打开 allow_virtual（API 平台、内部测试）时可用。
		return "", fmt.Errorf("virtual machines cannot be rented as a whole Mac")
	}
	id := fmt.Sprintf("mac-claim-%d", time.Now().UnixNano())
	m.claim = &macClaim{ClaimID: id}
	log.Printf("[runtime/macos] reserve claim=%s", id)
	return id, nil
}

// Run 开租。spec.Env 里要有 MAC_USER、MAC_PASSWORD、BRIDGE_TOKEN；MAC_ADMIN=1 时给管理员权限。
func (m *macHandler) Run(spec RunSpec) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.claim == nil || m.claim.ClaimID != spec.ClaimID {
		return "", fmt.Errorf("unknown claim %s", spec.ClaimID)
	}
	user, pass, token := spec.Env["MAC_USER"], spec.Env["MAC_PASSWORD"], spec.Env["BRIDGE_TOKEN"]
	if !tenantName.MatchString(user) {
		return "", fmt.Errorf("refusing tenant name %q", user)
	}
	if len(pass) < 12 || len(token) < 24 {
		return "", fmt.Errorf("tenant password or bridge token too short")
	}
	if spec.Tunnel == nil {
		return "", fmt.Errorf("no tunnel for remote desktop")
	}
	if _, err := m.exec("/usr/bin/id", user); err == nil {
		// 同名账号已存在：不是我们这次建的，不能接管也不能删。
		return "", fmt.Errorf("account %s already exists", user)
	}

	args := []string{"-addUser", user, "-fullName", "Cloud Mac", "-password", pass}
	if spec.Env["MAC_ADMIN"] == "1" {
		args = append(args, "-admin")
	}
	if out, err := m.exec("/usr/sbin/sysadminctl", args...); err != nil {
		return "", fmt.Errorf("create account: %v %s", err, redact(out, pass))
	}
	if _, err := m.exec("/usr/bin/id", user); err != nil {
		return "", fmt.Errorf("account %s not visible after create", user)
	}
	m.claim.User, m.claim.Created = user, true
	if err := m.saveState(); err != nil {
		log.Printf("[runtime/macos] WARN state not saved: %v", err)
	}

	if err := m.ensureServices(); err != nil {
		m.releaseLocked()
		return "", err
	}

	b := newWSBridge(token, map[string]string{"/vnc": "127.0.0.1:5900", "/ssh": "127.0.0.1:22"})
	port, stop, err := startBridge(b)
	if err != nil {
		m.releaseLocked()
		return "", fmt.Errorf("start bridge: %w", err)
	}
	m.claim.stopBridge = stop

	cmd, cfg, url, err := openTunnel(spec.Tunnel, port)
	m.track(cmd, cfg)
	if err != nil {
		m.releaseLocked()
		return "", err
	}
	if spec.SSHTunnel != nil {
		scmd, scfg, surl, serr := openTunnel(spec.SSHTunnel, 22)
		m.track(scmd, scfg)
		if serr != nil {
			m.releaseLocked()
			return "", fmt.Errorf("ssh tunnel: %w", serr)
		}
		m.claim.sshURL = surl
	}
	log.Printf("[runtime/macos] lease up claim=%s user=%s desktop=%s ssh=%s", spec.ClaimID, user, url, m.claim.sshURL)
	return url, nil
}

// SSHURL 给 hub 的 run_ack 带上 SSH 地址（没有 SSH 隧道时为空）。
func (m *macHandler) SSHURL(claimID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.claim == nil || m.claim.ClaimID != claimID {
		return ""
	}
	return m.claim.sshURL
}

func (m *macHandler) track(cmd *exec.Cmd, cfg string) {
	if cmd != nil {
		m.claim.tunnels = append(m.claim.tunnels, cmd)
	}
	if cfg != "" {
		m.claim.cfgPaths = append(m.claim.cfgPaths, cfg)
	}
}

// ensureServices 打开远程登录（SSH）和屏幕共享。两者都是系统自带的 launchd 服务，root 下直接启用；
// 已经开着的不受影响。最后核实端口真的在听，否则不交付。
func (m *macHandler) ensureServices() error {
	_, _ = m.exec("/bin/launchctl", "enable", "system/com.openssh.sshd")
	_, _ = m.exec("/bin/launchctl", "bootstrap", "system", "/System/Library/LaunchDaemons/ssh.plist")
	_, _ = m.exec("/bin/launchctl", "enable", "system/com.apple.screensharing")
	_, _ = m.exec("/bin/launchctl", "bootstrap", "system", "/System/Library/LaunchDaemons/com.apple.screensharing.plist")
	deadline := time.Now().Add(20 * time.Second)
	for {
		ssh, vnc := m.listening("127.0.0.1:22"), m.listening("127.0.0.1:5900")
		if ssh && vnc {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("remote access not ready (ssh=%v screen sharing=%v)", ssh, vnc)
		}
		time.Sleep(time.Second)
	}
}

func (m *macHandler) Release(claimID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.claim == nil || m.claim.ClaimID != claimID {
		return nil
	}
	return m.releaseLocked()
}

// releaseLocked 退租清理。任何一步失败都继续做后面的，最后核实账号已删除；没删掉就报错，
// hub 不会把这台机器重新上架。
func (m *macHandler) releaseLocked() error {
	c := m.claim
	if c == nil {
		return nil
	}
	if c.stopBridge != nil {
		c.stopBridge()
	}
	for _, t := range c.tunnels {
		if t.Process != nil {
			_ = t.Process.Kill()
			_, _ = t.Process.Wait()
		}
	}
	for _, p := range c.cfgPaths {
		_ = os.Remove(p)
		_ = os.Remove(strings.TrimSuffix(p, ".toml") + ".log")
	}
	var err error
	if c.Created && c.User != "" {
		err = m.deleteTenant(c.User)
	}
	if err != nil {
		log.Printf("[runtime/macos] release claim=%s FAILED: %v", c.ClaimID, err)
		return err // 状态文件留着，下次启动 CleanupOrphans 再试
	}
	m.claim = nil
	_ = os.Remove(m.statePath())
	log.Printf("[runtime/macos] released claim=%s", c.ClaimID)
	return nil
}

// deleteTenant 删租户：先杀进程，再删账号（连家目录），再清它在公共目录留下的文件，最后核实。
func (m *macHandler) deleteTenant(user string) error {
	if !tenantName.MatchString(user) {
		return fmt.Errorf("refusing to delete %q", user)
	}
	// 先记下 uid：账号删掉以后按名字就找不到它留下的文件了（真机测试踩过）。
	uid, _ := m.exec("/usr/bin/id", "-u", user)
	_, _ = m.exec("/usr/bin/pkill", "-KILL", "-u", user)
	time.Sleep(time.Second)
	if out, err := m.exec("/usr/sbin/sysadminctl", "-deleteUser", user); err != nil {
		log.Printf("[runtime/macos] sysadminctl -deleteUser %s: %v %s", user, err, out)
	}
	if n, err := strconv.Atoi(strings.TrimSpace(uid)); err == nil && n >= 501 {
		// 只清普通用户 uid（>=501）的文件，系统账号的 uid 永远碰不到。
		for _, dir := range []string{"/private/tmp", "/private/var/tmp", "/Users/Shared"} {
			_, _ = m.exec("/usr/bin/find", dir, "-xdev", "-uid", strconv.Itoa(n), "-delete")
		}
	}
	if _, err := m.exec("/usr/bin/id", user); err == nil {
		return fmt.Errorf("account %s still exists after delete", user)
	}
	if _, err := os.Stat(filepath.Join("/Users", user)); err == nil {
		return fmt.Errorf("home of %s still exists after delete", user)
	}
	return nil
}

func (m *macHandler) saveState() error {
	if err := os.MkdirAll(m.stateDir, 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(m.claim)
	return os.WriteFile(m.statePath(), b, 0o600)
}

// CleanupOrphans：agent 重启前若有没收尾的租约（hub 已按掉线关单），把那个租户删掉。
// 只认状态文件里记着、我们自己建的账号。
func (m *macHandler) CleanupOrphans() {
	b, err := os.ReadFile(m.statePath())
	if err != nil {
		return
	}
	var c macClaim
	if json.Unmarshal(b, &c) != nil {
		return
	}
	if c.Created && c.User != "" {
		if err := m.deleteTenant(c.User); err != nil {
			log.Printf("[runtime/macos] orphan cleanup of %s failed: %v", c.User, err)
			return
		}
		log.Printf("[runtime/macos] removed orphan tenant %s from claim %s", c.User, c.ClaimID)
	}
	_ = os.Remove(m.statePath())
}

func (m *macHandler) Prefetch(_ []string, frpcURLs []string, frpcSHA256 string) {
	if len(frpcURLs) == 0 {
		return
	}
	go func() {
		if _, err := ensureFrpc(frpcURLs, frpcSHA256); err != nil {
			log.Printf("[runtime/macos] prefetch frpc: %v", err)
		}
	}()
}

func redact(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "***")
}
