package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
	"github.com/cloudgpu-app/cloudgpu-agent/internal/toolkit"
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
//
// 上一个进程留下的租户没删掉（CleanupOrphans 失败）时，把那条租约装回 m.claim 并标记 orphan：
// 在它被删掉之前，Reserve 一律拒绝新租约，心跳里也一直报着它，hub 会据此隔离这台机器、重发 release。
type macHandler struct {
	mu        sync.Mutex
	allowVirt bool
	stateDir  string
	claim     *macClaim
	// orphan 为 true：上一个进程留下的租户可能还在（删除失败，或状态文件读不出来）。
	orphan bool
	// releaseErr 是最近一次退租 / 清孤儿失败的固定代码（见 ReleaseCode），成功后清空。
	releaseErr string
	exec       func(name string, args ...string) (string, error)
	listening  func(addr string) bool
	// ps 返回 `ps -Ao pcpu=,user=,comm=` 的标准输出，测试里替换。
	ps func() (string, error)

	// 心跳不能等 mu：开租、退租会占着锁几十秒，心跳卡住 hub 就会判掉线。
	// 拿不到锁时回最近一次的快照。
	statusMu   sync.Mutex
	statusGen  uint64 // 每次 cacheStatusLocked 加一
	lastStatus MacStatus

	// tenantAdmin：整机租户是不是管理员。默认 true（2026-12-05 定）；商家在配置里写
	// mac_tenant_admin: false 关掉。hub 下发 MAC_ADMIN=0 时这一单也不给。
	tenantAdmin bool

	// 预装 AI 工具包：启动时、之后每小时、每次退租后在后台全面检查一次（toolkitCheck，测试里替换），
	// 心跳只读缓存。单独一把锁，和开租 / 退租的 mu 互不等待。见 macstatus.go。
	toolkitCheck func(toolkit.CheckInput) toolkit.Result
	readRecord   func() []byte // 读磁盘上的完整性基线原文
	recordStamp  func() string // 基线和清单的 stat 指纹，变了就马上重查
	selfFiles    map[string]string
	now          func() time.Time
	tkMu         sync.Mutex
	tkRes        toolkit.Result
	tkAt         time.Time // 最近一次检查完成的时间；零值 = 还没检查过
	tkBusy       bool      // 正在检查
	tkPending    bool      // 检查期间又有人要求退租后检查：这次完了再来一次
	tkPostLease  bool      // 退租后的检查还没做完：心跳报 checking
	tkGen        uint64    // 每次要求退租后检查加一
	tkStamp      string    // 最近一次检查开始时的 recordStamp
	tkPin        []byte    // 开租时钉住的完整性基线
	tkPinned     bool
	tkTaint      *toolkit.Taint // 退租后还没核对完的「钉住的 / 退租时的」基线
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

// MacOptions 是 macos 运行时的选项。
type MacOptions struct {
	AllowVirtual bool
	// TenantAdmin：整机租户是不是管理员（配置 mac_tenant_admin，默认 true）。
	TenantAdmin bool
	// SelfFiles：agent 自己的二进制、配置、LaunchDaemon。启动时拍快照，退租后比对，被改过就报 persistence。
	SelfFiles []string
}

func newMacHandler(allowVirtual bool, stateDir string) *macHandler {
	return newMacHandlerOpts(MacOptions{AllowVirtual: allowVirtual, TenantAdmin: true}, stateDir)
}

func newMacHandlerOpts(o MacOptions, stateDir string) *macHandler {
	scanner := toolkit.New()
	var self map[string]string
	if len(o.SelfFiles) > 0 {
		self = toolkit.FileDigests(o.SelfFiles)
	}
	return &macHandler{
		allowVirt:   o.AllowVirtual,
		tenantAdmin: o.TenantAdmin,
		stateDir:    stateDir,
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
		ps: func() (string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// 只要标准输出：stderr 混进来会被当成进程行解析。
			out, err := exec.CommandContext(ctx, "/bin/ps", "-Ao", "pcpu=,user=,comm=").Output()
			return string(out), err
		},
		toolkitCheck: scanner.Check,
		readRecord:   scanner.ReadRecordBytes,
		recordStamp:  scanner.RecordStamp,
		selfFiles:    self,
		now:          time.Now,
	}
}

func (m *macHandler) statePath() string { return filepath.Join(m.stateDir, "mac-claim.json") }

func (m *macHandler) Reserve(_ int) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	defer m.cacheStatusLocked()
	// 机器空着（或挂着孤儿）时先确认没有上一个进程留下的租户：有就再删一次，删不掉就拒绝。
	// 这样即使启动时 CleanupOrphans 失败，或者根本没被调用，也不会把机器租给第二个人。
	if m.claim == nil || m.orphan {
		if err := m.cleanupOrphansLocked(); err != nil {
			return "", fmt.Errorf("previous tenant not removed yet (%s); not accepting new leases", m.releaseErr)
		}
	}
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

// Run 开租。spec.Env 里要有 MAC_USER、MAC_PASSWORD、BRIDGE_TOKEN。
// 租户默认是管理员（tenantAdmin）；商家关掉了，或 hub 下发 MAC_ADMIN=0，就建普通账号。
func (m *macHandler) Run(spec RunSpec) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	defer m.cacheStatusLocked()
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

	// 建账号之前钉住完整性基线：管理员租户能改磁盘上的那份，退租后按这份比对。
	m.toolkitPin()
	admin := m.tenantAdmin && spec.Env["MAC_ADMIN"] != "0"
	args := []string{"-addUser", user, "-fullName", "Cloud Mac", "-password", pass}
	if admin {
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
	log.Printf("[runtime/macos] lease up claim=%s user=%s admin=%v desktop=%s ssh=%s", spec.ClaimID, user, admin, url, m.claim.sshURL)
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
	defer m.cacheStatusLocked()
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
		// claim 和状态文件都留着：Reserve 继续拒绝，hub 重发 release 或下次启动 CleanupOrphans 再试。
		m.releaseErr = ReleaseCode(err)
		return err
	}
	if c.Created {
		// 租户（可能是管理员）用过这台机器：马上全面检查工具包和残留，检查完之前心跳报 checking。
		m.toolkitAfterLease(true)
	}
	m.claim = nil
	m.orphan = false
	m.releaseErr = ""
	_ = os.Remove(m.statePath())
	log.Printf("[runtime/macos] released claim=%s", c.ClaimID)
	return nil
}

