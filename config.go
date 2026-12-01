package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ConfigDir 记录 login.json 所在目录，下载产物默认落在它旁边。
var ConfigDir = "."

type Config struct {
	Accounts map[string]LoginInfo `json:"accounts"`
	General  GeneralConfig        `json:"general"`
}

type LoginInfo struct {
	Email       string `json:"email"`
	Password    string `json:"password"`
	PasswordEnv string `json:"password_env"`
	Server      string `json:"server"`
	Port        int    `json:"port"`
}

// ResolvePassword 优先取环境变量，避免把授权码写进磁盘。
func (l LoginInfo) ResolvePassword() (string, error) {
	if l.PasswordEnv != "" {
		if v := strings.TrimSpace(os.Getenv(l.PasswordEnv)); v != "" {
			return v, nil
		}
		return "", fmt.Errorf("环境变量 %s 未设置或为空", l.PasswordEnv)
	}
	if strings.TrimSpace(l.Password) != "" {
		return l.Password, nil
	}
	return "", errors.New("账户既没有 password 也没有 password_env")
}

func (l LoginInfo) HasPlaintextPassword() bool {
	return l.PasswordEnv == "" && strings.TrimSpace(l.Password) != ""
}

type ReadingConfig struct {
	Mode          string `json:"mode"`
	TyporaPath    string `json:"typora_path"`
	Format        string `json:"format"`
	ReuseExisting *bool  `json:"reuse_existing"`
	CacheTTLHours int    `json:"cache_ttl_hours"`
}

func (r ReadingConfig) Reuse() bool {
	return r.ReuseExisting == nil || *r.ReuseExisting
}

type GeneralConfig struct {
	DefaultLimit    int           `json:"default_limit"`
	PageSize        int           `json:"page_size"`
	CacheTimeout    int           `json:"cache_timeout"`
	AutoMarkRead    *bool         `json:"auto_mark_read"`
	ConfirmDelete   *bool         `json:"confirm_delete"`
	MaxBodySize     int           `json:"max_body_size"`
	ConnectionRetry int           `json:"connection_retry"`
	DialTimeoutSec  int           `json:"dial_timeout_sec"`
	OpTimeoutSec    int           `json:"op_timeout_sec"`
	DownloadDir     string        `json:"download_dir"`
	Reading         ReadingConfig `json:"reading"`
}

func (g GeneralConfig) AutoMarkReadEnabled() bool {
	return g.AutoMarkRead == nil || *g.AutoMarkRead
}

func (g GeneralConfig) ConfirmDeleteEnabled() bool {
	return g.ConfirmDelete == nil || *g.ConfirmDelete
}

func (g GeneralConfig) ResolveDownloadDir() string {
	dir := strings.TrimSpace(g.DownloadDir)
	if dir == "" {
		dir = filepath.Join(ConfigDir, "downloads")
	} else if !filepath.IsAbs(dir) {
		dir = filepath.Join(ConfigDir, dir)
	}
	return dir
}

func locateConfig() (string, error) {
	if p := strings.TrimSpace(os.Getenv("EMAIL_GO_CONFIG")); p != "" {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return filepath.Abs(p)
		}
		return "", fmt.Errorf("EMAIL_GO_CONFIG 指向的文件不存在: %s", p)
	}

	candidates := []string{"login.json"}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "login.json"))
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return filepath.Abs(p)
		}
	}
	return "", fmt.Errorf("未找到 login.json（已尝试: %s）", strings.Join(candidates, ", "))
}

// ConfigPath 记录本次加载的配置文件绝对路径，运行时回写（如更新授权码）要用。
var ConfigPath string

func loadConfig() (*Config, error) {
	path, err := locateConfig()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s 失败: %w", path, err)
	}

	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("%s 不是合法 JSON: %w", path, err)
	}
	ConfigDir = filepath.Dir(path)
	ConfigPath = path
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// saveConfig 原子地回写 login.json：先备份旧文件，再写临时文件并改名，
// 避免写到一半断电把用户仅有的凭据文件写坏。
func saveConfig(cfg *Config) error {
	path := ConfigPath
	if path == "" {
		return errors.New("配置路径未知，无法保存")
	}
	if data, err := os.ReadFile(path); err == nil {
		_ = os.WriteFile(path+".bak", data, 0o600)
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化配置失败: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("替换配置文件失败: %w", err)
	}
	return nil
}

func (c *Config) applyDefaults() {
	g := &c.General
	if g.DefaultLimit <= 0 {
		g.DefaultLimit = 20
	}
	if g.PageSize <= 0 {
		g.PageSize = 10
	}
	if g.CacheTimeout <= 0 {
		g.CacheTimeout = 120
	}
	if g.MaxBodySize <= 0 {
		g.MaxBodySize = 512
	}
	if g.DialTimeoutSec <= 0 {
		g.DialTimeoutSec = 10
	}
	if g.OpTimeoutSec <= 0 {
		g.OpTimeoutSec = 60
	}
	if g.Reading.Mode == "" {
		g.Reading.Mode = "inline"
	}
	if g.Reading.Format == "" {
		g.Reading.Format = "markdown"
	}
	if g.Reading.CacheTTLHours <= 0 {
		g.Reading.CacheTTLHours = 24
	}
	g.Reading.Mode = strings.ToLower(strings.TrimSpace(g.Reading.Mode))
}

func (c *Config) validate() error {
	if len(c.Accounts) == 0 {
		return errors.New("配置里没有任何邮箱账户")
	}
	for name, acc := range c.Accounts {
		if strings.TrimSpace(acc.Email) == "" {
			return fmt.Errorf("账户 %q 缺少 email", name)
		}
		if strings.TrimSpace(acc.Server) == "" {
			return fmt.Errorf("账户 %q 缺少 server", name)
		}
		if acc.Port == 0 {
			c.Accounts[name] = LoginInfo{
				Email: acc.Email, Password: acc.Password, PasswordEnv: acc.PasswordEnv,
				Server: acc.Server, Port: 993,
			}
		}
	}
	if c.General.Reading.Mode == "typora" && strings.TrimSpace(c.General.Reading.TyporaPath) == "" {
		return errors.New("reading.mode=typora 但没有配置 typora_path")
	}
	return nil
}
