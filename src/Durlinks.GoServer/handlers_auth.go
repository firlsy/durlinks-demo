package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// clientIP takes the peer address of the connection. Rate limiting uses
// realClientIP (trusted-proxy aware) instead; clientIP remains the raw peer
// for the trusted-proxy decision itself.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

const captchaCookie = "durlinks_captcha"

// MFA two-step login: after the password step passes, the server issues a
// short-lived, single-use challenge (an opaque random token kept server-side
// only). The browser jumps to /mfa, where the user enters the 6-digit code;
// the challenge authorizes ONLY that verify step. It is not a JWT, so it can
// never be presented as a session credential, and it dies on first success,
// after 5 wrong codes, after 5 minutes, when the account's TokenVersion
// changes (logout, password reset, MFA toggle), or when a newer challenge is
// issued for the same account.
//
// Brute-force budget: at most one live challenge per account (a new issue
// revokes the old one), 5 attempts per challenge, and both login steps share
// the per-IP loginIPGuard (60 requests / 5 min). A wrong code is never free:
// it costs one attempt on the challenge that issued it.
type mfaChallenge struct {
	userID   int
	username string
	tokenVer int
	// gen is the account challenge generation at issue time. A newer
	// issue bumps the generation, which strands this challenge even if
	// its second step already took it out of the map (in flight): it can
	// neither succeed nor re-insert itself after a wrong code.
	gen       uint64
	expiresAt time.Time
	attempts  int
}

const (
	mfaChallengeTTL      = 5 * time.Minute
	mfaChallengeMaxTries = 5
)

// TOTP replay + account-level wrong-code budget (in-memory; a restart
// clears both, which only reopens a ≤90s replay window for codes minted
// before the restart — acceptable for a single-binary deployment, and the
// same trade-off the challenge store already makes).
//
// Replay: the last counter that produced a successful login (or MFA
// disable) per account is remembered; the same counter never succeeds
// twice, so a code shoulder-surfed or logged within its ±30s window
// cannot be reused. Keyed by user ID + secret fingerprint, so re-binding
// MFA with a fresh secret starts clean. Enrollment verify does NOT record:
// the user legitimately logs in with the same code right after binding.
//
// Budget: wrong codes on either login path count against the ACCOUNT
// (10 per 15 minutes), not just the challenge/IP. Without it, an attacker
// holding the password could mint a fresh 5-try challenge indefinitely
// (rotating IPs past the per-IP guards) and guess codes forever.
const (
	totpWrongBudgetMax    = 10
	totpWrongBudgetWindow = 15 * time.Minute
)

type totpGuardState struct {
	fingerprint string
	lastCounter int64
	wrong       []time.Time
}

var (
	totpGuardMu sync.Mutex
	totpGuard   = map[int]*totpGuardState{}
)

func totpFingerprint(secret string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(secret)))
	return hex.EncodeToString(sum[:8])
}

func totpStateLocked(userID int, secret string) *totpGuardState {
	fp := totpFingerprint(secret)
	st, ok := totpGuard[userID]
	if !ok || st.fingerprint != fp {
		st = &totpGuardState{fingerprint: fp}
		totpGuard[userID] = st
	}
	return st
}

