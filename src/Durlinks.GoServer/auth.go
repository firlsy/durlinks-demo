package main

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ======================= 口令哈希（带参数，可按强度渐进升级） =======================

const (
	// pbkdf2Iterations 是新建哈希使用的迭代次数（OWASP 2023 建议值）。
	// 老库里 10 万次的哈希仍可验证，登录成功时会自动按这个强度重算一次。
	pbkdf2Iterations = 600_000
	pbkdf2KeyLen     = 32
	// passwordAlgo 标识新格式；不带前缀的 "salt:hash" 是历史格式，按 legacyIterations 验证。
	passwordAlgo     = "pbkdf2-sha256"
	legacyIterations = 100_000
	// 存储里的迭代次数来自数据库，异常大值会让单次登录吃满 CPU；
	// 这里设一个硬上限，超限直接判为无效哈希。
	pbkdf2MaxIterations = 1_000_000
	pbkdf2MaxKeyLen     = 1024
)

func pbkdf2SHA256(password string, salt []byte, iter, keyLen int) []byte {
	key, err := pbkdf2.Key(sha256.New, password, salt, iter, keyLen)
	if err != nil {
		// iter/keyLen 都是常量，正常不会失败；真失败就返回 nil，让校验必然不通过
		return nil
	}
	return key
}

// HashPassword 输出 "pbkdf2-sha256$<iter>$<saltB64>$<hashB64>"。
// 参数随哈希一起存，将来再提高强度时老口令仍能验证。
func HashPassword(password string) string {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	sum := pbkdf2SHA256(password, salt, pbkdf2Iterations, pbkdf2KeyLen)
	return fmt.Sprintf("%s$%d$%s$%s", passwordAlgo, pbkdf2Iterations,
		base64.StdEncoding.EncodeToString(salt), base64.StdEncoding.EncodeToString(sum))
}

// VerifyPassword 校验口令，并告知是否需要按当前强度重新哈希。
// 调用方（登录）在成功后就地升级，用户无感知地完成迁移。
func VerifyPassword(password, stored string) (ok bool, needsRehash bool) {
	stored = strings.TrimSpace(stored)
	if stored == "" {
		return false, false
	}

	// 新格式：pbkdf2-sha256$iter$salt$hash
	if strings.HasPrefix(stored, passwordAlgo+"$") {
		parts := strings.Split(stored, "$")
		if len(parts) != 4 {
			return false, false
		}
		iter, err := strconv.Atoi(parts[1])
		if err != nil || iter <= 0 || iter > pbkdf2MaxIterations {
			return false, false
		}
		salt, err1 := base64.StdEncoding.DecodeString(parts[2])
		expected, err2 := base64.StdEncoding.DecodeString(parts[3])
		if err1 != nil || err2 != nil || len(salt) == 0 || len(expected) == 0 || len(expected) > pbkdf2MaxKeyLen {
			return false, false
		}
		actual := pbkdf2SHA256(password, salt, iter, len(expected))
		if subtle.ConstantTimeCompare(expected, actual) != 1 {
			return false, false
		}
		return true, iter < pbkdf2Iterations || len(expected) != pbkdf2KeyLen
	}

	// 历史格式：base64(salt):base64(hash)，固定 10 万次
	parts := strings.Split(stored, ":")
	if len(parts) != 2 {
		return false, false
	}
	salt, err1 := base64.StdEncoding.DecodeString(parts[0])
	expected, err2 := base64.StdEncoding.DecodeString(parts[1])
	if err1 != nil || err2 != nil || len(salt) == 0 || len(expected) == 0 {
		return false, false
	}
	actual := pbkdf2SHA256(password, salt, legacyIterations, len(expected))
	if subtle.ConstantTimeCompare(expected, actual) != 1 {
		return false, false
	}
	return true, true
}