// deleteTenant 删租户：先杀进程，再删账号（连家目录），再清它在公共目录留下的文件，最后核实。
func (m *macHandler) deleteTenant(user string) error {
	if !tenantName.MatchString(user) {
		return &codedError{CodeTenantNameRefused, fmt.Sprintf("refusing to delete %q", user)}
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
		return &codedError{CodeTenantStillExists, fmt.Sprintf("account %s still exists after delete", user)}
	}
	if _, err := os.Stat(filepath.Join("/Users", user)); err == nil {
		return &codedError{CodeHomeStillExists, fmt.Sprintf("home of %s still exists after delete", user)}
	}
	return nil
}

// saveState 先写临时文件再改名：写到一半断电也不会留下读不出来的状态文件
// （读不出来就只能一直拒绝新租约，等人来处理）。
func (m *macHandler) saveState() error {
	if err := os.MkdirAll(m.stateDir, 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(m.claim)
	tmp := m.statePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.statePath())
}

// CleanupOrphans：agent 重启前若有没收尾的租约（hub 已按掉线关单），把那个租户删掉。
// 只认状态文件里记着、我们自己建的账号。删不掉时把那条租约装回 m.claim，Reserve 会一直拒绝，
// 直到之后某次清理成功（hub 重发 release，或下一次 Reserve 时重试）。
func (m *macHandler) CleanupOrphans() {
	m.mu.Lock()
	defer m.mu.Unlock()
	defer m.cacheStatusLocked()
	if err := m.cleanupOrphansLocked(); err != nil {
		log.Printf("[runtime/macos] orphan cleanup failed, refusing new leases until it succeeds: %v", err)
	}
}

// cleanupOrphansLocked 清上一个进程留下的租户。调用方持有 m.mu，且 m.claim 为空或是孤儿。
// 已经装回内存的孤儿直接按内存里的记录重试，不依赖状态文件还在。
func (m *macHandler) cleanupOrphansLocked() error {
	c := m.claim
	if c == nil {
		b, err := os.ReadFile(m.statePath())
		if errors.Is(err, fs.ErrNotExist) {
			m.orphan, m.releaseErr = false, ""
			return nil
		}
		var loaded macClaim
		if err == nil {
			err = json.Unmarshal(b, &loaded)
		}
		if err != nil {
			// 状态文件在、却读不出来：不知道租户是谁，只能当作可能还在，拒绝新租约。
			m.orphan, m.releaseErr = true, CodeStateUnreadable
			return &codedError{CodeStateUnreadable, fmt.Sprintf("read %s: %v", m.statePath(), err)}
		}
		c = &loaded
	}
	if c.Created && c.User != "" {
		if err := m.deleteTenant(c.User); err != nil {
			m.claim = &macClaim{ClaimID: c.ClaimID, User: c.User, Created: true}
			m.orphan, m.releaseErr = true, ReleaseCode(err)
			return err
		}
		log.Printf("[runtime/macos] removed orphan tenant %s from claim %s", c.User, c.ClaimID)
		// 上一个进程的租约：这个进程没有开租时钉住的基线，只能按磁盘上的比对。
		m.toolkitAfterLease(false)
	}
	m.claim, m.orphan, m.releaseErr = nil, false, ""
	_ = os.Remove(m.statePath())
	return nil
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
