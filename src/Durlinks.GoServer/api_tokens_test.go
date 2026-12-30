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

// API Token round: creation, hash-only storage, scope/role gating,
// revocation, token-caller refusals, and public /api/me introspection.

func apiTokenAdminReq(a *App, method, path, bearer, body string) *httptest.ResponseRecorder {
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	a.authMiddleware(a.apiRoutes(true)).ServeHTTP(rec, req)
	return rec
}

func apiTokenPublicReq(a *App, method, path, bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	a.portGuard(a.apiRoutes(false)).ServeHTTP(rec, req)
	return rec
}

func jwtFor(t *testing.T, a *App, username string) string {
	t.Helper()
	u, err := a.findUserByUsername(username)
	if err != nil || u == nil {
		t.Fatalf("load %s: %v", username, err)
	}
	return a.auth.IssueToken(u)
}

func createApiTokenViaAPI(t *testing.T, a *App, jwt, body string) (string, int) {
	t.Helper()
	rec := apiTokenAdminReq(a, http.MethodPost, "/api/admin/api-tokens", jwt, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("create token: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Token string      `json:"token"`
		Item  apiTokenDto `json:"item"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.Token, apiTokenPrefix) || len(out.Token) < len(apiTokenPrefix)+40 {
		t.Fatalf("token shape: %q", out.Token)
	}
	return out.Token, out.Item.ID
}

func TestApiTokenCreateAuthAndHashOnlyStorage(t *testing.T) {
	a := authFixApp(t)
	insertTestUser(t, a, "alice", RoleAdmin)
	jwt := jwtFor(t, a, "alice")

	plain, id := createApiTokenViaAPI(t, a, jwt,
		`{"name":"手机客户端","remark":"日常","scope":"write"}`)

	// Only the hash is stored, never the plaintext.
	var stored string
	if err := a.db.sql.QueryRow(a.db.Rebind(
		`SELECT "TokenHash" FROM "ApiTokens" WHERE "Id" = ?`), id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == plain || strings.Contains(stored, plain) {
		t.Fatal("plaintext token stored in database")
	}
	if stored != hashApiToken(plain) {
		t.Fatal("stored value is not the SHA-256 hash")
	}

	// The plaintext authenticates on the admin port.
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/stats", plain, ""); rec.Code != http.StatusOK {
		t.Fatalf("token GET stats: %d %s", rec.Code, rec.Body.String())
	}
	// LastUsedAt was stamped.
	var lastUsed any
	if err := a.db.sql.QueryRow(a.db.Rebind(
		`SELECT "LastUsedAt" FROM "ApiTokens" WHERE "Id" = ?`), id).Scan(&lastUsed); err != nil {
		t.Fatal(err)
	}
	if lastUsed == nil {
		t.Fatal("LastUsedAt not updated after use")
	}

	// The list leaks neither plaintext nor hash.
	rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/api-tokens", jwt, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, plain) || strings.Contains(body, stored) {
		t.Fatalf("list leaks credential material: %s", body)
	}
	var list struct {
		Items []apiTokenDto `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Name != "手机客户端" ||
		list.Items[0].Scope != "write" || list.Items[0].Status != "active" ||
		list.Items[0].ExpiresAt != nil || list.Items[0].OwnerUsername != "alice" {
		t.Fatalf("list item: %+v", list.Items)
	}
}

func TestApiTokenCreateValidation(t *testing.T) {
	a := authFixApp(t)
	insertTestUser(t, a, "alice", RoleAdmin)
	jwt := jwtFor(t, a, "alice")
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	cases := map[string]string{
		"empty name":    `{"name":"  ","scope":"read"}`,
		"long name":     `{"name":"` + strings.Repeat("字", 101) + `","scope":"read"}`,
		"long remark":   `{"name":"x","remark":"` + strings.Repeat("字", 501) + `","scope":"read"}`,
		"bad scope":     `{"name":"x","scope":"admin"}`,
		"missing scope": `{"name":"x"}`,
		"past expiry":   `{"name":"x","scope":"read","expiresAt":"` + past + `"}`,
		"bad expiry":    `{"name":"x","scope":"read","expiresAt":"明天"}`,
	}
	for name, body := range cases {
		if rec := apiTokenAdminReq(a, http.MethodPost, "/api/admin/api-tokens", jwt, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: got %d want 400 (%s)", name, rec.Code, rec.Body.String())
		}
	}
	// A future expiry is accepted and echoed.
	future := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	rec := apiTokenAdminReq(a, http.MethodPost, "/api/admin/api-tokens", jwt,
		`{"name":"x","scope":"read","expiresAt":"`+future+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("future expiry: %d %s", rec.Code, rec.Body.String())
	}
}

func TestApiTokenScopeAndRoleGating(t *testing.T) {
	a := authFixApp(t)
	insertTestUser(t, a, "alice", RoleAdmin)
	insertTestUser(t, a, "root2", RoleSuperAdmin)
	aliceJWT := jwtFor(t, a, "alice")
	rootJWT := jwtFor(t, a, "root2")

	readTok, _ := createApiTokenViaAPI(t, a, aliceJWT, `{"name":"ro","scope":"read"}`)
	writeTok, _ := createApiTokenViaAPI(t, a, aliceJWT, `{"name":"rw","scope":"write"}`)
	superTok, _ := createApiTokenViaAPI(t, a, rootJWT, `{"name":"su","scope":"write"}`)

	// Read token: GET passes, writes are refused.
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/stats", readTok, ""); rec.Code != http.StatusOK {
		t.Fatalf("read token GET: %d", rec.Code)
	}
	if rec := apiTokenAdminReq(a, http.MethodPost, "/api/admin/libraries", readTok,
		`{"name":"只读不该建成","visibleOnWeb":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("read token POST: got %d want 403", rec.Code)
	}
	// Write token can write.
	if rec := apiTokenAdminReq(a, http.MethodPost, "/api/admin/libraries", writeTok,
		`{"name":"可写建成","visibleOnWeb":true}`); rec.Code != http.StatusOK {
		t.Fatalf("write token POST: %d %s", rec.Code, rec.Body.String())
	}
	// Role follows the account: admin token cannot use super-admin APIs,
	// super-admin token can.
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/auth/users", writeTok, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("admin token super endpoint: got %d want 403", rec.Code)
	}
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/auth/users", superTok, ""); rec.Code != http.StatusOK {
		t.Fatalf("super token super endpoint: %d %s", rec.Code, rec.Body.String())
	}
}

func TestApiTokenExpiredRevokedDisabledDeleted(t *testing.T) {
	a := authFixApp(t)
	aliceID := insertTestUser(t, a, "alice", RoleAdmin)
	jwt := jwtFor(t, a, "alice")

	// Expired token: 401 on both ports.
	expiredTok, expiredID := createApiTokenViaAPI(t, a, jwt, `{"name":"exp","scope":"write"}`)
	past := isoTime(time.Now().Add(-time.Hour))
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "ApiTokens" SET "ExpiresAt" = ? WHERE "Id" = ?`), past, expiredID); err != nil {
		t.Fatal(err)
	}
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/stats", expiredTok, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired token admin: got %d want 401", rec.Code)
	}
	if rec := apiTokenPublicReq(a, http.MethodGet, "/api/me", expiredTok); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired token /api/me: got %d want 401", rec.Code)
	}
	// List marks it expired.
	rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/api-tokens", jwt, "")
	var list struct {
		Items []apiTokenDto `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Status != "expired" {
		t.Fatalf("expired status in list: %+v", list.Items)
	}

	// Revoked token: 401 immediately.
	tok, id := createApiTokenViaAPI(t, a, jwt, `{"name":"rev","scope":"write"}`)
	if rec := apiTokenAdminReq(a, http.MethodDelete,
		"/api/admin/api-tokens/"+strconv.Itoa(id), jwt, ""); rec.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
	}
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/stats", tok, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token: got %d want 401", rec.Code)
	}

	// Disabled owner's token: 401. Deleted owner's token: 401.
	tok2, _ := createApiTokenViaAPI(t, a, jwt, `{"name":"dis","scope":"write"}`)
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "Users" SET "Disabled" = ? WHERE "Id" = ?`), a.db.BoolValue(true), aliceID); err != nil {
		t.Fatal(err)
	}
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/stats", tok2, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled owner token: got %d want 401", rec.Code)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`DELETE FROM "Users" WHERE "Id" = ?`), aliceID); err != nil {
		t.Fatal(err)
	}
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/stats", tok2, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("deleted owner token: got %d want 401", rec.Code)
	}
}

