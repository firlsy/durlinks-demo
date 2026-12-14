package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Two-step login: after the password step passes, an MFA account gets no
// session — it gets a short-lived challenge and the browser jumps to /mfa,
// where the 6-digit code finishes the login. Before this, the login page had
// no code field at all, so an MFA-enabled account could never log in from the
// UI: every attempt died with "MFA 动态码错误".
func setupMfaLoginApp(t *testing.T, username string) (*App, string) {
	t.Helper()
	a := newTestApp(t)
	a.auth = NewAuth("test-secret")
	a.loginGuard = newLoginLimiter()
	a.loginIPGuard = newQueryLimiter(time.Hour, 1000)
	a.captchaGuard = newQueryLimiter(time.Hour, 1000)
	a.mfaGuard = newQueryLimiter(time.Hour, 1000)
	a.captcha = NewCaptchaStore()
	insertTestUser(t, a, username, RoleAdmin)

	// Enroll MFA: setup (idempotent) then verify with an independently
	// computed code, exactly as a real authenticator app would produce.
	claimsCtx := context.WithValue(context.Background(), claimsKey, &JWTClaims{UniqueName: username, Role: "Admin"})
	req := httptest.NewRequest("POST", "/api/auth/mfa/setup", strings.NewReader(`{"password":"long-enough-123"}`)).WithContext(claimsCtx)
	rec := httptest.NewRecorder()
	a.handleMfaSetup(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("setup 应返回 200，实际 %d", rec.Code)
	}
	var dto MfaSetupDto
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil || dto.Secret == "" {
		t.Fatalf("setup 响应解析失败: %v", err)
	}
	body := `{"code":` + strconv.Quote(computeTOTP(dto.Secret, time.Now().Unix()/30)) + `,"password":"long-enough-123"}`
	req = httptest.NewRequest("POST", "/api/auth/mfa/verify", strings.NewReader(body)).WithContext(claimsCtx)
	rec = httptest.NewRecorder()
	a.handleMfaVerify(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("verify 应返回 200，实际 %d (%s)", rec.Code, rec.Body.String())
	}
	return a, dto.Secret
}

func loginStep1(t *testing.T, a *App, username, password string, extra map[string]string) (int, LoginResponse) {
	t.Helper()
	a.captcha.store["test-cap"] = captchaEntry{code: "ABCD", createdAt: time.Now().Unix()}
	payload := map[string]string{
		"username": username, "password": password,
		"captchaId": "test-cap", "captchaCode": "ABCD",
	}
	for k, v := range extra {
		payload[k] = v
	}
	raw, _ := json.Marshal(payload)
	req := httptest.NewRequest("POST", "/api/auth/login", strings.NewReader(string(raw)))
	rec := httptest.NewRecorder()
	a.handleLogin(rec, req)
	var resp LoginResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析登录响应失败: %v", err)
		}
	}
	return rec.Code, resp
}

func mfaStep2(t *testing.T, a *App, token, code string) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"mfaToken": token, "code": code})
	req := httptest.NewRequest("POST", "/api/auth/mfa/login", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	a.handleMfaLogin(rec, req)
	var d map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &d)
	return rec.Code, d
}

// Happy path: step 1 returns a challenge and no session; step 2 with the
// correct code issues a session token that works.
func TestMfaTwoStepLoginHappyPath(t *testing.T) {
	a, secret := setupMfaLoginApp(t, "mfa-user")
	code, resp := loginStep1(t, a, "mfa-user", "long-enough-123", nil)
	if code != http.StatusOK {
		t.Fatalf("第一步应返回 200，实际 %d", code)
	}
	if !resp.MfaRequired || resp.MfaToken == "" {
		t.Fatalf("第一步应返回 mfaRequired + mfaToken，实际 %+v", resp)
	}
	if resp.Token != "" {
		t.Fatal("第一步不应签发会话 token")
	}
	// The challenge is not a JWT and can never be a session credential.
	if _, err := a.auth.ParseToken(resp.MfaToken); err == nil {
		t.Fatal("挑战令牌不应能通过 JWT 校验")
	}
	code2, d := mfaStep2(t, a, resp.MfaToken, computeTOTP(secret, time.Now().Unix()/30))
	if code2 != http.StatusOK {
		t.Fatalf("第二步应返回 200，实际 %d (%v)", code2, d)
	}
	token, _ := d["token"].(string)
	if token == "" {
		t.Fatalf("第二步应签发会话 token，实际 %v", d)
	}
	claims, err := a.auth.ParseToken(token)
	if err != nil || claims.UniqueName != "mfa-user" {
		t.Fatalf("签发的会话 token 无效: %v", err)
	}
	// Reusing the challenge must fail: it is single-use.
	code3, _ := mfaStep2(t, a, resp.MfaToken, computeTOTP(secret, time.Now().Unix()/30))
	if code3 == http.StatusOK {
		t.Fatal("已用过的挑战不应能再次换取会话")
	}
}

// Wrong codes burn the challenge's 5 attempts; the 5th wrong code kills the
// challenge immediately (no "0 attempts left" state that still accepts one
// more futile submission), and after that even the correct code is refused
// and the user must redo step 1.
func TestMfaTwoStepWrongCodeAttempts(t *testing.T) {
	a, secret := setupMfaLoginApp(t, "mfa-user")
	_, resp := loginStep1(t, a, "mfa-user", "long-enough-123", nil)
	wrong := computeTOTP(secret, time.Now().Unix()/30)
	if wrong == "000000" {
		wrong = "000001"
	} else {
		wrong = "000000"
	}
	for i := 0; i < mfaChallengeMaxTries-1; i++ {
		code, d := mfaStep2(t, a, resp.MfaToken, wrong)
		if code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次错码应返回 401，实际 %d", i+1, code)
		}
		wantLeft := float64(mfaChallengeMaxTries - i - 1)
		if left, _ := d["attemptsLeft"].(float64); left != wantLeft {
			t.Fatalf("第 %d 次错码后 attemptsLeft 应为 %.0f，实际 %v", i+1, wantLeft, d["attemptsLeft"])
		}
	}
	code, d := mfaStep2(t, a, resp.MfaToken, wrong)
	if code != http.StatusUnauthorized || d["code"] != "challenge_dead" {
		t.Fatalf("第 5 次错码应立即作废挑战，实际 %d %v", code, d)
	}
	if msg, _ := d["message"].(string); !strings.Contains(msg, "验证次数过多") {
		t.Fatalf("第 5 次错码应提示“验证次数过多”，实际 %v", d)
	}
	code, d = mfaStep2(t, a, resp.MfaToken, computeTOTP(secret, time.Now().Unix()/30))
	if code == http.StatusOK {
		t.Fatal("5 次错码后挑战应作废，正确码也不应通过")
	}
	if d["code"] != "challenge_dead" {
		t.Fatalf("第 6 次请求应返回 challenge_dead，实际 %v", d)
	}
}

// Step 1 carrying a wrong code is an error, not a silent downgrade to a
// challenge: a caller that only checks the HTTP status must not mistake a
// 200 + challenge for a completed login.
func TestMfaTwoStepWrongTotpCodeRejected(t *testing.T) {
	a, secret := setupMfaLoginApp(t, "mfa-user")
	wrong := computeTOTP(secret, time.Now().Unix()/30)
	if wrong == "000000" {
		wrong = "000001"
	} else {
		wrong = "000000"
	}
	code, resp := loginStep1(t, a, "mfa-user", "long-enough-123",
		map[string]string{"totpCode": wrong})
	if code != http.StatusUnauthorized {
		t.Fatalf("第一步带错码应返回 401，实际 %d %+v", code, resp)
	}
	if resp.MfaToken != "" {
		t.Fatal("第一步带错码不应签发挑战")
	}
}

// Two concurrent step-2 requests with the same challenge and the correct code
// must yield exactly one session: the challenge is taken atomically, so the
// second request finds nothing.
func TestMfaTwoStepConcurrentDoubleSpend(t *testing.T) {
	a, secret := setupMfaLoginApp(t, "mfa-user")
	_, resp := loginStep1(t, a, "mfa-user", "long-enough-123", nil)
	code := computeTOTP(secret, time.Now().Unix()/30)
	results := make([]int, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c, _ := mfaStep2(t, a, resp.MfaToken, code)
			results[i] = c
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, c := range results {
		if c == http.StatusOK {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("同一挑战并发兑换应恰好成功一次，实际成功 %d 次 (%v)", ok, results)
	}
}

// Issuing a second challenge revokes the first: the 5-attempt budget is per
// account, not per minted challenge.
func TestMfaTwoStepSecondChallengeRevokesFirst(t *testing.T) {
	a, secret := setupMfaLoginApp(t, "mfa-user")
	_, resp1 := loginStep1(t, a, "mfa-user", "long-enough-123", nil)
	_, resp2 := loginStep1(t, a, "mfa-user", "long-enough-123", nil)
	if resp1.MfaToken == resp2.MfaToken {
		t.Fatal("两次第一步应签发不同的挑战令牌")
	}
	code, _ := mfaStep2(t, a, resp1.MfaToken, computeTOTP(secret, time.Now().Unix()/30))
	if code == http.StatusOK {
		t.Fatal("旧挑战被新挑战签发时应作废")
	}
	code, _ = mfaStep2(t, a, resp2.MfaToken, computeTOTP(secret, time.Now().Unix()/30))
	if code != http.StatusOK {
		t.Fatalf("新挑战应能完成登录，实际 %d", code)
	}
}

// The account deleted between the steps invalidates the challenge.
func TestMfaTwoStepDeletedUserMidway(t *testing.T) {
	a, secret := setupMfaLoginApp(t, "mfa-user")
	_, resp := loginStep1(t, a, "mfa-user", "long-enough-123", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`DELETE FROM "Users" WHERE "Username" = ?`), "mfa-user"); err != nil {
		t.Fatalf("删除用户失败: %v", err)
	}
	code, _ := mfaStep2(t, a, resp.MfaToken, computeTOTP(secret, time.Now().Unix()/30))
	if code == http.StatusOK {
		t.Fatal("账号已删除后挑战不应通过")
	}
}

// The second step shares the per-IP login limiter with the first step: with
// a 3-per-window budget, step 1 takes one unit and the first two step-2
// calls take the other two, so the third step-2 call is refused with 429
// before any challenge is touched.
func TestMfaTwoStepSecondStepRateLimited(t *testing.T) {
	a, _ := setupMfaLoginApp(t, "mfa-user")
	a.loginIPGuard = newQueryLimiter(time.Minute, 3)
	_, resp := loginStep1(t, a, "mfa-user", "long-enough-123", nil)
	code, _ := mfaStep2(t, a, resp.MfaToken, "000000")
	if code != http.StatusUnauthorized {
		t.Fatalf("第一次第二步应返回 401，实际 %d", code)
	}
	code, _ = mfaStep2(t, a, resp.MfaToken, "000000")
	if code != http.StatusUnauthorized {
		t.Fatalf("第二次第二步应返回 401，实际 %d", code)
	}
	code, d := mfaStep2(t, a, resp.MfaToken, "000000")
	if code != http.StatusTooManyRequests {
		t.Fatalf("第三次第二步应返回 429，实际 %d %v", code, d)
	}
}

// A one-step API login that already carries a valid code still completes in
// a single call (backward compatibility for API clients).
func TestMfaTwoStepOneStepCompat(t *testing.T) {
	a, secret := setupMfaLoginApp(t, "mfa-user")
	code, resp := loginStep1(t, a, "mfa-user", "long-enough-123",
		map[string]string{"totpCode": computeTOTP(secret, time.Now().Unix()/30)})
	if code != http.StatusOK || resp.Token == "" || resp.MfaToken != "" {
		t.Fatalf("带有效动态码的一步登录应直接签发会话，实际 %d %+v", code, resp)
	}
}

// An expired challenge is refused.
func TestMfaTwoStepExpiredChallenge(t *testing.T) {
	a, _ := setupMfaLoginApp(t, "mfa-user")
	_, resp := loginStep1(t, a, "mfa-user", "long-enough-123", nil)
	a.mfaMu.Lock()
	a.mfaChallenges[resp.MfaToken].expiresAt = time.Now().Add(-time.Minute)
	a.mfaMu.Unlock()
	code, _ := mfaStep2(t, a, resp.MfaToken, "123456")
	if code == http.StatusOK {
		t.Fatal("过期挑战不应通过")
	}
}

// TokenVersion changing between the steps (logout, password reset, MFA
// toggle) invalidates the challenge: the password proof it rests on is stale.
func TestMfaTwoStepTokenVersionChange(t *testing.T) {
	a, secret := setupMfaLoginApp(t, "mfa-user")
	_, resp := loginStep1(t, a, "mfa-user", "long-enough-123", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "TokenVersion" = "TokenVersion" + 1 WHERE "Username" = ?`), "mfa-user"); err != nil {
		t.Fatalf("改 TokenVersion 失败: %v", err)
	}
	code, _ := mfaStep2(t, a, resp.MfaToken, computeTOTP(secret, time.Now().Unix()/30))
	if code == http.StatusOK {
		t.Fatal("TokenVersion 变化后挑战不应通过")
	}
}

// Disabling MFA between the steps invalidates the challenge.
func TestMfaTwoStepMfaDisabledMidway(t *testing.T) {
	a, secret := setupMfaLoginApp(t, "mfa-user")
	_, resp := loginStep1(t, a, "mfa-user", "long-enough-123", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = `+a.db.False()+`, "MfaSecret" = NULL WHERE "Username" = ?`), "mfa-user"); err != nil {
		t.Fatalf("关闭 MFA 失败: %v", err)
	}
	code, _ := mfaStep2(t, a, resp.MfaToken, computeTOTP(secret, time.Now().Unix()/30))
	if code == http.StatusOK {
		t.Fatal("中途关闭 MFA 后挑战不应通过")
	}
}

// The second-step endpoint must pass the auth middleware without a session:
// it is the step that CREATES the session. Before the whitelist entry was
// added, it died with "未登录" and the /mfa page could never verify a code.
func TestMfaLoginEndpointPassesMiddleware(t *testing.T) {
	a, _ := setupMfaLoginApp(t, "mfa-user")
	_, resp := loginStep1(t, a, "mfa-user", "long-enough-123", nil)
	body, _ := json.Marshal(map[string]string{"mfaToken": resp.MfaToken, "code": "000000"})
	req := httptest.NewRequest("POST", "/api/auth/mfa/login", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	a.adminHandler().ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized && strings.Contains(rec.Body.String(), "未登录") {
		t.Fatal("第二步接口应绕过登录中间件，实际被拦截为“未登录”")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错码应返回 401，实际 %d (%s)", rec.Code, rec.Body.String())
	}
}

// The /mfa page renders and carries the code input.
func TestMfaPageRenders(t *testing.T) {
	a := newTestApp(t)
	a.auth = NewAuth("test-secret")
	req := httptest.NewRequest("GET", "/mfa", nil)
	rec := httptest.NewRecorder()
	a.handleMfaPage(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/mfa 应返回 200，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "两步验证") || !strings.Contains(body, `id="code"`) {
		t.Fatal("/mfa 页面应包含“两步验证”标题与动态码输入框")
	}
	if !strings.Contains(body, "/api/auth/mfa/login") {
		t.Fatal("/mfa 页面应调用第二步登录接口")
	}
}
