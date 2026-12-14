package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func insertTestUser(t *testing.T, a *App, username string, role UserRole) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Users" ("Username","PasswordHash","Role","MfaSecret","MfaEnabled","CreatedAt") VALUES (?,?,?,?,?,?)`),
		username, HashPassword("long-enough-123"), int(role), nil, a.db.BoolValue(false), a.db.now())
	if err != nil {
		t.Fatalf("插入测试用户 %s 失败: %v", username, err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

func userIDByName(t *testing.T, a *App, username string) int {
	t.Helper()
	var id int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Users" WHERE "Username" = ?`), username).Scan(&id); err != nil {
		t.Fatalf("查用户 %s 的 Id 失败: %v", username, err)
	}
	return id
}

func userExists(t *testing.T, a *App, id int) bool {
	t.Helper()
	var n int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Users" WHERE "Id" = ?`), id).Scan(&n); err != nil {
		t.Fatalf("查用户 %d 是否存在失败: %v", id, err)
	}
	return n > 0
}

// Deleting users must not be able to lock the console out: the current login
// and the last enabled SuperAdmin are refused, while an ordinary Admin or a
// non-last SuperAdmin can be removed (L1-A: same count guard as demote/disable
// since the multi-SuperAdmin model landed).
func TestDeleteUserGuards(t *testing.T) {
	a := newTestApp(t)
	adminID := userIDByName(t, a, "admin") // seeded SuperAdmin
	super2ID := insertTestUser(t, a, "super2", RoleSuperAdmin)
	victimID := insertTestUser(t, a, "victim", RoleAdmin)

	do := func(actor, id string) int {
		t.Helper()
		req := httptest.NewRequest("DELETE", "/api/auth/users/"+id, nil)
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: actor, Role: "SuperAdmin"}))
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		a.handleDeleteUser(rec, req)
		return rec.Code
	}

	if code := do("admin", strconv.Itoa(victimID)); code != http.StatusOK {
		t.Fatalf("删除普通管理员应返回 200，实际 %d", code)
	}
	if userExists(t, a, victimID) {
		t.Fatal("删除成功后用户行应消失")
	}
	if code := do("admin", strconv.Itoa(super2ID)); code != http.StatusOK {
		t.Fatalf("删除非最后一位超管应返回 200，实际 %d", code)
	}
	if userExists(t, a, super2ID) {
		t.Fatal("删除成功后用户行应消失")
	}
	if code := do("admin", strconv.Itoa(adminID)); code != http.StatusForbidden {
		t.Fatalf("删除当前登录账号应返回 403，实际 %d", code)
	}
	// Only admin is left as an enabled SuperAdmin now; a forged non-self
	// SuperAdmin actor must still be refused (handler second layer).
	if code := do("ghost", strconv.Itoa(adminID)); code != http.StatusForbidden {
		t.Fatalf("删除最后一位启用的超管应返回 403，实际 %d", code)
	}
	if !userExists(t, a, adminID) {
		t.Fatal("被拒绝的删除不应删除用户")
	}
	if code := do("admin", "99999"); code != http.StatusNotFound {
		t.Fatalf("删除不存在的用户应返回 404，实际 %d", code)
	}
	if code := do("admin", "abc"); code != http.StatusBadRequest {
		t.Fatalf("非法 ID 应返回 400，实际 %d", code)
	}
}