func TestApiTokenOwnershipAndSuperAdminView(t *testing.T) {
	a := authFixApp(t)
	insertTestUser(t, a, "alice", RoleAdmin)
	insertTestUser(t, a, "bob", RoleAdmin)
	insertTestUser(t, a, "root2", RoleSuperAdmin)
	aliceJWT := jwtFor(t, a, "alice")
	bobJWT := jwtFor(t, a, "bob")
	rootJWT := jwtFor(t, a, "root2")

	_, aliceTokID := createApiTokenViaAPI(t, a, aliceJWT, `{"name":"alice的","scope":"read"}`)
	createApiTokenViaAPI(t, a, bobJWT, `{"name":"bob的","scope":"read"}`)

	// Ordinary admin lists only their own; super admin sees all + owners.
	count := func(jwt string) (int, map[string]bool) {
		rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/api-tokens", jwt, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
		}
		var list struct {
			Items []apiTokenDto `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		owners := map[string]bool{}
		for _, it := range list.Items {
			owners[it.OwnerUsername] = true
		}
		return len(list.Items), owners
	}
	if n, _ := count(aliceJWT); n != 1 {
		t.Fatalf("alice list count = %d want 1", n)
	}
	if n, owners := count(rootJWT); n != 2 || !owners["alice"] || !owners["bob"] {
		t.Fatalf("super list count = %d owners = %v", n, owners)
	}

	// Bob cannot delete Alice's token (404, same as missing); root can.
	if rec := apiTokenAdminReq(a, http.MethodDelete,
		"/api/admin/api-tokens/"+strconv.Itoa(aliceTokID), bobJWT, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("other's token delete: got %d want 404", rec.Code)
	}
	if rec := apiTokenAdminReq(a, http.MethodDelete,
		"/api/admin/api-tokens/999999", aliceJWT, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("missing token delete: got %d want 404", rec.Code)
	}
	if rec := apiTokenAdminReq(a, http.MethodDelete,
		"/api/admin/api-tokens/"+strconv.Itoa(aliceTokID), rootJWT, ""); rec.Code != http.StatusOK {
		t.Fatalf("super delete other's token: %d %s", rec.Code, rec.Body.String())
	}
}

func TestApiTokenCannotManageTokensOrCredentials(t *testing.T) {
	a := authFixApp(t)
	insertTestUser(t, a, "alice", RoleAdmin)
	jwt := jwtFor(t, a, "alice")
	tok, id := createApiTokenViaAPI(t, a, jwt, `{"name":"rw","scope":"write"}`)

	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/admin/api-tokens", ""},
		{http.MethodPost, "/api/admin/api-tokens", `{"name":"繁殖","scope":"write"}`},
		{http.MethodDelete, "/api/admin/api-tokens/" + strconv.Itoa(id), ""},
		{http.MethodPost, "/api/auth/password", `{"currentPassword":"long-enough-123","newPassword":"new-password-123"}`},
		{http.MethodPost, "/api/auth/mfa/setup", `{"password":"long-enough-123"}`},
		{http.MethodPost, "/api/auth/mfa/verify", `{"code":"000000","password":"long-enough-123"}`},
		{http.MethodPost, "/api/auth/mfa/disable", `{"code":"000000","password":"long-enough-123"}`},
		{http.MethodPost, "/api/auth/logout", ""},
	} {
		if rec := apiTokenAdminReq(a, tc.method, tc.path, tok, tc.body); rec.Code != http.StatusForbidden {
			t.Fatalf("token %s %s: got %d want 403 (%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	// But /api/auth/me stays available to token callers.
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/auth/me", tok, ""); rec.Code != http.StatusOK {
		t.Fatalf("token GET /api/auth/me: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPublicMe(t *testing.T) {
	a := authFixApp(t)
	insertTestUser(t, a, "alice", RoleAdmin)
	insertTestUser(t, a, "root2", RoleSuperAdmin)
	aliceJWT := jwtFor(t, a, "alice")
	rootJWT := jwtFor(t, a, "root2")
	readTok, _ := createApiTokenViaAPI(t, a, aliceJWT, `{"name":"只读端","scope":"read"}`)
	superTok, _ := createApiTokenViaAPI(t, a, rootJWT, `{"name":"超管端","scope":"write"}`)

	type meOut struct {
		Username     string  `json:"username"`
		Role         string  `json:"role"`
		Scope        string  `json:"scope"`
		TokenName    string  `json:"tokenName"`
		ExpiresAt    *string `json:"expiresAt"`
		Capabilities struct {
			Admin      bool `json:"admin"`
			Write      bool `json:"write"`
			SuperAdmin bool `json:"superAdmin"`
		} `json:"capabilities"`
	}
	get := func(bearer string) (int, meOut, string) {
		rec := apiTokenPublicReq(a, http.MethodGet, "/api/me", bearer)
		var out meOut
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out, rec.Body.String()
	}

	code, me, _ := get(readTok)
	if code != http.StatusOK || me.Username != "alice" || me.Role != "Admin" ||
		me.Scope != "read" || me.TokenName != "只读端" || me.ExpiresAt != nil ||
		!me.Capabilities.Admin || me.Capabilities.Write || me.Capabilities.SuperAdmin {
		t.Fatalf("read token /api/me: %d %+v", code, me)
	}
	code, me, _ = get(superTok)
	if code != http.StatusOK || me.Username != "root2" || me.Role != "SuperAdmin" ||
		!me.Capabilities.Write || !me.Capabilities.SuperAdmin {
		t.Fatalf("super token /api/me: %d %+v", code, me)
	}
	// Login JWT is accepted too, as a write-capable session.
	code, me, _ = get(aliceJWT)
	if code != http.StatusOK || me.Username != "alice" || me.Scope != "write" || me.ExpiresAt == nil {
		t.Fatalf("jwt /api/me: %d %+v", code, me)
	}
	// No token / bogus token: uniform 401 with the machine code.
	for _, bearer := range []string{"", apiTokenPrefix + "bogus-bogus-bogus", "not-a-jwt"} {
		code, _, body := get(bearer)
		if code != http.StatusUnauthorized || !strings.Contains(body, `"invalid_token"`) {
			t.Fatalf("/api/me bearer %q: %d %s", bearer, code, body)
		}
	}
	// The admin port does not register /api/me (it has /api/auth/me).
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/me", aliceJWT, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("admin port /api/me: got %d want 404", rec.Code)
	}
}

func TestApiTokenAuditTrail(t *testing.T) {
	a := authFixApp(t)
	insertTestUser(t, a, "alice", RoleAdmin)
	jwt := jwtFor(t, a, "alice")
	plain, id := createApiTokenViaAPI(t, a, jwt, `{"name":"审计端","scope":"read"}`)
	if rec := apiTokenAdminReq(a, http.MethodDelete,
		"/api/admin/api-tokens/"+strconv.Itoa(id), jwt, ""); rec.Code != http.StatusOK {
		t.Fatalf("revoke: %d", rec.Code)
	}
	rows, err := a.db.sql.Query(a.db.Rebind(
		`SELECT "Action", "Detail" FROM "AuditLog" WHERE "Action" LIKE 'token.%' ORDER BY "Id"`))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var actions []string
	for rows.Next() {
		var action, detail string
		if err := rows.Scan(&action, &detail); err != nil {
			t.Fatal(err)
		}
		actions = append(actions, action)
		if strings.Contains(detail, plain) || strings.Contains(detail, hashApiToken(plain)) {
			t.Fatalf("audit detail leaks credential: %s", detail)
		}
		if !strings.Contains(detail, "审计端") || !strings.Contains(detail, "read") {
			t.Fatalf("audit detail missing name/scope: %s", detail)
		}
	}
	if len(actions) != 2 || actions[0] != "token.create" || actions[1] != "token.revoke" {
		t.Fatalf("audit actions: %v", actions)
	}
}

func TestApiTokenPanelRendersInProfile(t *testing.T) {
	for _, tc := range []struct {
		super bool
		hint  string
	}{
		{false, "供原生客户端使用"},
		{true, "能看到全部账号的 Token"},
	} {
		var out strings.Builder
		data := adminData{View: "account", User: "alice", Role: "Admin", IsSuperAdmin: tc.super}
		if err := adminTemplate.Execute(&out, data); err != nil {
			t.Fatalf("account 渲染失败 (super=%v): %v", tc.super, err)
		}
		html := out.String()
		for _, want := range []string{`id="apiTokenPanel"`, `id="apiTokenModal"`, `id="apiTokenList"`, tc.hint} {
			if !strings.Contains(html, want) {
				t.Fatalf("account 页缺少 %s (super=%v)", want, tc.super)
			}
		}
		if strings.Contains(html, "<no value>") {
			t.Fatalf("account 页出现 <no value> (super=%v)", tc.super)
		}
	}
}

// Four-check fix round: read tokens must not export/download bulk data,
// token callers must not manage users, unknown scopes fail closed, and
// the 1C revocation semantics hold.
func TestApiTokenReadCannotExportOrDownload(t *testing.T) {
	a := authFixApp(t)
	insertTestUser(t, a, "root2", RoleSuperAdmin)
	rootJWT := jwtFor(t, a, "root2")
	readTok, _ := createApiTokenViaAPI(t, a, rootJWT, `{"name":"su-ro","scope":"read"}`)
	writeTok, _ := createApiTokenViaAPI(t, a, rootJWT, `{"name":"su-rw","scope":"write"}`)

	for _, path := range []string{
		"/api/admin/audit-logs/export",
		"/api/admin/export/opml",
		"/api/admin/ai/enrich/export",
	} {
		if rec := apiTokenAdminReq(a, http.MethodGet, path, readTok, ""); rec.Code != http.StatusForbidden {
			t.Fatalf("read token GET %s: got %d want 403 (%s)", path, rec.Code, rec.Body.String())
		}
		// Write token is not refused by this rule (exports succeed).
		if rec := apiTokenAdminReq(a, http.MethodGet, path, writeTok, ""); rec.Code == http.StatusForbidden {
			t.Fatalf("write token GET %s refused by read-export rule: %s", path, rec.Body.String())
		}
	}
	// Ordinary read surfaces stay open to the read token, including the
	// blank import template. (The backup list is not one of them: the
	// whole /api/admin/data/ tree is session-only, see
	// TestApiTokenCannotBackupRestoreOrNotify.)
	for _, path := range []string{"/api/admin/stats", "/api/admin/import/template", "/api/auth/users"} {
		if rec := apiTokenAdminReq(a, http.MethodGet, path, readTok, ""); rec.Code != http.StatusOK {
			t.Fatalf("read token GET %s: got %d want 200 (%s)", path, rec.Code, rec.Body.String())
		}
	}
}

// Whole-database backup/restore and notify config writes/tests are
// session-only: even a super-admin write token must be refused, while
// the JWT session keeps working and read surfaces stay open.
func TestApiTokenCannotBackupRestoreOrNotify(t *testing.T) {
	a := authFixApp(t)
	insertTestUser(t, a, "root2", RoleSuperAdmin)
	rootJWT := jwtFor(t, a, "root2")
	writeTok, _ := createApiTokenViaAPI(t, a, rootJWT, `{"name":"su-rw","scope":"write"}`)
	readTok, _ := createApiTokenViaAPI(t, a, rootJWT, `{"name":"su-ro","scope":"read"}`)

	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/admin/data/backups", ""},
		{http.MethodPost, "/api/admin/data/backup", ""},
		{http.MethodGet, "/api/admin/data/backups/whatever.db", ""},
		{http.MethodDelete, "/api/admin/data/backups/whatever.db", ""},
		{http.MethodPost, "/api/admin/data/restore", `{"name":"whatever.db","confirm":"恢复"}`},
		{http.MethodPut, "/api/admin/notify", `{}`},
		{http.MethodPost, "/api/admin/notify/test", `{}`},
		{http.MethodPost, "/api/admin/notify/digest/test", `{}`},
	} {
		for _, tok := range []string{writeTok, readTok} {
			if rec := apiTokenAdminReq(a, tc.method, tc.path, tok, tc.body); rec.Code != http.StatusForbidden {
				t.Fatalf("token %s %s: got %d want 403 (%s)", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		}
	}
	// JWT session is unaffected: backup list and notify config read OK,
	// and a notify save reaches the handler (not the token refusal).
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/data/backups", rootJWT, ""); rec.Code != http.StatusOK {
		t.Fatalf("jwt GET backups: %d %s", rec.Code, rec.Body.String())
	}
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/notify", writeTok, ""); rec.Code != http.StatusOK {
		t.Fatalf("write token GET notify config: %d %s", rec.Code, rec.Body.String())
	}
	if rec := apiTokenAdminReq(a, http.MethodPut, "/api/admin/notify", rootJWT, `{}`); rec.Code == http.StatusForbidden {
		t.Fatalf("jwt PUT notify refused: %s", rec.Body.String())
	}
}

func TestApiTokenCannotManageUsers(t *testing.T) {
	a := authFixApp(t)
	aliceID := insertTestUser(t, a, "alice", RoleAdmin)
	insertTestUser(t, a, "root2", RoleSuperAdmin)
	rootJWT := jwtFor(t, a, "root2")
	superTok, _ := createApiTokenViaAPI(t, a, rootJWT, `{"name":"su","scope":"write"}`)

	id := strconv.Itoa(aliceID)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/auth/users", `{"username":"planted","password":"planted-pass-123"}`},
		{http.MethodDelete, "/api/auth/users/" + id, ""},
		{http.MethodPost, "/api/auth/users/" + id + "/reset-password", `{"password":"reset-pass-123"}`},
		{http.MethodPost, "/api/auth/users/" + id + "/role", `{"role":"SuperAdmin"}`},
		{http.MethodPost, "/api/auth/users/" + id + "/disabled", `{"disabled":true}`},
		{http.MethodPost, "/api/auth/users/" + id + "/mfa-disable", ""},
	} {
		if rec := apiTokenAdminReq(a, tc.method, tc.path, superTok, tc.body); rec.Code != http.StatusForbidden {
			t.Fatalf("super token %s %s: got %d want 403 (%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	// No back-door account was planted, alice untouched, list still readable.
	if u, _ := a.findUserByUsername("planted"); u != nil {
		t.Fatal("token planted a user account")
	}
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/auth/users", superTok, ""); rec.Code != http.StatusOK {
		t.Fatalf("super token GET users: %d %s", rec.Code, rec.Body.String())
	}
}

func TestApiTokenUnknownScopeFailsClosed(t *testing.T) {
	a := authFixApp(t)
	insertTestUser(t, a, "alice", RoleAdmin)
	jwt := jwtFor(t, a, "alice")
	tok, id := createApiTokenViaAPI(t, a, jwt, `{"name":"rw","scope":"write"}`)
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "ApiTokens" SET "Scope" = 'admin' WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/stats", tok, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown scope admin: got %d want 401", rec.Code)
	}
	if rec := apiTokenAdminReq(a, http.MethodPost, "/api/admin/libraries", tok,
		`{"name":"不该建成","visibleOnWeb":true}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown scope write: got %d want 401", rec.Code)
	}
	if rec := apiTokenPublicReq(a, http.MethodGet, "/api/me", tok); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown scope /api/me: got %d want 401", rec.Code)
	}
	// Malformed shapes are rejected before any lookup.
	for _, bad := range []string{"dl_short", "dl_" + strings.Repeat("!", 43), "dl_" + strings.Repeat("a", 44)} {
		if validApiTokenFormat(bad) {
			t.Fatalf("validApiTokenFormat(%q) = true", bad)
		}
		if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/stats", bad, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("malformed token: got %d want 401", rec.Code)
		}
	}
}

