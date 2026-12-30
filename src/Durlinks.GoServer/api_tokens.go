package main

// API Tokens for the native client (2026-12-20 dual-mode design): an admin
// creates a named token in the console and pastes it into the client.
// Without a token the client only uses the public (frontend) APIs; with a
// valid token it also shows the admin surface and may switch back.
//
// Security shape:
//   - Plaintext is "dl_" + base64url(32 random bytes), shown exactly once
//     in the create response. Only its SHA-256 hex hash is stored.
//   - A token acts as its owner account: the role is read live from the
//     Users row on every request, so demotion/disable/deletion take
//     effect immediately (the lookup joins Users; a deleted owner's
//     tokens simply stop matching). Scope read|write is chosen at
//     creation; read tokens may only GET/HEAD.
//   - Token management, credential self-service (password, MFA,
//     logout), and user-management writes refuse API-token callers in
//     authMiddleware, so a leaked token cannot mint more tokens, lock
//     the owner out, or plant a new admin account as a back door.
//     Read-scope tokens also refuse export/download GETs (whole-database
//     backup, audit CSV, OPML, enrichment xlsx): "read" means viewing
//     the admin surface, not bulk-extracting it. Sensitive operations
//     keep their existing password re-confirmation.
//   - Revocation semantics (2026-12-20, option 1C): a super admin
//     resetting the owner's password, disabling the account, or
//     deleting it deletes all of the account's tokens in the same
//     operation; the owner's own password change, logout, and MFA
//     toggles leave tokens untouched. Token creation takes the same
//     userAdminMu lock as those paths and re-checks the account inside
//     it, so a create racing a disposal cannot insert after the purge.

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	apiTokenPrefix     = "dl_"
	apiTokenScopeRead  = "read"
	apiTokenScopeWrite = "write"

	apiTokenNameMax   = 100
	apiTokenRemarkMax = 500
	// Per-account cap (expired rows count until revoked) and the
	// longest selectable lifetime; "long-term" is expiresAt=null.
	apiTokenMaxPerUser = 50
	apiTokenMaxYears   = 10
)

type apiTokenRow struct {
	ID            int
	UserID        int
	Name          string
	Remark        string
	Scope         string
	ExpiresAt     *time.Time
	LastUsedAt    *time.Time
	CreatedAt     time.Time
	OwnerUsername string
}

type apiTokenDto struct {
	ID            int     `json:"id"`
	Name          string  `json:"name"`
	Remark        string  `json:"remark"`
	Scope         string  `json:"scope"`
	ExpiresAt     *string `json:"expiresAt"`
	LastUsedAt    *string `json:"lastUsedAt"`
	CreatedAt     string  `json:"createdAt"`
	Status        string  `json:"status"` // active | expired
	OwnerUsername string  `json:"ownerUsername"`
}

func (row *apiTokenRow) dto(now time.Time) apiTokenDto {
	d := apiTokenDto{
		ID:            row.ID,
		Name:          row.Name,
		Remark:        row.Remark,
		Scope:         row.Scope,
		CreatedAt:     isoTime(row.CreatedAt),
		Status:        "active",
		OwnerUsername: row.OwnerUsername,
	}
	if row.ExpiresAt != nil {
		s := isoTime(*row.ExpiresAt)
		d.ExpiresAt = &s
		if !row.ExpiresAt.After(now) {
			d.Status = "expired"
		}
	}
	if row.LastUsedAt != nil {
		s := isoTime(*row.LastUsedAt)
		d.LastUsedAt = &s
	}
	return d
}

func hashApiToken(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

func generateApiToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return apiTokenPrefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

// bearerToken extracts the Authorization: Bearer credential, if any.
func bearerToken(r *http.Request) string {
	header := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(header), "bearer ") {
		return strings.TrimSpace(header[len("bearer "):])
	}
	return ""
}

var errApiTokenInvalid = errors.New("api token invalid")

