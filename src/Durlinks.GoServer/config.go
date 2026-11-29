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

// Config 对齐原 appsettings.json：键名大小写不敏感（Go 的 json 解码本就忽略大小写）。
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
	// Web.Mode: go=服务端直接渲染用户端（默认）；static=托管 wwwroot-user 静态站
	// Web.AdminMode: 同上，作用于管理端（/console）
	Web struct {
		Mode      string `json:"mode"`
		AdminMode string `json:"adminMode"`
	} `json:"web"`
	BatchEnrich struct {
		MaxItems      int `json:"maxItems"`
		MinIntervalMs int `json:"minIntervalMs"`
	} `json:"batchEnrich"`
	Security struct {
		// CookieSecure 强制下发 Secure cookie（HTTPS 反代场景设为 true）。
		// 缺省时按 r.TLS 判断；BehindProxy 开启后信任 X-Forwarded-Proto。
		CookieSecure bool `json:"cookieSecure"`
		BehindProxy  bool `json:"behindProxy"`
		// TrustedProxies 是允许改写 X-Real-IP / X-Forwarded-For 的代理 IP 或 CIDR。
		// 为空时只信任回环地址；BehindProxy=false 时一律不信任代理头。
		TrustedProxies []string `json:"trustedProxies"`
	} `json:"security"`
}

// LoadConfig 读取 config.json（可选），环境变量优先覆盖，缺省值与 appsettings.json 一致。
func LoadConfig(path string) (*Config, error) {
	c := &Config{}
	// 默认值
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

	// 环境变量覆盖：只认 DURLINKS_* 前缀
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

	// 用户端 / 管理端渲染模式各自独立：默认 go（服务端直出）；
	// 显式写 static 才回退到托管 wwwroot-user / wwwroot-admin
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

// IsPlaceholderSecret 判断密钥是否为空或仍是示例占位符。
func IsPlaceholderSecret(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	up := strings.ToUpper(s)
	return strings.Contains(up, "CHANGE_ME") || strings.HasPrefix(strings.ToLower(s), "dev-")
}

// EnsureJWTSecret 校验并补齐 JWT 密钥，让发布包解压即可运行。
//
// 规则：
//   - 已配置且 >=32 位、不含占位符：原样使用；
//   - 未配置 / 仍是 CHANGE_ME、dev- 占位符：生成 48 位随机密钥，并尽力写回配置文件
//     （首次运行会就地创建 appsettings.json），返回实际落盘路径；
//   - 已配置但不足 32 位且不是占位符：报错，不悄悄替换用户写下的弱密钥。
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
		// 目录只读（如装在 Program Files）时退化为仅本次运行有效。
		// 这里绝不能把错误往上抛：上层会 log.Fatalf，等于"装到只读目录就起不来"。
		log.Printf("警告：JWT 密钥无法写入配置文件（%v）；本次运行使用临时密钥，重启后登录态会失效", perr)
		cfg.Jwt.Secret = secret
		return secret, "", nil
	}
	cfg.Jwt.Secret = secret
	return secret, p, nil
}

// persistJWTSecret 把密钥写入配置文件；文件不存在时按发布包默认值新建一份。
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
		// 首次运行：按发布包 appsettings.example.json 的默认值落一份，便于用户对照修改
		conf["database"] = map[string]any{"provider": "sqlite", "path": "data/durlinks.db"}
		conf["kestrel"] = map[string]any{"host": "0.0.0.0"}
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
	// 键名大小写不敏感：原文件的 "Secret" 必须就地改，否则会多出一个同名小写键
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

	// 原子写：先写临时文件再替换，避免中断时留下半截配置
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return "", err
	}
	// Windows 上 os.Chmod 不写 ACL；JWT 密钥必须和初始口令同一收紧口径。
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

// findKeyFold 在 JSON 对象里按大小写不敏感查键，返回原始键名（找不到返回空）。
// 配置文件既可能写成 "Jwt" 也可能写成 "jwt"，改写时必须沿用原键，避免出现重复键。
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

// stripBOM 去掉 Notepad 保存 UTF-8 时可能写入的 BOM，否则 json 解码会失败。
func stripBOM(b []byte) []byte {
	return bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
}

// ResolvePath 相对路径按基准目录解析（原实现以 ContentRoot 为基准）。
func ResolvePath(base, p string) string {
	if p == "" {
		return p
	}
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(base, p)
}
