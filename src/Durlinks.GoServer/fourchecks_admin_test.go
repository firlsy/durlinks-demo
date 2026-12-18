package main

// Four-checks 2026-12-19 must-fix groups 6 / 9 / 10 and the package
// half of 11: package password step-up limiter + failure audit,
// ordinary-admin ?view=llm fallback, audit-export snapshot, and the
// package dry-run not promising replaceable rows.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Group 10: the export file is the trail as of the pre-count snapshot —
// the export's own audit row is recorded in the table but must not
// appear in the CSV it describes.
func TestFourChecksAuditExportSnapshotExcludesOwnRow(t *testing.T) {
	a := setupAuditApp(t)
	for i, detail := range []string{"snap-oldest", "snap-middle", "snap-newest"} {
		if _, err := a.db.sql.Exec(`INSERT INTO "AuditLog" ("Actor","ActorId","Action","TargetType","TargetId","Detail","Ip","CreatedAt") VALUES (?,?,?,?,?,?,?,?)`,
			"alice", 1, "link.create", "link", itoa(i), detail, "127.0.0.1",
			fmt.Sprintf("2026-12-11T0%d:00:00.000000000Z", i)); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	a.handleExportAuditLogs(rec, auditClaimsReq("GET", "/api/admin/audit-logs/export", "", "boss", "SuperAdmin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("导出应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"snap-oldest", "snap-middle", "snap-newest"} {
		if !strings.Contains(body, want) {
			t.Fatalf("导出应含 %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, auditExportAudit) || strings.Contains(body, "导出审计日志") {
		t.Fatalf("导出文件不应含本次导出行:\n%s", body)
	}
	if lines := strings.Count(strings.TrimRight(body, "\r\n"), "\n") + 1; lines != 4 {
		t.Fatalf("导出应为表头+3 行，实际 %d 行:\n%s", lines, body)
	}
	// The export itself is still audited, after the snapshot.
	rows := auditRows(t, a)
	if len(rows) != 4 || rows[3].Action != auditExportAudit || rows[3].Actor != "boss" {
		t.Fatalf("导出审计行不对: %+v", rows)
	}
}

// Group 10 at the cap: exactly auditExportMaxRows matching rows must
// all export, oldest included — before the snapshot fix the export's
// own row took the last LIMIT slot and silently dropped the oldest.
func TestFourChecksAuditExportExactlyAtCapKeepsOldest(t *testing.T) {
	a := setupAuditApp(t)
	if _, err := a.db.sql.Exec(fmt.Sprintf(`WITH RECURSIVE seq(n) AS (
			SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < %d)
		INSERT INTO "AuditLog" ("Actor","ActorId","Action","TargetType","TargetId","Detail","Ip","CreatedAt")
		SELECT 'capactor', 1, 'link.create', 'link', '', 'cap-' || n, '127.0.0.1',
			'2026-12-11T02:00:00.000000000Z' FROM seq`, auditExportMaxRows)); err != nil {
		t.Fatalf("灌入上限条数失败: %v", err)
	}
	rec := httptest.NewRecorder()
	a.handleExportAuditLogs(rec, auditClaimsReq("GET", "/api/admin/audit-logs/export", "", "boss", "SuperAdmin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("恰达上限应可导出，实际 %d %s", rec.Code, rec.Body.String()[:200])
	}
	body := rec.Body.String()
	if lines := strings.Count(strings.TrimRight(body, "\r\n"), "\n") + 1; lines != auditExportMaxRows+1 {
		t.Fatalf("导出应为表头+%d 行，实际 %d 行", auditExportMaxRows, lines)
	}
	// Detail is followed by the IP column, so "cap-1," only matches the
	// oldest row itself, not cap-10/cap-100/...
	if !strings.Contains(body, "cap-1,") {
		t.Fatal("恰达上限时最旧一条 cap-1 不应被挤掉")
	}
	if !strings.Contains(body, fmt.Sprintf("cap-%d,", auditExportMaxRows)) {
		t.Fatal("最新一条应在导出中")
	}
	if strings.Contains(body, auditExportAudit) {
		t.Fatal("导出文件不应含本次导出行")
	}
}

// Group 9: an ordinary admin hand-typing ?view=llm lands on the
// dashboard and the SSR carries no provider config metadata; a super
// admin still gets the LLM page (control).
func TestFourChecksOrdinaryAdminLlmViewFallsBackToDashboard(t *testing.T) {
	a := newTestApp(t)
	a.auth = NewAuth("test-secret")
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "LlmConfigs"
		("Name","Protocol","RetryPolicy","MaxRetries","RetryOn","ApiEndpoint","ApiKey","Model","ModelsJson","IsConfigured","IsDefault","UpdatedAt")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`),
		"fourchecks-llm-name", "openai", "default", 2, "empty,rate_limit,server,timeout,network",
		"https://llm-meta.example.invalid/v1", "", "fourchecks-model-x", "",
		a.db.BoolValue(true), a.db.BoolValue(false), a.db.now()); err != nil {
		t.Fatal(err)
	}
	insertTestUser(t, a, "plain-admin", RoleAdmin)
	insertTestUser(t, a, "super-admin", RoleSuperAdmin)

	render := func(username string) string {
		t.Helper()
		user, err := a.findUserByUsername(username)
		if err != nil || user == nil {
			t.Fatalf("查用户 %s 失败: %v", username, err)
		}
		req := httptest.NewRequest(http.MethodGet, "/console?view=llm", nil)
		req.AddCookie(&http.Cookie{Name: authCookieName, Value: a.auth.IssueToken(user)})
		rec := httptest.NewRecorder()
		a.handleConsole(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 打开控制台应 200，实际 %d %s", username, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	html := render("plain-admin")
	for _, leak := range []string{"fourchecks-llm-name", "llm-meta.example.invalid", "fourchecks-model-x"} {
		if strings.Contains(html, leak) {
			t.Fatalf("普通管理员 ?view=llm 不应渲染 LLM 配置元数据 %q", leak)
		}
	}
	if !strings.Contains(html, "数据看板") {
		t.Fatal("普通管理员 ?view=llm 应回落数据看板")
	}

	if html := render("super-admin"); !strings.Contains(html, "fourchecks-llm-name") {
		t.Fatal("超管 ?view=llm 应仍能看到 LLM 配置（对照组）")
	}
}

// Group 6: package export/import password checks share the step-up
// failure limiter — after loginMaxFails wrong export passwords even
// the correct password is 429 on both endpoints — and failures are
// audited without the submitted password.
func TestFourChecksPackagePasswordStepUpLimiterAndAudit(t *testing.T) {
	a := setupAuditApp(t)
	uid := insertTestUser(t, a, "pkg-super", RoleSuperAdmin)

	exportReq := func(password string) *http.Request {
		body := fmt.Sprintf(`{"password":%q}`, password)
		req := httptest.NewRequest("POST", "/api/admin/export/package", strings.NewReader(body))
		return req.WithContext(context.WithValue(req.Context(), claimsKey,
			&JWTClaims{UniqueName: "pkg-super", Role: "SuperAdmin", NameID: itoa(uid)}))
	}
	for i := 0; i < loginMaxFails; i++ {
		rec := httptest.NewRecorder()
		a.handleExportPackage(rec, exportReq("wrong-package-pass"))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("第 %d 次错密码导出应 400，实际 %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	// Locked: the correct password no longer helps on export...
	rec := httptest.NewRecorder()
	a.handleExportPackage(rec, exportReq("long-enough-123"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("限流后正确密码导出应 429，实际 %d %s", rec.Code, rec.Body.String())
	}
	// ...nor on import: the budget is shared, rotating endpoints does
	// not multiply guesses.
	zipBytes := makePackageZip(t, map[string][]byte{"links.xlsx": packageLinksXLSX(t, a)})
	code, _, _ := callImportPackage(t, a, newImportPackageRequest(t, zipBytes, "pkg-super", "SuperAdmin", "long-enough-123", ""))
	if code != http.StatusTooManyRequests {
		t.Fatalf("限流后正确密码导入应 429（共享限流），实际 %d", code)
	}
	if n := countLinks(t, a); n != 0 {
		t.Fatalf("被拒导入不应写入链接，实际 %d 条", n)
	}

	rows := auditRows(t, a)
	var exportFailed, importFailed int
	for _, r := range rows {
		switch r.Action {
		case auditExportPackageFailed:
			exportFailed++
		case auditImportPackageFailed:
			importFailed++
		}
		if strings.Contains(r.Detail, "wrong-package-pass") || strings.Contains(r.Detail, "long-enough-123") {
			t.Fatalf("审计 detail 泄漏密码: %+v", r)
		}
		if r.Actor != "pkg-super" || r.ActorID != uid {
			t.Fatalf("失败审计 actor 不对: %+v", r)
		}
	}
	// Coalesced like login failures: repeats inside the window merge
	// into the first row instead of flooding AuditLog.
	if exportFailed != 1 || importFailed != 1 {
		t.Fatalf("失败审计应各合并为 1 条，实际 export=%d import=%d: %+v", exportFailed, importFailed, rows)
	}
}

// Group 11 (package half): a package restore drops auto-hidden replace
// candidates, so its dry-run must not report replaceable / 将更新/替换
// even when the package contains an auto-hidden row's URL. The row
// counts as skipped, exactly as the real restore treats it.
func TestFourChecksPackageDryRunNoReplaceable(t *testing.T) {
	a := setupAuditApp(t)
	insertTestUser(t, a, "pkg-super", RoleSuperAdmin)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	seed := a.importParsedLinksReport([]*parsedLink{
		{Title: "灰链 Alpha", URL: "https://example.com/alpha", LinkType: "普通网址", GroupName: "开发工具"},
	}, *libID, ImportManual, nil, nil)
	if seed.Imported != 1 {
		t.Fatalf("seed = %+v", seed)
	}
	if _, err := a.db.sql.Exec(`UPDATE "Links" SET "AutoHiddenAt" = '2026-12-01T00:00:00.000Z', "IsHidden" = 1 WHERE "Url" = 'https://example.com/alpha'`); err != nil {
		t.Fatal(err)
	}

	zipBytes := makePackageZip(t, map[string][]byte{"links.xlsx": packageLinksXLSX(t, a)})
	req := newImportPackageRequest(t, zipBytes, "pkg-super", "SuperAdmin", "long-enough-123", "")
	req.URL.RawQuery = "dryRun=1"
	rec := httptest.NewRecorder()
	a.handleImportPackage(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("包预演应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		DryRun           bool   `json:"dryRun"`
		Imported         int    `json:"imported"`
		Skipped          int    `json:"skipped"`
		ReplaceableCount int    `json:"replaceableCount"`
		Message          string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.DryRun || out.Imported != 2 || out.Skipped != 1 {
		t.Fatalf("包预演计数不对（alpha 应计跳过）: %+v", out)
	}
	if out.ReplaceableCount != 0 {
		t.Fatalf("包预演 replaceableCount 应为 0，实际 %d", out.ReplaceableCount)
	}
	if strings.Contains(out.Message, "将更新/替换") || strings.Contains(out.Message, "替换") {
		t.Fatalf("包预演文案不应报替换项: %s", out.Message)
	}
	if n := countLinks(t, a); n != 1 {
		t.Fatalf("预演零写入，库中应仍 1 条，实际 %d", n)
	}
}