// Resetting another admin's password must enforce the same >=8 rule, refuse
// self-service (which would skip the current-password check) and SuperAdmin
// targets, and invalidate the target's sessions via TokenVersion+1.
func TestResetUserPasswordGuards(t *testing.T) {
	a := newTestApp(t)
	adminID := userIDByName(t, a, "admin")
	super2ID := insertTestUser(t, a, "super2", RoleSuperAdmin)
	victimID := insertTestUser(t, a, "victim", RoleAdmin)

	do := func(id int, body string) int {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(id)+"/reset-password", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleResetUserPassword(rec, req)
		return rec.Code
	}
	hashOf := func(id int) (string, int) {
		t.Helper()
		var hash string
		var ver int
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "PasswordHash","TokenVersion" FROM "Users" WHERE "Id" = ?`), id).Scan(&hash, &ver); err != nil {
			t.Fatalf("读用户 %d 的口令哈希失败: %v", id, err)
		}
		return hash, ver
	}

	if code := do(victimID, `{"password":"short"}`); code != http.StatusBadRequest {
		t.Fatalf("短密码应返回 400，实际 %d", code)
	}
	if code := do(adminID, `{"password":"new-password-123"}`); code != http.StatusForbidden {
		t.Fatalf("重置自己的密码应返回 403，实际 %d", code)
	}
	if code := do(super2ID, `{"password":"new-password-123"}`); code != http.StatusForbidden {
		t.Fatalf("重置超级管理员密码应返回 403，实际 %d", code)
	}
	if code := do(99999, `{"password":"new-password-123"}`); code != http.StatusNotFound {
		t.Fatalf("重置不存在的用户应返回 404，实际 %d", code)
	}
	oldHash, oldVer := hashOf(victimID)
	if code := do(victimID, `{"password":"new-password-123"}`); code != http.StatusOK {
		t.Fatalf("重置普通管理员密码应返回 200，实际 %d", code)
	}
	newHash, newVer := hashOf(victimID)
	if newHash == oldHash {
		t.Fatal("重置后口令哈希应变化")
	}
	if ok, _ := VerifyPassword("new-password-123", newHash); !ok {
		t.Fatal("新密码应能通过校验")
	}
	if ok, _ := VerifyPassword("long-enough-123", newHash); ok {
		t.Fatal("旧密码重置后应失效")
	}
	if newVer != oldVer+1 {
		t.Fatalf("重置后 TokenVersion 应 +1（旧会话失效），实际 %d -> %d", oldVer, newVer)
	}
}

// The duplicate check used to run on the raw username while the insert used
// the trimmed one, so " tester " slipped past the 409 when "tester" existed.
func TestCreateUserTrimsUsernameConsistently(t *testing.T) {
	a := newTestApp(t)
	do := func(username string) int {
		t.Helper()
		body := fmt.Sprintf(`{"username":%q,"password":"long-enough-123"}`, username)
		req := httptest.NewRequest("POST", "/api/auth/users", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		rec := httptest.NewRecorder()
		a.handleCreateUser(rec, req)
		return rec.Code
	}
	if code := do("tester"); code != http.StatusOK {
		t.Fatalf("首次创建应返回 200，实际 %d", code)
	}
	if code := do(" tester "); code != http.StatusConflict {
		t.Fatalf("带空格的重复用户名应返回 409，实际 %d", code)
	}
}

// Phase 4-5 item 10: role changes. Promotion is always safe; demotion and
// the last-SuperAdmin guard are what must hold. The last-guard is exercised
// with a forged non-self SuperAdmin actor: through the real API it is
// unreachable (the caller is always an enabled SuperAdmin, so demoting
// another one never leaves zero), and the handler guard is the second layer
// for a forged or stale client — the same pattern as the delete guards.
func TestChangeUserRoleGuards(t *testing.T) {
	a := newTestApp(t)
	adminID := userIDByName(t, a, "admin") // seeded SuperAdmin
	super2ID := insertTestUser(t, a, "super2", RoleSuperAdmin)
	victimID := insertTestUser(t, a, "victim", RoleAdmin)

	do := func(actor string, id int, body string) int {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(id)+"/role", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: actor, Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleChangeUserRole(rec, req)
		return rec.Code
	}
	roleOf := func(id int) UserRole {
		t.Helper()
		u, err := a.findUserByID(id)
		if err != nil || u == nil {
			t.Fatalf("读用户 %d 失败: %v", id, err)
		}
		return u.Role
	}
	verOf := func(id int) int {
		t.Helper()
		var ver int
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "TokenVersion" FROM "Users" WHERE "Id" = ?`), id).Scan(&ver); err != nil {
			t.Fatal(err)
		}
		return ver
	}

	// Promote the Admin, then demote back: both succeed and bump TokenVersion.
	// M1: promotion requires MFA — without it the promote step is refused.
	if code := do("admin", victimID, `{"role":"SuperAdmin"}`); code != http.StatusBadRequest {
		t.Fatalf("未开 MFA 就提升应返回 400，实际 %d", code)
	}
	if roleOf(victimID) != RoleAdmin {
		t.Fatal("被拒绝的提升不应改变角色")
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = ?, "MfaSecret" = ? WHERE "Id" = ?`),
		a.db.BoolValue(true), "test-secret", victimID); err != nil {
		t.Fatal(err)
	}
	verBefore := verOf(victimID)
	if code := do("admin", victimID, `{"role":"SuperAdmin"}`); code != http.StatusOK {
		t.Fatalf("提升普通管理员应返回 200，实际 %d", code)
	}
	if roleOf(victimID) != RoleSuperAdmin {
		t.Fatal("提升后角色应为 SuperAdmin")
	}
	if verOf(victimID) != verBefore+1 {
		t.Fatal("角色变更后 TokenVersion 应 +1（旧会话失效）")
	}
	if code := do("admin", victimID, `{"role":"Admin"}`); code != http.StatusOK {
		t.Fatalf("降级回普通管理员应返回 200，实际 %d", code)
	}
	if roleOf(victimID) != RoleAdmin {
		t.Fatal("降级后角色应为 Admin")
	}
	// Same role / bad role / missing user.
	if code := do("admin", victimID, `{"role":"Admin"}`); code != http.StatusBadRequest {
		t.Fatalf("改成已有角色应返回 400，实际 %d", code)
	}
	if code := do("admin", victimID, `{"role":"Owner"}`); code != http.StatusBadRequest {
		t.Fatalf("非法角色名应返回 400，实际 %d", code)
	}
	if code := do("admin", 99999, `{"role":"SuperAdmin"}`); code != http.StatusNotFound {
		t.Fatalf("改不存在的用户应返回 404，实际 %d", code)
	}
	// Self-change is refused even though the actor is a SuperAdmin.
	if code := do("admin", adminID, `{"role":"Admin"}`); code != http.StatusForbidden {
		t.Fatalf("改自己的角色应返回 403，实际 %d", code)
	}
	// Last enabled SuperAdmin: demote super2 first (leaves only admin),
	// then a forged non-self SuperAdmin actor tries to demote admin.
	if code := do("admin", super2ID, `{"role":"Admin"}`); code != http.StatusOK {
		t.Fatalf("降级第二位超管应返回 200，实际 %d", code)
	}
	if code := do("ghost", adminID, `{"role":"Admin"}`); code != http.StatusForbidden {
		t.Fatalf("降级最后一位启用的超管应返回 403，实际 %d", code)
	}
	if roleOf(adminID) != RoleSuperAdmin {
		t.Fatal("被拒绝的降级不应改变角色")
	}
}

// Phase 4-5 item 11: suspend / resume. Disabling cuts the account off and
// bumps TokenVersion; re-enabling does not need to.
func TestSetUserDisabledGuards(t *testing.T) {
	a := newTestApp(t)
	adminID := userIDByName(t, a, "admin")
	super2ID := insertTestUser(t, a, "super2", RoleSuperAdmin)
	victimID := insertTestUser(t, a, "victim", RoleAdmin)

	do := func(actor string, id int, disabled bool) int {
		t.Helper()
		body := fmt.Sprintf(`{"disabled":%v}`, disabled)
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(id)+"/disabled", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: actor, Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleSetUserDisabled(rec, req)
		return rec.Code
	}
	stateOf := func(id int) (bool, int) {
		t.Helper()
		var disabled any
		var ver int
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Disabled","TokenVersion" FROM "Users" WHERE "Id" = ?`), id).Scan(&disabled, &ver); err != nil {
			t.Fatal(err)
		}
		return scanBool(disabled), ver
	}

	_, verBefore := stateOf(victimID)
	if code := do("admin", victimID, true); code != http.StatusOK {
		t.Fatalf("禁用普通管理员应返回 200，实际 %d", code)
	}
	dis, ver := stateOf(victimID)
	if !dis {
		t.Fatal("禁用后 Disabled 应为 true")
	}
	if ver != verBefore+1 {
		t.Fatalf("禁用后 TokenVersion 应 +1（旧会话失效），实际 %d -> %d", verBefore, ver)
	}
	if code := do("admin", victimID, true); code != http.StatusBadRequest {
		t.Fatalf("重复禁用应返回 400，实际 %d", code)
	}
	verBefore = ver
	if code := do("admin", victimID, false); code != http.StatusOK {
		t.Fatalf("重新启用应返回 200，实际 %d", code)
	}
	dis, ver = stateOf(victimID)
	if dis {
		t.Fatal("启用后 Disabled 应为 false")
	}
	// D-round: enabling bumps TokenVersion too, so a token minted before
	// the suspension cannot revive after re-enable.
	if ver != verBefore+1 {
		t.Fatalf("启用后 TokenVersion 应 +1（旧令牌不复活），实际 %d -> %d", verBefore, ver)
	}
	if code := do("admin", victimID, false); code != http.StatusBadRequest {
		t.Fatalf("重复启用应返回 400，实际 %d", code)
	}
	// P3-3: a missing disabled field must be a 400, not a silent re-enable.
	{
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(victimID)+"/disabled", strings.NewReader(`{}`))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(victimID))
		rec := httptest.NewRecorder()
		a.handleSetUserDisabled(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("缺 disabled 字段应返回 400，实际 %d", rec.Code)
		}
	}
	if code := do("admin", adminID, true); code != http.StatusForbidden {
		t.Fatalf("禁用自己应返回 403，实际 %d", code)
	}
	if code := do("admin", 99999, true); code != http.StatusNotFound {
		t.Fatalf("禁用不存在的用户应返回 404，实际 %d", code)
	}
	// Disabling a second SuperAdmin is fine; disabling the last enabled one
	// is refused (forged non-self actor: see TestChangeUserRoleGuards).
	if code := do("admin", super2ID, true); code != http.StatusOK {
		t.Fatalf("禁用第二位超管应返回 200，实际 %d", code)
	}
	if code := do("ghost", adminID, true); code != http.StatusForbidden {
		t.Fatalf("禁用最后一位启用的超管应返回 403，实际 %d", code)
	}
	dis, _ = stateOf(adminID)
	if dis {
		t.Fatal("被拒绝的禁用不应改变状态")
	}
}

