package toolkit

// 完整性基线：商家装好工具包后（scripts/macos-ai-toolkit.sh 最后一步调 `cloudgpu-agent -toolkit-record`）
// 记下每个工具「现在的样子」，之后每次检查（尤其是退租后）逐项比对。
//
// 为什么需要：整机租户默认是管理员，能 sudo，能改 /opt/homebrew、/Applications，也能留下开机自启的东西。
// 只看「文件还在不在」不够，要看「是不是还是商家装的那一份」。
//
// 记什么：
//   - 命令行工具：/opt/homebrew/bin 下的链接最终指向哪个文件、这个工具的整个安装目录
//     （Homebrew 的 keg、cask 目录或 npm 包目录）里每个文件的路径、类型、权限位、属主属组和内容 sha256，
//     合成一个摘要。不执行工具本身。
//   - 桌面 App：codesign 读出的签名身份（Identifier）和开发者 Team ID；检查时再用
//     codesign --verify --deep --strict 核对签名完整，App 自己合法更新（签名仍有效、同一开发者）不算改动。
//   - 开机自启和全局配置的基线，见 persistence.go。
//
// 做不到的（如实写进商家指南）：管理员租户能用 sudo 改任何东西，包括这份基线和 agent 本身；
// 这里只能发现「明显的」改动，不是安全边界。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// IntegrityPath 是完整性基线（root:wheel 644）。由 `cloudgpu-agent -toolkit-record` 写，agent 只读。
const IntegrityPath = "/Library/Application Support/CloudGPU/toolkit-integrity.json"

// IntegritySchema 是基线的格式版本。
const IntegritySchema = "cloudgpu_toolkit_integrity_v1"

const (
	maxIntegrityBytes = 4 << 20
	maxTreeEntries    = 400000
)

// Record 是完整性基线。
type Record struct {
	Schema      string       `json:"schema"`
	RecordedAt  string       `json:"recorded_at"`
	Tools       []ToolRecord `json:"tools"`
	Persistence Baseline     `json:"persistence"`
}

// ToolRecord 是一个工具的基线。
type ToolRecord struct {
	Name string `json:"name"`
	// 命令行工具
	Real  string `json:"real,omitempty"`  // 链接最终指向的文件
	Root  string `json:"root,omitempty"`  // 安装目录（keg / cask / npm 包）
	Tree  string `json:"tree,omitempty"`  // 安装目录的摘要，见 TreeDigest
	Files int    `json:"files,omitempty"` // 安装目录里的条目数（只给人看）
	// 桌面 App
	Team  string `json:"team,omitempty"`  // TeamIdentifier
	Ident string `json:"ident,omitempty"` // 签名里的 Identifier（一般就是 bundle id）
}

func (r *Record) tool(name string) *ToolRecord {
	if r == nil {
		return nil
	}
	for i := range r.Tools {
		if r.Tools[i].Name == name {
			return &r.Tools[i]
		}
	}
	return nil
}

// ParseRecord 解析基线；格式不对返回错误。
func ParseRecord(b []byte) (*Record, error) {
	if len(b) == 0 {
		return nil, errors.New("empty record")
	}
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	if r.Schema != IntegritySchema {
		return nil, fmt.Errorf("unknown schema %q", r.Schema)
	}
	return &r, nil
}

// ReadRecordBytes 读磁盘上的基线原文；不存在、太大、读不出来都返回 nil。
func (s *Scanner) ReadRecordBytes() []byte {
	b, err := readLimited(s.Root+IntegrityPath, maxIntegrityBytes)
	if err != nil {
		return nil
	}
	return b
}

// RecordStamp 是基线和工具清单两个文件的「指纹」（大小、修改时间），
// 心跳时比一比，变了说明商家刚重新记录过，马上重新检查，不用等一小时。只 stat，不读内容。
func (s *Scanner) RecordStamp() string {
	var b strings.Builder
	for _, p := range []string{IntegrityPath, ManifestPath} {
		fi, err := os.Stat(s.Root + p)
		if err != nil {
			b.WriteString("-;")
			continue
		}
		fmt.Fprintf(&b, "%d:%d;", fi.Size(), fi.ModTime().UnixNano())
	}
	return b.String()
}

