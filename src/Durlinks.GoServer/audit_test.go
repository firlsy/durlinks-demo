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

// setupAuditApp builds a test app with login plumbing and guarantees the
// AuditLog table exists (same DDL as db_migrate.go) even if the migration
// has not landed in this tree yet.
func setupAuditApp(t *testing.T) *App {
	t.Helper()
	a := newTestApp(t)
	if _, err := a.db.sql.Exec(`CREATE TABLE IF NOT EXISTS "AuditLog" (
		"Id" INTEGER NOT NULL CONSTRAINT "PK_AuditLog" PRIMARY KEY AUTOINCREMENT,
		"Actor" TEXT, "ActorId" INTEGER, "Action" TEXT, "TargetType" TEXT,
		"TargetId" TEXT, "Detail" TEXT, "Ip" TEXT, "CreatedAt" TEXT)`); err != nil {
		t.Fatalf("建 AuditLog 表失败: %v", err)
	}
	a.auth = NewAuth("test-secret")
	a.loginGuard = newLoginLimiter()
	a.loginIPGuard = newQueryLimiter(time.Hour, 1000)
	a.captchaGuard = newQueryLimiter(time.Hour, 1000)
	a.mfaGuard = newQueryLimiter(time.Hour, 1000)
	a.captcha = NewCaptchaStore()
	return a
}

type auditRow struct {
	Actor, Action, TargetType, TargetID, Detail, IP, CreatedAt string
	ActorID                                                    int
}

