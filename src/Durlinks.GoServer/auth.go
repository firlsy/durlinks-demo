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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skip2/go-qrcode"
)

// ======================= Password hashing (parameterized, upgradeable over time) =======================

const (
	// pbkdf2Iterations is the iteration count used for new hashes (OWASP 2023 recommendation).
	// Existing hashes with 100k iterations remain verifiable; on successful login they are
	// automatically re-hashed at this strength.
	pbkdf2Iterations = 600_000
	pbkdf2KeyLen     = 32
	// passwordAlgo identifies the new format; a "salt:hash" value without prefix is a legacy
	// format and is verified against legacyIterations.
	passwordAlgo     = "pbkdf2-sha256"
	legacyIterations = 100_000
	// The iteration count in storage comes from the database; an abnormally large value lets
	// a single login consume the whole CPU. Enforce a hard cap: anything above it is treated
	// as an invalid hash.
	pbkdf2MaxIterations = 1_000_000
	pbkdf2MaxKeyLen     = 1024
)

func pbkdf2SHA256(password string, salt []byte, iter, keyLen int) []byte {
	key, err := pbkdf2.Key(sha256.New, password, salt, iter, keyLen)
	if err != nil {
		// iter/keyLen are constants and should never fail; on real failure return nil so
		// verification is guaranteed to fail.
		return nil
	}
	return key
}

// Password rule (L4, 2026-12-09 cleanup): a password is trimmed of
// surrounding whitespace before it is length-checked, hashed, or verified,
// at every entry point (create, change, reset, login, MFA disable). The old
// code checked the trimmed length but hashed the raw value, so a password
// with a trailing space passed the "at least 8" check yet could only be
// typed back with that exact space — and the three entries disagreed on
// what "8 characters" meant (bytes vs runes vs UTF-16 units).
// Impact: passwords created before this change with leading/trailing spaces
// no longer verify (login trims the input, the stored hash is of the
// untrimmed value); such accounts need a super-admin reset.
func normalizePassword(p string) string { return strings.TrimSpace(p) }

// HashPassword produces "pbkdf2-sha256$<iter>$<saltB64>$<hashB64>".
// Parameters are stored with the hash, so raising the strength later still keeps
// old passwords verifiable.
func HashPassword(password string) string {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	sum := pbkdf2SHA256(password, salt, pbkdf2Iterations, pbkdf2KeyLen)
	return fmt.Sprintf("%s$%d$%s$%s", passwordAlgo, pbkdf2Iterations,
		base64.StdEncoding.EncodeToString(salt), base64.StdEncoding.EncodeToString(sum))
}