// Phase 4-5 item 12: super-admin MFA reset for another Admin. Self-service
// and SuperAdmin targets are refused, like reset-password; an account whose
// MFA is not enabled is a 400.
func TestDisableUserMfaGuards(t *testing.T) {
	a := newTestApp(t)
	adminID := userIDByName(t, a, "admin")
	super2ID := insertTestUser(t, a, "super2", RoleSuperAdmin)
	victimID := insertTestUser(t, a, "victim", RoleAdmin)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = ?, "MfaSecret" = ? WHERE "Id" = ?`),
		a.db.BoolValue(true), "test-secret", victimID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = ?, "MfaSecret" = ? WHERE "Id" = ?`),
		a.db.BoolValue(true), "test-secret", super2ID); err != nil {
		t.Fatal(err)
	}

	do := func(actor string, id int) int {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(id)+"/mfa-disable", nil)
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: actor, Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleDisableUserMfa(rec, req)
		return rec.Code
	}
	mfaOf := func(id int) (bool, *string, int) {
		t.Helper()
		var enabled any
		var secret sql.NullString
		var ver int
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "MfaEnabled","MfaSecret","TokenVersion" FROM "Users" WHERE "Id" = ?`), id).Scan(&enabled, &secret, &ver); err != nil {
			t.Fatal(err)
		}
		var s *string
		if secret.Valid {
			s = &secret.String
		}
		return scanBool(enabled), s, ver
	}

	if code := do("admin", adminID); code != http.StatusForbidden {
		t.Fatalf("关闭自己的 MFA 应返回 403，实际 %d", code)
	}
	if code := do("admin", super2ID); code != http.StatusForbidden {
		t.Fatalf("关闭超级管理员的 MFA 应返回 403，实际 %d", code)
	}
	if code := do("admin", 99999); code != http.StatusNotFound {
		t.Fatalf("关闭不存在用户的 MFA 应返回 404，实际 %d", code)
	}
	_, _, verBefore := mfaOf(victimID)
	if code := do("admin", victimID); code != http.StatusOK {
		t.Fatalf("关闭普通管理员的 MFA 应返回 200，实际 %d", code)
	}
	enabled, secret, ver := mfaOf(victimID)
	if enabled {
		t.Fatal("关闭后 MfaEnabled 应为 false")
	}
	if secret != nil {
		t.Fatal("关闭后 MfaSecret 应清空")
	}
	if ver != verBefore+1 {
		t.Fatalf("关闭 MFA 后 TokenVersion 应 +1，实际 %d -> %d", verBefore, ver)
	}
	if code := do("admin", victimID); code != http.StatusBadRequest {
		t.Fatalf("MFA 未开启时再关应返回 400，实际 %d", code)
	}
}

// Phase 4-5 item 11: a disabled account cannot log in even with the right
// password — the 403 lands after the password check (no info leak) and
// before MFA (no TOTP burn). The re-enable control proves the 403 came
// from the disabled flag, not from the captcha plumbing.
func TestLoginRejectsDisabledUser(t *testing.T) {
	a := newTestApp(t)
	a.loginGuard = newLoginLimiter()
	a.loginIPGuard = newQueryLimiter(time.Hour, 1000)
	a.captchaGuard = newQueryLimiter(time.Hour, 1000)
	a.mfaGuard = newQueryLimiter(time.Hour, 1000)
	a.captcha = NewCaptchaStore()
	a.auth = NewAuth("test-secret") // newTestApp leaves auth nil; the 200 control path issues a token

	victimID := insertTestUser(t, a, "victim", RoleAdmin)
	login := func(password string) (int, string) {
		t.Helper()
		id, _ := a.captcha.Generate("")
		code := a.captcha.store[id].code
		body := fmt.Sprintf(`{"username":"victim","password":%q,"captchaId":%q,"captchaCode":%q}`, password, id, code)
		req := httptest.NewRequest("POST", "/api/auth/login", strings.NewReader(body))
		rec := httptest.NewRecorder()
		a.handleLogin(rec, req)
		var resp struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec.Code, resp.Token
	}
	authed := func(token string) int {
		t.Helper()
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
		req := httptest.NewRequest("GET", "/api/auth/users", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		a.authMiddleware(next).ServeHTTP(rec, req)
		return rec.Code
	}
	// Control: the token works before the account is disabled.
	if code, token := login("long-enough-123"); code != http.StatusOK || token == "" {
		t.Fatalf("启用状态登录应返回 200 并签发 token，实际 %d", code)
	} else {
		if code := authed(token); code != http.StatusOK {
			t.Fatalf("禁用前旧 token 应通过中间件，实际 %d", code)
		}
	}
	code, token := login("long-enough-123")
	if code != http.StatusOK || token == "" {
		t.Fatalf("取旧 token 登录应返回 200，实际 %d", code)
	}
	// Disable through the handler (not raw SQL): only the handler bumps
	// TokenVersion, which is what invalidates the token.
	setDisabled := func(disabled bool) int {
		t.Helper()
		body := fmt.Sprintf(`{"disabled":%v}`, disabled)
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(victimID)+"/disabled", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(victimID))
		rec := httptest.NewRecorder()
		a.handleSetUserDisabled(rec, req)
		return rec.Code
	}
	if code := setDisabled(true); code != http.StatusOK {
		t.Fatalf("禁用应返回 200，实际 %d", code)
	}
	if code, _ := login("long-enough-123"); code != http.StatusForbidden {
		t.Fatalf("禁用账号登录应返回 403，实际 %d", code)
	}
	// P3-2: a wrong password must still be a 401 — the 403 must not leak
	// the disabled state to anyone who cannot already log in.
	if code, _ := login("wrong-password-123"); code != http.StatusUnauthorized {
		t.Fatalf("禁用账号错密码登录应返回 401，实际 %d", code)
	}
	// P3-2: a token issued before the disable must be rejected end to end.
	if code := authed(token); code != http.StatusUnauthorized {
		t.Fatalf("禁用后旧 token 应被中间件拒绝（401），实际 %d", code)
	}
	if code := setDisabled(false); code != http.StatusOK {
		t.Fatalf("重新启用应返回 200，实际 %d", code)
	}
	if code, _ := login("long-enough-123"); code != http.StatusOK {
		t.Fatalf("重新启用后登录应返回 200，实际 %d", code)
	}
}

// M1: demote → disable MFA → promote must not strip a SuperAdmin's second
// factor. The promotion step is refused while MFA is off, so the account
// stays an Admin until it re-enrolls.
func TestPromoteRequiresMfaThreeStep(t *testing.T) {
	a := newTestApp(t)
	super2ID := insertTestUser(t, a, "super2", RoleSuperAdmin)
	enableMfa := func(id int) {
		t.Helper()
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = ?, "MfaSecret" = ? WHERE "Id" = ?`),
			a.db.BoolValue(true), "test-secret", id); err != nil {
			t.Fatal(err)
		}
	}
	enableMfa(super2ID)
	role := func(id int, body string) int {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(id)+"/role", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleChangeUserRole(rec, req)
		return rec.Code
	}
	mfaOff := func(id int) int {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(id)+"/mfa-disable", nil)
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleDisableUserMfa(rec, req)
		return rec.Code
	}
	roleOf := func(id int) UserRole {
		t.Helper()
		u, err := a.findUserByID(id)
		if err != nil || u == nil {
			t.Fatalf("读用户 %d 失败: %v", id, err)
		}
		return u.Role
	}

	if code := role(super2ID, `{"role":"Admin"}`); code != http.StatusOK {
		t.Fatalf("第一步降级应返回 200，实际 %d", code)
	}
	if code := mfaOff(super2ID); code != http.StatusOK {
		t.Fatalf("第二步代关 MFA 应返回 200，实际 %d", code)
	}
	if code := role(super2ID, `{"role":"SuperAdmin"}`); code != http.StatusBadRequest {
		t.Fatalf("第三步无 MFA 提升应返回 400，实际 %d", code)
	}
	if roleOf(super2ID) != RoleAdmin {
		t.Fatal("被拒绝的提升不应改变角色")
	}
	enableMfa(super2ID)
	if code := role(super2ID, `{"role":"SuperAdmin"}`); code != http.StatusOK {
		t.Fatalf("重新开 MFA 后提升应返回 200，实际 %d", code)
	}
}

// P1/M2: two super admins acting at once must not be able to take the
// enabled-SuperAdmin count to zero. userAdminMu serialises count → UPDATE,
// so exactly one of the two concurrent removals succeeds.
func TestLastSuperAdminGuardConcurrent(t *testing.T) {
	a := newTestApp(t)
	adminID := userIDByName(t, a, "admin")
	super2ID := insertTestUser(t, a, "super2", RoleSuperAdmin)

	var wg sync.WaitGroup
	codes := make([]int, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(super2ID)+"/role", strings.NewReader(`{"role":"Admin"}`))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(super2ID))
		rec := httptest.NewRecorder()
		a.handleChangeUserRole(rec, req)
		codes[0] = rec.Code
	}()
	go func() {
		defer wg.Done()
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(adminID)+"/disabled", strings.NewReader(`{"disabled":true}`))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "super2", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(adminID))
		rec := httptest.NewRecorder()
		a.handleSetUserDisabled(rec, req)
		codes[1] = rec.Code
	}()
	wg.Wait()
	succeeded := 0
	for _, c := range codes {
		if c == http.StatusOK {
			succeeded++
		} else if c != http.StatusForbidden {
			t.Fatalf("并发操作应只返回 200 或 403，实际 %d", c)
		}
	}
	if succeeded != 1 {
		t.Fatalf("两次并发移除应恰好一次成功，实际成功 %d 次（codes %v）", succeeded, codes)
	}
	n, err := a.countEnabledSuperAdmins()
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("并发后应恰好剩 1 位启用的超管，实际 %d", n)
	}
}