// validApiTokenFormat is the cheap pre-check before hashing/querying:
// exactly "dl_" + 43 base64url chars (32 random bytes, no padding).
// Anything else can never match a stored hash, so reject it as invalid
// without touching the database (the public /api/me is unauthenticated
// and would otherwise hash+query arbitrary Bearer strings).
func validApiTokenFormat(plain string) bool {
	if len(plain) != len(apiTokenPrefix)+43 || !strings.HasPrefix(plain, apiTokenPrefix) {
		return false
	}
	for _, c := range plain[len(apiTokenPrefix):] {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// authenticateApiToken resolves a plaintext API token to its row and owner.
// errApiTokenInvalid covers malformed, unknown, expired, unknown-scope,
// and owner-gone-or-disabled — callers answer a uniform 401 so the
// response never says which. A nil error returns both values;
// LastUsedAt is refreshed at most once a minute. Only the owner columns
// the claims need are read — never the password hash or MFA secret.
func (a *App) authenticateApiToken(plain string) (*apiTokenRow, *User, error) {
	if !validApiTokenFormat(plain) {
		return nil, nil, errApiTokenInvalid
	}
	row := a.db.sql.QueryRow(a.db.Rebind(`
		SELECT t."Id", t."UserId", t."Name", t."Remark", t."Scope",
			t."ExpiresAt", t."LastUsedAt", t."CreatedAt",
			u."Id", u."Username", u."Role", u."Disabled", u."TokenVersion"
		FROM "ApiTokens" t JOIN "Users" u ON u."Id" = t."UserId"
		WHERE t."TokenHash" = ?`), hashApiToken(plain))
	var (
		tok       apiTokenRow
		expiresAt any
		lastUsed  any
		createdAt any
		u         User
		role      int
		disabled  any
	)
	err := row.Scan(&tok.ID, &tok.UserID, &tok.Name, &tok.Remark, &tok.Scope,
		&expiresAt, &lastUsed, &createdAt,
		&u.ID, &u.Username, &role, &disabled, &u.TokenVersion)
	if err == sql.ErrNoRows {
		return nil, nil, errApiTokenInvalid
	}
	if err != nil {
		return nil, nil, err
	}
	// Fail closed on a scope this build does not know: a corrupted or
	// future scope value must never fall through to "writable" just
	// because it is not exactly "read".
	if tok.Scope != apiTokenScopeRead && tok.Scope != apiTokenScopeWrite {
		return nil, nil, errApiTokenInvalid
	}
	u.Role = UserRole(role)
	u.Disabled = scanBool(disabled)
	tok.OwnerUsername = u.Username
	tok.CreatedAt = scanTime(createdAt)
	if expiresAt != nil {
		t := scanTime(expiresAt)
		tok.ExpiresAt = &t
	}
	if lastUsed != nil {
		t := scanTime(lastUsed)
		tok.LastUsedAt = &t
	}
	now := time.Now().UTC()
	if u.Disabled || (tok.ExpiresAt != nil && !tok.ExpiresAt.After(now)) {
		return nil, nil, errApiTokenInvalid
	}
	if tok.LastUsedAt == nil || now.Sub(*tok.LastUsedAt) > time.Minute {
		if _, err := a.db.sql.Exec(a.db.Rebind(
			`UPDATE "ApiTokens" SET "LastUsedAt" = ? WHERE "Id" = ?`),
			isoTime(now), tok.ID); err != nil {
			a.logf("更新 API Token 最后使用时间失败 #%d：%v", tok.ID, err)
		} else {
			tok.LastUsedAt = &now
		}
	}
	return &tok, &u, nil
}

// claimsForApiToken builds the request claims for an API-token caller, in
// the same shape the JWT path produces, plus the token markers the
// middleware and token-management handlers check.
func claimsForApiToken(tok *apiTokenRow, u *User) *JWTClaims {
	return &JWTClaims{
		NameID:        itoa(u.ID),
		UniqueName:    u.Username,
		Role:          u.Role.String(),
		TokenVersion:  u.TokenVersion,
		ViaApiToken:   true,
		ApiTokenID:    tok.ID,
		ApiTokenName:  tok.Name,
		ApiTokenScope: tok.Scope,
	}
}

// apiTokenForbiddenPath reports whether an API-token caller must be refused
// on this admin-port path+method: token management itself (no
// self-replication), credential self-service (password / MFA / logout),
// user-management writes, whole-database backup/restore, and notify
// config writes/tests. The user-management refusal matters most for a
// leaked super-admin write token: creating a fresh admin account (or
// resetting another admin's password) would plant a back door that
// survives revoking the token. Backup download hands out password
// hashes, MFA secrets and token hashes, restore replaces the whole
// database on a confirm string alone, and a notify-config write can
// point SMTP at an attacker's host and exfiltrate the stored SMTP
// password via a test send — all session-only, whatever the token
// scope. Listing users (GET) and reading the notify config stay
// available; the role gate still applies. path is already lowercased
// by the middleware.
func apiTokenForbiddenPath(path, method string) bool {
	switch path {
	case "/api/auth/logout", "/api/auth/password",
		"/api/auth/mfa/setup", "/api/auth/mfa/verify", "/api/auth/mfa/disable":
		return true
	case "/api/admin/notify/test", "/api/admin/notify/digest/test":
		return true
	}
	if path == "/api/admin/notify" && method == http.MethodPut {
		return true
	}
	if path == "/api/admin/data" || strings.HasPrefix(path, "/api/admin/data/") {
		return true
	}
	if path == "/api/admin/api-tokens" || strings.HasPrefix(path, "/api/admin/api-tokens/") {
		return true
	}
	if (path == "/api/auth/users" || strings.HasPrefix(path, "/api/auth/users/")) &&
		method != http.MethodGet && method != http.MethodHead {
		return true
	}
	return false
}

// readTokenExportPath reports whether a GET/HEAD is an export/download
// of bulk data, which read-scope tokens must not do even though the
// method is read-only: the audit-log CSV, the OPML export, and the
// enrichment xlsx. (The whole-database backup tree is refused for
// every token scope by apiTokenForbiddenPath, before this check; the
// backup-download branch below is belt-and-braces.) The import
// template GET is a blank form with no data and stays allowed, as do
// ordinary list/detail GETs. path is already lowercased by the
// middleware.
func readTokenExportPath(path string) bool {
	switch path {
	case "/api/admin/audit-logs/export",
		"/api/admin/export/opml",
		"/api/admin/ai/enrich/export":
		return true
	}
	// GET /api/admin/data/backups/{name} — a single non-empty segment
	// after the prefix (the list endpoint itself has no segment).
	if rest, ok := strings.CutPrefix(path, "/api/admin/data/backups/"); ok {
		return rest != "" && !strings.Contains(rest, "/")
	}
	return false
}

// refuseApiTokenCaller is the handler-level twin of the middleware's
// user-management refusal, wrapped around the user-admin write routes
// so they stay safe even if the middleware path list drifts.
func refuseApiTokenCaller(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if claims := claimsFrom(r); claims != nil && claims.ViaApiToken {
			writeErr(w, http.StatusForbidden, "API Token 不能执行用户管理操作，请使用登录会话")
			return
		}
		next(w, r)
	}
}

// deleteApiTokensOfUserTx removes every token of an account inside an
// open transaction and reports how many went. Used by the 1C revocation
// paths (super-admin password reset / disable / account deletion) so
// the token purge commits or rolls back with the account change.
func (a *App) deleteApiTokensOfUserTx(tx *sql.Tx, userID int) (int64, error) {
	res, err := tx.Exec(a.db.Rebind(`DELETE FROM "ApiTokens" WHERE "UserId" = ?`), userID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// requireJwtSession is the handler-level twin of the middleware refusal,
// so the token-management handlers stay safe even if routing changes.
func requireJwtSession(w http.ResponseWriter, r *http.Request) *JWTClaims {
	claims := claimsFrom(r)
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "未登录")
		return nil
	}
	if claims.ViaApiToken {
		writeErr(w, http.StatusForbidden, "API Token 不能管理 Token，请使用登录会话")
		return nil
	}
	return claims
}

func claimsUserID(claims *JWTClaims) int {
	id, _ := strconv.Atoi(claims.NameID)
	return id
}

// GET /api/admin/api-tokens — own tokens; super admins see everyone's.
func (a *App) handleListApiTokens(w http.ResponseWriter, r *http.Request) {
	claims := requireJwtSession(w, r)
	if claims == nil {
		return
	}
	q := `SELECT t."Id", t."UserId", t."Name", t."Remark", t."Scope",
		t."ExpiresAt", t."LastUsedAt", t."CreatedAt", u."Username"
		FROM "ApiTokens" t JOIN "Users" u ON u."Id" = t."UserId"`
	var args []any
	if claims.Role != "SuperAdmin" {
		q += ` WHERE t."UserId" = ?`
		args = append(args, claimsUserID(claims))
	}
	q += ` ORDER BY t."CreatedAt" DESC, t."Id" DESC`
	rows, err := a.db.sql.Query(a.db.Rebind(q), args...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer rows.Close()
	now := time.Now().UTC()
	items := []apiTokenDto{}
	for rows.Next() {
		var (
			tok       apiTokenRow
			expiresAt any
			lastUsed  any
			createdAt any
		)
		if err := rows.Scan(&tok.ID, &tok.UserID, &tok.Name, &tok.Remark, &tok.Scope,
			&expiresAt, &lastUsed, &createdAt, &tok.OwnerUsername); err != nil {
			writeInternalErr(w, err)
			return
		}
		tok.CreatedAt = scanTime(createdAt)
		if expiresAt != nil {
			t := scanTime(expiresAt)
			tok.ExpiresAt = &t
		}
		if lastUsed != nil {
			t := scanTime(lastUsed)
			tok.LastUsedAt = &t
		}
		items = append(items, tok.dto(now))
	}
	if err := rows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"items": items})
}