func tokenRowCount(t *testing.T, a *App, userID int) int {
	t.Helper()
	var n int
	if err := a.db.sql.QueryRow(a.db.Rebind(
		`SELECT COUNT(*) FROM "ApiTokens" WHERE "UserId" = ?`), userID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// 1C: super-admin password reset / disable / delete revoke all of the
// account's tokens; the owner's own password change does not.
func TestApiTokenRevocationSemantics1C(t *testing.T) {
	a := authFixApp(t)
	aliceID := insertTestUser(t, a, "alice", RoleAdmin)
	bobID := insertTestUser(t, a, "bob", RoleAdmin)
	carolID := insertTestUser(t, a, "carol", RoleAdmin)
	insertTestUser(t, a, "root2", RoleSuperAdmin)
	rootJWT := jwtFor(t, a, "root2")

	// Super-admin reset revokes.
	aliceTok, _ := createApiTokenViaAPI(t, a, jwtFor(t, a, "alice"), `{"name":"a1","scope":"write"}`)
	if rec := apiTokenAdminReq(a, http.MethodPost,
		"/api/auth/users/"+strconv.Itoa(aliceID)+"/reset-password", rootJWT,
		`{"password":"reset-pass-123"}`); rec.Code != http.StatusOK {
		t.Fatalf("reset alice: %d %s", rec.Code, rec.Body.String())
	}
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/stats", aliceTok, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token after super reset: got %d want 401", rec.Code)
	}
	if n := tokenRowCount(t, a, aliceID); n != 0 {
		t.Fatalf("alice token rows after reset = %d want 0", n)
	}

	// Disable revokes; re-enable does not revive.
	aliceTok2, _ := createApiTokenViaAPI(t, a, jwtFor(t, a, "alice"), `{"name":"a2","scope":"write"}`)
	if rec := apiTokenAdminReq(a, http.MethodPost,
		"/api/auth/users/"+strconv.Itoa(aliceID)+"/disabled", rootJWT,
		`{"disabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("disable alice: %d %s", rec.Code, rec.Body.String())
	}
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/stats", aliceTok2, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token after disable: got %d want 401", rec.Code)
	}
	if rec := apiTokenAdminReq(a, http.MethodPost,
		"/api/auth/users/"+strconv.Itoa(aliceID)+"/disabled", rootJWT,
		`{"disabled":false}`); rec.Code != http.StatusOK {
		t.Fatalf("enable alice: %d %s", rec.Code, rec.Body.String())
	}
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/stats", aliceTok2, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token after re-enable: got %d want 401 (must not revive)", rec.Code)
	}
	if n := tokenRowCount(t, a, aliceID); n != 0 {
		t.Fatalf("alice token rows after disable = %d want 0", n)
	}

	// Own password change leaves tokens alone.
	bobTok, _ := createApiTokenViaAPI(t, a, jwtFor(t, a, "bob"), `{"name":"b1","scope":"write"}`)
	if rec := apiTokenAdminReq(a, http.MethodPost, "/api/auth/password", jwtFor(t, a, "bob"),
		`{"currentPassword":"long-enough-123","newPassword":"bob-new-pass-123"}`); rec.Code != http.StatusOK {
		t.Fatalf("bob own password change: %d %s", rec.Code, rec.Body.String())
	}
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/stats", bobTok, ""); rec.Code != http.StatusOK {
		t.Fatalf("token after own password change: got %d want 200", rec.Code)
	}
	if n := tokenRowCount(t, a, bobID); n != 1 {
		t.Fatalf("bob token rows = %d want 1", n)
	}

	// Deleting the account removes its token rows in the same operation.
	carolTok, _ := createApiTokenViaAPI(t, a, jwtFor(t, a, "carol"), `{"name":"c1","scope":"write"}`)
	if rec := apiTokenAdminReq(a, http.MethodDelete,
		"/api/auth/users/"+strconv.Itoa(carolID), rootJWT, ""); rec.Code != http.StatusOK {
		t.Fatalf("delete carol: %d %s", rec.Code, rec.Body.String())
	}
	if n := tokenRowCount(t, a, carolID); n != 0 {
		t.Fatalf("carol token rows after delete = %d want 0", n)
	}
	if rec := apiTokenAdminReq(a, http.MethodGet, "/api/admin/stats", carolTok, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token after owner delete: got %d want 401", rec.Code)
	}
}

func TestApiTokenCreateLimits(t *testing.T) {
	a := authFixApp(t)
	aliceID := insertTestUser(t, a, "alice", RoleAdmin)
	jwt := jwtFor(t, a, "alice")

	// Control characters in name/remark.
	for _, body := range []string{
		`{"name":"a\nb","scope":"read"}`,
		`{"name":"ok","remark":"x\ty","scope":"read"}`,
	} {
		if rec := apiTokenAdminReq(a, http.MethodPost, "/api/admin/api-tokens", jwt, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("control char %s: got %d want 400", body, rec.Code)
		}
	}
	// Expiry beyond 10 years.
	far := time.Now().AddDate(11, 0, 0).UTC().Format(time.RFC3339)
	if rec := apiTokenAdminReq(a, http.MethodPost, "/api/admin/api-tokens", jwt,
		`{"name":"far","scope":"read","expiresAt":"`+far+`"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("11y expiry: got %d want 400 (%s)", rec.Code, rec.Body.String())
	}
	// Per-account cap of 50 (seed rows directly; expired ones count too).
	for i := 0; i < apiTokenMaxPerUser; i++ {
		if _, err := a.db.sql.Exec(a.db.Rebind(
			`INSERT INTO "ApiTokens" ("UserId","Name","Remark","TokenHash","Scope","ExpiresAt","LastUsedAt","CreatedAt") VALUES (?,?,?,?,?,NULL,NULL,?)`),
			aliceID, "seed", "", hashApiToken("seed-"+strconv.Itoa(i)), "read", isoTime(time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	if rec := apiTokenAdminReq(a, http.MethodPost, "/api/admin/api-tokens", jwt,
		`{"name":"one-too-many","scope":"read"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("51st token: got %d want 400 (%s)", rec.Code, rec.Body.String())
	}
}

func TestApiTokenAuditDistinguishesTokenCaller(t *testing.T) {
	a := authFixApp(t)
	insertTestUser(t, a, "alice", RoleAdmin)
	jwt := jwtFor(t, a, "alice")
	tok, id := createApiTokenViaAPI(t, a, jwt, `{"name":"客户端甲","scope":"write"}`)

	if rec := apiTokenAdminReq(a, http.MethodPost, "/api/admin/libraries", tok,
		`{"name":"token建的库","visibleOnWeb":true}`); rec.Code != http.StatusOK {
		t.Fatalf("token create library: %d %s", rec.Code, rec.Body.String())
	}
	if rec := apiTokenAdminReq(a, http.MethodPost, "/api/admin/libraries", jwt,
		`{"name":"会话建的库","visibleOnWeb":true}`); rec.Code != http.StatusOK {
		t.Fatalf("session create library: %d %s", rec.Code, rec.Body.String())
	}
	rows, err := a.db.sql.Query(a.db.Rebind(
		`SELECT "Actor", "Detail" FROM "AuditLog" WHERE "Action" = 'library.create' ORDER BY "Id"`))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var actor, detail string
		if err := rows.Scan(&actor, &detail); err != nil {
			t.Fatal(err)
		}
		if actor != "alice" {
			t.Fatalf("audit actor = %q want alice", actor)
		}
		details = append(details, detail)
	}
	if len(details) != 2 {
		t.Fatalf("library.create audit rows = %d want 2 (%v)", len(details), details)
	}
	wantPrefix := "［API Token「客户端甲」#" + strconv.Itoa(id) + "］"
	if !strings.HasPrefix(details[0], wantPrefix) {
		t.Fatalf("token audit detail missing prefix %q: %q", wantPrefix, details[0])
	}
	if strings.Contains(details[1], "API Token") {
		t.Fatalf("session audit detail should not carry token prefix: %q", details[1])
	}
}

// Create must serialise against the 1C disposal paths (super-admin
// reset / disable / delete hold userAdminMu while purging tokens) and
// re-check the account under that lock: a create whose session passed
// the middleware just before a disposal must not insert after the
// purge. The cap count + INSERT are under the same lock, so concurrent
// creates cannot overshoot the per-account limit either.
func TestApiTokenCreateRechecksAccountUnderLock(t *testing.T) {
	a := authFixApp(t)
	aliceID := insertTestUser(t, a, "alice", RoleAdmin)
	alice, err := a.findUserByID(aliceID)
	if err != nil || alice == nil {
		t.Fatalf("load alice: %v", err)
	}
	// Direct handler calls with hand-built claims simulate a request
	// that already passed the middleware before the account changed.
	create := func(claims *JWTClaims) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/admin/api-tokens",
			strings.NewReader(`{"name":"race","scope":"write"}`))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, claims))
		rec := httptest.NewRecorder()
		a.handleCreateApiToken(rec, req)
		return rec
	}
	base := func() *JWTClaims {
		return &JWTClaims{
			NameID: strconv.Itoa(aliceID), UniqueName: "alice",
			Role: "Admin", TokenVersion: alice.TokenVersion,
		}
	}

	// TokenVersion moved on (reset/logout committed after middleware).
	stale := base()
	stale.TokenVersion = alice.TokenVersion + 1
	if rec := create(stale); rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale TokenVersion create: got %d want 401 (%s)", rec.Code, rec.Body.String())
	}
	// Account disabled after middleware.
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "Users" SET "Disabled" = ? WHERE "Id" = ?`),
		a.db.BoolValue(true), aliceID); err != nil {
		t.Fatal(err)
	}
	if rec := create(base()); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled create: got %d want 401 (%s)", rec.Code, rec.Body.String())
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "Users" SET "Disabled" = ? WHERE "Id" = ?`),
		a.db.BoolValue(false), aliceID); err != nil {
		t.Fatal(err)
	}
	// Account gone after middleware.
	gone := base()
	gone.NameID = strconv.Itoa(aliceID + 1000)
	if rec := create(gone); rec.Code != http.StatusUnauthorized {
		t.Fatalf("deleted-account create: got %d want 401 (%s)", rec.Code, rec.Body.String())
	}
	if n := tokenRowCount(t, a, aliceID); n != 0 {
		t.Fatalf("token rows after refused creates = %d want 0", n)
	}

	// Race against a disposal: hold userAdminMu (as reset/disable/delete
	// do), start a create with a then-valid session, commit the
	// disposal (TokenVersion bump + token purge) under the lock, then
	// release. The create must be refused and leave no row behind —
	// otherwise the token would survive the disposal and revive on
	// re-enable.
	jwt := jwtFor(t, a, "alice")
	userAdminMu.Lock()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- apiTokenAdminReq(a, http.MethodPost, "/api/admin/api-tokens", jwt,
			`{"name":"race","scope":"write"}`)
	}()
	// Give the create a chance to reach the lock; even if it is delayed
	// past the unlock, the middleware then sees the bumped version and
	// the outcome assertions below are the same.
	time.Sleep(100 * time.Millisecond)
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "Users" SET "TokenVersion" = "TokenVersion" + 1 WHERE "Id" = ?`),
		aliceID); err != nil {
		userAdminMu.Unlock()
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`DELETE FROM "ApiTokens" WHERE "UserId" = ?`), aliceID); err != nil {
		userAdminMu.Unlock()
		t.Fatal(err)
	}
	userAdminMu.Unlock()
	rec := <-done
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("create racing disposal: got %d want 401 (%s)", rec.Code, rec.Body.String())
	}
	if n := tokenRowCount(t, a, aliceID); n != 0 {
		t.Fatalf("token rows after racing disposal = %d want 0", n)
	}

	// Concurrent creates at the cap boundary: seed 49, fire 8 creates
	// with a fresh session; exactly one may land.
	for i := 0; i < apiTokenMaxPerUser-1; i++ {
		if _, err := a.db.sql.Exec(a.db.Rebind(
			`INSERT INTO "ApiTokens" ("UserId","Name","Remark","TokenHash","Scope","ExpiresAt","LastUsedAt","CreatedAt") VALUES (?,?,?,?,?,NULL,NULL,?)`),
			aliceID, "seed", "", hashApiToken("cap-seed-"+strconv.Itoa(i)), "read", isoTime(time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	freshJWT := jwtFor(t, a, "alice")
	const racers = 8
	codes := make([]int, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = apiTokenAdminReq(a, http.MethodPost, "/api/admin/api-tokens", freshJWT,
				`{"name":"cap-race","scope":"read"}`).Code
		}(i)
	}
	wg.Wait()
	okCount := 0
	for _, code := range codes {
		switch code {
		case http.StatusOK:
			okCount++
		case http.StatusBadRequest:
		default:
			t.Fatalf("concurrent cap create: unexpected code %d (all %v)", code, codes)
		}
	}
	if okCount != 1 {
		t.Fatalf("concurrent cap creates succeeded = %d want 1 (codes %v)", okCount, codes)
	}
	if n := tokenRowCount(t, a, aliceID); n != apiTokenMaxPerUser {
		t.Fatalf("token rows at cap = %d want %d", n, apiTokenMaxPerUser)
	}
}
