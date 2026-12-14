package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Works out of the box: with no config file present, auto-generates appsettings.json + a random secret
func TestEnsureJWTSecretCreatesConfig(t *testing.T) {
	dir := t.TempDir()
	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	secret, path, err := EnsureJWTSecret(cfg, "", dir)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if len(secret) != 48 {
		t.Fatalf("密钥长度应为 48，实际 %d", len(secret))
	}
	if path != filepath.Join(dir, "appsettings.json") {
		t.Fatalf("落盘路径不对: %s", path)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var conf map[string]any
	if err := json.Unmarshal(raw, &conf); err != nil {
		t.Fatalf("生成的配置不是合法 JSON: %v", err)
	}
	jwt, _ := conf["jwt"].(map[string]any)
	if jwt["secret"] != secret {
		t.Fatalf("文件里的密钥与返回值不一致: %v", jwt["secret"])
	}
	if _, ok := conf["database"]; !ok {
		t.Fatal("缺少 database 段")
	}
	if _, ok := conf["ports"]; !ok {
		t.Fatal("缺少 ports 段")
	}
	kestrel, _ := conf["kestrel"].(map[string]any)
	if kestrel["host"] != "localhost" {
		t.Fatalf("首次生成配置应默认只监听回环 localhost，实际 %v", kestrel["host"])
	}
}

// Existing config with only a placeholder: replace in place, keeping other keys intact
func TestEnsureJWTSecretReplacesPlaceholder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "appsettings.json")
	src := `{"Kestrel":{"Host":"127.0.0.1"},"Jwt":{"Secret":"CHANGE_ME_openssl_rand_base64_48"},"Security":{"BehindProxy":true}}`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	secret, written, err := EnsureJWTSecret(cfg, path, dir)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if written != path {
		t.Fatalf("应写回原文件，实际 %q", written)
	}

	raw, _ := os.ReadFile(path)
	var conf map[string]any
	json.Unmarshal(raw, &conf)
	if findKeyFold(conf, "jwt") != "Jwt" {
		t.Fatalf("应沿用原键 Jwt，实际键: %v", conf)
	}
	jwt, _ := conf["Jwt"].(map[string]any)
	if len(jwt) != 1 || jwt["Secret"] != secret {
		t.Fatalf("密钥未就地写回: %v", jwt)
	}
	sec, _ := conf["Security"].(map[string]any)
	if sec["BehindProxy"] != true {
		t.Fatalf("其他配置被破坏: %v", conf)
	}
	if cfg.Jwt.Secret != secret {
		t.Fatal("配置对象里的密钥未同步")
	}
}

// A compliant secret is used as-is; the file is left untouched
func TestEnsureJWTSecretKeepsValidSecret(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "appsettings.json")
	valid := strings.Repeat("a1b2c3d4", 5) // 40 chars
	if err := os.WriteFile(path, []byte(`{"jwt":{"secret":"`+valid+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	secret, written, err := EnsureJWTSecret(cfg, path, dir)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if secret != valid || written != "" {
		t.Fatalf("合规密钥不应被替换: %q %q", secret, written)
	}
}

// An explicitly written short secret is an operator error; it must error out rather than be silently replaced
func TestEnsureJWTSecretRejectsShortSecret(t *testing.T) {
	cfg, _ := LoadConfig("")
	cfg.Jwt.Secret = "only-16-chars!!"
	if _, _, err := EnsureJWTSecret(cfg, "", t.TempDir()); err == nil {
		t.Fatal("短密钥应报错")
	}
}

// Configs saved as UTF-8 with BOM by Notepad must still be readable
func TestLoadConfigWithBOM(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "appsettings.json")
	body := []byte(`{"ports":{"public":9000,"admin":9001}}`)
	if err := os.WriteFile(path, append([]byte{0xEF, 0xBB, 0xBF}, body...), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("带 BOM 的配置应当能读: %v", err)
	}
	if cfg.Ports.Public != 9000 || cfg.Ports.Admin != 9001 {
		t.Fatalf("端口解析失败: %+v", cfg.Ports)
	}
}