type createApiTokenRequest struct {
	Name      string  `json:"name"`
	Remark    string  `json:"remark"`
	Scope     string  `json:"scope"`
	ExpiresAt *string `json:"expiresAt"`
}

// POST /api/admin/api-tokens — create a token for the signed-in account.
// The plaintext is returned in this response only; only its hash is stored.
func (a *App) handleCreateApiToken(w http.ResponseWriter, r *http.Request) {
	claims := requireJwtSession(w, r)
	if claims == nil {
		return
	}
	var dto createApiTokenRequest
	if err := decodeJSON(r, &dto, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, "参数不正确")
		return
	}
	name := strings.TrimSpace(dto.Name)
	if name == "" || utf8.RuneCountInString(name) > apiTokenNameMax {
		writeErr(w, http.StatusBadRequest, "名称必填且不能超过 100 个字符")
		return
	}
	remark := strings.TrimSpace(dto.Remark)
	if utf8.RuneCountInString(remark) > apiTokenRemarkMax {
		writeErr(w, http.StatusBadRequest, "备注不能超过 500 个字符")
		return
	}
	// Names/remarks surface in the console list, the client, and audit
	// details; control characters (newlines etc.) only break layout.
	if strings.ContainsFunc(name, unicode.IsControl) || strings.ContainsFunc(remark, unicode.IsControl) {
		writeErr(w, http.StatusBadRequest, "名称和备注不能包含控制字符")
		return
	}
	if dto.Scope != apiTokenScopeRead && dto.Scope != apiTokenScopeWrite {
		writeErr(w, http.StatusBadRequest, "权限范围须为 read（只读）或 write（可写）")
		return
	}
	now := time.Now().UTC()
	var expiresAt *time.Time
	if dto.ExpiresAt != nil {
		raw := strings.TrimSpace(*dto.ExpiresAt)
		t, err := time.Parse(time.RFC3339, raw)
		if raw == "" || err != nil {
			writeErr(w, http.StatusBadRequest, "有效期格式不正确，应为 RFC3339 时间")
			return
		}
		t = t.UTC()
		if !t.After(now) {
			writeErr(w, http.StatusBadRequest, "有效期须为未来时间")
			return
		}
		if t.After(now.AddDate(apiTokenMaxYears, 0, 0)) {
			writeErr(w, http.StatusBadRequest, "有效期最长 10 年，长期有效请不填有效期")
			return
		}
		expiresAt = &t
	}
	plain, err := generateApiToken()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	var expiresArg any
	if expiresAt != nil {
		expiresArg = isoTime(*expiresAt)
	}
	userID := claimsUserID(claims)
	// Serialise against the 1C revocation paths: super-admin password
	// reset / disable / delete all hold userAdminMu while they bump
	// TokenVersion (or delete the row) and purge the account's tokens.
	// A create that passed the middleware just before such an operation
	// must not INSERT after the purge — the new token would survive the
	// disposal and revive on re-enable. So the account re-check, the
	// per-account cap count, and the INSERT all run under the same
	// lock; the cap check inside the lock also keeps concurrent creates
	// from overshooting the limit. Audit and the response stay outside.
	var id int
	var ownerName string
	status, msg, err := func() (int, string, error) {
		userAdminMu.Lock()
		defer userAdminMu.Unlock()
		fresh, err := a.findUserByID(userID)
		if err != nil {
			return 0, "", err
		}
		if fresh == nil || fresh.Disabled ||
			fresh.TokenVersion != claims.TokenVersion ||
			fresh.Username != claims.UniqueName {
			return http.StatusUnauthorized, "登录状态已失效，请重新登录", nil
		}
		ownerName = fresh.Username
		// Per-account cap so a runaway client/script cannot fill the
		// table; expired tokens count until revoked, which the
		// message says.
		var existing int
		if err := a.db.sql.QueryRow(a.db.Rebind(
			`SELECT COUNT(*) FROM "ApiTokens" WHERE "UserId" = ?`),
			userID).Scan(&existing); err != nil {
			return 0, "", err
		}
		if existing >= apiTokenMaxPerUser {
			return http.StatusBadRequest, "每个账号最多创建 50 个 Token，请先吊销不用的（已过期的也占用名额）", nil
		}
		insertSQL := `INSERT INTO "ApiTokens" ("UserId","Name","Remark","TokenHash","Scope","ExpiresAt","LastUsedAt","CreatedAt") VALUES (?,?,?,?,?,?,NULL,?)`
		insertArgs := []any{userID, name, remark, hashApiToken(plain), dto.Scope, expiresArg, isoTime(now)}
		if a.db.pg {
			err = a.db.sql.QueryRow(a.db.Rebind(insertSQL+` RETURNING "Id"`), insertArgs...).Scan(&id)
		} else {
			var res sql.Result
			res, err = a.db.sql.Exec(a.db.Rebind(insertSQL), insertArgs...)
			if err == nil {
				var last int64
				last, err = res.LastInsertId()
				id = int(last)
			}
		}
		return 0, "", err
	}()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if status != 0 {
		writeErr(w, status, msg)
		return
	}
	row := &apiTokenRow{
		ID: id, UserID: userID, Name: name, Remark: remark,
		Scope: dto.Scope, ExpiresAt: expiresAt, CreatedAt: now,
		OwnerUsername: ownerName,
	}
	a.auditLog(r, auditTokenCreate, "api_token", auditID(id),
		auditDetailf("创建 API Token「%s」（%s）", name, dto.Scope))
	writeOK(w, map[string]any{
		"token": plain,
		"item":  row.dto(now),
	})
}

