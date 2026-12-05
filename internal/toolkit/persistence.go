package toolkit

// 开机自启和全局配置的基线：管理员租户退租后可能留下的「后门」，尽力而为地找出来。
//
// 记录时（商家确认这台机器干净）把下面这些位置的现状记进基线；退租后再扫一遍，
// 新出现的或内容变了的，一律报成 persistence:<…>，状态 incomplete，等商家人工看过、
// 处理完再重新记录基线（bash macos-ai-toolkit.sh --rebaseline）。agent 只报告，不删除任何东西。
//
// 覆盖不到的（写进商家指南）：登录项 / 后台项目数据库（BTM）、系统设置里的各种开关、钥匙串、
// 商家家目录里除 LaunchAgents 和 authorized_keys 以外的文件、用 sudo 起的仍在运行的 root 进程、
// 固件和恢复系统层面的改动。

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Baseline 是开机自启和全局配置的基线。切片为 nil（JSON null）表示记录时读不出来，检查时不比这一项。
type Baseline struct {
	Files    map[string]string `json:"files"`    // 路径 → 摘要（见 entryDigest）
	Users    []string          `json:"users"`    // 本机全部账号名（dscl . -list /Users）
	Admins   []string          `json:"admins"`   // admin 组成员
	Profiles []string          `json:"profiles"` // 已安装的描述文件（computer/<id> 或 user/<id>）
}

type scanRoot struct {
	path    string
	shallow bool // 只看第一层（目录本身也算一个条目）
}

// persistenceRoots：系统级的开机自启、提权、全局 shell 配置、PATH 上排在前面的目录。
// /etc 在 macOS 上是 /private/etc 的链接，这里直接写真实路径（WalkDir 不跟随根上的链接）。
var persistenceRoots = []scanRoot{
	{"/Library/LaunchDaemons", false},
	{"/Library/LaunchAgents", false},
	{"/Library/PrivilegedHelperTools", false},
	{"/Library/StartupItems", false},
	{"/Library/Extensions", false},
	{"/Library/Security/SecurityAgentPlugins", false},
	{"/private/var/root/Library/LaunchAgents", false},
	{"/private/var/root/.ssh", false},
	{"/private/var/at/tabs", false}, // crontab
	{"/private/etc/sudoers", false},
	{"/private/etc/sudoers.d", false},
	{"/private/etc/pam.d", false},
	{"/private/etc/ssh", false},
	{"/private/etc/hosts", false},
	{"/private/etc/paths", false},
	{"/private/etc/paths.d", false},
	{"/private/etc/zshrc", false},
	{"/private/etc/zprofile", false},
	{"/private/etc/zshenv", false},
	{"/private/etc/bashrc", false},
	{"/private/etc/profile", false},
	// PATH 里排在 /opt/homebrew/bin 前面的 /usr/local/bin：放个同名的 claude、git 就能截胡下一个租户。
	{"/usr/local/bin", true},
	{"/usr/local/sbin", true},
	{"/opt/homebrew/bin", true},
	{"/opt/homebrew/sbin", true},
	// .pth 文件会在每次启动 Python 时执行。
	{"/opt/homebrew/lib/python3.12/site-packages", true},
}

// persistenceSkip：agent 自己的 LaunchDaemon。升级 agent 会重写它；agent 自己的文件另外按启动时的快照比对（Self）。
var persistenceSkip = map[string]bool{
	"/Library/LaunchDaemons/app.cloudgpu.agent.plist": true,
}

// 每个家目录里看的位置（租户账号的家目录由 agent 管，不看）。
var homeDeep = []string{"Library/LaunchAgents"}
var homeFiles = []string{".ssh/authorized_keys", ".ssh/authorized_keys2"}

// tenantHome 和 runtime 的租户名规则一致：cg + 3~20 位小写字母数字。
var tenantHome = regexp.MustCompile(`^cg[a-z0-9]{3,20}$`)

const (
	maxRootEntries  = 20000
	maxHashBytes    = 64 << 20
	maxPersistItems = 20
)

