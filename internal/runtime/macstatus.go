package runtime

import (
	"errors"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudgpu-app/cloudgpu-agent/internal/toolkit"
)

// 退租 / 清孤儿失败的固定代码。只往 hub 报这些代码，绝不报命令原始输出（可能带账号、路径甚至密码）。
const (
	CodeTenantStillExists = "tenant_still_exists" // 删账号后 id 还能查到
	CodeHomeStillExists   = "home_still_exists"   // 账号删了，家目录还在
	CodeTenantNameRefused = "tenant_name_refused" // 记录里的名字不符合 cg 前缀规则，拒绝删除
	CodeStateUnreadable   = "state_unreadable"    // 状态文件在，但读不出来，不知道租户是谁
	CodeReleaseFailed     = "release_failed"      // 其它失败
)

// codedError 带一个固定代码；Error() 里的细节只进本机日志。
type codedError struct {
	code string
	msg  string
}

func (e *codedError) Error() string { return e.msg }

// ReleaseCode 把 Release 返回的错误换成固定代码，给 release_ack.reason 和心跳用。nil 返回空串。
func ReleaseCode(err error) string {
	if err == nil {
		return ""
	}
	var ce *codedError
	if errors.As(err, &ce) {
		return ce.code
	}
	return CodeReleaseFailed
}

// MacStatus 是 macos 模式心跳里的 mac 字段。字段顺序就是 JSON 顺序。
type MacStatus struct {
	ClaimID       *string   `json:"claim_id"`       // 当前租约，没有为 null
	Tenant        *string   `json:"tenant"`         // 当前租户账号，没有为 null
	ReleaseError  *string   `json:"release_error"`  // 最近一次退租失败的固定代码，没有为 null
	OrphanPending bool      `json:"orphan_pending"` // 上一个进程留下的租户还没删掉
	Procs         []MacProc `json:"procs"`          // 租户自己的进程（最多 maxProcs 条），没有为 []
	// Toolkit 是预装 AI 工具包里就绪的工具（固定工具名 + 版本），没有为 []。
	// 后台每小时检测一次，心跳只读缓存（见 toolkitSnapshot）。
	Toolkit []toolkit.Item `json:"toolkit"`
}

// MacProc 是一条租户进程：CPU 占用和裁剪过的命令名，给 hub 查挖矿之类的滥用。
type MacProc struct {
	PCPU float64 `json:"pcpu"`
	Comm string  `json:"comm"`
}

// MacStatusReporter 由 macos 运行时实现，hub 心跳调用。
type MacStatusReporter interface {
	MacStatus() MacStatus
}

// ToolkitRefresher 由 macos 运行时实现：agent 启动时调一次，在后台检测预装工具包，不阻塞。
type ToolkitRefresher interface {
	RefreshToolkit()
}

// toolkitInterval：工具包多久重新检测一次。装 / 升级工具是商家偶尔做的事，一小时足够。
const toolkitInterval = time.Hour

const (
	maxProcs   = 50
	maxCommLen = 64
)

// MacStatus 给心跳用。拿不到锁（正在开租 / 退租）时不等，回最近一次的快照。
// 进程列表只在有租约、且租户是我们建的账号时采集，只采租户自己的进程，商家的进程一概不报。
func (m *macHandler) MacStatus() MacStatus {
	if !m.mu.TryLock() {
		m.statusMu.Lock()
		defer m.statusMu.Unlock()
		st := m.lastStatus
		if st.Procs == nil {
			st.Procs = []MacProc{}
		}
		st.Toolkit = m.toolkitSnapshot()
		return st
	}
	st := m.statusLocked()
	m.statusMu.Lock()
	gen := m.statusGen
	m.statusMu.Unlock()
	m.mu.Unlock()
	if st.Tenant != nil && m.ps != nil {
		out, err := m.ps()
		if err != nil {
			log.Printf("[runtime/macos] ps failed: %v", err)
		}
		st.Procs = tenantProcs(out, *st.Tenant)
	}
	m.statusMu.Lock()
	if m.statusGen == gen {
		// 跑 ps 期间状态没变过才写回，免得旧快照盖掉新的。
		m.lastStatus = st
	}
	m.statusMu.Unlock()
	st.Toolkit = m.toolkitSnapshot()
	return st
}