func auditRows(t *testing.T, a *App) []auditRow {
	t.Helper()
	rows, err := a.db.sql.Query(`SELECT "Actor","ActorId","Action","TargetType","TargetId","Detail","Ip","CreatedAt" FROM "AuditLog" ORDER BY "Id"`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		if err := rows.Scan(&r.Actor, &r.ActorID, &r.Action, &r.TargetType, &r.TargetID, &r.Detail, &r.IP, &r.CreatedAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func auditClaimsReq(method, path, body, username, role string) *http.Request {
	ctx := context.WithValue(context.Background(), claimsKey, &JWTClaims{UniqueName: username, Role: role, NameID: "7"})
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	return req.WithContext(ctx)
}

// Login success and credential failures (wrong password, unknown user)
// all land in the audit log; the submitted password never does. A known
// account is recorded under its canonical name, an unknown one as
// "anonymous" with only the truncated attempted name in Detail.
func TestAuditLoginSuccessAndFailure(t *testing.T) {
	a := setupAuditApp(t)
	uid := insertTestUser(t, a, "audit-user", RoleAdmin)

	if code, _ := loginStep1(t, a, "audit-user", "wrong-password-1", nil); code != http.StatusUnauthorized {
		t.Fatalf("错密码应 401，实际 %d", code)
	}
	if code, _ := loginStep1(t, a, "ghost-user", "whatever-123", nil); code != http.StatusUnauthorized {
		t.Fatalf("未知用户应 401，实际 %d", code)
	}
	if code, resp := loginStep1(t, a, "audit-user", "long-enough-123", nil); code != http.StatusOK || resp.Token == "" {
		t.Fatalf("正确密码应登录成功，实际 %d", code)
	}

	rows := auditRows(t, a)
	if len(rows) != 3 {
		t.Fatalf("应有 3 条审计（失败/失败/成功），实际 %d: %+v", len(rows), rows)
	}
	if rows[0].Action != auditAuthLoginFailed || rows[0].Actor != "audit-user" || rows[0].ActorID != uid {
		t.Fatalf("错密码审计不对: %+v", rows[0])
	}
	if rows[1].Action != auditAuthLoginFailed || rows[1].Actor != "anonymous" || rows[1].ActorID != 0 ||
		!strings.Contains(rows[1].Detail, "尝试账号：ghost-user") {
		t.Fatalf("未知用户审计不对（应为 anonymous + 截断尝试名）: %+v", rows[1])
	}
	if rows[2].Action != auditAuthLogin || rows[2].Actor != "audit-user" || rows[2].ActorID != uid || rows[2].IP == "" {
		t.Fatalf("登录成功审计不对: %+v", rows[2])
	}
	for _, r := range rows {
		if strings.Contains(r.Detail, "wrong-password-1") || strings.Contains(r.Detail, "long-enough-123") {
			t.Fatalf("审计 detail 泄漏密码: %+v", r)
		}
	}
}

// Deleting a link records link.delete with the title as the summary.
func TestAuditDeleteLink(t *testing.T) {
	a := setupAuditApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "待删标题", URL: "https://example.com/del", LibraryID: libID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	req := auditClaimsReq("DELETE", "/api/admin/links/"+itoa(id), "", "boss", "SuperAdmin")
	req.SetPathValue("id", itoa(id))
	rec := httptest.NewRecorder()
	a.handleSoftDelete(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("删链应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	rows := auditRows(t, a)
	if len(rows) != 1 || rows[0].Action != auditLinkDelete || rows[0].Actor != "boss" ||
		rows[0].TargetID != itoa(id) || !strings.Contains(rows[0].Detail, "待删标题") {
		t.Fatalf("删链审计不对: %+v", rows)
	}
}

// LLM config create/update audit rows carry name+protocol only: neither
// the API key nor the endpoint may appear in any Detail.
func TestAuditLlmConfigNoSecret(t *testing.T) {
	a := setupAuditApp(t)
	const secret = "sk-auditsecret123456"
	save := func(id int, key string) int {
		body := `{"id":` + itoa(id) + `,"name":"audit-llm","protocol":"openai","apiEndpoint":"https://api.example.com/v1","apiKey":"` + key + `","model":"m","models":["m"]}`
		req := auditClaimsReq("POST", "/api/admin/llm/configs", body, "boss", "SuperAdmin")
		rec := httptest.NewRecorder()
		a.handleSaveLlmConfig(rec, req)
		if rec.Code == http.StatusOK && id == 0 {
			var dto LlmConfigDto
			if err := json.Unmarshal(rec.Body.Bytes(), &dto); err == nil {
				return dto.ID
			}
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("保存 LLM 配置应 200，实际 %d %s", rec.Code, rec.Body.String())
		}
		return id
	}
	id := save(0, secret)
	save(id, "sk-anothersecret789")

	rows := auditRows(t, a)
	if len(rows) != 2 || rows[0].Action != auditLlmCreate || rows[1].Action != auditLlmUpdate {
		t.Fatalf("LLM 审计不对: %+v", rows)
	}
	for _, r := range rows {
		if !strings.Contains(r.Detail, "audit-llm") {
			t.Fatalf("LLM 审计应含配置名: %+v", r)
		}
		if strings.Contains(r.Detail, secret) || strings.Contains(r.Detail, "sk-anothersecret789") ||
			strings.Contains(r.Detail, "api.example.com") {
			t.Fatalf("LLM 审计 detail 泄漏密钥/端点: %+v", r)
		}
	}
}

// Filtering (actor/action/date range inclusive), pagination, ordering,
// the filters endpoint, and super-admin-only access (plain admin = 403).
func TestAuditListFilterPaginationAndPermission(t *testing.T) {
	a := setupAuditApp(t)
	seed := []struct{ actor, action, created string }{
		{"alice", "link.delete", "2026-12-10T10:00:00.000000000Z"},
		{"alice", "link.delete", "2026-12-10T17:00:00.000000000Z"}, // 12-11 01:00 CST
		{"alice", "link.create", "2026-12-11T02:00:00.000000000Z"}, // 12-11 10:00 CST
		{"alice", "link.delete", "2026-12-11T17:00:00.000000000Z"}, // 12-12 01:00 CST
		{"bob", "link.delete", "2026-12-11T03:00:00.000000000Z"},
	}
	for i, s := range seed {
		if _, err := a.db.sql.Exec(`INSERT INTO "AuditLog" ("Actor","ActorId","Action","TargetType","TargetId","Detail","Ip","CreatedAt") VALUES (?,?,?,?,?,?,?,?)`,
			s.actor, 1, s.action, "link", strconv.Itoa(i), "seed", "127.0.0.1", s.created); err != nil {
			t.Fatal(err)
		}
	}
	list := superAdminOnly(a.handleListAuditLogs)
	get := func(path, role string) (int, auditPagedResult) {
		req := auditClaimsReq("GET", path, "", "boss", role)
		rec := httptest.NewRecorder()
		list(rec, req)
		var out auditPagedResult
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code, out
	}

	// Plain admin must not see the audit trail (IPs + full history).
	if code, _ := get("/api/admin/audit-logs", "Admin"); code != http.StatusForbidden {
		t.Fatalf("普通管理员查审计应 403，实际 %d", code)
	}
	filters := superAdminOnly(a.handleAuditLogFilters)
	rec := httptest.NewRecorder()
	filters(rec, auditClaimsReq("GET", "/api/admin/audit-logs/filters", "", "boss", "Admin"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("普通管理员查审计筛选项应 403，实际 %d", rec.Code)
	}

	// actor filter + pagination + DESC order.
	code, page1 := get("/api/admin/audit-logs?actor=alice&page=1&pageSize=2", "SuperAdmin")
	if code != http.StatusOK || page1.Total != 4 || page1.TotalPages != 2 || len(page1.Items) != 2 {
		t.Fatalf("第一页不对: %d %+v", code, page1)
	}
	if page1.Items[0].CreatedAt <= page1.Items[1].CreatedAt {
		t.Fatalf("应按 CreatedAt DESC: %+v", page1.Items)
	}
	_, page2 := get("/api/admin/audit-logs?actor=alice&page=2&pageSize=2", "SuperAdmin")
	if len(page2.Items) != 2 || page2.Items[0].ID == page1.Items[0].ID {
		t.Fatalf("第二页不对: %+v", page2)
	}

	// action filter.
	_, byAction := get("/api/admin/audit-logs?action=link.create", "SuperAdmin")
	if byAction.Total != 1 || byAction.Items[0].Actor != "alice" {
		t.Fatalf("action 筛选不对: %+v", byAction)
	}

	// Date range: 2026-12-11 (CST) inclusive both ends.
	_, byDate := get("/api/admin/audit-logs?from=2026-12-11&to=2026-12-11&pageSize=50", "SuperAdmin")
	if byDate.Total != 3 {
		t.Fatalf("2026-12-11 应含 3 条（CST 全天），实际 %d: %+v", byDate.Total, byDate.Items)
	}
	// Invalid date is a 400, not a silent empty list.
	if code, _ := get("/api/admin/audit-logs?from=not-a-date", "SuperAdmin"); code != http.StatusBadRequest {
		t.Fatalf("非法日期应 400，实际 %d", code)
	}

	// Filters endpoint: distinct actors/actions.
	rec = httptest.NewRecorder()
	filters(rec, auditClaimsReq("GET", "/api/admin/audit-logs/filters", "", "boss", "SuperAdmin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("筛选项应 200，实际 %d", rec.Code)
	}
	var f struct {
		Actors  []string `json:"actors"`
		Actions []string `json:"actions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Actors) != 2 || len(f.Actions) != 2 {
		t.Fatalf("筛选项去重不对: %+v", f)
	}
}

// Detail sanitization backstop: secret shapes redacted, 500-rune cap,
// and a claim-less request is recorded as anonymous.
func TestAuditSanitizeAndAnonymous(t *testing.T) {
	a := setupAuditApp(t)
	req := httptest.NewRequest("POST", "/x", nil)
	a.auditLog(req, "test.action", "thing", "1",
		"password=hunter2 apiKey: sk-abcdefgh1234 Bearer tok123 https://user:pass@example.com/ "+strings.Repeat("长", 600))
	rows := auditRows(t, a)
	if len(rows) != 1 || rows[0].Actor != "anonymous" || rows[0].ActorID != 0 {
		t.Fatalf("无 claims 应记 anonymous: %+v", rows)
	}
	d := rows[0].Detail
	for _, leak := range []string{"hunter2", "sk-abcdefgh1234", "tok123", "user:pass@"} {
		if strings.Contains(d, leak) {
			t.Fatalf("detail 未脱敏 %q: %s", leak, d)
		}
	}
	if n := len([]rune(d)); n > auditDetailMaxRunes {
		t.Fatalf("detail 应截断到 %d 字，实际 %d", auditDetailMaxRunes, n)
	}
}

// A missing/broken AuditLog table must never break the business action:
// login still succeeds and the failure is only logged.
func TestAuditWriteFailureDoesNotBlockLogin(t *testing.T) {
	a := setupAuditApp(t)
	insertTestUser(t, a, "audit-user", RoleAdmin)
	if _, err := a.db.sql.Exec(`DROP TABLE "AuditLog"`); err != nil {
		t.Fatal(err)
	}
	if code, resp := loginStep1(t, a, "audit-user", "long-enough-123", nil); code != http.StatusOK || resp.Token == "" {
		t.Fatalf("审计表缺失时登录仍应成功，实际 %d", code)
	}
}

// Unknown-account failures: actor is anonymous, Detail keeps only the
// first 32 runes of the attempted name (a password pasted into the
// username box must not be stored whole), and the filters dropdown
// contains neither "anonymous" nor the attempted name.
func TestAuditLoginFailedUnknownAnonymousTruncated(t *testing.T) {
	a := setupAuditApp(t)
	attempted := strings.Repeat("x", 40) + "secret-tail"
	if code, _ := loginStep1(t, a, attempted, "whatever-123", nil); code != http.StatusUnauthorized {
		t.Fatalf("未知用户应 401，实际 %d", code)
	}
	rows := auditRows(t, a)
	if len(rows) != 1 || rows[0].Action != auditAuthLoginFailed ||
		rows[0].Actor != "anonymous" || rows[0].ActorID != 0 {
		t.Fatalf("未知账号失败应记 anonymous: %+v", rows)
	}
	if strings.Contains(rows[0].Detail, attempted) || strings.Contains(rows[0].Detail, "secret-tail") {
		t.Fatalf("detail 不应含完整尝试串: %s", rows[0].Detail)
	}
	if !strings.Contains(rows[0].Detail, "尝试账号："+strings.Repeat("x", 32)+"…") {
		t.Fatalf("detail 应含截断到 32 字的尝试名: %s", rows[0].Detail)
	}

	rec := httptest.NewRecorder()
	superAdminOnly(a.handleAuditLogFilters)(rec, auditClaimsReq("GET", "/api/admin/audit-logs/filters", "", "boss", "SuperAdmin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("筛选项应 200，实际 %d", rec.Code)
	}
	var f struct {
		Actors  []string `json:"actors"`
		Actions []string `json:"actions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	for _, actor := range f.Actors {
		if actor == "anonymous" || strings.Contains(actor, "secret-tail") {
			t.Fatalf("筛选下拉不应含 anonymous/失败自填名: %v", f.Actors)
		}
	}
	if len(f.Actors) != 0 {
		t.Fatalf("只有匿名失败时筛选下拉应为空: %v", f.Actors)
	}
}

// Window coalescing: repeats of the same IP+username inside 10 minutes
// write no new rows; when the window rolls over, one summary row carries
// the suppressed count before the fresh first row. Different usernames
// are not merged. Login 429s coalesce the same way.
func TestAuditLoginFailedWindowCoalesce(t *testing.T) {
	a := setupAuditApp(t)
	insertTestUser(t, a, "coalesce-user", RoleAdmin)

	for i := 0; i < 3; i++ {
		if code, _ := loginStep1(t, a, "coalesce-user", "wrong-password-1", nil); code != http.StatusUnauthorized {
			t.Fatalf("错密码应 401，实际 %d", code)
		}
	}
	if rows := auditRows(t, a); len(rows) != 1 {
		t.Fatalf("窗口内同 IP+用户名只应记首条，实际 %d 条: %+v", len(rows), rows)
	}

	// Roll the window over by ageing the entry, then fail again: a
	// summary row (2 suppressed) plus the new window's first row.
	a.auditFailMu.Lock()
	for _, e := range a.auditFailWindows {
		e.start = time.Now().Add(-auditFailWindow - time.Minute)
	}
	a.auditFailMu.Unlock()
	if code, _ := loginStep1(t, a, "coalesce-user", "wrong-password-1", nil); code != http.StatusUnauthorized {
		t.Fatalf("错密码应 401，实际 %d", code)
	}
	rows := auditRows(t, a)
	if len(rows) != 3 {
		t.Fatalf("窗口滚动后应有首条+汇总+新首条共 3 条，实际 %d: %+v", len(rows), rows)
	}
	if !strings.Contains(rows[1].Detail, "另合并 2 次") || rows[1].Actor != "coalesce-user" {
		t.Fatalf("汇总行不对: %+v", rows[1])
	}
	if strings.Contains(rows[2].Detail, "另合并") {
		t.Fatalf("新窗口首条不应带汇总后缀: %+v", rows[2])
	}

	// Different attempted names from the same IP are separate keys.
	for _, name := range []string{"ghost-a", "ghost-b"} {
		if code, _ := loginStep1(t, a, name, "whatever-123", nil); code != http.StatusUnauthorized {
			t.Fatalf("未知用户应 401，实际 %d", code)
		}
	}
	if rows := auditRows(t, a); len(rows) != 5 {
		t.Fatalf("不同用户名不应合并，应共 5 条，实际 %d: %+v", len(rows), rows)
	}

	// Rate-limit 429s: one coalesced summary row, repeats merged.
	a.loginIPGuard = newQueryLimiter(time.Hour, 1)
	if code, _ := loginStep1(t, a, "coalesce-user", "wrong-password-1", nil); code != http.StatusUnauthorized {
		t.Fatalf("限流额度内应 401，实际 %d", code)
	}
	for i := 0; i < 2; i++ {
		if code, _ := loginStep1(t, a, "coalesce-user", "wrong-password-1", nil); code != http.StatusTooManyRequests {
			t.Fatalf("超限应 429，实际 %d", code)
		}
	}
	rows = auditRows(t, a)
	rateLimited := 0
	for _, r := range rows {
		if r.Action == auditAuthLoginRateLimited {
			rateLimited++
			if r.Actor != "anonymous" {
				t.Fatalf("限流行应记 anonymous: %+v", r)
			}
		}
	}
	if rateLimited != 1 {
		t.Fatalf("429 应合并为 1 条汇总行，实际 %d 条（共 %d 行）", rateLimited, len(rows))
	}
}

// Filters dropdown: only known accounts (ActorId > 0) appear — legacy
// rows with attacker-typed actors and anonymous rows are excluded.
func TestAuditFiltersExcludeAnonymousAndAttempted(t *testing.T) {
	a := setupAuditApp(t)
	seed := []struct {
		actor   string
		actorID int
		action  string
	}{
		{"alice", 1, "link.delete"},
		{"bob", 2, "auth.login"},
		{"anonymous", 0, "auth.login_failed"},
		{"typed-by-attacker", 0, "auth.login_failed"},
	}
	for _, s := range seed {
		if _, err := a.db.sql.Exec(`INSERT INTO "AuditLog" ("Actor","ActorId","Action","TargetType","TargetId","Detail","Ip","CreatedAt") VALUES (?,?,?,?,?,?,?,?)`,
			s.actor, s.actorID, s.action, "user", "", "seed", "127.0.0.1", "2026-12-11T02:00:00.000000000Z"); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	superAdminOnly(a.handleAuditLogFilters)(rec, auditClaimsReq("GET", "/api/admin/audit-logs/filters", "", "boss", "SuperAdmin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("筛选项应 200，实际 %d", rec.Code)
	}
	var f struct {
		Actors  []string `json:"actors"`
		Actions []string `json:"actions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Actors) != 2 || f.Actors[0] != "alice" || f.Actors[1] != "bob" {
		t.Fatalf("筛选下拉只应含已知账号 alice/bob: %v", f.Actors)
	}
}

// Added instrumentation, sampled: notify test (attempt recorded with its
// outcome, webhook value never in Detail) and apply-default-library.
func TestAuditNotifyTestAndApplyDefaultLibrary(t *testing.T) {
	a := setupAuditApp(t)
	// Loopback webhook: sendDing's public-URL guard rejects it before any
	// network I/O, so the dispatch fails fast and deterministically.
	if err := a.saveNotifyConfig(&NotifyConfig{
		DingEnabled: true, DingWebhook: "https://127.0.0.1:9/robot/send?access_token=hooksecret",
		Template: defaultNotifyTemplate,
	}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	a.handleTestNotify(rec, auditClaimsReq("POST", "/api/admin/notify/test", "", "boss", "SuperAdmin"))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("通知测试发送失败应 502，实际 %d %s", rec.Code, rec.Body.String())
	}
	rows := auditRows(t, a)
	if len(rows) != 1 || rows[0].Action != auditNotifyTest || rows[0].Actor != "boss" ||
		!strings.Contains(rows[0].Detail, "结果：失败") {
		t.Fatalf("通知测试审计不对: %+v", rows)
	}
	if strings.Contains(rows[0].Detail, "hooksecret") || strings.Contains(rows[0].Detail, "127.0.0.1") {
		t.Fatalf("通知测试 detail 泄漏 webhook: %s", rows[0].Detail)
	}

	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	insertTestTask(t, a, *libID, taskReady, "https://example.com/audit-apply", `[]`, "识别完成")
	body := `{"libraryId":` + itoa(*libID) + `}`
	rec = httptest.NewRecorder()
	a.handleApplyTaskDefaultLibrary(rec, auditClaimsReq("POST", "/api/admin/import/tasks/apply-default-library", body, "boss", "SuperAdmin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("改默认库应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	rows = auditRows(t, a)
	if len(rows) != 2 || rows[1].Action != auditRecognizeApplyDefaultLibrary || rows[1].Actor != "boss" ||
		!strings.Contains(rows[1].Detail, "影响 1 个任务") {
		t.Fatalf("改默认库审计不对: %+v", rows)
	}
}

// Link edit Detail names the changed fields only — never their values —
// and a no-op re-save reports no field changes. Batch delete Detail
// carries the id list.
func TestAuditLinkUpdateChangedFieldNames(t *testing.T) {
	a := setupAuditApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "原标题", URL: "https://example.com/old-path", LibraryID: libID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Same-host URL change + stored icon: no background icon refresh.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IconUrl" = ? WHERE "Id" = ?`),
		"https://example.com/favicon.ico", id); err != nil {
		t.Fatal(err)
	}

	edit := func(body string) {
		t.Helper()
		req := auditClaimsReq("PUT", "/api/admin/links/"+itoa(id), body, "boss", "SuperAdmin")
		req.SetPathValue("id", itoa(id))
		rec := httptest.NewRecorder()
		a.handleUpdateLink(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("编辑链接应 200，实际 %d %s", rec.Code, rec.Body.String())
		}
	}
	edit(`{"title":"新标题XYZ","url":"https://example.com/new-path","tags":["新标签XYZ"],"remark":"原备注不变"}`)
	rows := auditRows(t, a)
	if len(rows) != 1 || rows[0].Action != auditLinkUpdate {
		t.Fatalf("编辑审计不对: %+v", rows)
	}
	d := rows[0].Detail
	for _, name := range []string{"变更：", "标题", "URL", "标签", "备注"} {
		if !strings.Contains(d, name) {
			t.Fatalf("编辑 detail 应含字段名 %q: %s", name, d)
		}
	}
	for _, value := range []string{"新标题XYZ", "new-path", "新标签XYZ", "原备注不变", "原标题", "old-path"} {
		if strings.Contains(d, value) {
			t.Fatalf("编辑 detail 不应含字段值 %q: %s", value, d)
		}
	}

	// Re-saving identical values: no field changes.
	edit(`{"title":"新标题XYZ","url":"https://example.com/new-path","tags":["新标签XYZ"]}`)
	rows = auditRows(t, a)
	if len(rows) != 2 || !strings.Contains(rows[1].Detail, "无字段变更") {
		t.Fatalf("无变更重存 detail 不对: %+v", rows)
	}

	// Batch delete records the id list (first 20 + total).
	rec := httptest.NewRecorder()
	a.handleBatchDelete(rec, auditClaimsReq("POST", "/api/admin/links/batch-delete",
		`{"ids":[`+itoa(id)+`]}`, "boss", "SuperAdmin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("批量删除应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	rows = auditRows(t, a)
	if len(rows) != 3 || rows[2].Action != auditLinkBatchDelete ||
		!strings.Contains(rows[2].Detail, "ids="+itoa(id)+"（共 1 条）") {
		t.Fatalf("批量删除审计应含 id 列表: %+v", rows)
	}
}
