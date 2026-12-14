package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config mirrors the original appsettings.json: keys are case-insensitive (Go's JSON
// decoding ignores case anyway).
type Config struct {
	Database struct {
		Provider string `json:"provider"`
		Path     string `json:"path"`
		SeedXlsx string `json:"seedXlsx"`
	} `json:"database"`
	ConnectionStrings struct {
		Postgres string `json:"postgres"`
	} `json:"connectionStrings"`
	Kestrel struct {
		Host string `json:"host"`
	} `json:"kestrel"`
	Ports struct {
		Public int `json:"public"`
		Admin  int `json:"admin"`
	} `json:"ports"`
	StaticFiles struct {
		UserDir  string `json:"userDir"`
		AdminDir string `json:"adminDir"`
	} `json:"staticFiles"`
	Jwt struct {
		Secret string `json:"secret"`
	} `json:"jwt"`
	// Web.Mode: go=server renders the user site directly (default); static=serve the
	// wwwroot-user static site.
	// Web.AdminMode: same, but for the admin site (/console)
	Web struct {
		Mode      string `json:"mode"`
		AdminMode string `json:"adminMode"`
	} `json:"web"`
	BatchEnrich struct {
		MaxItems      int `json:"maxItems"`
		MinIntervalMs int `json:"minIntervalMs"`
	} `json:"batchEnrich"`
	Security struct {
		// CookieSecure forces Secure cookies (set true behind an HTTPS reverse proxy).
		// When unset, it is decided from r.TLS; with BehindProxy enabled, X-Forwarded-Proto is trusted.
		CookieSecure bool `json:"cookieSecure"`
		BehindProxy  bool `json:"behindProxy"`
		// TrustedProxies lists proxy IPs or CIDRs allowed to rewrite X-Real-IP / X-Forwarded-For.
		// When empty, only loopback is trusted; with BehindProxy=false, proxy headers are never trusted.
		TrustedProxies []string `json:"trustedProxies"`
	} `json:"security"`
}

// LoadConfig reads config.json (optional); environment variables override, and defaults
// match appsettings.json.
func LoadConfig(path string) (*Config, error) {
	c := &Config{}
	// Defaults
	c.Database.Provider = "sqlite"
	c.Database.Path = "data/durlinks.db"
	c.Kestrel.Host = "localhost"
	c.Ports.Public = 8789
	c.Ports.Admin = 8788
	c.StaticFiles.UserDir = "wwwroot-user"
	c.StaticFiles.AdminDir = "wwwroot-admin"
	c.Web.Mode = "go"
	c.Web.AdminMode = "go"
	c.BatchEnrich.MaxItems = 200000
	c.BatchEnrich.MinIntervalMs = 100

	if path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(stripBOM(raw), c); err != nil {
				return nil, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}

	// Environment overrides: only the DURLINKS_* prefix is recognized
	env := func(keys ...string) (string, bool) {
		for _, k := range keys {
			if v, ok := os.LookupEnv(k); ok && v != "" {
				return v, true
			}
		}
		return "", false
	}
	if v, ok := env("DURLINKS_DB_PROVIDER"); ok {
		c.Database.Provider = v
	}
	if v, ok := env("DURLINKS_DB_PATH"); ok {
		c.Database.Path = v
	}
	if v, ok := env("DURLINKS_SEED_XLSX"); ok {
		c.Database.SeedXlsx = v
	}
	if v, ok := env("DURLINKS_POSTGRES"); ok {
		c.ConnectionStrings.Postgres = v
	}
	if v, ok := env("DURLINKS_HOST"); ok {
		c.Kestrel.Host = v
	}
	if v, ok := env("DURLINKS_PORT_PUBLIC"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			c.Ports.Public = n
		}
	}
	if v, ok := env("DURLINKS_PORT_ADMIN"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			c.Ports.Admin = n
		}
	}
	if v, ok := env("DURLINKS_JWT_SECRET"); ok {
		c.Jwt.Secret = v
	}
	if v, ok := env("DURLINKS_STATIC_USER"); ok {
		c.StaticFiles.UserDir = v
	}
	if v, ok := env("DURLINKS_STATIC_ADMIN"); ok {
		c.StaticFiles.AdminDir = v
	}
	if v, ok := env("DURLINKS_COOKIE_SECURE"); ok {
		c.Security.CookieSecure = strings.EqualFold(v, "true") || v == "1"
	}
	if v, ok := env("DURLINKS_BEHIND_PROXY"); ok {
		c.Security.BehindProxy = strings.EqualFold(v, "true") || v == "1"
	}
	if v, ok := env("DURLINKS_TRUSTED_PROXIES"); ok {
		for _, part := range strings.Split(v, ",") {
			if s := strings.TrimSpace(part); s != "" {
				c.Security.TrustedProxies = append(c.Security.TrustedProxies, s)
			}
		}
	}

	c.Database.Provider = strings.ToLower(strings.TrimSpace(c.Database.Provider))
	if c.Database.Provider == "" {
		c.Database.Provider = "sqlite"
	}

	// User/admin render modes are independent: default go (server-rendered);
	// fall back to serving wwwroot-user / wwwroot-admin only when explicitly set to static
	c.Web.Mode = strings.ToLower(strings.TrimSpace(c.Web.Mode))
	c.Web.AdminMode = strings.ToLower(strings.TrimSpace(c.Web.AdminMode))
	if c.Web.Mode != "static" {
		c.Web.Mode = "go"
	}
	if c.Web.AdminMode != "static" {
		c.Web.AdminMode = "go"
	}
	return c, nil
}