// VerifyPassword validates a password and reports whether it needs re-hashing at the
// current strength. The caller (login) upgrades in place on success, so the migration
// is transparent to the user.
func VerifyPassword(password, stored string) (ok bool, needsRehash bool) {
	stored = strings.TrimSpace(stored)
	if stored == "" {
		return false, false
	}

	// New format: pbkdf2-sha256$iter$salt$hash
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

	// Legacy format: base64(salt):base64(hash), fixed 100k iterations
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

// verifyPassword validates a password and upgrades a weaker hash in place on success.
// Only PasswordHash is changed; TokenVersion is untouched, so the user notices nothing
// and the current session stays valid. Upgrade failures are only logged: a login that
// was otherwise correct must not be rejected because of a database write failure.
func (a *App) verifyPassword(user *User, password string) bool {
	if user == nil {
		return false
	}
	// L4: login verifies the trimmed password, matching how new passwords
	// are hashed (see normalizePassword).
	ok, needsRehash := VerifyPassword(normalizePassword(password), user.PasswordHash)
	if !ok {
		return false
	}
	if needsRehash {
		// P1-1 (global review 2026-12-10): upgrade with the TRIMMED value —
		// verification above compares the trimmed input, so storing a hash
		// of the raw (spaced) password would lock the account permanently.
		newHash := HashPassword(normalizePassword(password))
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

	// API-token callers reuse this claims shape (api_tokens.go); these
	// markers are request-local only and never enter a JWT payload.
	ViaApiToken   bool   `json:"-"`
	ApiTokenID    int    `json:"-"`
	ApiTokenName  string `json:"-"`
	ApiTokenScope string `json:"-"`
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

// ======================= TOTP (RFC 6238, SHA1 / 6 digits / 30s) =======================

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

// BuildMfaQRImage renders the otpauth URI as a PNG QR code and returns it as
// a data URL for the setup panel, so the account can be added by scanning
// instead of typing the 32-character secret (manual entry is where a wrong
// secret most often comes from). "" on any encoding failure; the panel still
// shows the secret text as a fallback.
func BuildMfaQRImage(otpauthURI string) string {
	png, err := qrcode.Encode(otpauthURI, qrcode.Medium, 256)
	if err != nil || len(png) == 0 {
		return ""
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
}

func urlEscape(s string) string {
	// Aligned with Uri.EscapeDataString: escape everything except -_.!~*'()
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

// verifyTotpCounter checks code against the ±30s window and reports WHICH
// counter matched, so callers can enforce replay protection (a counter that
// already produced a successful login must not succeed again).
func verifyTotpCounter(secret, code string) (int64, bool) {
	secret = strings.TrimSpace(secret)
	code = strings.TrimSpace(code)
	if secret == "" || code == "" {
		return 0, false
	}
	counter := time.Now().Unix() / 30
	for delta := int64(-1); delta <= 1; delta++ {
		expected := computeTOTP(secret, counter+delta)
		if expected != "" && subtle.ConstantTimeCompare([]byte(expected), []byte(code)) == 1 {
			return counter + delta, true
		}
	}
	return 0, false
}

// VerifyTotp allows a ±30s window on both sides.
func VerifyTotp(secret, code string) bool {
	_, ok := verifyTotpCounter(secret, code)
	return ok
}

// ======================= Image captcha (SVG, in-memory, single use) =======================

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

// Generate creates a captcha, auto-generating the ticket when empty. Returns (id, svg).
func (c *CaptchaStore) Generate(ticket string) (string, string) {
	c.cleanupIfNeeded()
	id := ticket
	// The ticket comes from a client cookie: cap its length so a huge
	// cookie value cannot become a huge map key, and never trust it as
	// an identifier beyond this store.
	if strings.TrimSpace(id) == "" || len(id) > 64 {
		id = randomToken()
	}
	code := make([]byte, 4)
	for i := range code {
		code[i] = c.chars[randomInt(len(c.chars))]
	}
	c.mu.Lock()
	// Hard bound at insert time, not just in the 60s GC: within one GC
	// interval an attacker rotating tickets could otherwise grow the map
	// without limit. Evict by createdAt, oldest first, down to half the
	// cap — map iteration order is random, so the previous loop could
	// evict a captcha minted a second ago (the user is still typing it)
	// while keeping near-expired ones.
	if _, exists := c.store[id]; !exists && len(c.store) >= c.maxSize {
		c.evictOldestLocked(c.maxSize / 2)
	}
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
	// Draw characters as dot-matrix rectangles; emit no <text> nodes at all.
	// The previous implementation wrote the characters in plain text inside <text>
	// (with only a few zero-width characters mixed in), so a script could strip entities
	// like &#8203; and read the answer directly — the captcha was effectively useless.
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

// captchaGlyphs is the 5x7 bitmap font used by the captcha: 5 bits per row, with the
// most significant bit as the leftmost dot. Only built-in bitmap glyphs are used — no
// server fonts, and no plain text leaked in the response.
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

// Verify checks and consumes (single use).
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
		c.evictOldestLocked(c.maxSize / 2)
	}
}

// evictOldestLocked deletes entries oldest-first (by createdAt, key as a
// deterministic tie-break for entries minted within the same second) until
// at most target entries remain. Caller holds c.mu. The newest entries —
// the ones users are about to submit — always survive.
func (c *CaptchaStore) evictOldestLocked(target int) {
	if len(c.store) <= target {
		return
	}
	keys := make([]string, 0, len(c.store))
	for k := range c.store {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if c.store[keys[i]].createdAt != c.store[keys[j]].createdAt {
			return c.store[keys[i]].createdAt < c.store[keys[j]].createdAt
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		if len(c.store) <= target {
			break
		}
		delete(c.store, k)
	}
}
