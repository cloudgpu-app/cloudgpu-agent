package toolkit

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// tree 在临时根下搭假的 /opt/homebrew 和 /Applications。
type tree struct {
	t    *testing.T
	root string
}

func newTree(t *testing.T) tree { return tree{t, t.TempDir()} }

func (f tree) file(path string, mode os.FileMode, body string) {
	f.t.Helper()
	p := filepath.Join(f.root, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		f.t.Fatal(err)
	}
}

func (f tree) link(path, target string) {
	f.t.Helper()
	p := filepath.Join(f.root, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		f.t.Fatal(err)
	}
}

func (f tree) formula(formula, version, bin string) {
	f.file("/opt/homebrew/Cellar/"+formula+"/"+version+"/bin/"+bin, 0o755, "")
	f.link("/opt/homebrew/bin/"+bin, "../Cellar/"+formula+"/"+version+"/bin/"+bin)
}

func (f tree) npm(pkg, version, bin, rel string) {
	f.file("/opt/homebrew/lib/node_modules/"+pkg+"/package.json", 0o644,
		`{"name":"`+pkg+`","dependencies":{"a":{"version":"9.9.9"}},"version":"`+version+`"}`)
	f.file("/opt/homebrew/lib/node_modules/"+pkg+"/"+rel, 0o755, "")
	f.link("/opt/homebrew/bin/"+bin, "../lib/node_modules/"+pkg+"/"+rel)
}

func (f tree) app(name string) {
	f.file("/Applications/"+name+".app/Contents/Info.plist", 0o644, "<plist/>")
	f.file("/Applications/"+name+".app/Contents/MacOS/"+name, 0o755, "")
}

// manifest 写清单；tools 是 名字 → 版本。
func (f tree) manifest(tools map[string]string) {
	f.t.Helper()
	type e struct {
		Name      string `json:"name"`
		Version   string `json:"version"`
		CheckedAt string `json:"checked_at"`
	}
	m := struct {
		Schema string `json:"schema"`
		Tools  []e    `json:"tools"`
	}{Schema: ManifestSchema}
	for n, v := range tools {
		m.Tools = append(m.Tools, e{n, v, "2026-12-04T00:00:00Z"})
	}
	b, _ := json.Marshal(m)
	f.file(ManifestPath, 0o644, string(b))
}

func (f tree) scanner(appVersions map[string]string) *Scanner {
	return &Scanner{Root: f.root, AppVersion: func(p string) (string, error) {
		for name, v := range appVersions {
			if strings.Contains(p, "/"+name+".app/") {
				return v, nil
			}
		}
		return "", errors.New("plutil failed")
	}}
}

func allListed(v string) map[string]string {
	m := map[string]string{}
	for _, n := range Names() {
		m[n] = v
	}
	return m
}