// Taint 是 runtime 在退租时记下的东西：开租时钉住的基线（Pinned）和退租那一刻磁盘上的基线（AtRelease）。
type Taint struct {
	Pinned    []byte
	AtRelease []byte
}

// ChooseRecord 决定这次检查拿哪份基线比对。
//
//   - 没有 Taint（没出租过，或 agent 重启过）：用磁盘上的。
//   - 磁盘上的和退租那一刻的不一样：是退租之后改的。那时租户已经被删了，只能是商家重新记录，用磁盘上的。
//   - 退租那一刻的和开租时钉住的一样：租约期间没动过，用磁盘上的。
//   - 否则租约期间基线被改过：用开租时钉住的那份比对，并报 integrity，直到商家重新记录。
//
// resolved 为 true 表示 Taint 用完了，可以清掉。
func ChooseRecord(onDisk []byte, t *Taint) (use []byte, tampered, resolved bool) {
	if t == nil {
		return onDisk, false, true
	}
	if !bytes.Equal(onDisk, t.AtRelease) || bytes.Equal(t.AtRelease, t.Pinned) {
		return onDisk, false, true
	}
	return t.Pinned, true, false
}

// packageRoot：从链接最终指向的文件推出工具的安装目录。
//
//	.../Cellar/<名字>/<版本>/...      → .../Cellar/<名字>/<版本>
//	.../Caskroom/<名字>/<版本>/...    → .../Caskroom/<名字>/<版本>
//	.../lib/node_modules/<包>/...     → .../lib/node_modules/<包>（@scope/包 算两段）
//	别的                              → 文件本身
func packageRoot(real string) string {
	for _, marker := range []string{"/Cellar/", "/Caskroom/"} {
		if i := strings.Index(real, marker); i >= 0 {
			parts := strings.SplitN(real[i+len(marker):], "/", 3)
			if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
				return real[:i+len(marker)] + parts[0] + "/" + parts[1]
			}
			return real
		}
	}
	const nm = "/lib/node_modules/"
	if i := strings.Index(real, nm); i >= 0 {
		parts := strings.Split(real[i+len(nm):], "/")
		n := 1
		if strings.HasPrefix(parts[0], "@") {
			n = 2
		}
		if len(parts) > n {
			return real[:i+len(nm)] + strings.Join(parts[:n], "/")
		}
	}
	return real
}

// TreeDigest 给一个目录（或单个文件）算摘要：按字典序走一遍，每个条目记
// 相对路径、类型和权限位（含 setuid / setgid）、属主属组、内容（普通文件的 sha256 / 链接的指向）。
// 跳过 __pycache__：Python 运行时会在里面生成缓存文件，算进去会天天误报（这是已知的漏洞，写在商家指南里）。
func TreeDigest(root string) (string, int, error) {
	h := sha256.New()
	n := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "__pycache__" && p != root {
			return filepath.SkipDir
		}
		n++
		if n > maxTreeEntries {
			return errors.New("too many files")
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		var content string
		switch {
		case fi.Mode().IsRegular():
			sum, err := fileSHA256(p)
			if err != nil {
				return err
			}
			content = sum
		case fi.Mode()&fs.ModeSymlink != 0:
			t, err := os.Readlink(p)
			if err != nil {
				return err
			}
			content = "->" + t
		case fi.IsDir():
			content = "dir"
		default:
			content = "special"
		}
		uid, gid := owner(fi)
		fmt.Fprintf(h, "%q %o %d %d %q\n", filepath.ToSlash(rel), uint32(fi.Mode()), uid, gid, content)
		return nil
	})
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// cliRecord 记一个命令行工具的现状。
func (s *Scanner) cliRecord(t tool) (ToolRecord, error) {
	real, err := filepath.EvalSymlinks(s.Root + t.path)
	if err != nil {
		return ToolRecord{}, err
	}
	real = strings.TrimPrefix(filepath.ToSlash(real), filepath.ToSlash(s.Root))
	root := packageRoot(real)
	tree, n, err := TreeDigest(s.Root + root)
	if err != nil {
		return ToolRecord{}, err
	}
	return ToolRecord{Name: t.name, Real: real, Root: root, Tree: tree, Files: n}, nil
}