// totpBudgetLocked prunes expired wrong-code stamps and reports whether the
// account is over budget. Caller holds totpGuardMu.
func totpBudgetLocked(st *totpGuardState, now time.Time) bool {
	cutoff := now.Add(-totpWrongBudgetWindow)
	kept := st.wrong[:0]
	for _, t := range st.wrong {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	st.wrong = kept
	return len(st.wrong) >= totpWrongBudgetMax
}

// claimTotpLogin verifies code for a login (or MFA-disable) attempt and, on
// success, atomically records the counter so it cannot be replayed. It
// returns ok=false for a wrong code, a replayed counter, or an account
// over its wrong-code budget; overBudget distinguishes the last case so the
// handler can answer 429 instead of "wrong code". Wrong codes (including
// replays of a once-valid code) consume budget.
func claimTotpLogin(userID int, secret, code string) (ok, overBudget bool) {
	totpGuardMu.Lock()
	defer totpGuardMu.Unlock()
	return claimTotpLoginLocked(userID, secret, code)
}

// claimTotpLoginLocked is claimTotpLogin with totpGuardMu already held. The
// second-step login calls it while also holding mfaMu, so the generation
// check, the counter burn, and the challenge claim/reinsert are one atomic
// unit. Lock order is always mfaMu -> totpGuardMu; nothing holding
// totpGuardMu ever takes mfaMu (the one-step login and MFA-disable paths
// take totpGuardMu alone via claimTotpLogin).
func claimTotpLoginLocked(userID int, secret, code string) (ok, overBudget bool) {
	counter, valid := verifyTotpCounter(secret, code)
	st := totpStateLocked(userID, secret)
	now := time.Now()
	if totpBudgetLocked(st, now) {
		return false, true
	}
	if !valid || counter <= st.lastCounter {
		st.wrong = append(st.wrong, now)
		return false, false
	}
	st.lastCounter = counter
	st.wrong = nil
	return true, false
}

func (a *App) newMfaChallenge(u *User) string {
	tok := randomToken()
	a.mfaMu.Lock()
	defer a.mfaMu.Unlock()
	if a.mfaChallenges == nil {
		a.mfaChallenges = map[string]*mfaChallenge{}
	}
	// Lazy sweep + one live challenge per account: drop expired entries and
	// revoke any older challenge for this user, so the 5-attempt budget is
	// per account, not per minted challenge.
	now := time.Now()
	for k, ch := range a.mfaChallenges {
		if now.After(ch.expiresAt) || ch.userID == u.ID {
			delete(a.mfaChallenges, k)
		}
	}
	if a.mfaGen == nil {
		a.mfaGen = map[int]uint64{}
	}
	a.mfaGen[u.ID]++
	a.mfaChallenges[tok] = &mfaChallenge{
		userID: u.ID, username: u.Username, tokenVer: u.TokenVersion,
		gen:       a.mfaGen[u.ID],
		expiresAt: now.Add(mfaChallengeTTL),
	}
	return tok
}

// takeMfaChallenge atomically removes and returns the challenge for tok, or
// nil when it is unknown or expired. Taking it out of the map first is what
// makes "single-use" hold under concurrency: a second request with the same
// token finds nothing. A wrong code re-inserts the same struct (attempts
// already bumped) via reinsertMfaChallenge; a success never re-inserts.
func (a *App) takeMfaChallenge(tok string) *mfaChallenge {
	a.mfaMu.Lock()
	defer a.mfaMu.Unlock()
	ch, ok := a.mfaChallenges[tok]
	if !ok {
		return nil
	}
	delete(a.mfaChallenges, tok)
	if time.Now().After(ch.expiresAt) {
		return nil
	}
	return ch
}

// reinsertMfaChallenge puts a taken challenge back after a wrong code, so the
// user can retry within the remaining attempts. It refuses when the challenge
// is exhausted or expired: the 5th wrong code kills it immediately instead of
// leaving a 0-attempt challenge that accepts one more futile submission.
func (a *App) reinsertMfaChallenge(tok string, ch *mfaChallenge) bool {
	a.mfaMu.Lock()
	defer a.mfaMu.Unlock()
	return a.reinsertMfaChallengeLocked(tok, ch)
}

// reinsertMfaChallengeLocked is reinsertMfaChallenge with mfaMu already held.
func (a *App) reinsertMfaChallengeLocked(tok string, ch *mfaChallenge) bool {
	if ch.attempts >= mfaChallengeMaxTries || time.Now().After(ch.expiresAt) {
		return false
	}
	// A newer challenge was issued while this one was taken out for its
	// second step: re-inserting would resurrect it alongside the new one
	// (two live challenges, double the guess budget). Refuse.
	if a.mfaGen[ch.userID] != ch.gen {
		return false
	}
	if a.mfaChallenges == nil {
		a.mfaChallenges = map[string]*mfaChallenge{}
	}
	a.mfaChallenges[tok] = ch
	return true
}

// mfaChallengeCurrent reports whether ch is still the account's live
// generation.
func (a *App) mfaChallengeCurrent(ch *mfaChallenge) bool {
	a.mfaMu.Lock()
	defer a.mfaMu.Unlock()
	return a.mfaChallengeCurrentLocked(ch)
}

// mfaChallengeCurrentLocked is mfaChallengeCurrent with mfaMu already held.
func (a *App) mfaChallengeCurrentLocked(ch *mfaChallenge) bool {
	return a.mfaGen[ch.userID] == ch.gen
}

// claimMfaChallenge atomically settles a successful second step: it fails
// when a newer challenge superseded ch while the code was being verified,
// and on success bumps the generation so no other in-flight copy of any
// older challenge can also complete.
func (a *App) claimMfaChallenge(ch *mfaChallenge) bool {
	a.mfaMu.Lock()
	defer a.mfaMu.Unlock()
	return a.claimMfaChallengeLocked(ch)
}

// claimMfaChallengeLocked is claimMfaChallenge with mfaMu already held.
func (a *App) claimMfaChallengeLocked(ch *mfaChallenge) bool {
	if a.mfaGen[ch.userID] != ch.gen {
		return false
	}
	if a.mfaGen == nil {
		a.mfaGen = map[int]uint64{}
	}
	a.mfaGen[ch.userID]++
	return true
}

// invalidateMfaChallenges revokes every challenge issued for the account:
// the generation bump strands any copy already taken out of the map (second
// step in flight), and the map sweep drops the still-parked one. Used when
// a one-step login (password + totpCode in one call) succeeds — a challenge
// minted earlier must not remain redeemable after the account has already
// completed a full login.
func (a *App) invalidateMfaChallenges(userID int) {
	a.mfaMu.Lock()
	defer a.mfaMu.Unlock()
	if a.mfaGen == nil {
		a.mfaGen = map[int]uint64{}
	}
	a.mfaGen[userID]++
	for k, ch := range a.mfaChallenges {
		if ch.userID == userID {
			delete(a.mfaChallenges, k)
		}
	}
}

type mfaSettleOutcome int

const (
	mfaSettleSuccess mfaSettleOutcome = iota
	// mfaSettleWrong: wrong code, challenge re-inserted, attemptsLeft valid.
	mfaSettleWrong
	// mfaSettleDead: superseded/expired/exhausted — challenge_dead, and no
	// attemptsLeft may be reported (the challenge is gone, not retryable).
	mfaSettleDead
	// mfaSettleOverBudget: account wrong-code budget exhausted (429); the
	// challenge is not re-inserted.
	mfaSettleOverBudget
)

// settleMfaChallenge resolves one second-step attempt as a single atomic
// unit under mfaMu: generation check, TOTP claim (counter burn / wrong-code
// budget, under totpGuardMu — lock order mfaMu -> totpGuardMu), and the
// challenge claim (success) or reinsert (wrong code) all happen inside the
// same critical section. A newer challenge therefore cannot slip in
// between the check and the burn: a superseded challenge neither burns the
// TOTP counter nor consumes wrong-code budget, and a wrong code whose
// reinsert is refused (superseded/expired) reports dead, never a
// misleading attemptsLeft for a challenge that no longer exists.
// ch must already have been taken out of the map (takeMfaChallenge).
func (a *App) settleMfaChallenge(tok string, ch *mfaChallenge, secret, code string) (mfaSettleOutcome, int) {
	a.mfaMu.Lock()
	defer a.mfaMu.Unlock()
	if !a.mfaChallengeCurrentLocked(ch) || ch.attempts >= mfaChallengeMaxTries ||
		time.Now().After(ch.expiresAt) {
		return mfaSettleDead, 0
	}
	totpGuardMu.Lock()
	ok, over := claimTotpLoginLocked(ch.userID, secret, code)
	totpGuardMu.Unlock()
	if !ok {
		if over {
			return mfaSettleOverBudget, 0
		}
		ch.attempts++
		if ch.attempts >= mfaChallengeMaxTries {
			return mfaSettleDead, 0
		}
		if !a.reinsertMfaChallengeLocked(tok, ch) {
			return mfaSettleDead, 0
		}
		return mfaSettleWrong, mfaChallengeMaxTries - ch.attempts
	}
	if !a.claimMfaChallengeLocked(ch) {
		// Unreachable while mfaMu is held across the generation check
		// (no newer challenge can be issued in between); kept so the
		// outcome stays explicit if the locking ever changes.
		return mfaSettleDead, 0
	}
	return mfaSettleSuccess, 0
}

// Step-up password verification (MFA setup/verify/disable, change
// password) shares one failure limiter keyed by account + real IP, so the
// four endpoints cannot be rotated to multiply the guess budget for a
// stolen session. It is a separate loginLimiter instance from loginGuard:
// login failures never consume step-up quota and vice versa, and the TOTP
// wrong-code budget (claimTotpLogin) is untouched — only password failures
// count here, and a correct password clears the counter. reserve() counts
// the attempt atomically before the (slow) PBKDF2 verify, so concurrent
// guesses cannot all pass the check first; the 10th failure locks the key
// for 5 minutes and further attempts answer 429 without verifying.
type stepUpResult int

const (
	stepUpOK stepUpResult = iota
	stepUpWrong
	stepUpLocked
)

func (a *App) stepUpLimiter() *loginLimiter {
	a.stepUpGuardMu.Lock()
	defer a.stepUpGuardMu.Unlock()
	if a.stepUpGuard == nil {
		// Tests constructing App by hand; production sets it in main.
		a.stepUpGuard = newLoginLimiter()
	}
	return a.stepUpGuard
}

// verifyStepUpPassword checks password as a step-up factor for user,
// applying the shared failure limiter. left is the remaining lock time
// when the result is stepUpLocked.
func (a *App) verifyStepUpPassword(r *http.Request, user *User, password string) (stepUpResult, time.Duration) {
	guard := a.stepUpLimiter()
	key := a.realClientIP(r) + "|" + strconv.Itoa(user.ID)
	if blocked, left := guard.reserve(key); blocked {
		return stepUpLocked, left
	}
	if !a.verifyPassword(user, password) {
		// reserve() already counted this failure.
		return stepUpWrong, 0
	}
	guard.success(key)
	return stepUpOK, 0
}

// writeStepUpLocked answers 429 for a step-up attempt over the failure
// limit, mirroring the login lockout message.
func writeStepUpLocked(w http.ResponseWriter, left time.Duration) {
	minutes := int(left.Minutes()) + 1
	writeJSON(w, http.StatusTooManyRequests, APIError{Message: fmt.Sprintf("密码错误次数过多，请 %d 分钟后再试", minutes)})
}

// captchaGenAllowed caps captcha generation per real IP (both the JSON
// and image endpoints). Nil guard (tests constructing App by hand) allows.
func (a *App) captchaGenAllowed(r *http.Request) bool {
	return a.captchaGenGuard == nil || a.captchaGenGuard.allow(a.realClientIP(r))
}

func (a *App) handleCaptcha(w http.ResponseWriter, r *http.Request) {
	if !a.captchaGenAllowed(r) {
		writeErr(w, http.StatusTooManyRequests, "验证码请求过于频繁，请稍后再试")
		return
	}
	id, svg := a.captcha.Generate("")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	writeOK(w, CaptchaDto{
		ID:       id,
		Svg:      svg,
		ImageURL: "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svg)),
	})
}

func (a *App) handleCaptchaImage(w http.ResponseWriter, r *http.Request) {
	if !a.captchaGenAllowed(r) {
		writeErr(w, http.StatusTooManyRequests, "验证码请求过于频繁，请稍后再试")
		return
	}
	ticket := ""
	if ck, err := r.Cookie(captchaCookie); err == nil {
		ticket = ck.Value
	}
	if strings.TrimSpace(ticket) == "" {
		ticket = randomToken()
	}
	id, svg := a.captcha.Generate(ticket)
	http.SetCookie(w, &http.Cookie{
		Name:     captchaCookie,
		Value:    id,
		Path:     "/",
		HttpOnly: true,
		Secure:   a.cookieSecure(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   300,
	})
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	_, _ = w.Write([]byte(svg))
}

func (a *App) handleMfaCheck(w http.ResponseWriter, r *http.Request) {
	// Anonymously accessible; rate-limited per IP to prevent enumerating usernames to probe MFA status
	if !a.mfaGuard.allow(a.realClientIP(r)) {
		writeErr(w, http.StatusTooManyRequests, "查询过于频繁，请稍后再试")
		return
	}
	username := strings.TrimSpace(r.URL.Query().Get("username"))
	var n int
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Users" WHERE "Username" = ? AND "MfaEnabled" = `+a.db.True()), username).Scan(&n)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, MfaCheckDto{MfaEnabled: n > 0})
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	// First apply an overall rate limit by real IP: limiting only by "IP|username"
	// lets attackers bypass it by rotating usernames and get 9 free guesses per
	// username. Behind a reverse proxy, realClientIP reads X-Real-IP; for direct
	// connections it falls back to RemoteAddr, so forged headers don't work.
	if !a.loginIPGuard.allow(a.realClientIP(r)) {
		a.auditLoginRateLimited(r, "", "登录请求过于频繁（IP 限流）")
		writeErr(w, http.StatusTooManyRequests, "登录请求过于频繁，请稍后再试")
		return
	}
	var req LoginRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	captchaID := ""
	if req.CaptchaID != nil && strings.TrimSpace(*req.CaptchaID) != "" {
		captchaID = *req.CaptchaID
	} else if ck, err := r.Cookie(captchaCookie); err == nil {
		captchaID = ck.Value
	}
	code := ""
	if req.CaptchaCode != nil {
		code = *req.CaptchaCode
	}
	if !a.captcha.Verify(captchaID, code) {
		// Wrong captcha only incurs a light per-IP rate limit and never consumes
		// the account's password-failure quota. Otherwise anyone firing 11 wrong-captcha
		// requests could lock the target account for 5 minutes — well below the
		// 60-per-5-minute overall limit, making scripting easy.
		if !a.captchaGuard.allow(a.realClientIP(r)) {
			a.auditLoginRateLimited(r, req.Username, "验证码错误次数过多（限流）")
			writeErr(w, http.StatusTooManyRequests, "验证码错误次数过多，请稍后再试")
			return
		}
		writeErr(w, http.StatusBadRequest, "验证码错误或已过期")
		return
	}

	// The password attempt quota is consumed only after the captcha passes:
	// only genuine password guessing triggers account lockout.
	// Failure counter key uses the real client IP (trusted-proxy aware):
	// behind Cloudflare Tunnel / a reverse proxy RemoteAddr is always the
	// loopback proxy, which would collapse every visitor into one bucket
	// and let one attacker lock the account for everyone.
	loginKey := a.realClientIP(r) + "|" + strings.ToLower(strings.TrimSpace(req.Username))
	// Atomically reserve one attempt to avoid concurrent requests passing the
	// check before counting (TOCTOU bypass)
	if blocked, left := a.loginGuard.reserve(loginKey); blocked {
		a.auditLoginRateLimited(r, req.Username, "登录失败次数过多（账号限流）")
		minutes := int(left.Minutes()) + 1
		writeJSON(w, http.StatusTooManyRequests, APIError{Message: fmt.Sprintf("登录失败次数过多，请 %d 分钟后再试", minutes)})
		return
	}

	user, err := a.findUserByUsername(strings.TrimSpace(req.Username))
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if user == nil || !a.verifyPassword(user, req.Password) {
		// Counting was already done atomically in reserve(); don't fail again here.
		// Audit: a known account is recorded under its canonical username;
		// an unknown one stays anonymous with only a truncated attempted
		// name in Detail (see auditLoginFailed).
		failedID := 0
		attempted := req.Username
		if user != nil {
			failedID = user.ID
			attempted = user.Username
		}
		a.auditLoginFailed(r, attempted, failedID, "用户名或密码错误")
		writeErr(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}

	// Disabled accounts stop here: after the password check (so the 403 does
	// not leak the disabled state to anyone who cannot already log in) and
	// before MFA (no point burning a TOTP attempt on a suspended account).
	// The password was correct, so the attempt is not a guessing failure.
	if user.Disabled {
		a.loginGuard.success(loginKey)
		a.auditLoginFailed(r, user.Username, user.ID, "账号已禁用")
		writeErr(w, http.StatusForbidden, "账号已禁用，请联系超级管理员")
		return
	}

	if user.MfaEnabled {
		secret := ""
		if user.MfaSecret != nil {
			secret = *user.MfaSecret
		}
		totp := ""
		if req.TotpCode != nil {
			totp = *req.TotpCode
		}
		if totp != "" {
			// A code was supplied: it must be right. A wrong code is an
			// error (401), not a silent downgrade to a challenge — otherwise
			// a caller that only checks the HTTP status would mistake a
			// 200 + challenge for a completed login.
			if ok, over := claimTotpLogin(user.ID, secret, totp); !ok {
				if over {
					a.auditLoginFailed(r, user.Username, user.ID, "MFA 动态码错误次数过多")
					writeErr(w, http.StatusTooManyRequests, "动态码错误次数过多，请稍后再试")
					return
				}
				a.auditLoginFailed(r, user.Username, user.ID, "MFA 动态码错误")
				writeErr(w, http.StatusUnauthorized, "MFA 动态码错误")
				return
			}
			// Valid code: one-step API login completes here. Revoke any
			// challenge issued earlier for this account: it must not
			// stay redeemable after a full login has already succeeded.
			a.invalidateMfaChallenges(user.ID)
		} else {
			// No code: the password step passed, but no session is issued.
			// The password-guessing quota is spent, not the TOTP quota.
			// The browser jumps to /mfa and finishes login with the
			// short-lived challenge below.
			a.loginGuard.success(loginKey)
			writeOK(w, LoginResponse{
				Username:    user.Username,
				Role:        user.Role.String(),
				MfaEnabled:  true,
				MfaRequired: true,
				MfaToken:    a.newMfaChallenge(user),
			})
			return
		}
	}

	a.loginGuard.success(loginKey)
	a.issueSession(w, r, user)
}

// issueSession is the single place that mints a session: token + the HttpOnly
// cookie page navigation relies on + the success body. Both login paths
// (handleLogin and handleMfaLogin) use it, so a cookie parameter can never
// silently diverge between them. MfaRequired is always false here: a response
// carrying a token means the login is complete and no further MFA step is
// needed; the challenge response is the only one that sets it true.
func (a *App) issueSession(w http.ResponseWriter, r *http.Request, user *User) {
	tokenStr := a.auth.IssueToken(user)
	// Page navigation (/console) cannot carry an Authorization header, so an extra
	// HttpOnly cookie is issued here; API requests still use Bearer tokens, with
	// both credentials sharing the same TokenVersion.
	http.SetCookie(w, &http.Cookie{
		Name: authCookieName, Value: tokenStr, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: 12 * 3600, Secure: a.cookieSecure(r),
	})
	a.auditLogAs(r, user.Username, user.ID, auditAuthLogin, "user", auditID(user.ID), "登录成功")
	writeOK(w, LoginResponse{
		Token:       tokenStr,
		Username:    user.Username,
		Role:        user.Role.String(),
		MfaEnabled:  user.MfaEnabled,
		MfaRequired: false,
	})
}

// handleMfaLogin POST /api/auth/mfa/login — second login step: the challenge
// from step 1 plus the 6-digit code from the authenticator app. On success it
// issues the same session token + cookie as handleLogin. The challenge is
// taken out of the map first, so a concurrent request with the same token
// finds nothing: single-use holds even under concurrency. A wrong code puts
// it back (attempts already bumped) unless it is exhausted — the 5th wrong
// code kills it immediately, so the client never sees "0 attempts left" and
// still gets one more futile submission.
func (a *App) handleMfaLogin(w http.ResponseWriter, r *http.Request) {
	if !a.loginIPGuard.allow(a.realClientIP(r)) {
		a.auditLoginRateLimited(r, "", "登录请求过于频繁（IP 限流）")
		writeErr(w, http.StatusTooManyRequests, "登录请求过于频繁，请稍后再试")
		return
	}
	var req MfaLoginRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	tok := strings.TrimSpace(req.MfaToken)
	code := strings.TrimSpace(req.Code)
	if tok == "" {
		writeErrCode(w, http.StatusUnauthorized, "challenge_dead", "验证已过期，请重新登录")
		return
	}
	if code == "" {
		writeErr(w, http.StatusBadRequest, "请填写动态码")
		return
	}
	ch := a.takeMfaChallenge(tok)
	if ch == nil {
		writeErrCode(w, http.StatusUnauthorized, "challenge_dead", "验证已过期，请重新登录")
		return
	}
	user, err := a.findUserByID(ch.userID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	// The account changed under the challenge (disabled, deleted, password
	// reset, logout, MFA toggled): the password proof it rests on is stale.
	// Checked before the attempt cap, so a disabled account reports the
	// accurate error instead of "too many attempts".
	if user == nil || user.Username != ch.username || user.TokenVersion != ch.tokenVer ||
		!user.MfaEnabled || user.Disabled {
		a.auditLoginFailed(r, ch.username, ch.userID, "MFA 验证已失效")
		writeErrCode(w, http.StatusUnauthorized, "challenge_dead", "验证已失效，请重新登录")
		return
	}
	if ch.attempts >= mfaChallengeMaxTries {
		writeErrCode(w, http.StatusUnauthorized, "challenge_dead", "验证次数过多，请重新登录")
		return
	}
	secret := ""
	if user.MfaSecret != nil {
		secret = *user.MfaSecret
	}
	// Generation check + TOTP burn + claim/reinsert are one atomic unit
	// under mfaMu (see settleMfaChallenge): a challenge superseded while
	// this second step was in flight is dead without burning the counter
	// or the wrong-code budget, and a refused reinsert reports
	// challenge_dead instead of a misleading attemptsLeft.
	switch outcome, left := a.settleMfaChallenge(tok, ch, secret, code); outcome {
	case mfaSettleSuccess:
		// fall through to session issue below
	case mfaSettleWrong:
		a.auditLoginFailed(r, user.Username, user.ID, "MFA 动态码错误")
		writeJSON(w, http.StatusUnauthorized, APIError{Message: "MFA 动态码错误", AttemptsLeft: &left})
		return
	case mfaSettleOverBudget:
		a.auditLoginFailed(r, user.Username, user.ID, "MFA 动态码错误次数过多")
		// Account budget exhausted: the challenge was not re-inserted,
		// so re-issuing challenges cannot reset the guess budget.
		writeErr(w, http.StatusTooManyRequests, "动态码错误次数过多，请稍后再试")
		return
	default: // mfaSettleDead
		a.auditLoginFailed(r, user.Username, user.ID, "MFA 验证已失效")
		if ch.attempts >= mfaChallengeMaxTries {
			writeErrCode(w, http.StatusUnauthorized, "challenge_dead", "验证次数过多，请重新登录")
		} else {
			writeErrCode(w, http.StatusUnauthorized, "challenge_dead", "验证已失效，请重新登录")
		}
		return
	}
	a.loginGuard.success(a.realClientIP(r) + "|" + strings.ToLower(user.Username))
	a.issueSession(w, r, user)
}

// handleLogout revokes the current account server-side: TokenVersion+1 invalidates all issued Bearer tokens.
// Admin write endpoints require Bearer, so claims can always be read from the context
// here; the cookie is cleared again to invalidate both page-navigation and API credentials.
func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	claims := claimsFrom(r)
	if claims != nil {
		// NameID is a string in the JWT; pass it as int so PostgreSQL
		// does not reject integer = text (SQLite's column affinity
		// silently converted it, masking the bug). The middleware has
		// already verified NameID matches the account row, so a parse
		// failure means the claims did not come from a token we issued:
		// skip the revocation write rather than guess an account, but
		// still clear the cookie below.
		if id, err := strconv.Atoi(claims.NameID); err == nil {
			if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "TokenVersion" = "TokenVersion" + 1 WHERE "Id" = ? AND "Username" = ?`), id, claims.UniqueName); err != nil {
				writeInternalErr(w, err)
				return
			}
		} else {
			a.logf("登出时 NameID 无法解析为用户 Id（%q），跳过 TokenVersion 撤销", claims.NameID)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name: authCookieName, Value: "", Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: -1, Secure: a.cookieSecure(r),
	})
	a.auditLog(r, auditAuthLogout, "user", "", "退出登录")
	writeOK(w, map[string]string{"message": "已退出"})
}

func (a *App) handleMe(w http.ResponseWriter, r *http.Request) {
	claims := claimsFrom(r)
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "未登录")
		return
	}
	user, err := a.findUserByUsername(claims.UniqueName)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	mfa := false
	if user != nil {
		mfa = user.MfaEnabled
	}
	writeOK(w, map[string]any{
		"username":   claims.UniqueName,
		"role":       claims.Role,
		"mfaEnabled": mfa,
	})
}

func (a *App) handleMfaDisable(w http.ResponseWriter, r *http.Request) {
	claims := claimsFrom(r)
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "未登录")
		return
	}
	var dto MfaDisableRequest
	if err := decodeJSON(r, &dto, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	user, err := a.findUserByUsername(claims.UniqueName)
	if err != nil || user == nil {
		writeErr(w, http.StatusUnauthorized, "未登录")
		return
	}
	if !user.MfaEnabled {
		writeErr(w, http.StatusBadRequest, "MFA 未开启")
		return
	}
	// Disabling MFA must require BOTH factors. Accepting either one let anyone with a
	// stolen password turn MFA off and then log in unimpeded, making the second factor
	// pointless.
	// The password check goes through the shared step-up failure limiter;
	// a missing password counts as a failed attempt like a wrong one.
	password := ""
	if dto.Password != nil {
		password = *dto.Password
	}
	stepUp, left := a.verifyStepUpPassword(r, user, password)
	if stepUp == stepUpLocked {
		writeStepUpLocked(w, left)
		return
	}
	pwdOK := stepUp == stepUpOK
	// Claim (and thereby burn) the TOTP counter only once the password has
	// also passed: a code-only attempt must not consume the code the user
	// then presents together with the password.
	codeOK := false
	if pwdOK && dto.Code != nil && user.MfaSecret != nil {
		codeOK, _ = claimTotpLogin(user.ID, *user.MfaSecret, *dto.Code)
	}
	if !codeOK || !pwdOK {
		writeErr(w, http.StatusBadRequest, "需要同时提供正确的动态码与密码")
		return
	}
	// TokenVersion+1 after MFA state changes: tokens issued before enabling become
	// invalid immediately, so MFA isn't rendered pointless.
	// Conditional write (review P3-3): pin MfaEnabled so a concurrent
	// admin proxy-disable cannot turn this into a second 200.
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = ?, "MfaSecret" = NULL, "TokenVersion" = "TokenVersion" + 1 WHERE "Id" = ? AND "MfaEnabled" = ?`), a.db.BoolValue(false), user.ID, a.db.BoolValue(true))
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusBadRequest, "MFA 未开启")
		return
	}
	a.auditLog(r, auditAuthMfaDisable, "user", auditID(user.ID), user.Username+" 关闭 MFA")
	writeOK(w, map[string]string{"message": "MFA 已关闭"})
}

func (a *App) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	claims := claimsFrom(r)
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "未登录")
		return
	}
	var dto ChangePasswordRequest
	if err := decodeJSON(r, &dto, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// L4: length counts trimmed runes, and the hash is of the same trimmed
	// value (see normalizePassword) — the check and the stored value must
	// never disagree about surrounding spaces again.
	if len([]rune(normalizePassword(dto.NewPassword))) < 8 {
		writeErr(w, http.StatusBadRequest, "新密码至少 8 位")
		return
	}
	user, err := a.findUserByUsername(claims.UniqueName)
	if err != nil || user == nil {
		writeErr(w, http.StatusUnauthorized, "未登录")
		return
	}
	// Current-password check through the shared step-up failure limiter
	// (verifyPassword also upgrades a weak stored hash in place and
	// updates user.PasswordHash, so the conditional write below pins the
	// hash that is actually stored).
	switch stepUp, left := a.verifyStepUpPassword(r, user, dto.CurrentPassword); stepUp {
	case stepUpLocked:
		writeStepUpLocked(w, left)
		return
	case stepUpWrong:
		writeErr(w, http.StatusBadRequest, "当前密码错误")
		return
	}
	if normalizePassword(dto.NewPassword) == normalizePassword(dto.CurrentPassword) {
		writeErr(w, http.StatusBadRequest, "新密码不能与当前密码相同")
		return
	}
	// TokenVersion+1 after password change: all previously issued JWTs become invalid immediately.
	// Conditional write (review P3-3, same pattern as the admin reset): the
	// current-password check above verified user.PasswordHash, so pin it —
	// a concurrent admin reset (or another self-change) must not be
	// silently overwritten, and must not silently overwrite it either.
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "PasswordHash" = ?, "TokenVersion" = "TokenVersion" + 1 WHERE "Id" = ? AND "PasswordHash" = ?`), HashPassword(normalizePassword(dto.NewPassword)), user.ID, user.PasswordHash)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusBadRequest, "该账号密码已被修改，请重试")
		return
	}
	a.auditLog(r, auditAuthPassword, "user", auditID(user.ID), user.Username+" 修改密码")
	writeOK(w, map[string]string{"message": "密码已修改，请重新登录"})
}

// confirmPendingMfaSecret re-reads the account and reports whether secret
// is still its pending (not yet enabled) MFA secret. handleMfaSetup calls
// it immediately before returning a secret on every branch, so a race with
// verify (enables MFA), regenerate (replaces the secret), or disable
// (clears it) fails the setup instead of returning an enabled or stale
// secret.
func (a *App) confirmPendingMfaSecret(userID int, secret string) (bool, error) {
	fresh, err := a.findUserByID(userID)
	if err != nil {
		return false, err
	}
	if fresh == nil || fresh.MfaEnabled || fresh.MfaSecret == nil || *fresh.MfaSecret != secret {
		return false, nil
	}
	return true, nil
}

func (a *App) handleMfaSetup(w http.ResponseWriter, r *http.Request) {
	claims := claimsFrom(r)
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "未登录")
		return
	}
	user, err := a.findUserByUsername(claims.UniqueName)
	if err != nil || user == nil {
		writeErr(w, http.StatusUnauthorized, "未登录")
		return
	}
	if user.MfaEnabled {
		writeErr(w, http.StatusBadRequest, "MFA 已开启，如需重新绑定请先关闭 MFA")
		return
	}
	// Optional {"regenerate": true} mints a fresh secret even when a pending
	// one exists.
	// Step-up: the current password is required for every setup call —
	// minting, re-reading the pending secret, and regenerating alike. A
	// stolen session alone must not be able to fetch a secret and bind
	// the attacker's authenticator (which would also bump TokenVersion
	// and lock the owner out). Same bar as MFA disable.
	var req struct {
		Regenerate bool   `json:"regenerate"`
		Password   string `json:"password"`
	}
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	switch stepUp, left := a.verifyStepUpPassword(r, user, req.Password); stepUp {
	case stepUpLocked:
		writeStepUpLocked(w, left)
		return
	case stepUpWrong:
		writeErr(w, http.StatusBadRequest, "当前密码错误")
		return
	}
	secret := ""
	switch {
	case req.Regenerate:
		// Explicit user action: replace the pending secret. There is no
		// other way to invalidate a pending secret — disabling MFA requires
		// it to be enabled — so without this, losing the authenticator
		// entry (phone reset, deleted item) would pin the account out of
		// MFA enrollment for good, fixable only by direct DB access.
		secret = GenerateMfaSecret()
		// Conditional write pinning the pre-state just read (pending
		// secret value + still not enabled): a concurrent verify that
		// enabled MFA, or a concurrent regenerate, must not be silently
		// overwritten — the loser gets 400 instead of a second secret
		// that no longer matches what the winner returned.
		var res sql.Result
		var err error
		if user.MfaSecret != nil && *user.MfaSecret != "" {
			res, err = a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaSecret" = ? WHERE "Id" = ? AND "MfaEnabled" = ? AND "MfaSecret" = ?`), secret, user.ID, a.db.BoolValue(false), *user.MfaSecret)
		} else {
			res, err = a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaSecret" = ? WHERE "Id" = ? AND "MfaEnabled" = ? AND ("MfaSecret" IS NULL OR "MfaSecret" = '')`), secret, user.ID, a.db.BoolValue(false))
		}
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeErr(w, http.StatusBadRequest, "MFA 状态已变化，请刷新后重试")
			return
		}
	case user.MfaSecret != nil && *user.MfaSecret != "":
		// Idempotent setup: a pending (not yet verified) secret is returned
		// as is instead of generating a new one. Every setup call used to
		// mint a fresh secret and overwrite MfaSecret, so opening the panel
		// twice (or double-clicking the enable button) silently invalidated
		// the secret already entered into the authenticator app — every
		// code from the app then failed with "动态码错误" while the panel
		// showed a different secret.
		secret = *user.MfaSecret
	default:
		// First setup: mint conditionally so two concurrent first calls
		// cannot produce two different secrets. If the conditional write
		// misses, another call already minted one — re-read and return it.
		secret = GenerateMfaSecret()
		res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaSecret" = ? WHERE "Id" = ? AND "MfaEnabled" = ? AND ("MfaSecret" IS NULL OR "MfaSecret" = '')`), secret, user.ID, a.db.BoolValue(false))
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			// Another call won the mint (or MFA was enabled meanwhile).
			// Adopt the stored secret only as a candidate: the re-read
			// confirmation below decides whether it may be returned —
			// an already-enabled account's secret must never leak here.
			fresh, err := a.findUserByID(user.ID)
			if err != nil {
				writeInternalErr(w, err)
				return
			}
			if fresh == nil {
				writeErr(w, http.StatusUnauthorized, "未登录")
				return
			}
			if fresh.MfaSecret != nil && *fresh.MfaSecret != "" {
				secret = *fresh.MfaSecret
			}
		}
	}
	// Re-read before returning, on every branch (idempotent pending
	// secret, first mint, regenerate): a concurrent verify may have
	// enabled MFA — or a concurrent regenerate/disable may have replaced
	// or cleared the secret — since the snapshot this handler started
	// from. Returning the secret in that state would hand out an enabled
	// account's live TOTP secret (or a stale one that no longer enrolls),
	// so fail explicitly instead.
	confirmed, err := a.confirmPendingMfaSecret(user.ID, secret)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if !confirmed {
		writeErr(w, http.StatusBadRequest, "MFA 状态已变化，请刷新后重试")
		return
	}
	uri := BuildOtpAuthURI(user.Username, secret)
	writeOK(w, MfaSetupDto{Secret: secret, QrURI: uri, QrImage: BuildMfaQRImage(uri)})
}

