// Package toolkit 检测商家 Mac 上的「预装 AI 工具包」（scripts/macos-ai-toolkit.sh 装的那一套），给心跳上报。
//
// 规则：
//   - 只认下面 catalog 里的固定工具名。清单（toolkit.json）里写了别的名字一概不报，
//     商家改清单也没法往心跳里塞任意文字。
//   - 一个工具要同时满足「清单里有」和「本机真的有、其他账号能读能执行、其他账号不能写」才报。
//     清单说明商家跑过脚本（PATH、权限都配好了）；文件检查保证它现在还在、租户真的能用。
//   - 版本从安装位置读（Homebrew 的 Cellar / Caskroom 目录名、npm 包的 package.json、App 的 Info.plist），
//     读不到才用清单里的；都没有就留空。绝不执行工具本身：agent 是 root，不跑第三方程序。
package toolkit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ManifestPath 是脚本写的清单（root:wheel 644）。
const ManifestPath = "/Library/Application Support/CloudGPU/toolkit.json"

// ManifestSchema 是清单的格式版本。
const ManifestSchema = "cloudgpu_toolkit_v1"

const (
	maxManifestBytes = 64 << 10
	maxPackageBytes  = 1 << 20
)

// Item 是心跳里 toolkit 数组的一项。
type Item struct {
	Name    string `json:"name"`    // 固定工具名，见 Names
	Version string `json:"version"` // 读不到为空串
}

type kind int

const (
	cli kind = iota // 命令行工具：/opt/homebrew/bin 下的一个可执行文件（多半是符号链接）
	app             // 桌面 App：/Applications 下的 .app
)

type tool struct {
	name string
	kind kind
	path string
}

// catalog 和 scripts/macos-ai-toolkit.sh 的 catalog、后端的白名单一致；顺序就是上报顺序。
var catalog = []tool{
	{"git", cli, "/opt/homebrew/bin/git"},
	{"git-lfs", cli, "/opt/homebrew/bin/git-lfs"},
	{"node", cli, "/opt/homebrew/bin/node"},
	{"python", cli, "/opt/homebrew/bin/python3.12"},
	{"uv", cli, "/opt/homebrew/bin/uv"},
	{"ffmpeg", cli, "/opt/homebrew/bin/ffmpeg"},
	{"gh", cli, "/opt/homebrew/bin/gh"},
	{"jq", cli, "/opt/homebrew/bin/jq"},
	{"claude-code", cli, "/opt/homebrew/bin/claude"},
	{"codex", cli, "/opt/homebrew/bin/codex"},
	{"gemini-cli", cli, "/opt/homebrew/bin/gemini"},
	{"claude-desktop", app, "/Applications/Claude.app"},
	{"chatgpt", app, "/Applications/ChatGPT.app"},
	{"antigravity", app, "/Applications/Antigravity.app"},
	{"vscode", app, "/Applications/Visual Studio Code.app"},
	{"chrome", app, "/Applications/Google Chrome.app"},
	{"comfyui", app, "/Applications/ComfyUI.app"},
}

// Names 返回全部固定工具名（按上报顺序）。
func Names() []string {
	out := make([]string, len(catalog))
	for i, t := range catalog {
		out[i] = t.name
	}
	return out
}

var versionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,31}$`)

// Clean 只放行 [A-Za-z0-9._+-]、最长 32 个字符、字母数字开头的版本号；别的一律当不知道（空串）。
func Clean(v string) string {
	v = strings.TrimSpace(v)
	if !versionRe.MatchString(v) {
		return ""
	}
	return v
}

// Scanner 做一次检测。字段都可以在测试里替换。
type Scanner struct {
	// Root 加在所有路径前面，只给测试用；生产为空。
	Root string
	// AppVersion 读 App 的 Info.plist 里的 CFBundleShortVersionString。
	AppVersion func(infoPlist string) (string, error)
	// Run 执行系统自带的命令（codesign、dscl、profiles），返回合并的标准输出和标准错误。
	// 只跑 /usr/bin 下的系统程序，从不执行工具包里的第三方程序。
	Run func(timeout time.Duration, name string, args ...string) (string, error)
}

// New 返回生产用的 Scanner：App 版本用系统自带的 /usr/bin/plutil 读（Info.plist 可能是二进制格式）。
func New() *Scanner {
	return &Scanner{AppVersion: plutilVersion, Run: runCommand}
}

func runCommand(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return string(out), err
}

func (s *Scanner) run(timeout time.Duration, name string, args ...string) (string, error) {
	if s.Run == nil {
		return "", errors.New("no command runner")
	}
	return s.Run(timeout, name, args...)
}

func plutilVersion(infoPlist string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/plutil", "-extract", "CFBundleShortVersionString", "raw", "-o", "-", infoPlist).Output()
	return strings.TrimSpace(string(out)), err
}

// Scan 检测一次，返回就绪的工具（按 catalog 顺序）。清单不在、读不出来时返回空表（不是 nil）。
func (s *Scanner) Scan() []Item {
	items := []Item{}
	listed := s.readManifest()
	for _, t := range catalog {
		mv, ok := listed[t.name]
		if !ok {
			continue
		}
		p := s.Root + t.path
		var v string
		switch t.kind {
		case cli:
			v, ok = s.cliVersion(p)
		case app:
			v, ok = s.appVersion(p)
		}
		if !ok {
			continue
		}
		if v = Clean(v); v == "" {
			v = Clean(mv)
		}
		items = append(items, Item{Name: t.name, Version: v})
	}
	return items
}

// readManifest 读清单：名字 → 清单里的版本。读不到、太大、格式不对都返回 nil（等于什么都没装）。
func (s *Scanner) readManifest() map[string]string {
	b, err := readLimited(s.Root+ManifestPath, maxManifestBytes)
	if err != nil {
		return nil
	}
	var m struct {
		Schema string `json:"schema"`
		Tools  []struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"tools"`
	}
	if json.Unmarshal(b, &m) != nil || m.Schema != ManifestSchema {
		return nil
	}
	out := map[string]string{}
	for _, t := range m.Tools {
		out[t.Name] = t.Version
	}
	return out
}

// readLimited 读整个文件，超过 limit 字节当读不出来。
func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, os.ErrInvalid
	}
	return b, nil
}

// othersCanUse：其他账号（租户）能读能执行 / 进入，且不能写。
func othersCanUse(mode os.FileMode) bool {
	return mode.Perm()&0o005 == 0o005 && mode.Perm()&0o002 == 0
}

// cliVersion：p 顺着链接指向一个租户可用的普通文件才算有；版本从真实路径推出来。
func (s *Scanner) cliVersion(p string) (string, bool) {
	fi, err := os.Stat(p)
	if err != nil || !fi.Mode().IsRegular() || !othersCanUse(fi.Mode()) {
		return "", false
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", true
	}
	real = filepath.ToSlash(real)
	for _, marker := range []string{"/Cellar/", "/Caskroom/"} {
		if i := strings.Index(real, marker); i >= 0 {
			parts := strings.Split(real[i+len(marker):], "/")
			if len(parts) >= 3 {
				return parts[1], true
			}
			return "", true
		}
	}
	const nm = "/lib/node_modules/"
	if i := strings.Index(real, nm); i >= 0 {
		parts := strings.Split(real[i+len(nm):], "/")
		n := 1
		if strings.HasPrefix(parts[0], "@") {
			n = 2
		}
		if len(parts) <= n {
			return "", true
		}
		pkg := real[:i+len(nm)] + strings.Join(parts[:n], "/") + "/package.json"
		b, err := readLimited(pkg, maxPackageBytes)
		if err != nil {
			return "", true
		}
		var meta struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(b, &meta) != nil {
			return "", true
		}
		return meta.Version, true
	}
	return "", true
}

// appVersion：.app 目录和 Info.plist 都在、租户能进入能读才算有。
func (s *Scanner) appVersion(p string) (string, bool) {
	fi, err := os.Stat(p)
	if err != nil || !fi.IsDir() || !othersCanUse(fi.Mode()) {
		return "", false
	}
	info := filepath.Join(p, "Contents", "Info.plist")
	ii, err := os.Stat(info)
	if err != nil || !ii.Mode().IsRegular() || ii.Mode().Perm()&0o004 == 0 {
		return "", false
	}
	if s.AppVersion == nil {
		return "", true
	}
	v, err := s.AppVersion(info)
	if err != nil {
		return "", true
	}
	return v, true
}