// DELETE /api/admin/api-tokens/{id} — revoke (deleting the row is the
// revocation). Own tokens only; super admins may revoke anyone's.
// Missing and not-yours are both 404.
func (a *App) handleDeleteApiToken(w http.ResponseWriter, r *http.Request) {
	claims := requireJwtSession(w, r)
	if claims == nil {
		return
	}
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "Token 不存在")
		return
	}
	var ownerID int
	var name, scope, ownerName string
	err := a.db.sql.QueryRow(a.db.Rebind(`
		SELECT t."UserId", t."Name", t."Scope", u."Username"
		FROM "ApiTokens" t JOIN "Users" u ON u."Id" = t."UserId"
		WHERE t."Id" = ?`), id).Scan(&ownerID, &name, &scope, &ownerName)
	if err == sql.ErrNoRows || (err == nil && claims.Role != "SuperAdmin" && ownerID != claimsUserID(claims)) {
		writeErr(w, http.StatusNotFound, "Token 不存在")
		return
	}
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	// Pin the owner in the DELETE too, so a concurrent ownership change
	// (there is none today) could not widen what this call removes.
	res, err := a.db.sql.Exec(a.db.Rebind(
		`DELETE FROM "ApiTokens" WHERE "Id" = ? AND "UserId" = ?`), id, ownerID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusNotFound, "Token 不存在")
		return
	}
	detail := auditDetailf("吊销 API Token「%s」（%s）", name, scope)
	if ownerID != claimsUserID(claims) {
		detail = auditDetailf("吊销 %s 的 API Token「%s」（%s）", ownerName, name, scope)
	}
	a.auditLog(r, auditTokenRevoke, "api_token", auditID(id), detail)
	writeOK(w, map[string]bool{"deleted": true})
}