// verifyPassword 校验口令，校验通过时把旧强度的哈希就地升级。
// 只改 PasswordHash，不碰 TokenVersion：用户无感知，当前登录继续有效。
// 升级失败只记日志，不能让一次本来正确的登录因为写库失败而被拒绝。
func (a *App) verifyPassword(user *User, password string) bool {
	if user == nil {
		return false
	}
	ok, needsRehash := VerifyPassword(password, user.PasswordHash)
	if !ok {
		return false
	}
	if needsRehash {
		newHash := HashPassword(password)
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "PasswordHash" = ? WHERE "Id" = ? AND "PasswordHash" = ?`),
			newHash, user.ID, user.PasswordHash); err != nil {
			a.logf("口令哈希升级失败（用户 %d）：%v", user.ID, err)
		} else {
			user.PasswordHash = newHash
		}
	}
	return true
}

// ======================= JWT (HS256) =======================

type JWTClaims struct {
	Issuer       string `json:"iss"`
	Audience     string `json:"aud"`
	ExpiresAt    int64  `json:"exp"`
	IssuedAt     int64  `json:"iat"`
	NameID       string `json:"nameid"`
	UniqueName   string `json:"unique_name"`
	Role         string `json:"role"`
	TokenVersion int    `json:"tv"`
}

type Auth struct {
	secret []byte
}

func NewAuth(secret string) *Auth { return &Auth{secret: []byte(secret)} }

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (a *Auth) IssueToken(u *User) string {
	now := time.Now().UTC()
	claims := JWTClaims{
		Issuer:       "durlinks",
		Audience:     "durlinks-admin",
		ExpiresAt:    now.Add(12 * time.Hour).Unix(),
		IssuedAt:     now.Unix(),
		NameID:       strconv.Itoa(u.ID),
		UniqueName:   u.Username,
		Role:         u.Role.String(),
		TokenVersion: u.TokenVersion,
	}
	header := b64url([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload, _ := json.Marshal(claims)
	body := header + "." + b64url(payload)
	mac := hmac.New(sha256.New, a.secret)
	mac.Write([]byte(body))
	return body + "." + b64url(mac.Sum(nil))
}

var errInvalidToken = errors.New("令牌无效或已过期")

func (a *Auth) ParseToken(token string) (*JWTClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errInvalidToken
	}
	mac := hmac.New(sha256.New, a.secret)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	expected := mac.Sum(nil)
	got, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || subtle.ConstantTimeCompare(expected, got) != 1 {
		return nil, errInvalidToken
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errInvalidToken
	}
	var claims JWTClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, errInvalidToken
	}
	if claims.Issuer != "durlinks" || claims.Audience != "durlinks-admin" {
		return nil, errInvalidToken
	}
	if claims.ExpiresAt == 0 || time.Now().Unix() >= claims.ExpiresAt {
		return nil, errInvalidToken
	}
	return &claims, nil
}

// ======================= TOTP (RFC 6238, SHA1/6 位/30 秒) =======================

func base32Encode(data []byte) string {
	return strings.TrimRight(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(data), "=")
}

func base32Decode(s string) ([]byte, error) {
	s = strings.ToUpper(strings.TrimRight(strings.TrimSpace(s), "="))
	return base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
}

func GenerateMfaSecret() string {
	b := make([]byte, 20)
	_, _ = rand.Read(b)
	return base32Encode(b)
}

func BuildOtpAuthURI(username, secret string) string {
	label := urlEscape("Durlinks:" + username)
	return fmt.Sprintf("otpauth://totp/%s?secret=%s&issuer=Durlinks&algorithm=SHA1&digits=6&period=30", label, secret)
}

func urlEscape(s string) string {
	// 与 Uri.EscapeDataString 对齐：保留 -_.!~*'() 之外的字符都转义
	var b strings.Builder
	for _, c := range []byte(s) {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '!' || c == '~' || c == '*' || c == '\'' || c == '(' || c == ')' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func computeTOTP(secret string, counter int64) string {
	key, err := base32Decode(secret)
	if err != nil || len(key) == 0 {
		return ""
	}
	var buf [8]byte
	for i := 7; i >= 0; i-- {
		buf[i] = byte(counter & 0xFF)
		counter >>= 8
	}
	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0F
	bin := (int(sum[offset])&0x7F)<<24 | int(sum[offset+1])<<16 | int(sum[offset+2])<<8 | int(sum[offset+3])
	return fmt.Sprintf("%06d", bin%1000000)
}

// VerifyTotp 允许前后 30 秒窗口。
func VerifyTotp(secret, code string) bool {
	secret = strings.TrimSpace(secret)
	code = strings.TrimSpace(code)
	if secret == "" || code == "" {
		return false
	}
	counter := time.Now().Unix() / 30
	for delta := int64(-1); delta <= 1; delta++ {
		expected := computeTOTP(secret, counter+delta)
		if expected != "" && subtle.ConstantTimeCompare([]byte(expected), []byte(code)) == 1 {
			return true
		}
	}
	return false
}

// ======================= 图形验证码（SVG，内存存储，一次性消费） =======================

type captchaEntry struct {
	code      string
	createdAt int64
}

type CaptchaStore struct {
	mu      sync.Mutex
	store   map[string]captchaEntry
	lastGC  int64
	chars   []byte
	ttl     int64
	maxSize int
}

func NewCaptchaStore() *CaptchaStore {
	return &CaptchaStore{
		store:   map[string]captchaEntry{},
		chars:   []byte("ABCDEFGHJKLMNPQRSTUVWXYZ23456789"),
		ttl:     300,
		maxSize: 5000,
	}
}

func randomInt(max int) int {
	if max <= 0 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(max)))
	if err != nil {
		return 0
	}
	return int(n.Int64())
}

func randomToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}

// Generate 生成验证码，ticket 为空时自动生成。返回 (id, svg)。
func (c *CaptchaStore) Generate(ticket string) (string, string) {
	c.cleanupIfNeeded()
	id := ticket
	if strings.TrimSpace(id) == "" {
		id = randomToken()
	}
	code := make([]byte, 4)
	for i := range code {
		code[i] = c.chars[randomInt(len(c.chars))]
	}
	c.mu.Lock()
	c.store[id] = captchaEntry{code: string(code), createdAt: time.Now().Unix()}
	c.mu.Unlock()

	var sb strings.Builder
	sb.WriteString("<svg xmlns='http://www.w3.org/2000/svg' width='120' height='38' viewBox='0 0 120 38'>\n")
	sb.WriteString("<rect width='120' height='38' fill='#eef2ff'/>\n")
	for i := 0; i < 4; i++ {
		fmt.Fprintf(&sb, "<line x1='%d' y1='%d' x2='%d' y2='%d' stroke='#c7d2fe' stroke-width='1'/>\n",
			randomInt(120), randomInt(38), randomInt(120), randomInt(38))
	}
	colors := []string{"#1e3a8a", "#3730a3", "#0f766e", "#9a3412"}
	// 用点阵矩形画字符，不输出任何 <text> 节点。
	// 之前的实现把字符明文写在 <text> 里（只夹了几个零宽字符），脚本去掉
	// &#8203; 之类的实体就能直接读到答案，验证码等于不存在。
	for i, ch := range code {
		glyph, ok := captchaGlyphs[ch]
		if !ok {
			continue
		}
		x := 10 + i*27
		y := 4 + randomInt(6)
		color := colors[randomInt(len(colors))]
		rotate := randomInt(30) - 15
		fmt.Fprintf(&sb, "<g transform='translate(%d %d) rotate(%d 7 10)' fill='%s'>", x, y, rotate, color)
		for row := 0; row < 7; row++ {
			for col := 0; col < 5; col++ {
				if glyph[row]&(1<<uint(4-col)) == 0 {
					continue
				}
				fmt.Fprintf(&sb, "<rect x='%d' y='%d' width='2' height='3'/>", col*3, row*3)
			}
		}
		sb.WriteString("</g>")
	}
	sb.WriteString("</svg>\n")
	return id, sb.String()
}

// captchaGlyphs 是验证码用的 5x7 点阵字库：每行 5 个位，最高位是最左边一点。
// 只用系统自带的位图字形，不依赖服务器字体，也不用在响应里泄露明文。
var captchaGlyphs = map[byte][7]uint8{
	'A': {0x0E, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'B': {0x1E, 0x11, 0x11, 0x1E, 0x11, 0x11, 0x1E},
	'C': {0x0E, 0x11, 0x10, 0x10, 0x10, 0x11, 0x0E},
	'D': {0x1E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x1E},
	'E': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x1F},
	'F': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x10},
	'G': {0x0E, 0x11, 0x10, 0x17, 0x11, 0x11, 0x0F},
	'H': {0x11, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'J': {0x07, 0x02, 0x02, 0x02, 0x02, 0x12, 0x0C},
	'K': {0x11, 0x12, 0x14, 0x18, 0x14, 0x12, 0x11},
	'L': {0x10, 0x10, 0x10, 0x10, 0x10, 0x10, 0x1F},
	'M': {0x11, 0x1B, 0x15, 0x15, 0x11, 0x11, 0x11},
	'N': {0x11, 0x19, 0x15, 0x13, 0x11, 0x11, 0x11},
	'P': {0x1E, 0x11, 0x11, 0x1E, 0x10, 0x10, 0x10},
	'Q': {0x0E, 0x11, 0x11, 0x11, 0x15, 0x12, 0x0D},
	'R': {0x1E, 0x11, 0x11, 0x1E, 0x14, 0x12, 0x11},
	'S': {0x0F, 0x10, 0x10, 0x0E, 0x01, 0x01, 0x1E},
	'T': {0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
	'U': {0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	'V': {0x11, 0x11, 0x11, 0x11, 0x11, 0x0A, 0x04},
	'W': {0x11, 0x11, 0x11, 0x15, 0x15, 0x1B, 0x11},
	'X': {0x11, 0x11, 0x0A, 0x04, 0x0A, 0x11, 0x11},
	'Y': {0x11, 0x11, 0x0A, 0x04, 0x04, 0x04, 0x04},
	'Z': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x10, 0x1F},
	'2': {0x0E, 0x11, 0x01, 0x02, 0x04, 0x08, 0x1F},
	'3': {0x1F, 0x02, 0x04, 0x02, 0x01, 0x11, 0x0E},
	'4': {0x02, 0x06, 0x0A, 0x12, 0x1F, 0x02, 0x02},
	'5': {0x1F, 0x10, 0x1E, 0x01, 0x01, 0x11, 0x0E},
	'6': {0x06, 0x08, 0x10, 0x1E, 0x11, 0x11, 0x0E},
	'7': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08},
	'8': {0x0E, 0x11, 0x11, 0x0E, 0x11, 0x11, 0x0E},
	'9': {0x0E, 0x11, 0x11, 0x0F, 0x01, 0x02, 0x0C},
}

// Verify 校验并消费（一次性）。
func (c *CaptchaStore) Verify(id, code string) bool {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(code) == "" {
		return false
	}
	c.mu.Lock()
	entry, ok := c.store[id]
	if ok {
		delete(c.store, id)
	}
	c.mu.Unlock()
	if !ok {
		return false
	}
	if time.Now().Unix()-entry.createdAt > c.ttl {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(code), entry.code)
}

func (c *CaptchaStore) cleanupIfNeeded() {
	now := time.Now().Unix()
	c.mu.Lock()
	defer c.mu.Unlock()
	if now-c.lastGC < 60 {
		return
	}
	c.lastGC = now
	for k, v := range c.store {
		if now-v.createdAt > c.ttl {
			delete(c.store, k)
		}
	}
	if len(c.store) > c.maxSize {
		// 简单粗暴：超限时清空一半（与原实现一致）
		i := 0
		for k := range c.store {
			delete(c.store, k)
			i++
			if i >= c.maxSize/2 {
				break
			}
		}
	}
}