func (a *App) handleMfaVerify(w http.ResponseWriter, r *http.Request) {
	claims := claimsFrom(r)
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "未登录")
		return
	}
	var dto struct {
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &dto, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	user, err := a.findUserByUsername(claims.UniqueName)
	if err != nil || user == nil || user.MfaSecret == nil {
		writeErr(w, http.StatusBadRequest, "请先获取密钥")
		return
	}
	// Step-up, checked before the code so a password-only failure never
	// burns a TOTP counter: enabling MFA with a stolen session alone
	// must not be possible (see handleMfaSetup).
	switch stepUp, left := a.verifyStepUpPassword(r, user, dto.Password); stepUp {
	case stepUpLocked:
		writeStepUpLocked(w, left)
		return
	case stepUpWrong:
		writeErr(w, http.StatusBadRequest, "当前密码错误")
		return
	}
	if !VerifyTotp(*user.MfaSecret, dto.Code) {
		writeErr(w, http.StatusBadRequest, "动态码错误")
		return
	}
	// TokenVersion+1 after MFA is enabled: tokens issued before enabling become invalid immediately.
	// Conditional write (review P3-3): pin the secret that was just verified.
	// Without it, a re-verify on an already-enabled account racing an admin
	// proxy-disable could flip MfaEnabled back to true after the secret was
	// cleared, leaving MfaEnabled=true with MfaSecret=NULL — an account that
	// can never pass its own MFA check again.
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = ?, "TokenVersion" = "TokenVersion" + 1 WHERE "Id" = ? AND "MfaEnabled" = ? AND "MfaSecret" = ?`), a.db.BoolValue(true), user.ID, a.db.BoolValue(false), *user.MfaSecret)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusBadRequest, "密钥已失效，请重新获取")
		return
	}
	a.auditLog(r, auditAuthMfaEnable, "user", auditID(user.ID), user.Username+" 绑定 MFA")
	writeOK(w, map[string]string{"message": "MFA 已开启"})
}

func (a *App) handleListUsers(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.sql.Query(`SELECT "Id","Username","Role","MfaEnabled","Disabled","CreatedAt" FROM "Users" ORDER BY "Id"`)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer rows.Close()
	out := []UserDto{}
	for rows.Next() {
		var (
			id, role  int
			username  string
			mfa       any
			disabled  any
			createdAt any
		)
		if err := rows.Scan(&id, &username, &role, &mfa, &disabled, &createdAt); err != nil {
			writeInternalErr(w, err)
			return
		}
		out = append(out, UserDto{
			ID: id, Username: username, Role: UserRole(role).String(),
			MfaEnabled: scanBool(mfa), Disabled: scanBool(disabled), CreatedAt: isoTime(scanTime(createdAt)),
		})
	}
	if err := rows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, out)
}

// isUniqueViolation reports whether err is a unique-constraint failure on
// either engine (P3-8): SQLite reports "UNIQUE constraint failed: ...",
// PostgreSQL reports "duplicate key value violates unique constraint ..."
// (SQLSTATE 23505). Both mean "this username was just taken", which is a
// 409, not a 500.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "duplicate key value violates unique constraint")
}

func (a *App) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req CreateUserRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Trim once and use the trimmed name everywhere: the duplicate check used to
	// run on the raw name while the insert used the trimmed one, so creating
	// " tester " while "tester" existed slipped past the 409 and hit the DB
	// unique constraint as a 500.
	username := strings.TrimSpace(req.Username)
	if username == "" || strings.TrimSpace(req.Password) == "" {
		writeErr(w, http.StatusBadRequest, "用户名与密码不能为空")
		return
	}
	// Same threshold as "change password": admin-created accounts shouldn't have 1-character passwords either.
	// L4: length counts trimmed runes and the hash is of the trimmed value.
	if len([]rune(normalizePassword(req.Password))) < 8 {
		writeErr(w, http.StatusBadRequest, "密码至少 8 位")
		return
	}
	var exists int
	// P3-8: a failed duplicate check used to be ignored (exists stayed 0)
	// and the flow fell through to the INSERT, which then 500'd on the
	// unique constraint. Surface the query error instead.
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Users" WHERE "Username" = ?`), username).Scan(&exists); err != nil {
		writeInternalErr(w, err)
		return
	}
	if exists > 0 {
		writeErr(w, http.StatusConflict, "用户名已存在")
		return
	}
	now := a.db.now()
	var id int
	if a.db.pg {
		err := a.db.sql.QueryRow(a.db.Rebind(`INSERT INTO "Users" ("Username","PasswordHash","Role","MfaSecret","MfaEnabled","CreatedAt") VALUES (?,?,?,?,?,?) RETURNING "Id"`),
			username, HashPassword(normalizePassword(req.Password)), int(RoleAdmin), nil, a.db.BoolValue(false), now).Scan(&id)
		if err != nil {
			// P3-8: two concurrent creates of the same name both pass the
			// check above; the loser hits the unique constraint and gets
			// a 409, not a 500.
			if isUniqueViolation(err) {
				writeErr(w, http.StatusConflict, "用户名已存在")
				return
			}
			writeInternalErr(w, err)
			return
		}
	} else {
		res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Users" ("Username","PasswordHash","Role","MfaSecret","MfaEnabled","CreatedAt") VALUES (?,?,?,?,?,?)`),
			username, HashPassword(normalizePassword(req.Password)), int(RoleAdmin), nil, a.db.BoolValue(false), now)
		if err != nil {
			if isUniqueViolation(err) {
				writeErr(w, http.StatusConflict, "用户名已存在")
				return
			}
			writeInternalErr(w, err)
			return
		}
		last, _ := res.LastInsertId()
		id = int(last)
	}
	a.auditLog(r, auditUserCreate, "user", auditID(id), "新建用户 "+username)
	writeOK(w, UserDto{ID: id, Username: username, Role: RoleAdmin.String(), MfaEnabled: false, CreatedAt: isoTime(time.Now())})
}

