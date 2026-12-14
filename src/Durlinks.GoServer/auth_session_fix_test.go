package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// D-round auth/session fixes: deleted-then-recreated username must not
// revive the old JWT, disabled accounts' tokens die in the middleware,
// re-enabling bumps TokenVersion, captcha generation is rate-limited with
// bounded storage, MFA enrollment requires step-up password, and an MFA
// challenge superseded mid-flight can neither succeed nor re-insert.

func authFixApp(t *testing.T) *App {
	t.Helper()
	a := newTestApp(t)
	a.auth = NewAuth("test-secret")
	a.captcha = NewCaptchaStore()
	a.captchaGenGuard = newQueryLimiter(time.Minute, 3)
	a.loginGuard = newLoginLimiter()
	a.loginIPGuard = newQueryLimiter(time.Hour, 1000)
	a.captchaGuard = newQueryLimiter(time.Hour, 1000)
	a.mfaGuard = newQueryLimiter(time.Hour, 1000)
	return a
}

func middlewareStatus(a *App, token string) int {
	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	a.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, req)
	return rec.Code
}

func TestMiddlewareRejectsRecreatedUserOldToken(t *testing.T) {
	a := authFixApp(t)
	id1 := insertTestUser(t, a, "victim", RoleAdmin)
	u1, err := a.findUserByID(id1)
	if err != nil || u1 == nil {
		t.Fatalf("load user: %v", err)
	}
	oldToken := a.auth.IssueToken(u1)
	if got := middlewareStatus(a, oldToken); got != http.StatusOK {
		t.Fatalf("valid token should pass, got %d", got)
	}
	// Delete and re-create the same username: new Id, same TokenVersion (0).
	if _, err := a.db.sql.Exec(a.db.Rebind(`DELETE FROM "Users" WHERE "Id" = ?`), id1); err != nil {
		t.Fatal(err)
	}
	id2 := insertTestUser(t, a, "victim", RoleAdmin)
	if id2 == id1 {
		t.Skip("sqlite reused the Id; scenario not reproducible here")
	}
	if got := middlewareStatus(a, oldToken); got != http.StatusUnauthorized {
		t.Fatalf("old token against re-created user should be 401, got %d", got)
	}
	// Cookie path (webadmin authFromRequest) applies the same check.
	req := httptest.NewRequest("GET", "/console", nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: oldToken})
	if u, _ := a.authFromRequest(req); u != nil {
		t.Fatal("authFromRequest accepted old token for re-created user")
	}
}

func TestMiddlewareRejectsDisabledAndEnableBumpsTokenVersion(t *testing.T) {
	a := authFixApp(t)
	insertTestUser(t, a, "root", RoleSuperAdmin)
	targetID := insertTestUser(t, a, "victim", RoleAdmin)
	u, _ := a.findUserByID(targetID)
	token := a.auth.IssueToken(u)

	setDisabled := func(disabled bool) int {
		body := `{"disabled":` + strconv.FormatBool(disabled) + `}`
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(targetID)+"/disabled", strings.NewReader(body))
		req.SetPathValue("id", strconv.Itoa(targetID))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "root", Role: "SuperAdmin"}))
		rec := httptest.NewRecorder()
		a.handleSetUserDisabled(rec, req)
		return rec.Code
	}

	if code := setDisabled(true); code != http.StatusOK {
		t.Fatalf("disable should be 200, got %d", code)
	}
	if got := middlewareStatus(a, token); got != http.StatusUnauthorized {
		t.Fatalf("disabled user's token should be 401, got %d", got)
	}
	// Even a token minted with the post-disable TokenVersion (e.g. race
	// between disable and issue) is rejected while Disabled.
	u2, _ := a.findUserByID(targetID)
	if got := middlewareStatus(a, a.auth.IssueToken(u2)); got != http.StatusUnauthorized {
		t.Fatalf("fresh token for disabled user should be 401, got %d", got)
	}
	tvBefore := u2.TokenVersion
	if code := setDisabled(false); code != http.StatusOK {
		t.Fatalf("enable should be 200, got %d", code)
	}
	u3, _ := a.findUserByID(targetID)
	if u3.TokenVersion != tvBefore+1 {
		t.Fatalf("enable should bump TokenVersion %d -> %d, got %d", tvBefore, tvBefore+1, u3.TokenVersion)
	}
	if got := middlewareStatus(a, token); got != http.StatusUnauthorized {
		t.Fatalf("pre-disable token must stay dead after re-enable, got %d", got)
	}
	if got := middlewareStatus(a, a.auth.IssueToken(u3)); got != http.StatusOK {
		t.Fatalf("new token after re-enable should pass, got %d", got)
	}
}