// L4/L2 corners: demoting a disabled SuperAdmin needs no guard; promoting a
// disabled Admin works but does not count until re-enabled; MFA-disable on a
// disabled account is refused.
func TestUserAdminStateCorners(t *testing.T) {
	a := newTestApp(t)
	adminID := userIDByName(t, a, "admin")
	super2ID := insertTestUser(t, a, "super2", RoleSuperAdmin)
	victimID := insertTestUser(t, a, "victim", RoleAdmin)
	enableMfa := func(id int) {
		t.Helper()
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = ?, "MfaSecret" = ? WHERE "Id" = ?`),
			a.db.BoolValue(true), "test-secret", id); err != nil {
			t.Fatal(err)
		}
	}
	role := func(id int, body string) int {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(id)+"/role", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleChangeUserRole(rec, req)
		return rec.Code
	}
	setDisabled := func(id int, disabled bool) int {
		t.Helper()
		body := fmt.Sprintf(`{"disabled":%v}`, disabled)
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(id)+"/disabled", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleSetUserDisabled(rec, req)
		return rec.Code
	}
	mfaOff := func(id int) int {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(id)+"/mfa-disable", nil)
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleDisableUserMfa(rec, req)
		return rec.Code
	}
	countSA := func() int {
		t.Helper()
		n, err := a.countEnabledSuperAdmins()
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	_ = adminID

	// Demoting an already-disabled SuperAdmin removes nobody who can act,
	// so the last-SuperAdmin guard must not fire (exemption branch).
	if code := setDisabled(super2ID, true); code != http.StatusOK {
		t.Fatalf("禁用第二位超管应返回 200，实际 %d", code)
	}
	if code := role(super2ID, `{"role":"Admin"}`); code != http.StatusOK {
		t.Fatalf("降级已禁用超管应返回 200，实际 %d", code)
	}
	// Promoting a disabled Admin works, but it does not count as an enabled
	// SuperAdmin until re-enabled.
	enableMfa(victimID)
	if code := setDisabled(victimID, true); code != http.StatusOK {
		t.Fatalf("禁用普通管理员应返回 200，实际 %d", code)
	}
	if code := role(victimID, `{"role":"SuperAdmin"}`); code != http.StatusOK {
		t.Fatalf("提升已禁用管理员应返回 200，实际 %d", code)
	}
	if n := countSA(); n != 1 {
		t.Fatalf("已禁用的超管不应计入，期望 1 位，实际 %d", n)
	}
	if code := setDisabled(victimID, false); code != http.StatusOK {
		t.Fatalf("重新启用应返回 200，实际 %d", code)
	}
	if n := countSA(); n != 2 {
		t.Fatalf("重新启用后应有 2 位启用的超管，实际 %d", n)
	}
	// MFA-disable on a disabled account: refused, MFA state untouched.
	plainID := insertTestUser(t, a, "plain", RoleAdmin)
	enableMfa(plainID)
	if code := setDisabled(plainID, true); code != http.StatusOK {
		t.Fatalf("禁用 plain 应返回 200，实际 %d", code)
	}
	if code := mfaOff(plainID); code != http.StatusBadRequest {
		t.Fatalf("对已禁用账号关 MFA 应返回 400，实际 %d", code)
	}
	u, err := a.findUserByID(plainID)
	if err != nil || u == nil {
		t.Fatal(err)
	}
	if !u.MfaEnabled {
		t.Fatal("被拒绝的关 MFA 不应改变 MFA 状态")
	}
}

// P3-1: deleting a disabled SuperAdmin must not trip the last-SuperAdmin
// guard. The guard counts ENABLED SuperAdmins, and a disabled one is not
// among them — deleting it cannot lock user management out. Demote already
// exempts this case (TestUserAdminStateCorners); delete used not to.
func TestDeleteDisabledSuperAdminWhenLast(t *testing.T) {
	a := newTestApp(t)
	adminID := userIDByName(t, a, "admin") // the only enabled SuperAdmin
	super2ID := insertTestUser(t, a, "super2", RoleSuperAdmin)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "Disabled" = ? WHERE "Id" = ?`),
		a.db.BoolValue(true), super2ID); err != nil {
		t.Fatal(err)
	}
	if n, err := a.countEnabledSuperAdmins(); err != nil || n != 1 {
		t.Fatalf("应只剩 1 位启用的超管，实际 %d (%v)", n, err)
	}

	del := func(actor string, id int) int {
		t.Helper()
		req := httptest.NewRequest("DELETE", "/api/auth/users/"+strconv.Itoa(id), nil)
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: actor, Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleDeleteUser(rec, req)
		return rec.Code
	}

	// Forged non-self actor, so the self-guard cannot mask the count guard.
	if code := del("ghost", super2ID); code != http.StatusOK {
		t.Fatalf("删除已禁用超管应返回 200，实际 %d", code)
	}
	if userExists(t, a, super2ID) {
		t.Fatal("删除成功后用户行应消失")
	}
	if code := del("ghost", adminID); code != http.StatusForbidden {
		t.Fatalf("删除最后一位启用的超管仍应返回 403，实际 %d", code)
	}
}