func (a *App) findUserByID(id int) (*User, error) {
	row := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id","Username","PasswordHash","Role","MfaSecret","MfaEnabled","Disabled","TokenVersion","CreatedAt" FROM "Users" WHERE "Id" = ?`), id)
	var (
		u         User
		role      int
		mfaSecret sql.NullString
		mfa       any
		disabled  any
		createdAt any
	)
	if err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &role, &mfaSecret, &mfa, &disabled, &u.TokenVersion, &createdAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	u.Role = UserRole(role)
	u.MfaSecret = nullableString(mfaSecret)
	u.MfaEnabled = scanBool(mfa)
	u.Disabled = scanBool(disabled)
	u.CreatedAt = scanTime(createdAt)
	return &u, nil
}

// userAdminMu serialises every user-admin mutation (create excepted: it only
// INSERTs a new Admin row) and API-token creation, which re-checks the
// account under this lock so it cannot insert after a 1C token purge
// (reset/disable/delete). S1: the guard is count-then-act, so the branch
// decision must be made on a row re-read under this lock, not on the
// snapshot loadUserTarget returned — without the lock, two super admins
// acting at once could both read n == 2 and both proceed (or a promote
// could land between a plain delete's load and its DELETE), leaving zero
// enabled SuperAdmins and locking user management out. Single process,
// single binary: a mutex closes the race (a COUNT subquery inside the UPDATE
// would not — under PG READ COMMITTED two overlapping statements can both
// still see 2). Same precedent as dataOpMu / importMu.
//
// The mutations ALSO pin their pre-state in the UPDATE's WHERE (role,
// Disabled, MfaEnabled, old password hash). The lock serialises user-admin
// handlers against each other; the pins cover writers that do not take this
// lock (self-service password/MFA changes, login hash upgrades).
var userAdminMu sync.Mutex

