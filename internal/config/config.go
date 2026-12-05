package config

import (
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Config is loaded from /etc/cloudgpu-agent/config.yaml (or wherever --config
// points). Only a handful of fields are mandatory; everything else has a
// sensible default so the installer-generated file stays short.
type Config struct {
	// URL the agent dials. Default wss://cloudgpu.app/api/p2p/ws — the token
	// is appended at runtime: /api/p2p/ws/<token>.
	HubURL string `yaml:"hub_url"`

	// Plaintext supplier token from /suppliers/signup. SHA-256 hash on the
	// server side matches against p2p_supplier.token_hash.
	// 拿到设备凭据（agent_secret）之后会从配置里删掉（omitempty：空了就不写回）。
	SupplierToken string `yaml:"supplier_token,omitempty"`

	// 批量注册码（cgek_ 开头，install 脚本的 --enroll）：只能用来登记这台设备，
	// 拿到设备凭据之后从配置里删掉。
	EnrollKey string `yaml:"enroll_key,omitempty"`

	// 这台设备自己的凭据（hub 登记成功后下发，64 位十六进制）。有它就只用它连
	// /api/p2p/ws/a/<agent_id>（Authorization: Bearer），不再用供应商令牌 / 注册码。
	AgentSecret string `yaml:"agent_secret,omitempty"`

	// 首次登记时报给 hub 的设备名（install 脚本的 --name）。只在用令牌 / 注册码登记时发送；
	// hub 只在这台还没有名字时采用，之后商家在后台改名为准。
	Name string `yaml:"name,omitempty"`

	// Persistent cache dir for model weights. Per-template subdirs get
	// mounted into containers as the template requests.
	CacheDir string `yaml:"cache_dir"`

	// Soft cap on disk used by the cache. LRU eviction kicks in above this.
	CacheMaxGB int `yaml:"cache_max_gb"`

	// Heartbeat cadence (seconds). Server marks us offline after >60s gap.
	HeartbeatSeconds int `yaml:"heartbeat_seconds"`

	// Idle detection window in seconds — a GPU must be continuously idle for
	// this long before we report it as available.
	IdleWindowSeconds int `yaml:"idle_window_seconds"`

	// Runtime mode: "docker" (real GPU), "macos" (whole-Mac rental) or "mock" (dry-run, for control-plane tests).
	Runtime string `yaml:"runtime"`

	// macos 模式下是否允许在虚拟机里出租。默认 false：个人商家必须整机出租；
	// 只有 API 平台的虚拟机和我们自己的测试虚拟机才打开。
	AllowVirtual bool `yaml:"allow_virtual"`

	// macos 模式：整机租户是不是管理员。不写 = true（2026-12-05 起整机租户默认是管理员）；
	// 商家写 mac_tenant_admin: false 并重启 agent 就只建普通账号。用指针区分「没写」和「写了 false」。
	MacTenantAdmin *bool `yaml:"mac_tenant_admin,omitempty"`

	// Optional persistent agent id. If blank, a new uuid is generated on
	// first run and written back to this file so subsequent starts keep the
	// same p2p_agent row.
	AgentID string `yaml:"agent_id"`
}

// Defaults used when the config file omits a field.
func Defaults() Config {
	return Config{
		HubURL:            "wss://cloudgpu.app/api/p2p/ws",
		CacheDir:          "/var/cache/cloudgpu-data",
		CacheMaxGB:        200,
		HeartbeatSeconds:  15,
		IdleWindowSeconds: 60,
		Runtime:           "docker",
	}
}

// TenantAdmin：整机租户是不是管理员（没写配置时为 true）。
func (c *Config) TenantAdmin() bool {
	return c.MacTenantAdmin == nil || *c.MacTenantAdmin
}

// Load reads the yaml file at path, filling defaults for missing fields.
// Returns an error if the file is missing, unreadable, or lacks a credential
// (supplier_token / enroll_key / agent_secret 至少一个).
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	cfg := Defaults()
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.SupplierToken == "" && cfg.EnrollKey == "" && cfg.AgentSecret == "" {
		return nil, fmt.Errorf("one of supplier_token, enroll_key or agent_secret is required in %s", path)
	}
	if cfg.AgentSecret != "" && cfg.AgentID == "" {
		// 凭据是绑在 agent_id 上的：没有 agent_id 的凭据连不上，宁可现在说清楚
		return nil, fmt.Errorf("agent_secret without agent_id in %s: re-run the install command to enroll this device again", path)
	}
	return &cfg, nil
}

// Save writes the config back to disk. Used only to persist a newly
// generated agent_id so restarts keep the same identity.
func Save(path string, cfg *Config) error {
	out, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, out, 0o600)
}

// SaveCredential 把 hub 下发的设备凭据写回配置文件：写入 agent_secret（和 agent_id），
// 删掉 supplier_token / enroll_key。在原文件的 YAML 节点上改，保留其它键、顺序和注释，
// 不会把命令行的临时覆盖（--runtime 之类）写进去。原子写（同目录临时文件 + fsync + rename），权限 0600。
func SaveCredential(path, agentID, secret string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("%s is not a yaml mapping", path)
	}
	m := doc.Content[0]
	removeKey(m, "supplier_token")
	removeKey(m, "enroll_key")
	setKey(m, "agent_id", agentID)
	setKey(m, "agent_secret", secret)
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, out, 0o600)
}

func removeKey(m *yaml.Node, key string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			i -= 2
		}
	}
}

func setKey(m *yaml.Node, key, value string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value, Style: yaml.DoubleQuotedStyle}
			return
		}
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value, Style: yaml.DoubleQuotedStyle})
}

// WriteFileAtomic 先写同目录下的临时文件（权限 perm）、fsync，再 rename 覆盖目标，最后 fsync 目录。
// 写到一半断电 / 被杀，原文件保持原样，不会留下半个配置（半个配置 = 令牌删了、凭据没写进去，这台机器就再也连不上）。
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}