// P3-3: two concurrent disables of the same account must not both report
// success. The UPDATE pins the pre-state in its WHERE, so the loser affects
// 0 rows and gets 400 ("already disabled") instead of a second 200. Same
// for a concurrent double enable afterwards.
func TestSetUserDisabledConcurrentDuplicate(t *testing.T) {
	a := newTestApp(t)
	victimID := insertTestUser(t, a, "victim", RoleAdmin)

	do := func(disabled bool) int {
		body := fmt.Sprintf(`{"disabled":%v}`, disabled)
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(victimID)+"/disabled", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(victimID))
		rec := httptest.NewRecorder()
		a.handleSetUserDisabled(rec, req)
		return rec.Code
	}
	race := func(disabled bool) {
		t.Helper()
		var wg sync.WaitGroup
		codes := make([]int, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				codes[i] = do(disabled)
			}(i)
		}
		wg.Wait()
		ok, dup := 0, 0
		for _, c := range codes {
			if c == http.StatusOK {
				ok++
			} else if c == http.StatusBadRequest {
				dup++
			} else {
				t.Fatalf("并发重复操作应只返回 200 或 400，实际 %d (codes %v)", c, codes)
			}
		}
		if ok != 1 || dup != 1 {
			t.Fatalf("并发重复操作应恰好一次成功、一次 400，实际成功 %d 次、400 %d 次 (codes %v)", ok, dup, codes)
		}
	}
	stateOf := func() bool {
		t.Helper()
		var disabled any
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Disabled" FROM "Users" WHERE "Id" = ?`), victimID).Scan(&disabled); err != nil {
			t.Fatal(err)
		}
		return scanBool(disabled)
	}

	race(true)
	if !stateOf() {
		t.Fatal("并发禁用后账号应处于禁用态")
	}
	race(false)
	if stateOf() {
		t.Fatal("并发启用后账号应处于启用态")
	}
}

// S1 hammer: delete / promote / delete racing must never take the enabled
// SuperAdmin count to zero. The window is narrow (A must be suspended
// between its snapshot load and its DELETE while B promotes the same target
// and C deletes the last SuperAdmin), so this is a probabilistic smoke test
// rather than a deterministic lock: the fix is correct by construction (all
// user-admin mutations serialise under userAdminMu with a fresh read), and
// the test guards the invariant against future regressions. It runs the
// exact S1 interleave (A delete T, B promote T, C delete SA) every round.
func TestUserAdminThreeWayInterleave(t *testing.T) {
	a := newTestApp(t)

	enableMfa := func(id int) {
		t.Helper()
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = ?, "MfaSecret" = ? WHERE "Id" = ?`),
			a.db.BoolValue(true), "test-secret", id); err != nil {
			t.Fatal(err)
		}
	}
	del := func(actor string, id int) int {
		t.Helper()
		req := httptest.NewRequest("DELETE", "/api/auth/users/"+strconv.Itoa(id), nil)
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: actor, Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleDeleteUser(rec, req)
		return rec.Code
	}
	role := func(id int, body string) int {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(id)+"/role", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleChangeUserRole(rec, req)
		return rec.Code
	}

	// Exactly one enabled SuperAdmin (sa) plus one MFA-enabled Admin (t).
	// The seeded admin is removed from the count first (n==2 at that point,
	// so deleting it as a forged actor is allowed).
	saID := insertTestUser(t, a, "sa", RoleSuperAdmin)
	enableMfa(saID)
	adminID := userIDByName(t, a, "admin")
	if code := del("ghost", adminID); code != http.StatusOK {
		t.Fatalf("清理种子管理员应返回 200，实际 %d", code)
	}
	if n, err := a.countEnabledSuperAdmins(); err != nil || n != 1 {
		t.Fatalf("应只剩 1 位启用的超管，实际 %d (%v)", n, err)
	}

	violations := 0
	// Precompute the password hash once: insertTestUser hashes with bcrypt
	// on every call (~250ms under -race), which would dominate the loop.
	pwHash := HashPassword("long-enough-123")
	insertRaw := func(username string, role UserRole) int {
		t.Helper()
		res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Users" ("Username","PasswordHash","Role","MfaSecret","MfaEnabled","CreatedAt") VALUES (?,?,?,?,?,?)`),
			username, pwHash, int(role), "test-secret", a.db.BoolValue(true), a.db.now())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return int(id)
	}
	for round := 0; round < 100; round++ {
		// Fresh target each round (the previous one may have been deleted).
		tID := insertRaw("t", RoleAdmin)

		var wg sync.WaitGroup
		codes := make([]int, 3)
		wg.Add(3)
		go func() { defer wg.Done(); codes[0] = del("admin", tID) }()                  // A: delete t
		go func() { defer wg.Done(); codes[1] = role(tID, `{"role":"SuperAdmin"}`) }() // B: promote t
		go func() { defer wg.Done(); codes[2] = del("ghost", saID) }()                 // C: delete sa
		wg.Wait()

		if n, err := a.countEnabledSuperAdmins(); err != nil || n < 1 {
			violations++
			t.Logf("round %d: 启用超管数归零 (codes %v)", round, codes)
		}
		// Repair the round's target for the next round (sa survives unless
		// the invariant already broke, in which case re-seed it too).
		if _, err := a.db.sql.Exec(a.db.Rebind(`DELETE FROM "Users" WHERE "Id" = ?`), tID); err != nil {
			t.Fatal(err)
		}
		if !userExists(t, a, saID) {
			saID = insertRaw("sa", RoleSuperAdmin)
		}
	}
	if violations > 0 {
		t.Fatalf("三方交错 %d/100 轮把启用超管数归零", violations)
	}
}

// S2: promote and proxy-MFA-disable racing on the same target must never
// leave a SuperAdmin without MFA. The promote pre-check reads a snapshot;
// without the MfaEnabled pin in the UPDATE, an MFA-off landing between the
// check and the write creates an MFA-less SuperAdmin.
func TestPromoteMfaRace(t *testing.T) {
	a := newTestApp(t)
	victimID := insertTestUser(t, a, "victim", RoleAdmin)

	role := func(body string) int {
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(victimID)+"/role", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(victimID))
		rec := httptest.NewRecorder()
		a.handleChangeUserRole(rec, req)
		return rec.Code
	}
	mfaOff := func() int {
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(victimID)+"/mfa-disable", nil)
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(victimID))
		rec := httptest.NewRecorder()
		a.handleDisableUserMfa(rec, req)
		return rec.Code
	}

	violations := 0
	for i := 0; i < 100; i++ {
		// Reset to Admin + MFA on for every round.
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "Role" = ?, "MfaEnabled" = ?, "MfaSecret" = ?, "Disabled" = ? WHERE "Id" = ?`),
			int(RoleAdmin), a.db.BoolValue(true), "test-secret", a.db.BoolValue(false), victimID); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); role(`{"role":"SuperAdmin"}`) }()
		go func() { defer wg.Done(); mfaOff() }()
		wg.Wait()
		u, err := a.findUserByID(victimID)
		if err != nil || u == nil {
			t.Fatal(err)
		}
		if u.Role == RoleSuperAdmin && !u.MfaEnabled {
			violations++
			t.Logf("round %d: 出现无 MFA 的超管", i)
		}
	}
	if violations > 0 {
		t.Fatalf("提升与关 MFA 竞态 %d/100 轮造出无 MFA 的超管", violations)
	}
}

// S4: the conditional-write pattern must cover role change, MFA-off and
// reset-password too — concurrent duplicates must not both report success.
func TestConcurrentDuplicateRoleMfaPassword(t *testing.T) {
	a := newTestApp(t)

	// Double demote needs n>=3 so the guard does not mask the duplicate.
	super2ID := insertTestUser(t, a, "super2", RoleSuperAdmin)
	super3ID := insertTestUser(t, a, "super3", RoleSuperAdmin)
	_ = super3ID
	victimID := insertTestUser(t, a, "victim", RoleAdmin)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = ?, "MfaSecret" = ? WHERE "Id" = ?`),
		a.db.BoolValue(true), "test-secret", victimID); err != nil {
		t.Fatal(err)
	}

	role := func(id int, body string) int {
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(id)+"/role", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleChangeUserRole(rec, req)
		return rec.Code
	}
	mfaOff := func(id int) int {
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(id)+"/mfa-disable", nil)
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleDisableUserMfa(rec, req)
		return rec.Code
	}
	resetPwd := func(id int, pw string) int {
		body := fmt.Sprintf(`{"password":%q}`, pw)
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(id)+"/reset-password", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleResetUserPassword(rec, req)
		return rec.Code
	}
	race2 := func(fn func() int) []int {
		t.Helper()
		var wg sync.WaitGroup
		codes := make([]int, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(i int) { defer wg.Done(); codes[i] = fn() }(i)
		}
		wg.Wait()
		return codes
	}

	// Two concurrent demotes of the same SuperAdmin: exactly one 200.
	if codes := race2(func() int { return role(super2ID, `{"role":"Admin"}`) }); sortedInts(codes)[0] != 200 || sortedInts(codes)[1] != 400 {
		t.Fatalf("并发重复降级应恰好一次 200、一次 400，实际 %v", codes)
	}
	// Two concurrent MFA-offs: exactly one 200.
	if codes := race2(func() int { return mfaOff(victimID) }); sortedInts(codes)[0] != 200 || sortedInts(codes)[1] != 400 {
		t.Fatalf("并发重复关 MFA 应恰好一次 200、一次 400，实际 %v", codes)
	}
	// Two concurrent resets with different passwords: exactly one 200, and
	// the winner's password is the one that verifies.
	pws := []string{"ResetPass111!", "ResetPass222!"}
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); codes[i] = resetPwd(victimID, pws[i]) }(i)
	}
	wg.Wait()
	if sortedInts(codes)[0] != 200 || sortedInts(codes)[1] != 400 {
		t.Fatalf("并发重置不同密码应恰好一次 200、一次 400，实际 %v", codes)
	}
	u, err := a.findUserByID(victimID)
	if err != nil || u == nil {
		t.Fatal(err)
	}
	ok0, _ := VerifyPassword(pws[0], u.PasswordHash)
	ok1, _ := VerifyPassword(pws[1], u.PasswordHash)
	if !ok0 && !ok1 {
		t.Fatal("重置成功后密码应为两位胜出者之一")
	}
	// Two concurrent resets with the same password: the loser sees the
	// same-value 400, not a second success.
	if codes := race2(func() int { return resetPwd(victimID, "ResetPass333!") }); sortedInts(codes)[0] != 200 || sortedInts(codes)[1] != 400 {
		t.Fatalf("并发重置相同密码应恰好一次 200、一次 400，实际 %v", codes)
	}
}