// loadUserTarget is the shared prologue of the five user-admin handlers:
// parse {id}, load the row, 404 when missing, and refuse self-service with
// the handler's own message (each endpoint has its own reason for it).
// It returns false when it has already written the response.
func (a *App) loadUserTarget(w http.ResponseWriter, r *http.Request, selfMsg string) (*User, bool) {
	claims := claimsFrom(r)
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "用户 ID 不正确")
		return nil, false
	}
	target, err := a.findUserByID(id)
	if err != nil {
		writeInternalErr(w, err)
		return nil, false
	}
	if target == nil {
		writeErr(w, http.StatusNotFound, "用户不存在")
		return nil, false
	}
	if claims != nil && target.Username == claims.UniqueName {
		writeErr(w, http.StatusForbidden, selfMsg)
		return nil, false
	}
	return target, true
}

// guardedLastSuperAdminRemovalLocked runs mutate while the caller holds
// userAdminMu and only when more than one enabled SuperAdmin exists, so the
// mutation cannot take the count to zero. Callers use it for demote /
// disable / delete of a SuperAdmin target, after re-reading the target under
// the lock. It returns false when it has already written the response (guard
// refused or count query failed); the caller still checks RowsAffected on
// the returned result for the already-deleted race.
func (a *App) guardedLastSuperAdminRemovalLocked(w http.ResponseWriter, mutate func() (sql.Result, error)) (sql.Result, bool) {
	n, err := a.countEnabledSuperAdmins()
	if err != nil {
		writeInternalErr(w, err)
		return nil, false
	}
	if n <= 1 {
		writeErr(w, http.StatusForbidden, "至少保留一位启用的超级管理员")
		return nil, false
	}
	res, err := mutate()
	if err != nil {
		writeInternalErr(w, err)
		return nil, false
	}
	return res, true
}

