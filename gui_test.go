package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// 更新授权码会重写 login.json：必须能读回、且旧文件有备份，不能把凭据写坏。
func TestSaveConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "login.json")

	cfg := &Config{
		Accounts: map[string]LoginInfo{
			"demo": {Email: "demo@example.com", Server: "imap.example.com", Port: 993, Password: "old-secret"},
		},
	}
	seed, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, seed, 0o600); err != nil {
		t.Fatal(err)
	}

	oldPath := ConfigPath
	ConfigPath = path
	defer func() { ConfigPath = oldPath }()

	acc := cfg.Accounts["demo"]
	acc.Password = "new-secret"
	acc.PasswordEnv = ""
	cfg.Accounts["demo"] = acc

	if err := saveConfig(cfg); err != nil {
		t.Fatalf("saveConfig 失败: %v", err)
	}

	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Fatalf("旧配置没有备份: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got Config
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("写回的 JSON 不合法: %v", err)
	}
	if got.Accounts["demo"].Password != "new-secret" {
		t.Fatalf("授权码没有写回，得到 %q", got.Accounts["demo"].Password)
	}
	if got.Accounts["demo"].PasswordEnv != "" {
		t.Fatal("password_env 应该被清空，否则环境变量会覆盖新授权码")
	}

	// 临时文件不能残留
	if _, err := os.Stat(path + ".tmp"); err == nil {
		t.Fatal("临时文件没有清理")
	}
}

func TestIsAuthError(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{"imap: LOGIN failed: AUTHENTICATIONFAILED service unavailable", true},
		{"Invalid credentials (Failure)", true},
		{"login failed", true},
		{"dial tcp 1.2.3.4:993: i/o timeout", false},
		{"no such mailbox", false},
	}
	for _, c := range cases {
		got := isAuthError(errString(c.msg))
		if got != c.want {
			t.Errorf("isAuthError(%q) = %v, 期望 %v", c.msg, got, c.want)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }
