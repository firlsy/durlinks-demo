package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// D-round B-path fixes: MFA setup re-read before returning a secret,
// shared step-up password failure limiter, atomic challenge settle
// (generation + TOTP burn + claim/reinsert under one mfaMu section),
// one-step login revoking issued challenges, captcha eviction by age,
// and logout passing NameID as int.

func dfixClaims(username string) context.Context {
	return context.WithValue(context.Background(), claimsKey, &JWTClaims{UniqueName: username, Role: "Admin"})
}

func dfixCall(a *App, handler func(http.ResponseWriter, *http.Request), username, body, remoteAddr string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/auth/x", strings.NewReader(body)).WithContext(dfixClaims(username))
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

// 4a: the re-read confirmation setup performs before returning a secret on
// every branch. Deterministic interleave: mint a pending secret, then land
// the racing writes (verify enables MFA / regenerate replaces / disable
// clears) before the confirmation runs — it must refuse in each case, so
// the handler answers an explicit error instead of returning an enabled
// or stale secret.
func TestConfirmPendingMfaSecretReRead(t *testing.T) {
	a := authFixApp(t)
	id := insertTestUser(t, a, "victim", RoleAdmin)
	rec := dfixCall(a, a.handleMfaSetup, "victim", `{"password":"long-enough-123"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("setup 应返回 200，实际 %d", rec.Code)
	}
	var dto MfaSetupDto
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil || dto.Secret == "" {
		t.Fatalf("setup 响应解析失败: %v", err)
	}
	if ok, err := a.confirmPendingMfaSecret(id, dto.Secret); err != nil || !ok {
		t.Fatalf("待绑定密钥应确认通过，实际 ok=%v err=%v", ok, err)
	}
	// Racing verify enables MFA with this secret: no longer returnable.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = ? WHERE "Id" = ?`), a.db.BoolValue(true), id); err != nil {
		t.Fatal(err)
	}
	if ok, _ := a.confirmPendingMfaSecret(id, dto.Secret); ok {
		t.Fatal("已启用 MFA 的密钥不应再被 setup 返回")
	}
	// Handler level: setup on the now-enabled account errors and the
	// response must not contain the secret.
	rec = dfixCall(a, a.handleMfaSetup, "victim", `{"password":"long-enough-123"}`, "")
	if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), dto.Secret) {
		t.Fatalf("已启用时 setup 应报错且不含密钥，实际 %d %s", rec.Code, rec.Body.String())
	}
	// Racing regenerate replaced the pending secret.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = ?, "MfaSecret" = ? WHERE "Id" = ?`), a.db.BoolValue(false), "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP", id); err != nil {
		t.Fatal(err)
	}
	if ok, _ := a.confirmPendingMfaSecret(id, dto.Secret); ok {
		t.Fatal("已被替换的旧密钥不应确认通过")
	}
	// Racing disable cleared the secret.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaSecret" = NULL WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}
	if ok, _ := a.confirmPendingMfaSecret(id, dto.Secret); ok {
		t.Fatal("已被清除的密钥不应确认通过")
	}
}

// 4b: setup/verify/change-password share one per-account+IP failure
// limiter. Seeded failures plus one wrong password on each endpoint reach
// the lock; afterwards even the correct password gets 429. A correct
// password clears the counter, and other IPs / other accounts are
// unaffected. The limiter is a separate instance from loginGuard.
func TestStepUpPasswordSharedFailureLimiter(t *testing.T) {
	a := authFixApp(t)
	id := insertTestUser(t, a, "victim", RoleAdmin)
	otherID := insertTestUser(t, a, "other", RoleAdmin)
	_ = otherID
	// Pending secret so verify reaches the password check.
	if rec := dfixCall(a, a.handleMfaSetup, "victim", `{"password":"long-enough-123"}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("setup 应返回 200，实际 %d", rec.Code)
	}
	if a.stepUpLimiter() == a.loginGuard {
		t.Fatal("step-up 限流器不得与 loginGuard 共用实例（预算会互相消耗）")
	}
	key := "192.0.2.1|" + strconv.Itoa(id) // httptest default RemoteAddr
	for i := 0; i < 8; i++ {
		a.stepUpLimiter().fail(key)
	}
	// 9th failure via setup, 10th via change-password: shared counting.
	if rec := dfixCall(a, a.handleMfaSetup, "victim", `{"password":"wrong-password"}`, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("第 9 次错密 setup 应返回 400，实际 %d", rec.Code)
	}
	if rec := dfixCall(a, a.handleChangePassword, "victim", `{"currentPassword":"wrong-password","newPassword":"new-long-enough-1"}`, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("第 10 次错密改密应返回 400，实际 %d", rec.Code)
	}
	// Locked: correct password on verify now gets 429, MFA stays off.
	u, _ := a.findUserByUsername("victim")
	code := computeTOTP(*u.MfaSecret, time.Now().Unix()/30)
	rec := dfixCall(a, a.handleMfaVerify, "victim", `{"code":"`+code+`","password":"long-enough-123"}`, "")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("超限后正确密码 verify 应返回 429，实际 %d (%s)", rec.Code, rec.Body.String())
	}
	if u2, _ := a.findUserByUsername("victim"); u2.MfaEnabled {
		t.Fatal("限流期间 MFA 不应被开启")
	}
	// Per-IP: same account from another IP is not locked.
	if rec := dfixCall(a, a.handleMfaSetup, "victim", `{"password":"long-enough-123"}`, "198.51.100.7:1234"); rec.Code != http.StatusOK {
		t.Fatalf("其他 IP 应不受锁影响，实际 %d", rec.Code)
	}
	// Per-account: another account from the locked IP is not locked.
	if rec := dfixCall(a, a.handleMfaSetup, "other", `{"password":"long-enough-123"}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("其他账号应不受锁影响，实际 %d", rec.Code)
	}
}