// GET /api/me — public-port token introspection for the native client:
// paste a token, learn whose it is and what the client may show. Accepts
// an API token or a login JWT. Public data endpoints are unaffected.
func (a *App) handlePublicMe(w http.ResponseWriter, r *http.Request) {
	invalid := func() {
		writeErrCode(w, http.StatusUnauthorized, "invalid_token", "Token 无效或已过期")
	}
	token := bearerToken(r)
	if token == "" {
		invalid()
		return
	}
	if strings.HasPrefix(token, apiTokenPrefix) {
		tok, u, err := a.authenticateApiToken(token)
		if err == errApiTokenInvalid {
			invalid()
			return
		}
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		var expiresAt *string
		if tok.ExpiresAt != nil {
			s := isoTime(*tok.ExpiresAt)
			expiresAt = &s
		}
		writeOK(w, map[string]any{
			"username":  u.Username,
			"role":      u.Role.String(),
			"scope":     tok.Scope,
			"tokenName": tok.Name,
			"expiresAt": expiresAt,
			"capabilities": map[string]bool{
				"admin":      true,
				"write":      tok.Scope == apiTokenScopeWrite,
				"superAdmin": u.Role == RoleSuperAdmin,
			},
		})
		return
	}
	// Login JWT: same live checks as the admin middleware.
	claims, err := a.auth.ParseToken(token)
	if err != nil {
		invalid()
		return
	}
	u, err := a.findUserByUsername(claims.UniqueName)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if u == nil || u.Disabled || u.TokenVersion != claims.TokenVersion || claims.NameID != itoa(u.ID) {
		invalid()
		return
	}
	expires := isoTime(time.Unix(claims.ExpiresAt, 0).UTC())
	writeOK(w, map[string]any{
		"username":  u.Username,
		"role":      u.Role.String(),
		"scope":     apiTokenScopeWrite,
		"tokenName": "",
		"expiresAt": &expires,
		"capabilities": map[string]bool{
			"admin":      true,
			"write":      true,
			"superAdmin": u.Role == RoleSuperAdmin,
		},
	})
}
