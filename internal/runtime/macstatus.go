package runtime

import (
	"errors"
	"fmt"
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
	// 后台检查，心跳只读缓存（见 toolkitSnapshot）。
	Toolkit []toolkit.Item `json:"toolkit"`
	// ToolkitStatus：ok（可以上架）| incomplete（不能上架，原因见 ToolkitMissing）|
	// checking（退租后的全面检查或启动后的第一次检查还没做完，先不上架）。
	ToolkitStatus string `json:"toolkitStatus"`
	// ToolkitMissing：没就绪的工具名（固定工具名）、integrity、check-failed、persistence:<…>；
	// ok 和 checking 时为 []。
	ToolkitMissing []string `json:"toolkitMissing"`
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

// toolkitInterval：没有租约时工具包多久重新检查一次。装 / 升级工具是商家偶尔做的事，一小时足够；
// 退租后不等这个间隔，马上检查。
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
		m.toolkitSnapshot(&st)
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
	m.toolkitSnapshot(&st)
	return st
}

// RefreshToolkit 在后台重新检查一次预装工具包；已经在检查就不重复起。不阻塞。
// agent 启动时调一次，之后由心跳每小时（或基线 / 清单文件变了时）触发。
func (m *macHandler) RefreshToolkit() { m.requestToolkitCheck(false) }

// toolkitPin 在开租、建租户账号之前钉住完整性基线（管理员租户能改磁盘上的那份）。调用方持有 m.mu。
// 上一次退租后的核对还没了结（Taint 还在）时，继续钉那份更早的、可信的基线。
func (m *macHandler) toolkitPin() {
	if m.readRecord == nil {
		return
	}
	disk := m.readRecord()
	m.tkMu.Lock()
	defer m.tkMu.Unlock()
	use, _, resolved := toolkit.ChooseRecord(disk, m.tkTaint)
	if resolved {
		m.tkTaint = nil
	}
	m.tkPin, m.tkPinned = use, true
}

// toolkitAfterLease 在租户账号删掉之后调用（调用方持有 m.mu）：记下退租那一刻的基线，
// 心跳马上改报 checking，并在后台起一次全面检查。usePin=false 时（上一个进程留下的租户）
// 没有开租时钉住的基线，只能按磁盘上的比对。
func (m *macHandler) toolkitAfterLease(usePin bool) {
	var atRelease []byte
	if m.readRecord != nil {
		atRelease = m.readRecord()
	}
	m.tkMu.Lock()
	if usePin && m.tkPinned {
		m.tkTaint = &toolkit.Taint{Pinned: m.tkPin, AtRelease: atRelease}
	}
	m.tkPin, m.tkPinned = nil, false
	m.tkPostLease = true
	m.tkGen++
	m.tkMu.Unlock()
	m.requestToolkitCheck(true)
}

// requestToolkitCheck 起一次后台检查。正在检查时：退租后的检查（afterLease）排在这次后面再跑一次
// （正在跑的那次可能是退租之前开始的）；普通的刷新直接跳过。
func (m *macHandler) requestToolkitCheck(afterLease bool) {
	m.tkMu.Lock()
	if m.toolkitCheck == nil {
		m.tkMu.Unlock()
		return
	}
	if m.tkBusy {
		if afterLease {
			m.tkPending = true
		}
		m.tkMu.Unlock()
		return
	}
	m.tkBusy = true
	m.tkMu.Unlock()
	go m.toolkitLoop()
}