// RefreshToolkit 在后台重新检测一次预装工具包；已经在检测就不重复起。不阻塞。
func (m *macHandler) RefreshToolkit() {
	m.tkMu.Lock()
	if m.tkBusy || m.toolkitScan == nil {
		m.tkMu.Unlock()
		return
	}
	m.tkBusy = true
	m.tkMu.Unlock()
	go func() {
		items := []toolkit.Item{}
		defer func() {
			if r := recover(); r != nil {
				// 检测出错不能拖垮 agent：保留上一次的结果，一小时后再试。
				log.Printf("[runtime/macos] toolkit scan panicked: %v", r)
				m.tkMu.Lock()
				m.tkAt, m.tkBusy = m.now(), false
				m.tkMu.Unlock()
			}
		}()
		if got := m.toolkitScan(); got != nil {
			items = got
		}
		m.tkMu.Lock()
		m.tkItems, m.tkAt, m.tkBusy = items, m.now(), false
		m.tkMu.Unlock()
		log.Printf("[runtime/macos] toolkit: %d tools ready", len(items))
	}()
}

// toolkitSnapshot 给心跳：回最近一次检测的结果（拷贝），过期了就在后台起一次新检测，自己不等。
func (m *macHandler) toolkitSnapshot() []toolkit.Item {
	m.tkMu.Lock()
	stale := m.tkAt.IsZero() || m.now().Sub(m.tkAt) >= toolkitInterval
	items := append([]toolkit.Item{}, m.tkItems...)
	m.tkMu.Unlock()
	if stale {
		m.RefreshToolkit()
	}
	return items
}

// cacheStatusLocked 在每次改状态之后刷新快照（不含进程列表），心跳拿不到锁时用。调用方持有 m.mu。
func (m *macHandler) cacheStatusLocked() {
	st := m.statusLocked()
	m.statusMu.Lock()
	m.statusGen++
	m.lastStatus = st
	m.statusMu.Unlock()
}

func (m *macHandler) statusLocked() MacStatus {
	st := MacStatus{OrphanPending: m.orphan, Procs: []MacProc{}, Toolkit: []toolkit.Item{}}
	if c := m.claim; c != nil {
		id := c.ClaimID
		st.ClaimID = &id
		if c.Created && tenantName.MatchString(c.User) {
			u := c.User
			st.Tenant = &u
		}
	}
	if m.releaseErr != "" {
		code := m.releaseErr
		st.ReleaseError = &code
	}
	return st
}

// tenantProcs 从 `ps -Ao pcpu=,user=,comm=` 的输出里挑出 tenant 的进程，按 CPU 从高到低最多留 maxProcs 条。
// user 列必须和租户名完全相等；解析不了的行、非有限的 CPU 值（NaN 会让整条心跳序列化失败）一律跳过。
func tenantProcs(out, tenant string) []MacProc {
	procs := []MacProc{}
	if tenant == "" {
		return procs
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[1] != tenant {
			continue
		}
		pcpu, err := strconv.ParseFloat(strings.Replace(f[0], ",", ".", 1), 64)
		if err != nil || math.IsNaN(pcpu) || math.IsInf(pcpu, 0) || pcpu < 0 {
			continue
		}
		procs = append(procs, MacProc{PCPU: pcpu, Comm: shortComm(strings.Join(f[2:], " "))})
	}
	sort.SliceStable(procs, func(i, j int) bool { return procs[i].PCPU > procs[j].PCPU })
	if len(procs) > maxProcs {
		procs = procs[:maxProcs]
	}
	return procs
}

// shortComm 只留路径最后两段（不报租户的目录结构），字符限定在 [A-Za-z0-9._ /-]，
// 其它字符换成 _，超长时保留末尾 maxCommLen 个字符（可执行文件名在末尾，查滥用要看它）。
func shortComm(comm string) string {
	var segs []string
	for _, s := range strings.Split(comm, "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	if len(segs) > 2 {
		segs = segs[len(segs)-2:]
	}
	var b strings.Builder
	for _, r := range strings.Join(segs, "/") {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9',
			r == '.', r == '_', r == ' ', r == '/', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	s := b.String()
	if len(s) > maxCommLen {
		s = s[len(s)-maxCommLen:]
	}
	if s == "" {
		s = "-"
	}
	return s
}