func TestCaptchaGenerationRateLimitedAndBounded(t *testing.T) {
	a := authFixApp(t) // captchaGenGuard: 3/min
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		a.handleCaptcha(rec, httptest.NewRequest("GET", "/api/auth/captcha", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("generation %d should be 200, got %d", i, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	a.handleCaptcha(rec, httptest.NewRequest("GET", "/api/auth/captcha", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("4th generation should be 429, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	a.handleCaptchaImage(rec, httptest.NewRequest("GET", "/api/auth/captcha/image", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("image generation over limit should be 429, got %d", rec.Code)
	}

	// Storage bound holds at insert time, inside one GC interval.
	store := NewCaptchaStore()
	store.maxSize = 100
	for i := 0; i < 500; i++ {
		store.Generate("ticket-" + strconv.Itoa(i))
		if len(store.store) > 100 {
			t.Fatalf("store grew past cap: %d", len(store.store))
		}
	}
	// Oversized client ticket is replaced, not used as a map key.
	id, _ := store.Generate(strings.Repeat("x", 5000))
	if len(id) > 64 {
		t.Fatalf("oversized ticket kept as id (len %d)", len(id))
	}
}

func TestMfaEnrollmentRequiresStepUpPassword(t *testing.T) {
	a := authFixApp(t)
	insertTestUser(t, a, "victim", RoleAdmin)
	claims := &JWTClaims{UniqueName: "victim", Role: "Admin"}
	call := func(handler func(http.ResponseWriter, *http.Request), body string) int {
		req := httptest.NewRequest("POST", "/api/auth/mfa/setup", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, claims))
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec.Code
	}
	if code := call(a.handleMfaSetup, `{}`); code != http.StatusBadRequest {
		t.Fatalf("setup without password should be 400, got %d", code)
	}
	if code := call(a.handleMfaSetup, `{"password":"wrong-password"}`); code != http.StatusBadRequest {
		t.Fatalf("setup with wrong password should be 400, got %d", code)
	}
	if code := call(a.handleMfaSetup, `{"regenerate":true}`); code != http.StatusBadRequest {
		t.Fatalf("regenerate without password should be 400, got %d", code)
	}
	// Correct password mints; verify still needs the password too.
	u, _ := a.findUserByUsername("victim")
	if u.MfaSecret != nil && *u.MfaSecret != "" {
		t.Fatal("failed step-up attempts must not mint a secret")
	}
	if code := call(a.handleMfaSetup, `{"password":"long-enough-123"}`); code != http.StatusOK {
		t.Fatalf("setup with password should be 200, got %d", code)
	}
	u, _ = a.findUserByUsername("victim")
	code := computeTOTP(*u.MfaSecret, time.Now().Unix()/30)
	if got := call(a.handleMfaVerify, `{"code":"`+code+`"}`); got != http.StatusBadRequest {
		t.Fatalf("verify without password should be 400, got %d", got)
	}
	if got := call(a.handleMfaVerify, `{"code":"`+code+`","password":"wrong-password"}`); got != http.StatusBadRequest {
		t.Fatalf("verify with wrong password should be 400, got %d", got)
	}
	u, _ = a.findUserByUsername("victim")
	if u.MfaEnabled {
		t.Fatal("MFA enabled despite failed step-up")
	}
	if got := call(a.handleMfaVerify, `{"code":"`+code+`","password":"long-enough-123"}`); got != http.StatusOK {
		t.Fatalf("verify with code+password should be 200, got %d", got)
	}
}

func TestMfaChallengeGenerationStrandsSuperseded(t *testing.T) {
	a := authFixApp(t)
	id := insertTestUser(t, a, "victim", RoleAdmin)
	u, _ := a.findUserByID(id)

	tokA := a.newMfaChallenge(u)
	chA := a.takeMfaChallenge(tokA) // second step in flight
	if chA == nil {
		t.Fatal("challenge A should be takeable")
	}
	tokB := a.newMfaChallenge(u) // newer issue supersedes A
	if a.mfaChallengeCurrent(chA) {
		t.Fatal("superseded challenge still current")
	}
	if a.reinsertMfaChallenge(tokA, chA) {
		t.Fatal("superseded challenge re-inserted itself")
	}
	if a.claimMfaChallenge(chA) {
		t.Fatal("superseded challenge claimed success")
	}
	chB := a.takeMfaChallenge(tokB)
	if chB == nil || !a.mfaChallengeCurrent(chB) {
		t.Fatal("newest challenge should be live")
	}
	if !a.claimMfaChallenge(chB) {
		t.Fatal("newest challenge should claim success")
	}
	if a.claimMfaChallenge(chB) {
		t.Fatal("challenge claimed twice")
	}
	// Wrong-code reinsert still works for the live generation.
	tokC := a.newMfaChallenge(u)
	chC := a.takeMfaChallenge(tokC)
	chC.attempts++
	if !a.reinsertMfaChallenge(tokC, chC) {
		t.Fatal("live challenge should re-insert after wrong code")
	}
}