// entryDigest：普通文件是内容 sha256（太大的只记大小），链接是指向，目录记 dir；都带权限位和属主。
func entryDigest(p string, fi fs.FileInfo) string {
	uid, gid := owner(fi)
	meta := fmt.Sprintf("%o:%d:%d:", uint32(fi.Mode()), uid, gid)
	switch {
	case fi.Mode().IsRegular():
		if fi.Size() > maxHashBytes {
			return meta + fmt.Sprintf("size=%d", fi.Size())
		}
		sum, err := fileSHA256(p)
		if err != nil {
			return meta + "unreadable"
		}
		return meta + sum
	case fi.Mode()&fs.ModeSymlink != 0:
		t, _ := os.Readlink(p)
		return meta + "->" + t
	case fi.IsDir():
		return meta + "dir"
	}
	return meta + "special"
}

// FileDigests 给几个文件算摘要（agent 启动时给自己的二进制、配置、LaunchDaemon 拍快照用）。读不到的记 missing。
func FileDigests(paths []string) map[string]string {
	out := map[string]string{}
	for _, p := range paths {
		fi, err := os.Lstat(p)
		if err != nil {
			out[p] = "missing"
			continue
		}
		out[p] = entryDigest(p, fi)
	}
	return out
}

// walkRoot 把一个位置下的条目加进 out（键是不带测试根的真实路径）。
func (s *Scanner) walkRoot(root string, shallow bool, out map[string]string) {
	full := s.Root + root
	fi, err := os.Lstat(full)
	if err != nil {
		return
	}
	if !fi.IsDir() {
		if !persistenceSkip[root] {
			out[root] = entryDigest(full, fi)
		}
		return
	}
	n := 0
	_ = filepath.WalkDir(full, func(p string, d fs.DirEntry, err error) error {
		key := root + filepath.ToSlash(strings.TrimPrefix(p, full))
		if err != nil {
			if p != full {
				out[key] = "unreadable"
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if p == full || persistenceSkip[key] {
			return nil
		}
		n++
		if n > maxRootEntries {
			out[root+"/..."] = "too-many-entries"
			return filepath.SkipAll
		}
		info, err := d.Info()
		if err != nil {
			out[key] = "unreadable"
			return nil
		}
		if d.IsDir() {
			if shallow {
				out[key] = entryDigest(p, info)
				return filepath.SkipDir
			}
			return nil
		}
		out[key] = entryDigest(p, info)
		return nil
	})
}

// collectFiles 扫全部位置，包括 /Users 下每个（非租户的）家目录。
func (s *Scanner) collectFiles() map[string]string {
	out := map[string]string{}
	for _, r := range persistenceRoots {
		s.walkRoot(r.path, r.shallow, out)
	}
	entries, _ := os.ReadDir(s.Root + "/Users")
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || name == "Shared" || strings.HasPrefix(name, ".") || tenantHome.MatchString(name) {
			continue
		}
		for _, d := range homeDeep {
			s.walkRoot("/Users/"+name+"/"+d, false, out)
		}
		for _, f := range homeFiles {
			s.walkRoot("/Users/"+name+"/"+f, false, out)
		}
	}
	return out
}

func (s *Scanner) listUsers() ([]string, error) {
	out, err := s.run(30*time.Second, "/usr/bin/dscl", ".", "-list", "/Users")
	if err != nil {
		return nil, err
	}
	return sortedFields(out), nil
}

func (s *Scanner) listAdmins() ([]string, error) {
	out, err := s.run(30*time.Second, "/usr/bin/dscl", ".", "-read", "/Groups/admin", "GroupMembership")
	if err != nil {
		return nil, err
	}
	out = strings.TrimSpace(out)
	rest, ok := strings.CutPrefix(out, "GroupMembership:")
	if !ok {
		return nil, fmt.Errorf("unexpected dscl output")
	}
	return sortedFields(rest), nil
}

// listProfiles 列已安装的描述文件。`profiles list -all` 每个描述文件一行
// 「_computerlevel[1] attribute: profileIdentifier: com.example」（用户级的开头是用户名）。
func (s *Scanner) listProfiles() ([]string, error) {
	out, err := s.run(60*time.Second, "/usr/bin/profiles", "list", "-all")
	if strings.Contains(out, "There are no") {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		i := strings.Index(line, "profileIdentifier:")
		if i < 0 {
			continue
		}
		id := strings.TrimSpace(line[i+len("profileIdentifier:"):])
		if id == "" {
			continue
		}
		level := "user"
		if strings.HasPrefix(strings.TrimSpace(line), "_computerlevel") {
			level = "computer"
		}
		set[level+"/"+id] = true
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func sortedFields(s string) []string {
	set := map[string]bool{}
	for _, f := range strings.Fields(s) {
		set[f] = true
	}
	out := make([]string, 0, len(set))
	for f := range set {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// TakeBaseline 记录现状。读不出来的一项记 nil，并在 problems 里说明（给商家看）。
func (s *Scanner) TakeBaseline() (Baseline, []string) {
	b := Baseline{Files: s.collectFiles()}
	var problems []string
	var err error
	if b.Users, err = s.listUsers(); err != nil {
		problems = append(problems, fmt.Sprintf("账号列表读不出来（这一项以后不比对）：%v", err))
	}
	if b.Admins, err = s.listAdmins(); err != nil {
		problems = append(problems, fmt.Sprintf("管理员列表读不出来（这一项以后不比对）：%v", err))
	}
	if b.Profiles, err = s.listProfiles(); err != nil {
		problems = append(problems, fmt.Sprintf("描述文件列表读不出来（这一项以后不比对）：%v", err))
	}
	return b, problems
}

// diffBaseline 和基线比：返回上报用的条目（已清洗）和给本机日志看的明细。
// exclude 是检查时还在的当前租户账号（只在开租和检查撞在一起时出现），不算新账号。
func (s *Scanner) diffBaseline(base Baseline, exclude string) (items, details []string) {
	now := s.collectFiles()
	var paths []string
	for p, d := range now {
		if old, ok := base.Files[p]; !ok || old != d {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	for _, p := range paths {
		what := "新出现"
		if _, ok := base.Files[p]; ok {
			what = "内容、权限或属主变了"
		}
		items = append(items, "persistence:"+cleanItem(maskHome(p)))
		details = append(details, fmt.Sprintf("%s：%s", what, p))
	}
	newNames := func(kind string, base []string, list func() ([]string, error)) {
		if base == nil {
			return
		}
		cur, err := list()
		if err != nil {
			items = append(items, "persistence:unreadable:"+kind)
			details = append(details, fmt.Sprintf("%s 读不出来：%v", kind, err))
			return
		}
		known := map[string]bool{}
		for _, n := range base {
			known[n] = true
		}
		for _, n := range cur {
			if !known[n] && n != exclude {
				items = append(items, "persistence:"+kind+":"+cleanItem(n))
				details = append(details, fmt.Sprintf("新的 %s：%s", kind, n))
			}
		}
	}
	newNames("user", base.Users, s.listUsers)
	newNames("admin", base.Admins, s.listAdmins)
	newNames("profile", base.Profiles, s.listProfiles)
	return items, details
}

// diffSelf：agent 自己的文件和启动时的快照比。
func diffSelf(self map[string]string) (items, details []string) {
	if len(self) == 0 {
		return nil, nil
	}
	paths := make([]string, 0, len(self))
	for p := range self {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	now := FileDigests(paths)
	for _, p := range paths {
		if now[p] != self[p] {
			items = append(items, "persistence:"+cleanItem(p))
			details = append(details, fmt.Sprintf("agent 自己的文件在运行期间被改过：%s", p))
		}
	}
	return items, details
}

// maskHome：/Users/<名字>/… 换成 /Users/*/…，不往外报商家的账号名。
func maskHome(p string) string {
	rest, ok := strings.CutPrefix(p, "/Users/")
	if !ok {
		return p
	}
	if i := strings.Index(rest, "/"); i >= 0 {
		return "/Users/*" + rest[i:]
	}
	return "/Users/*"
}

// cleanItem：上报的条目里路径和名字来自租户可控的文件名，只放行 [A-Za-z0-9._/@+:-*]，
// 别的换成 _，超过 160 个字符时保留开头和结尾。
func cleanItem(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '/', r == '@', r == '+', r == ':', r == '-', r == '*':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > 160 {
		out = out[:60] + "..." + out[len(out)-97:]
	}
	return out
}