// writeDisabledStateErr reports that an account is already in the
// requested Disabled state. The pre-check and the 0-row branch of
// handleSetUserDisabled must always say the same thing, so the message lives
// here alone.
func writeDisabledStateErr(w http.ResponseWriter, disabled bool) {
	if disabled {
		writeErr(w, http.StatusBadRequest, "该账号已禁用")
	} else {
		writeErr(w, http.StatusBadRequest, "该账号未被禁用")
	}
}

// handleDeleteUser removes an account. The route is superAdminOnly; the
// guards below are the second layer so a forged or stale client cannot lock
// the console out: deleting yourself is refused, and deleting the last
// enabled SuperAdmin is refused (a non-last SuperAdmin can be deleted —
// same rule as demote/disable since the multi-SuperAdmin model landed).
func (a *App) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	target, ok := a.loadUserTarget(w, r, "不能删除当前登录账号")
	if !ok {
		return
	}
	id := target.ID
	// S1: the whole mutation runs under userAdminMu, and the branch is
	// decided on a fresh row read under the lock — never on the snapshot
	// loadUserTarget returned. A concurrent promote between the load and
	// the DELETE could otherwise turn this plain delete into a removal of
	// an enabled SuperAdmin after the guard already counted it.
	userAdminMu.Lock()
	defer userAdminMu.Unlock()
	fresh, err := a.findUserByID(id)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if fresh == nil {
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	// The account's API tokens go in the same transaction (1C): no
	// orphan rows left behind for a deleted owner. revokedTokens is
	// only meaningful when the delete actually removed the row.
	var revokedTokens int64
	deleteUser := func(pinPreState bool) (sql.Result, error) {
		tx, err := a.db.sql.Begin()
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		var res sql.Result
		if pinPreState {
			res, err = tx.Exec(a.db.Rebind(`DELETE FROM "Users" WHERE "Id" = ? AND "Role" = ? AND "Disabled" = ?`), id, int(fresh.Role), a.db.BoolValue(fresh.Disabled))
		} else {
			res, err = tx.Exec(a.db.Rebind(`DELETE FROM "Users" WHERE "Id" = ?`), id)
		}
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			if revokedTokens, err = a.deleteApiTokensOfUserTx(tx, id); err != nil {
				return nil, err
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return res, nil
	}
	var res sql.Result
	if fresh.Role == RoleSuperAdmin && !fresh.Disabled {
		res, ok = a.guardedLastSuperAdminRemovalLocked(w, func() (sql.Result, error) {
			return deleteUser(false)
		})
		if !ok {
			return
		}
	} else {
		// Pin the pre-state as well: under the lock no user-admin handler
		// can change Role/Disabled, so a 0-row result here means the row
		// is gone, which the re-read below reports as 404.
		res, err = deleteUser(true)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if u, err := a.findUserByID(id); err != nil {
			writeInternalErr(w, err)
			return
		} else if u == nil {
			writeErr(w, http.StatusNotFound, "用户不存在")
			return
		} else {
			writeErr(w, http.StatusBadRequest, "该账号状态已变化，请重试")
			return
		}
	}
	detail := "删除用户 " + target.Username
	if revokedTokens > 0 {
		detail += "，连带吊销其 " + strconv.FormatInt(revokedTokens, 10) + " 个 API Token"
	}
	a.auditLog(r, auditUserDelete, "user", auditID(target.ID), detail)
	writeOK(w, map[string]string{"message": "已删除 " + target.Username})
}

// handleResetUserPassword lets the super admin set a new password for another
// admin (e.g. a compromised or orphaned account). The route is superAdminOnly;
// resetting your own password here is refused because this endpoint skips the
// current-password check that change-password requires. TokenVersion+1 logs
// the target out of all sessions immediately, and the target's API tokens
// are deleted in the same transaction (1C: a reset is a security action,
// so long-lived client tokens must not survive it — unlike the owner's
// own password change, which leaves tokens alone).
func (a *App) handleResetUserPassword(w http.ResponseWriter, r *http.Request) {
	var req ResetUserPasswordRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len([]rune(normalizePassword(req.Password))) < 8 {
		writeErr(w, http.StatusBadRequest, "密码至少 8 位")
		return
	}
	target, ok := a.loadUserTarget(w, r, "请在系统设置中修改自己的密码")
	if !ok {
		return
	}
	if target.Role == RoleSuperAdmin {
		writeErr(w, http.StatusForbidden, "超级管理员密码不可在此重置")
		return
	}
	// L4: same-value rejection, like change-password has: resetting to the
	// current password used to write the same hash, bump TokenVersion and
	// log the target out while changing nothing.
	if ok, _ := VerifyPassword(normalizePassword(req.Password), target.PasswordHash); ok {
		writeErr(w, http.StatusBadRequest, "新密码不能与当前密码相同")
		return
	}
	// Hash before taking the lock: bcrypt takes ~250ms and the lock must
	// only cover one SELECT + one UPDATE.
	newHash := HashPassword(normalizePassword(req.Password))
	// S1+S3: the mutation runs under userAdminMu on a fresh row, and the
	// UPDATE pins Role=Admin and the old hash. A concurrent promote between
	// the snapshot load and this write could otherwise let another admin
	// reset a SuperAdmin's password, and a concurrent reset would silently
	// overwrite the first one's password with two 200s.
	userAdminMu.Lock()
	defer userAdminMu.Unlock()
	fresh, err := a.findUserByID(target.ID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if fresh == nil {
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	if fresh.Role == RoleSuperAdmin {
		writeErr(w, http.StatusForbidden, "超级管理员密码不可在此重置")
		return
	}
	// Password update + API-token purge commit together (1C).
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	res, err := tx.Exec(a.db.Rebind(`UPDATE "Users" SET "PasswordHash" = ?, "TokenVersion" = "TokenVersion" + 1 WHERE "Id" = ? AND "Role" = ? AND "PasswordHash" = ?`), newHash, target.ID, int(RoleAdmin), target.PasswordHash)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	var revokedTokens int64
	if n, _ := res.RowsAffected(); n > 0 {
		if revokedTokens, err = a.deleteApiTokensOfUserTx(tx, target.ID); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		u, err := a.findUserByID(target.ID)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if u == nil {
			writeErr(w, http.StatusNotFound, "用户不存在")
			return
		}
		if u.Role == RoleSuperAdmin {
			writeErr(w, http.StatusForbidden, "超级管理员密码不可在此重置")
			return
		}
		if ok, _ := VerifyPassword(normalizePassword(req.Password), u.PasswordHash); ok {
			writeErr(w, http.StatusBadRequest, "新密码不能与当前密码相同")
			return
		}
		writeErr(w, http.StatusBadRequest, "该账号密码已被修改，请重试")
		return
	}
	resetDetail := "重置用户 " + target.Username + " 的密码"
	if revokedTokens > 0 {
		resetDetail += "，连带吊销其 " + strconv.FormatInt(revokedTokens, 10) + " 个 API Token"
	}
	a.auditLog(r, auditUserResetPassword, "user", auditID(target.ID), resetDetail)
	msg := "已重置 " + target.Username + " 的密码，该账号需重新登录"
	if fresh.Disabled {
		msg = "已重置 " + target.Username + " 的密码，该账号当前已禁用，启用后需用新密码重新登录"
	}
	writeOK(w, map[string]string{"message": msg})
}

// countEnabledSuperAdmins counts accounts that can still administer users:
// role SuperAdmin and not disabled. Every guard that could remove the last
// one (demote, disable) consults this so user management can never lock
// itself out — a disabled SuperAdmin does not count, because it cannot act.
func (a *App) countEnabledSuperAdmins() (int, error) {
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Users" WHERE "Role" = 0 AND "Disabled" = ` + a.db.False()).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// handleChangeUserRole lets the super admin promote an Admin to SuperAdmin or
// demote a SuperAdmin to Admin (Phase 4-5 item 10). The route is
// superAdminOnly; the guards below are the second layer: changing your own
// role would lock you out of (or into) user management, and demoting the
// last enabled SuperAdmin would leave nobody able to manage users. The
// target's sessions are invalidated (TokenVersion+1) so the new role applies
// on the next request instead of lingering in old tokens.
func (a *App) handleChangeUserRole(w http.ResponseWriter, r *http.Request) {
	var req ChangeUserRoleRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var role UserRole
	switch req.Role {
	case RoleSuperAdmin.String():
		role = RoleSuperAdmin
	case RoleAdmin.String():
		role = RoleAdmin
	default:
		writeErr(w, http.StatusBadRequest, "角色不正确")
		return
	}
	target, ok := a.loadUserTarget(w, r, "不能更改自己的角色")
	if !ok {
		return
	}
	// S1: the whole mutation runs under userAdminMu, and every decision
	// below is made on a fresh row read under the lock — never on the
	// snapshot loadUserTarget returned. A concurrent enable/disable/promote
	// between the load and the UPDATE could otherwise demote an enabled
	// SuperAdmin the guard already counted (S1), or promote an account
	// whose MFA was just turned off (S2).
	userAdminMu.Lock()
	defer userAdminMu.Unlock()
	fresh, err := a.findUserByID(target.ID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if fresh == nil {
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	if fresh.Role == role {
		writeErr(w, http.StatusBadRequest, "该账号已经是"+role.String())
		return
	}
	// M1: a SuperAdmin must have MFA. Without this, demote → disable MFA →
	// promote strips another super admin's second factor in three steps,
	// which is exactly what handleDisableUserMfa's guard exists to prevent.
	// Existing accounts are unaffected (only the promotion action is gated);
	// the seeded admin is already a SuperAdmin.
	if role == RoleSuperAdmin && !fresh.MfaEnabled {
		writeErr(w, http.StatusBadRequest, "提升为超级管理员前请先开启 MFA")
		return
	}
	// S2+S4: the UPDATE pins the pre-state (old role, and MfaEnabled for a
	// promote), so a concurrent duplicate or a self-service MFA-off landing
	// between the check and the write cannot slip through: the loser
	// affects 0 rows and gets the matching 400 below instead of a second
	// 200.
	update := func() (sql.Result, error) {
		if role == RoleSuperAdmin {
			return a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "Role" = ?, "TokenVersion" = "TokenVersion" + 1 WHERE "Id" = ? AND "Role" = ? AND "MfaEnabled" = ?`), int(role), target.ID, int(fresh.Role), a.db.BoolValue(true))
		}
		return a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "Role" = ?, "TokenVersion" = "TokenVersion" + 1 WHERE "Id" = ? AND "Role" = ?`), int(role), target.ID, int(fresh.Role))
	}
	var res sql.Result
	if fresh.Role == RoleSuperAdmin && role == RoleAdmin && !fresh.Disabled {
		// Only an enabled SuperAdmin counts toward the "at least one"
		// invariant: demoting an already-disabled one removes nobody who
		// can act, so it needs no guard — but the guarded path runs the
		// count and the UPDATE under userAdminMu.
		var ok bool
		res, ok = a.guardedLastSuperAdminRemovalLocked(w, update)
		if !ok {
			return
		}
	} else {
		var err error
		res, err = update()
		if err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		u, err := a.findUserByID(target.ID)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if u == nil {
			writeErr(w, http.StatusNotFound, "用户不存在")
			return
		}
		if u.Role == role {
			writeErr(w, http.StatusBadRequest, "该账号已经是"+role.String())
			return
		}
		if role == RoleSuperAdmin && !u.MfaEnabled {
			writeErr(w, http.StatusBadRequest, "提升为超级管理员前请先开启 MFA")
			return
		}
		writeErr(w, http.StatusBadRequest, "该账号状态已变化，请重试")
		return
	}
	a.auditLog(r, auditUserRole, "user", auditID(target.ID), target.Username+" 角色设为 "+role.String())
	msg := target.Username + " 已设为 " + role.String() + "，该账号需重新登录"
	if fresh.Disabled {
		msg = target.Username + " 已设为 " + role.String() + "，该账号当前已禁用，启用后需重新登录"
	}
	writeOK(w, map[string]string{"message": msg})
}

// handleSetUserDisabled suspends or resumes an account (Phase 4-5 item 11).
// The route is superAdminOnly; the guards mirror the role change: disabling
// yourself or the last enabled SuperAdmin would lock user management out.
// Disabling invalidates the target's sessions (TokenVersion+1) so a
// suspended account is cut off immediately, not at token expiry, and
// deletes the target's API tokens in the same transaction (1C) — so
// re-enabling the account never revives its old client tokens.
func (a *App) handleSetUserDisabled(w http.ResponseWriter, r *http.Request) {
	var req SetUserDisabledRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Disabled == nil {
		writeErr(w, http.StatusBadRequest, "缺少 disabled 字段")
		return
	}
	disabled := *req.Disabled
	target, ok := a.loadUserTarget(w, r, "不能禁用当前登录账号")
	if !ok {
		return
	}
	// S1+S5: the whole mutation runs under userAdminMu, and the pre-check
	// and the branch are decided on a fresh row read under the lock. A
	// concurrent duplicate therefore sees the already-flipped state in its
	// pre-check and answers 400 — it never reaches the guard, so the
	// guarded duplicate-disable can no longer come back 403.
	userAdminMu.Lock()
	defer userAdminMu.Unlock()
	fresh, err := a.findUserByID(target.ID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if fresh == nil {
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	if fresh.Disabled == disabled {
		writeDisabledStateErr(w, disabled)
		return
	}
	// One conditional write for all branches; disabling also purges
	// the account's API tokens in the same transaction (1C).
	// Conditional write: a concurrent flip of the same account must
	// not report success twice. The WHERE pins the pre-state, so the
	// loser affects 0 rows and gets 400 below instead of a second 200.
	// Enabling bumps TokenVersion too: a session minted before the
	// suspension must stay dead after re-enable, not revive (API
	// tokens were deleted at disable time, so they cannot revive).
	var revokedTokens int64
	flip := func() (sql.Result, error) {
		tx, err := a.db.sql.Begin()
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		res, err := tx.Exec(a.db.Rebind(`UPDATE "Users" SET "Disabled" = ?, "TokenVersion" = "TokenVersion" + 1 WHERE "Id" = ? AND "Disabled" = ?`),
			a.db.BoolValue(disabled), target.ID, a.db.BoolValue(!disabled))
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n > 0 && disabled {
			if revokedTokens, err = a.deleteApiTokensOfUserTx(tx, target.ID); err != nil {
				return nil, err
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return res, nil
	}
	var res sql.Result
	if disabled && fresh.Role == RoleSuperAdmin {
		var ok bool
		res, ok = a.guardedLastSuperAdminRemovalLocked(w, flip)
		if !ok {
			return
		}
	} else {
		var err error
		res, err = flip()
		if err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// The conditional write above is the reason this can happen
		// without the user being gone: a concurrent request already
		// flipped the state. Tell the two cases apart instead of
		// reporting every 0-row write as 404.
		u, err := a.findUserByID(target.ID)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if u == nil {
			writeErr(w, http.StatusNotFound, "用户不存在")
			return
		}
		writeDisabledStateErr(w, disabled)
		return
	}
	if disabled {
		disableDetail := "禁用用户 " + target.Username
		if revokedTokens > 0 {
			disableDetail += "，连带吊销其 " + strconv.FormatInt(revokedTokens, 10) + " 个 API Token"
		}
		a.auditLog(r, auditUserDisable, "user", auditID(target.ID), disableDetail)
		writeOK(w, map[string]string{"message": "已禁用 " + target.Username + "，该账号已无法登录"})
	} else {
		a.auditLog(r, auditUserEnable, "user", auditID(target.ID), "启用用户 "+target.Username)
		writeOK(w, map[string]string{"message": "已启用 " + target.Username + "，该账号需重新登录"})
	}
}

// handleDisableUserMfa lets the super admin turn off another admin's MFA
// (Phase 4-5 item 12) — the emergency path when the account owner loses
// their authenticator and cannot pass the second factor at all. The route
// is superAdminOnly; the guards mirror reset-password: your own MFA is
// managed in account settings (which requires both factors), and a
// SuperAdmin's MFA is never touched here, so one super admin cannot strip
// another's second factor. The target re-enrolls from account settings;
// enabling for someone else is impossible by design (it needs their own
// authenticator scan). TokenVersion+1 logs the target out immediately.
func (a *App) handleDisableUserMfa(w http.ResponseWriter, r *http.Request) {
	target, ok := a.loadUserTarget(w, r, "请在系统设置中关闭自己的 MFA")
	if !ok {
		return
	}
	// S1+S4: the mutation runs under userAdminMu on a fresh row, and the
	// UPDATE pins MfaEnabled, so a concurrent duplicate answers 400
	// instead of a second 200, and a concurrent promote cannot turn the
	// target into a SuperAdmin between the refusal check and the write.
	userAdminMu.Lock()
	defer userAdminMu.Unlock()
	fresh, err := a.findUserByID(target.ID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if fresh == nil {
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	if fresh.Role == RoleSuperAdmin {
		writeErr(w, http.StatusForbidden, "超级管理员的 MFA 不可在此关闭")
		return
	}
	if fresh.Disabled {
		writeErr(w, http.StatusBadRequest, "该账号已禁用，请先启用")
		return
	}
	if !fresh.MfaEnabled {
		writeErr(w, http.StatusBadRequest, "该账号未开启 MFA")
		return
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = ?, "MfaSecret" = NULL, "TokenVersion" = "TokenVersion" + 1 WHERE "Id" = ? AND "MfaEnabled" = ?`), a.db.BoolValue(false), target.ID, a.db.BoolValue(true))
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		u, err := a.findUserByID(target.ID)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if u == nil {
			writeErr(w, http.StatusNotFound, "用户不存在")
			return
		}
		if u.Role == RoleSuperAdmin {
			writeErr(w, http.StatusForbidden, "超级管理员的 MFA 不可在此关闭")
			return
		}
		if u.Disabled {
			writeErr(w, http.StatusBadRequest, "该账号已禁用，请先启用")
			return
		}
		writeErr(w, http.StatusBadRequest, "该账号未开启 MFA")
		return
	}
	a.auditLog(r, auditUserMfaDisable, "user", auditID(target.ID), "关闭用户 "+target.Username+" 的 MFA")
	writeOK(w, map[string]string{"message": "已关闭 " + target.Username + " 的 MFA，该账号需重新登录并由本人重新绑定"})
}

func (a *App) findUserByUsername(username string) (*User, error) {
	row := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id","Username","PasswordHash","Role","MfaSecret","MfaEnabled","Disabled","TokenVersion","CreatedAt" FROM "Users" WHERE "Username" = ?`), username)
	var (
		u         User
		role      int
		mfaSecret sql.NullString
		mfa       any
		disabled  any
		createdAt any
	)
	if err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &role, &mfaSecret, &mfa, &disabled, &u.TokenVersion, &createdAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	u.Role = UserRole(role)
	u.MfaSecret = nullableString(mfaSecret)
	u.MfaEnabled = scanBool(mfa)
	u.Disabled = scanBool(disabled)
	u.CreatedAt = scanTime(createdAt)
	return &u, nil
}