func sortedInts(in []int) []int {
	out := make([]int, len(in))
	copy(out, in)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// S3: a reset whose snapshot was taken while the target was an Admin must
// not land after the target was promoted. The reset spends ~500ms in bcrypt
// (same-value check + hash) before its UPDATE, so a promote issued right
// after the reset starts always completes first; the reset's lock-internal
// fresh read must then refuse with 403 and the password must stay unchanged.
// Without the lock + fresh read + Role pin, the reset's unconditional UPDATE
// would report 200 and rewrite a SuperAdmin's password. (The logic report
// suggested asserting on the final state alone, but reset-then-promote is a
// legal order that produces the same final state — the race must be biased
// so the promote provably lands first, and the 403 is the observable.)
func TestResetPromoteRace(t *testing.T) {
	a := newTestApp(t)
	victimID := insertTestUser(t, a, "victim", RoleAdmin)
	// Promote requires MFA on.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Users" SET "MfaEnabled" = ?, "MfaSecret" = ? WHERE "Id" = ?`),
		a.db.BoolValue(true), "test-secret", victimID); err != nil {
		t.Fatal(err)
	}
	reset := func() int {
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(victimID)+"/reset-password", strings.NewReader(`{"password":"ResetPass999!"}`))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(victimID))
		rec := httptest.NewRecorder()
		a.handleResetUserPassword(rec, req)
		return rec.Code
	}
	promote := func() int {
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(victimID)+"/role", strings.NewReader(`{"role":"SuperAdmin"}`))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(victimID))
		rec := httptest.NewRecorder()
		a.handleChangeUserRole(rec, req)
		return rec.Code
	}
	// Start the reset, give it 50ms to load its (still-Admin) snapshot and
	// enter bcrypt, then promote — the promote lands ~450ms before the
	// reset's UPDATE, so the reset must see a SuperAdmin in its fresh read.
	resetDone := make(chan int, 1)
	go func() { resetDone <- reset() }()
	time.Sleep(50 * time.Millisecond)
	if code := promote(); code != 200 {
		t.Fatalf("提升应 200，实际 %d", code)
	}
	if code := <-resetDone; code != 403 {
		t.Fatalf("提升先完成后重置应 403，实际 %d", code)
	}
	u, err := a.findUserByID(victimID)
	if err != nil || u == nil {
		t.Fatal(err)
	}
	if u.Role != RoleSuperAdmin {
		t.Fatalf("目标应已是超管，实际 %v", u.Role)
	}
	if ok, _ := VerifyPassword("long-enough-123", u.PasswordHash); !ok {
		t.Fatal("重置被拒后密码应保持原值")
	}
	if ok, _ := VerifyPassword("ResetPass999!", u.PasswordHash); ok {
		t.Fatal("重置被拒后密码不应是重置值")
	}
}

// Logic Should-2: the admin-reset pin must also hold against a writer that
// does NOT take userAdminMu — the account's own password change. Both sides
// pin the hash they verified (the self-change pin is the review P3-3 fix),
// so concurrent admin-reset and self-change must report exactly one 200 and
// one 400, and the final password must be the winner's. The reset is
// launched first (its snapshot is then stale by construction); the
// self-change follows 50ms later and lands its UPDATE ~200ms before the
// reset's, so the reset's pin is the deciding factor.
func TestResetSelfChangeRace(t *testing.T) {
	a := newTestApp(t)
	victimID := insertTestUser(t, a, "victim", RoleAdmin) // password "long-enough-123"
	reset := func() int {
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(victimID)+"/reset-password", strings.NewReader(`{"password":"ResetPass999!"}`))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(victimID))
		rec := httptest.NewRecorder()
		a.handleResetUserPassword(rec, req)
		return rec.Code
	}
	selfChange := func() int {
		req := httptest.NewRequest("POST", "/api/auth/change-password", strings.NewReader(`{"currentPassword":"long-enough-123","newPassword":"SelfChange999!"}`))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "victim", Role: "Admin"}))
		rec := httptest.NewRecorder()
		a.handleChangePassword(rec, req)
		return rec.Code
	}
	resetDone := make(chan int, 1)
	go func() { resetDone <- reset() }()
	time.Sleep(50 * time.Millisecond)
	selfCode := selfChange()
	resetCode := <-resetDone
	codes := sortedInts([]int{resetCode, selfCode})
	if codes[0] != 200 || codes[1] != 400 {
		t.Fatalf("重置与自服务改密竞态应恰好一次 200、一次 400，实际 [reset=%d self=%d]", resetCode, selfCode)
	}
	u, err := a.findUserByID(victimID)
	if err != nil || u == nil {
		t.Fatal(err)
	}
	okReset, _ := VerifyPassword("ResetPass999!", u.PasswordHash)
	okSelf, _ := VerifyPassword("SelfChange999!", u.PasswordHash)
	if !okReset && !okSelf {
		t.Fatal("终态密码应为两位胜出者之一")
	}
}

// S5: two concurrent disables of the same SuperAdmin must answer {200, 400},
// never 403. With the lock-internal fresh read the loser sees the target is
// already disabled in its pre-check and answers 400; without it the loser
// can reach the guard after the count dropped to 1 and get the misleading
// "at least one enabled SuperAdmin" 403.
func TestSetUserDisabledConcurrentDuplicateSuperAdmin(t *testing.T) {
	a := newTestApp(t)
	super2ID := insertTestUser(t, a, "super2", RoleSuperAdmin) // n==2 with the seeded admin

	do := func() int {
		req := httptest.NewRequest("POST", "/api/auth/users/"+strconv.Itoa(super2ID)+"/disabled", strings.NewReader(`{"disabled":true}`))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(super2ID))
		rec := httptest.NewRecorder()
		a.handleSetUserDisabled(rec, req)
		return rec.Code
	}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); codes[i] = do() }(i)
	}
	wg.Wait()
	if sortedInts(codes)[0] != 200 || sortedInts(codes)[1] != 400 {
		t.Fatalf("并发重复禁用超管应恰好一次 200、一次 400，实际 %v", codes)
	}
}