// 4b (success clears + disable endpoint): a correct step-up password
// zeroes the failure counter; MFA disable counts password failures too,
// and a wrong-password disable must not burn the TOTP counter.
func TestStepUpPasswordSuccessClearsAndDisableCounts(t *testing.T) {
	a := authFixApp(t)
	id := insertTestUser(t, a, "victim", RoleAdmin)
	key := "192.0.2.1|" + strconv.Itoa(id)
	for i := 0; i < 9; i++ {
		a.stepUpLimiter().fail(key)
	}
	if rec := dfixCall(a, a.handleMfaSetup, "victim", `{"password":"long-enough-123"}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("9 次失败后正确密码 setup 应返回 200，实际 %d", rec.Code)
	}
	a.stepUpLimiter().mu.Lock()
	_, stillCounted := a.stepUpLimiter().data[key]
	a.stepUpLimiter().mu.Unlock()
	if stillCounted {
		t.Fatal("密码校验成功应清零失败计数")
	}
	// Enroll, then disable: wrong password first (must not burn the code),
	// then the same code with the correct password succeeds.
	u, _ := a.findUserByUsername("victim")
	secret := *u.MfaSecret
	code := computeTOTP(secret, time.Now().Unix()/30)
	if rec := dfixCall(a, a.handleMfaVerify, "victim", `{"code":"`+code+`","password":"long-enough-123"}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("verify 应返回 200，实际 %d", rec.Code)
	}
	if rec := dfixCall(a, a.handleMfaDisable, "victim", `{"code":"`+code+`","password":"wrong-password"}`, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("错密 disable 应返回 400，实际 %d", rec.Code)
	}
	if rec := dfixCall(a, a.handleMfaDisable, "victim", `{"code":"`+code+`","password":"long-enough-123"}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("同码+正确密码 disable 应返回 200（错密不应烧码），实际 %d", rec.Code)
	}
	// Re-enroll and drive disable into the lock: 9 seeded + 1 wrong
	// disable password = locked; correct password + fresh code gets 429
	// and MFA stays enabled.
	if rec := dfixCall(a, a.handleMfaSetup, "victim", `{"password":"long-enough-123"}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("重新 setup 应返回 200，实际 %d", rec.Code)
	}
	u, _ = a.findUserByUsername("victim")
	secret = *u.MfaSecret
	code = computeTOTP(secret, time.Now().Unix()/30)
	if rec := dfixCall(a, a.handleMfaVerify, "victim", `{"code":"`+code+`","password":"long-enough-123"}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("重新 verify 应返回 200，实际 %d", rec.Code)
	}
	for i := 0; i < 9; i++ {
		a.stepUpLimiter().fail(key)
	}
	if rec := dfixCall(a, a.handleMfaDisable, "victim", `{"code":"`+code+`","password":"wrong-password"}`, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("第 10 次错密 disable 应返回 400，实际 %d", rec.Code)
	}
	nextCode := computeTOTP(secret, time.Now().Unix()/30+1)
	if rec := dfixCall(a, a.handleMfaDisable, "victim", `{"code":"`+nextCode+`","password":"long-enough-123"}`, ""); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("超限后 disable 应返回 429，实际 %d", rec.Code)
	}
	if u2, _ := a.findUserByUsername("victim"); !u2.MfaEnabled {
		t.Fatal("限流期间 MFA 不应被关闭")
	}
}

// 4c: settle is atomic — a superseded challenge (newer challenge issued
// while its second step was in flight) reports dead and burns neither the
// TOTP counter nor the wrong-code budget; a wrong code whose reinsert is
// refused (expired) reports dead, not attemptsLeft.
func TestSettleMfaChallengeSupersededBurnsNothing(t *testing.T) {
	a, secret := setupMfaLoginApp(t, "mfa-user")
	u, _ := a.findUserByUsername("mfa-user")
	_, resp := loginStep1(t, a, "mfa-user", "long-enough-123", nil)
	ch := a.takeMfaChallenge(resp.MfaToken) // second step in flight
	if ch == nil {
		t.Fatal("挑战应可取走")
	}
	_ = a.newMfaChallenge(u) // newer issue supersedes the in-flight one
	code := computeTOTP(secret, time.Now().Unix()/30)
	if outcome, _ := a.settleMfaChallenge(resp.MfaToken, ch, secret, code); outcome != mfaSettleDead {
		t.Fatalf("被取代挑战应为 dead，实际 %v", outcome)
	}
	// The counter was not burned: the same code still claims cleanly.
	if ok, over := claimTotpLogin(u.ID, secret, code); !ok || over {
		t.Fatalf("被取代挑战不应烧 TOTP counter，同码应仍可成功 ok=%v over=%v", ok, over)
	}

	// Wrong-code budget likewise untouched by a superseded challenge.
	a2, secret2 := setupMfaLoginApp(t, "mfa-user")
	u2, _ := a2.findUserByUsername("mfa-user")
	if ok, _ := claimTotpLogin(u2.ID, secret2, "000000"); ok {
		t.Skip("000000 恰为当前动态码，跳过预算断言")
	}
	_, resp2 := loginStep1(t, a2, "mfa-user", "long-enough-123", nil)
	ch2 := a2.takeMfaChallenge(resp2.MfaToken)
	_ = a2.newMfaChallenge(u2)
	if outcome, _ := a2.settleMfaChallenge(resp2.MfaToken, ch2, secret2, "111111"); outcome != mfaSettleDead {
		t.Fatalf("被取代挑战错码应为 dead，实际 %v", outcome)
	}
	totpGuardMu.Lock()
	st := totpGuard[u2.ID]
	wrong := 0
	if st != nil && st.fingerprint == totpFingerprint(secret2) {
		wrong = len(st.wrong)
	}
	totpGuardMu.Unlock()
	if wrong != 1 {
		t.Fatalf("被取代挑战不应消耗错码预算，wrong 应仍为 1，实际 %d", wrong)
	}

	// Reinsert refused (challenge expired mid-flight): dead, no
	// attemptsLeft, and the challenge is not resurrected in the map.
	a3, secret3 := setupMfaLoginApp(t, "mfa-user")
	_, resp3 := loginStep1(t, a3, "mfa-user", "long-enough-123", nil)
	ch3 := a3.takeMfaChallenge(resp3.MfaToken)
	ch3.expiresAt = time.Now().Add(-time.Minute)
	wrongCode := computeTOTP(secret3, time.Now().Unix()/30)
	if wrongCode == "000000" {
		wrongCode = "000001"
	} else {
		wrongCode = "000000"
	}
	outcome, left := a3.settleMfaChallenge(resp3.MfaToken, ch3, secret3, wrongCode)
	if outcome != mfaSettleDead || left != 0 {
		t.Fatalf("reinsert 被拒应为 dead 且无 attemptsLeft，实际 outcome=%v left=%d", outcome, left)
	}
	a3.mfaMu.Lock()
	_, resurrected := a3.mfaChallenges[resp3.MfaToken]
	a3.mfaMu.Unlock()
	if resurrected {
		t.Fatal("已过期挑战不应被 reinsert 复活")
	}
	// Live wrong code still reinserts with attemptsLeft (handler contract).
	_, resp4 := loginStep1(t, a3, "mfa-user", "long-enough-123", nil)
	ch4 := a3.takeMfaChallenge(resp4.MfaToken)
	outcome, left = a3.settleMfaChallenge(resp4.MfaToken, ch4, secret3, wrongCode)
	if outcome != mfaSettleWrong || left != mfaChallengeMaxTries-1 {
		t.Fatalf("活挑战错码应为 wrong/left=%d，实际 outcome=%v left=%d", mfaChallengeMaxTries-1, outcome, left)
	}
	if code, _ := mfaStep2(t, a3, resp4.MfaToken, computeTOTP(secret3, time.Now().Unix()/30)); code != http.StatusOK {
		t.Fatalf("reinsert 后正确码应完成登录，实际 %d", code)
	}
}

// 4d: a successful one-step login (totpCode in the first call) revokes
// every challenge previously issued for the account.
func TestOneStepLoginInvalidatesChallenges(t *testing.T) {
	a, secret := setupMfaLoginApp(t, "mfa-user")
	_, resp := loginStep1(t, a, "mfa-user", "long-enough-123", nil)
	if resp.MfaToken == "" {
		t.Fatal("第一步应签发挑战")
	}
	code, resp2 := loginStep1(t, a, "mfa-user", "long-enough-123",
		map[string]string{"totpCode": computeTOTP(secret, time.Now().Unix()/30)})
	if code != http.StatusOK || resp2.Token == "" {
		t.Fatalf("一步登录应成功，实际 %d", code)
	}
	// Next counter's code (not the burned one) against the old challenge:
	// must be challenge_dead, proving revocation rather than replay.
	nextCode := computeTOTP(secret, time.Now().Unix()/30+1)
	code, d := mfaStep2(t, a, resp.MfaToken, nextCode)
	if code != http.StatusUnauthorized || d["code"] != "challenge_dead" {
		t.Fatalf("一步登录后旧挑战应作废，实际 %d %v", code, d)
	}
	a.mfaMu.Lock()
	remaining := len(a.mfaChallenges)
	a.mfaMu.Unlock()
	if remaining != 0 {
		t.Fatalf("一步登录后不应残留挑战，实际 %d", remaining)
	}
}

// 5: captcha eviction is oldest-first by createdAt; the newest entries
// and the just-generated captcha survive, on both the insert-time bound
// and the periodic cleanup path.
func TestCaptchaEvictionOldestFirstNewSurvives(t *testing.T) {
	now := time.Now().Unix()
	store := NewCaptchaStore()
	store.maxSize = 10
	store.lastGC = now // isolate the insert-time bound from cleanup
	for i := 0; i < 10; i++ {
		store.store["old-"+strconv.Itoa(i)] = captchaEntry{code: "ABCD", createdAt: now - 100 + int64(i)}
	}
	id, _ := store.Generate("new-ticket")
	if id != "new-ticket" {
		t.Fatalf("新验证码 id 应为 new-ticket，实际 %s", id)
	}
	if _, ok := store.store["new-ticket"]; !ok {
		t.Fatal("新生成的验证码不应被淘汰")
	}
	for i := 0; i < 5; i++ {
		if _, ok := store.store["old-"+strconv.Itoa(i)]; ok {
			t.Fatalf("最旧的 old-%d 应先被淘汰", i)
		}
	}
	for i := 5; i < 10; i++ {
		if _, ok := store.store["old-"+strconv.Itoa(i)]; !ok {
			t.Fatalf("较新的 old-%d 应存活", i)
		}
	}

	// Cleanup path: over cap, oldest half goes, newest survive.
	store2 := NewCaptchaStore()
	store2.maxSize = 10
	for i := 0; i < 20; i++ {
		store2.store["e-"+strconv.Itoa(i)] = captchaEntry{code: "ABCD", createdAt: now - 100 + int64(i)}
	}
	store2.cleanupIfNeeded()
	if len(store2.store) != 5 {
		t.Fatalf("cleanup 后应剩 5 条，实际 %d", len(store2.store))
	}
	for i := 15; i < 20; i++ {
		if _, ok := store2.store["e-"+strconv.Itoa(i)]; !ok {
			t.Fatalf("cleanup 应保留最新的 e-%d", i)
		}
	}
}

// 5: captcha generation limiting stays per real IP (User-Agent is
// attacker-controlled, so it is not part of the bucket; NAT headroom
// comes from the relaxed 90/min quota in main). Same IP with rotating UA
// still hits the cap; a different IP does not.
func TestCaptchaGenLimitPerIPNotUA(t *testing.T) {
	a := authFixApp(t)
	a.captchaGenGuard = newQueryLimiter(time.Minute, 2)
	gen := func(remoteAddr, ua string) int {
		req := httptest.NewRequest("GET", "/api/auth/captcha", nil)
		req.RemoteAddr = remoteAddr
		req.Header.Set("User-Agent", ua)
		rec := httptest.NewRecorder()
		a.handleCaptcha(rec, req)
		return rec.Code
	}
	if c := gen("203.0.113.9:1", "UA-A"); c != http.StatusOK {
		t.Fatalf("第 1 次生成应 200，实际 %d", c)
	}
	if c := gen("203.0.113.9:2", "UA-B"); c != http.StatusOK {
		t.Fatalf("第 2 次生成应 200，实际 %d", c)
	}
	if c := gen("203.0.113.9:3", "UA-C"); c != http.StatusTooManyRequests {
		t.Fatalf("同 IP 换 UA 第 3 次应 429，实际 %d", c)
	}
	if c := gen("203.0.113.10:1", "UA-A"); c != http.StatusOK {
		t.Fatalf("其他 IP 应 200，实际 %d", c)
	}
}

// 5: logout converts NameID to int for the revocation update (PG rejects
// integer = text); a mismatched or unparseable NameID revokes nothing but
// still clears the cookie.
func TestLogoutNameIDIntConversion(t *testing.T) {
	a := authFixApp(t)
	id := insertTestUser(t, a, "victim", RoleAdmin)
	logout := func(nameID string) int {
		req := httptest.NewRequest("POST", "/api/auth/logout", nil)
		req = req.WithContext(context.WithValue(req.Context(), claimsKey,
			&JWTClaims{NameID: nameID, UniqueName: "victim"}))
		rec := httptest.NewRecorder()
		a.handleLogout(rec, req)
		return rec.Code
	}
	tv := func() int {
		u, _ := a.findUserByID(id)
		return u.TokenVersion
	}
	before := tv()
	if c := logout(strconv.Itoa(id + 999)); c != http.StatusOK || tv() != before {
		t.Fatalf("NameID 不匹配不应撤销，code=%d tv %d->%d", c, before, tv())
	}
	if c := logout("not-a-number"); c != http.StatusOK || tv() != before {
		t.Fatalf("NameID 无法解析不应撤销且应 200，code=%d tv %d->%d", c, before, tv())
	}
	if c := logout(strconv.Itoa(id)); c != http.StatusOK || tv() != before+1 {
		t.Fatalf("NameID 匹配应撤销（TV+1），code=%d tv %d->%d", c, before, tv())
	}
}