// 清单 + 真实文件都在：按固定顺序报，版本从安装位置读，不用清单里的旧值。
func TestScanReportsInstalledTools(t *testing.T) {
	f := newTree(t)
	f.formula("git", "2.56.1", "git")
	f.formula("python@3.12", "3.12.16", "python3.12")
	f.npm("@anthropic-ai/claude-code", "2.1.337", "claude", "bin/claude.exe")
	f.npm("@google/gemini-cli", "0.72.0", "gemini", "bundle/gemini.js")
	// codex 由 Homebrew cask 提供
	f.file("/opt/homebrew/Caskroom/codex/0.174.0/codex-aarch64-apple-darwin", 0o755, "")
	f.link("/opt/homebrew/bin/codex", "../Caskroom/codex/0.174.0/codex-aarch64-apple-darwin")
	f.app("Claude")
	f.app("ComfyUI")
	f.manifest(allListed("0.0.1-old"))

	got := f.scanner(map[string]string{"Claude": "1.0.3", "ComfyUI": ""}).Scan()
	want := []Item{
		{"git", "2.56.1"},
		{"python", "3.12.16"},
		{"claude-code", "2.1.337"},
		{"codex", "0.174.0"},
		{"gemini-cli", "0.72.0"},
		{"claude-desktop", "1.0.3"},
		{"comfyui", "0.0.1-old"}, // Info.plist 读不出版本：退回清单里的
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

// 只报清单里有的；清单里有但文件没了的不报；清单里的陌生名字不报。
func TestScanNeedsBothManifestAndFiles(t *testing.T) {
	f := newTree(t)
	f.formula("git", "2.56.1", "git")
	f.formula("jq", "1.8.2", "jq")
	f.app("Claude")
	f.manifest(map[string]string{
		"git":                        "2.56.1",
		"node":                       "26.14.0", // 清单说有，实际没有
		"claude-desktop":             "1.0.3",
		"<script>alert(1)</script>":  "1",
		"商家的店名 call 138xxxx":         "1",
		strings.Repeat("x", 1000):    "1",
		"/Applications/Secret.app":   "1",
		"../../../../etc/master.pwd": "1",
	})
	got := f.scanner(nil).Scan()
	want := []Item{{"git", "2.56.1"}, {"claude-desktop", "1.0.3"}} // jq 不在清单里；App 版本读不到用清单的
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

// 租户用不了（其他账号不能执行 / 不能进入）或者其他账号能写（不安全）的，不报。
func TestScanSkipsToolsTenantsCannotSafelyUse(t *testing.T) {
	f := newTree(t)
	f.formula("git", "2.56.1", "git")
	f.formula("jq", "1.8.2", "jq")
	f.formula("uv", "0.13.13", "uv")
	f.app("Claude")
	f.app("ChatGPT")
	chmod := func(p string, mode os.FileMode) {
		if err := os.Chmod(filepath.Join(f.root, p), mode); err != nil {
			t.Fatal(err)
		}
	}
	chmod("/opt/homebrew/Cellar/jq/1.8.2/bin/jq", 0o750)   // 其他账号不能执行
	chmod("/opt/homebrew/Cellar/uv/0.13.13/bin/uv", 0o777) // 其他账号能写
	chmod("/Applications/ChatGPT.app", 0o750)              // 其他账号进不去
	f.manifest(allListed("1"))
	got := f.scanner(map[string]string{"Claude": "1.0.3"}).Scan()
	want := []Item{{"git", "2.56.1"}, {"claude-desktop", "1.0.3"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

// 版本带奇怪字符：当不知道；清单里的也不合格就留空。
func TestScanCleansVersions(t *testing.T) {
	f := newTree(t)
	f.npm("@openai/codex", "1.0 <b>bold</b>", "codex", "bin/codex.js")
	f.npm("@google/gemini-cli", "0.72.0", "gemini", "bundle/gemini.js")
	f.app("Claude")
	f.manifest(map[string]string{"codex": "$(reboot)", "gemini-cli": "x", "claude-desktop": "1.0.3"})
	got := f.scanner(map[string]string{"Claude": strings.Repeat("9", 40)}).Scan()
	want := []Item{{"codex", ""}, {"gemini-cli", "0.72.0"}, {"claude-desktop", "1.0.3"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	for in, want := range map[string]string{
		"2.1.337": "2.1.337", " 3.12.16_1 ": "3.12.16_1", "1.0.0-beta+exp.sha": "1.0.0-beta+exp.sha",
		"": "", "-1": "", "1 2": "", "1;rm": "", "版本": "", strings.Repeat("1", 33): "",
	} {
		if got := Clean(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
}

// 没有清单、清单坏了、太大、格式版本不对：一律当没装，返回空表（JSON 里是 []，不是 null）。
func TestScanWithoutUsableManifest(t *testing.T) {
	cases := map[string]func(f tree){
		"missing": func(f tree) {},
		"garbage": func(f tree) { f.file(ManifestPath, 0o644, "{not json") },
		"schema":  func(f tree) { f.file(ManifestPath, 0o644, `{"schema":"v0","tools":[{"name":"git","version":"1"}]}`) },
		"too big": func(f tree) {
			f.file(ManifestPath, 0o644, `{"schema":"`+ManifestSchema+`","tools":[{"name":"git","version":"1"}],"pad":"`+
				strings.Repeat("x", maxManifestBytes)+`"}`)
		},
	}
	for name, setup := range cases {
		f := newTree(t)
		f.formula("git", "2.56.1", "git")
		setup(f)
		got := f.scanner(nil).Scan()
		if got == nil || len(got) != 0 {
			t.Errorf("%s: got %#v, want empty non-nil", name, got)
		}
		if b, _ := json.Marshal(got); string(b) != "[]" {
			t.Errorf("%s: json %s", name, b)
		}
	}
}

// 名字表和脚本里的 catalog 一致（脚本测试里也有一份，三处改动要一起改）。
func TestNamesAreFixed(t *testing.T) {
	want := []string{"git", "git-lfs", "node", "python", "uv", "ffmpeg", "gh", "jq",
		"claude-code", "codex", "gemini-cli", "claude-desktop", "chatgpt", "antigravity", "vscode", "chrome", "comfyui"}
	if !reflect.DeepEqual(Names(), want) {
		t.Fatalf("Names() = %v", Names())
	}
	b, err := os.ReadFile("../../scripts/macos-ai-toolkit.sh")
	if err != nil {
		t.Fatal(err)
	}
	// 脚本里 catalog() 的每一行：名字|方式|来源|路径
	script := string(b)
	start := strings.Index(script, "catalog() {\n  cat <<'EOF'\n")
	if start < 0 {
		t.Fatal("catalog() not found in script")
	}
	body := script[start+len("catalog() {\n  cat <<'EOF'\n"):]
	body = body[:strings.Index(body, "\nEOF\n")]
	var lines []string
	for _, tl := range catalog {
		lines = append(lines, tl.name+"|"+tl.path)
	}
	var fromScript []string
	for _, line := range strings.Split(body, "\n") {
		f := strings.Split(line, "|")
		if len(f) != 4 {
			t.Fatalf("bad catalog line %q", line)
		}
		fromScript = append(fromScript, f[0]+"|"+f[3])
	}
	if !reflect.DeepEqual(lines, fromScript) {
		t.Fatalf("agent catalog and script catalog differ:\nagent  %v\nscript %v", lines, fromScript)
	}
}