// IsPlaceholderSecret reports whether the secret is empty or still a sample placeholder.
func IsPlaceholderSecret(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	up := strings.ToUpper(s)
	return strings.Contains(up, "CHANGE_ME") || strings.HasPrefix(strings.ToLower(s), "dev-")
}

// EnsureJWTSecret validates and completes the JWT secret so a release package runs
// right after extraction.
//
// Rules:
//   - Configured, >=32 chars and no placeholder: used as-is;
//   - Unset / still CHANGE_ME or dev- placeholder: generate a 48-char random secret and
//     best-effort write it back to the config file (appsettings.json is created on first
//     run), returning the actual path written;
//   - Configured but <32 chars and not a placeholder: return an error; never silently
//     replace a weak secret written by the user.
func EnsureJWTSecret(cfg *Config, cfgPath, baseDir string) (secret string, writtenTo string, err error) {
	secret = strings.TrimSpace(cfg.Jwt.Secret)
	if !IsPlaceholderSecret(secret) {
		if len(secret) < 32 {
			return "", "", fmt.Errorf("Jwt.Secret 只有 %d 位，至少需要 32 位（可用 openssl rand -base64 48 生成）", len(secret))
		}
		return secret, "", nil
	}

	secret = randomSecret(48)
	p, perr := persistJWTSecret(cfgPath, baseDir, secret)
	if perr != nil {
		// If the directory is read-only (e.g. installed under Program Files), degrade to
		// a secret valid only for this run. Never propagate the error upward: the caller
		// would log.Fatalf, meaning "cannot start at all when installed to a read-only dir".
		log.Printf("警告：JWT 密钥无法写入配置文件（%v）；本次运行使用临时密钥，重启后登录态会失效", perr)
		cfg.Jwt.Secret = secret
		return secret, "", nil
	}
	cfg.Jwt.Secret = secret
	return secret, p, nil
}

// persistJWTSecret writes the secret to the config file; when the file does not exist,
// a new one is created with release-package defaults.
func persistJWTSecret(cfgPath, baseDir, secret string) (string, error) {
	target := cfgPath
	if target == "" {
		target = filepath.Join(baseDir, "appsettings.json")
	}

	conf := map[string]any{}
	raw, rerr := os.ReadFile(target)
	switch {
	case rerr == nil:
		if err := json.Unmarshal(stripBOM(raw), &conf); err != nil {
			return "", fmt.Errorf("配置文件 %s 不是合法 JSON: %w", target, err)
		}
	case os.IsNotExist(rerr):
		// First run: write a copy with appsettings.example.json defaults so the user
		// has a reference to edit
		conf["database"] = map[string]any{"provider": "sqlite", "path": "data/durlinks.db"}
		// Default loopback only (same as LoadConfig defaults): exposing the
		// admin port publicly must be an explicit operator choice.
		conf["kestrel"] = map[string]any{"host": "localhost"}
		conf["ports"] = map[string]any{"public": 8789, "admin": 8788}
		conf["web"] = map[string]any{"mode": "go", "adminMode": "go"}
	default:
		return "", rerr
	}

	key := findKeyFold(conf, "jwt")
	var jwt map[string]any
	if key != "" {
		jwt, _ = conf[key].(map[string]any)
	}
	if jwt == nil {
		jwt = map[string]any{}
		if key == "" {
			key = "jwt"
		}
	}
	// Key names are case-insensitive: an existing "Secret" key must be edited in place,
	// otherwise a duplicate lowercase key would be introduced.
	secretKey := findKeyFold(jwt, "secret")
	if secretKey == "" {
		secretKey = "secret"
	}
	jwt[secretKey] = secret
	conf[key] = jwt

	out, err := json.MarshalIndent(conf, "", "  ")
	if err != nil {
		return "", err
	}
	out = append(out, '\n')

	// Atomic write: write a temp file first, then rename, to avoid leaving a half-written
	// config after an interruption.
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return "", err
	}
	// On Windows os.Chmod does not write ACLs; the JWT secret must be hardened the same
	// way as the initial admin password.
	if err := restrictPrivatePath(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := restrictPrivatePath(target, 0o600); err != nil {
		return "", err
	}
	return target, nil
}

// findKeyFold looks up a key case-insensitively in a JSON object and returns the original
// key name (empty if not found).
// The config file may spell the key either "Jwt" or "jwt"; edits must reuse the original
// key to avoid duplicate keys.
func findKeyFold(m map[string]any, name string) string {
	if _, ok := m[name]; ok {
		return name
	}
	for k := range m {
		if strings.EqualFold(k, name) {
			return k
		}
	}
	return ""
}

// stripBOM removes the BOM Notepad may write when saving UTF-8; otherwise JSON decoding fails.
func stripBOM(b []byte) []byte {
	return bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
}

// ResolvePath resolves relative paths against the base directory (the original used
// ContentRoot as the base).
func ResolvePath(base, p string) string {
	if p == "" {
		return p
	}
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(base, p)
}