// signInfo 读 App 的签名身份和 Team ID（codesign -dv 输出在 stderr，Run 合并了两路输出）。
func (s *Scanner) signInfo(app string) (ident, team string, err error) {
	out, err := s.run(30*time.Second, "/usr/bin/codesign", "-dv", "--verbose=2", app)
	if err != nil {
		return "", "", fmt.Errorf("codesign -dv: %v", err)
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "Identifier="); ok {
			ident = v
		}
		if v, ok := strings.CutPrefix(line, "TeamIdentifier="); ok && v != "not set" {
			team = v
		}
	}
	if ident == "" {
		return "", "", errors.New("no signing identifier")
	}
	return ident, team, nil
}

// verifyApp：codesign --verify --deep --strict 通过（签名完整、没被改过）。
func (s *Scanner) verifyApp(app string) error {
	if _, err := s.run(10*time.Minute, "/usr/bin/codesign", "--verify", "--deep", "--strict", app); err != nil {
		return fmt.Errorf("codesign --verify: %v", err)
	}
	return nil
}

func (s *Scanner) appRecord(t tool) (ToolRecord, error) {
	p := s.Root + t.path
	if err := s.verifyApp(p); err != nil {
		return ToolRecord{}, err
	}
	ident, team, err := s.signInfo(p)
	if err != nil {
		return ToolRecord{}, err
	}
	return ToolRecord{Name: t.name, Team: team, Ident: ident}, nil
}

// verifyTool 拿基线比对一个工具；不一致时返回原因（只进本机日志）。
func (s *Scanner) verifyTool(t tool, r *ToolRecord) error {
	if r == nil {
		return errors.New("基线里没有这个工具（装好后没有重新记录基线）")
	}
	switch t.kind {
	case cli:
		got, err := s.cliRecord(t)
		if err != nil {
			return fmt.Errorf("读不出安装目录：%v", err)
		}
		if got.Real != r.Real || got.Root != r.Root {
			return fmt.Errorf("链接指向变了：%s（基线 %s）", got.Real, r.Real)
		}
		if got.Tree != r.Tree {
			return fmt.Errorf("安装目录 %s 里的文件和基线不一致（被改过、增删过文件或改过权限 / 属主）", got.Root)
		}
	case app:
		p := s.Root + t.path
		if err := s.verifyApp(p); err != nil {
			return err
		}
		ident, team, err := s.signInfo(p)
		if err != nil {
			return err
		}
		if ident != r.Ident || team != r.Team {
			return fmt.Errorf("签名身份变了：%s / %s（基线 %s / %s）", ident, team, r.Ident, r.Team)
		}
	}
	return nil
}

// MakeRecord 记录当前状态，给 `cloudgpu-agent -toolkit-record` 用。problems 是没记上的工具和原因（给商家看）。
func (s *Scanner) MakeRecord(now time.Time) (*Record, []string) {
	rec := &Record{Schema: IntegritySchema, RecordedAt: now.UTC().Format(time.RFC3339), Tools: []ToolRecord{}}
	var problems []string
	for _, t := range catalog {
		var (
			r   ToolRecord
			err error
		)
		switch t.kind {
		case cli:
			r, err = s.cliRecord(t)
		case app:
			r, err = s.appRecord(t)
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s：%v", t.name, err))
			continue
		}
		rec.Tools = append(rec.Tools, r)
	}
	var bp []string
	rec.Persistence, bp = s.TakeBaseline()
	problems = append(problems, bp...)
	return rec, problems
}

// SaveRecord 写基线：先写同目录临时文件再改名；文件 644，目录 755，属主 root:wheel（gid 0）。
func (s *Scanner) SaveRecord(rec *Record) error {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	dest := s.Root + IntegrityPath
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(tmp, 0, 0); err != nil {
			return err
		}
	}
	return os.Rename(tmp, dest)
}