// toolkitLoop 在后台检查，直到没有排队的退租后检查为止。
func (m *macHandler) toolkitLoop() {
	for {
		m.tkMu.Lock()
		gen, taint := m.tkGen, m.tkTaint
		m.tkPending = false
		m.tkMu.Unlock()

		var stamp string
		if m.recordStamp != nil {
			stamp = m.recordStamp()
		}
		var disk []byte
		if m.readRecord != nil {
			disk = m.readRecord()
		}
		use, tampered, resolved := toolkit.ChooseRecord(disk, taint)
		in := toolkit.CheckInput{Record: use, RecordTampered: tampered, ExcludeUser: m.currentTenant(), Self: m.selfFiles}
		res := m.runToolkitCheck(in)

		m.tkMu.Lock()
		m.tkRes, m.tkAt, m.tkStamp = res, m.now(), stamp
		if resolved && m.tkTaint == taint {
			m.tkTaint = nil
		}
		if m.tkGen == gen {
			// 这次检查是在最近一次退租之后开始的：退租后的检查做完了。
			m.tkPostLease = false
		}
		again := m.tkPending
		if !again {
			m.tkBusy = false
		}
		m.tkMu.Unlock()
		log.Printf("[runtime/macos] toolkit: status=%s ready=%d missing=%v", res.Status, len(res.Items), res.Missing)
		for _, d := range res.Details {
			log.Printf("[runtime/macos] toolkit: %s", d)
		}
		if !again {
			return
		}
	}
}

// runToolkitCheck 跑一次检查；出错（panic）不能拖垮 agent，也不能沿用上一次的 ok：当 incomplete。
func (m *macHandler) runToolkitCheck(in toolkit.CheckInput) (res toolkit.Result) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[runtime/macos] toolkit check panicked: %v", r)
			m.tkMu.Lock()
			items := append([]toolkit.Item{}, m.tkRes.Items...)
			m.tkMu.Unlock()
			res = toolkit.FailedResult(items, fmt.Sprintf("检查出错：%v", r))
		}
	}()
	res = m.toolkitCheck(in)
	if res.Items == nil {
		res.Items = []toolkit.Item{}
	}
	if res.Missing == nil {
		res.Missing = []string{}
	}
	if res.Status != toolkit.StatusOK && res.Status != toolkit.StatusIncomplete {
		res.Status = toolkit.StatusIncomplete
	}
	if res.Status == toolkit.StatusOK && len(res.Missing) > 0 {
		res.Status = toolkit.StatusIncomplete
	}
	return res
}

// currentTenant：检查开始时还在的当前租户（只在检查和开租撞在一起时有），不当成新账号报。
func (m *macHandler) currentTenant() string {
	m.statusMu.Lock()
	defer m.statusMu.Unlock()
	if m.lastStatus.Tenant != nil {
		return *m.lastStatus.Tenant
	}
	return ""
}

// toolkitSnapshot 给心跳：最近一次检查的结果（拷贝）。没检查过、或退租后的检查还没做完，状态报 checking。
// 没有租约时，结果过期（一小时）或基线 / 清单文件变了，就在后台起一次新检查，自己不等。
// 有租约时不起：检查要读整个工具目录、跑 codesign，不占租户的机器；退租后马上会全面检查。
func (m *macHandler) toolkitSnapshot(st *MacStatus) {
	leased := st.ClaimID != nil
	m.tkMu.Lock()
	stale := m.tkAt.IsZero() || m.now().Sub(m.tkAt) >= toolkitInterval
	lastStamp := m.tkStamp
	st.Toolkit = append([]toolkit.Item{}, m.tkRes.Items...)
	if m.tkAt.IsZero() || m.tkPostLease {
		st.ToolkitStatus, st.ToolkitMissing = toolkit.StatusChecking, []string{}
	} else {
		st.ToolkitStatus, st.ToolkitMissing = m.tkRes.Status, append([]string{}, m.tkRes.Missing...)
	}
	m.tkMu.Unlock()
	if leased {
		return
	}
	if !stale && m.recordStamp != nil && m.recordStamp() != lastStamp {
		stale = true
	}
	if stale {
		m.RefreshToolkit()
	}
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
	st := MacStatus{OrphanPending: m.orphan, Procs: []MacProc{}, Toolkit: []toolkit.Item{},
		ToolkitStatus: toolkit.StatusChecking, ToolkitMissing: []string{}}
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
