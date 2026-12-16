package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func auditClaimsReqID(method, path, body, username, role string, id int) *http.Request {
	r := auditClaimsReq(method, path, body, username, role)
	claims := claimsFrom(r)
	claims.NameID = itoa(id)
	return r
}

// Theme defaults, persistence, validation and the super-admin gate.
func TestThemesSaveLoadAndGate(t *testing.T) {
	a := setupAuditApp(t)
	if got := a.loadThemes(); got.AdminTheme != themeCream || got.PublicTheme != themeCream {
		t.Fatalf("默认主题应为 cream/cream，得到 %+v", got)
	}
	put := superAdminOnly(a.handleSaveThemes)
	rec := httptest.NewRecorder()
	put(rec, auditClaimsReq("PUT", "/api/admin/theme", `{"adminTheme":"dark","publicTheme":"mint"}`, "boss", "SuperAdmin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("保存主题状态码=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := a.loadThemes(); got.AdminTheme != themeDark || got.PublicTheme != themeMint {
		t.Fatalf("保存后主题=%+v，期望 dark/mint", got)
	}
	// Invalid theme rejected, previous value kept.
	rec = httptest.NewRecorder()
	put(rec, auditClaimsReq("PUT", "/api/admin/theme", `{"adminTheme":"neon","publicTheme":"mint"}`, "boss", "SuperAdmin"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法主题状态码=%d，期望 400", rec.Code)
	}
	if got := a.loadThemes(); got.AdminTheme != themeDark {
		t.Fatalf("非法保存不应改主题，得到 %+v", got)
	}
	// Ordinary admin: site write 403, but read + personal theme allowed.
	rec = httptest.NewRecorder()
	put(rec, auditClaimsReq("PUT", "/api/admin/theme", `{"adminTheme":"blue","publicTheme":"blue"}`, "alice", "Admin"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("普通管理员改全站主题状态码=%d，期望 403", rec.Code)
	}
	if got := a.loadThemes(); got.AdminTheme != themeDark || got.PublicTheme != themeMint {
		t.Fatalf("普通管理员不应改全站主题，得到 %+v", got)
	}
	aliceID := insertTestUser(t, a, "alice-theme", RoleAdmin)
	aliceReq := func(method, path, body string) *http.Request {
		return auditClaimsReqID(method, path, body, "alice-theme", "Admin", aliceID)
	}
	rec = httptest.NewRecorder()
	a.handleSaveMyTheme(rec, aliceReq("PUT", "/api/admin/theme/me", `{"theme":"blue"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("普通管理员保存个人主题状态码=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := a.effectiveAdminTheme(aliceID); got != themeBlue {
		t.Fatalf("个人主题应优先于全站 dark，得到 %s", got)
	}
	if got := a.effectiveAdminTheme(99999); got != themeDark {
		t.Fatalf("未设置个人主题应跟随全站 dark，得到 %s", got)
	}
	// Clearing personal theme falls back to site; invalid rejected.
	rec = httptest.NewRecorder()
	a.handleSaveMyTheme(rec, aliceReq("PUT", "/api/admin/theme/me", `{"theme":"neon"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法个人主题状态码=%d，期望 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	a.handleSaveMyTheme(rec, aliceReq("PUT", "/api/admin/theme/me", `{"theme":""}`))
	if rec.Code != http.StatusOK || a.effectiveAdminTheme(aliceID) != themeDark {
		t.Fatalf("清除个人主题后应跟随全站，code=%d eff=%s", rec.Code, a.effectiveAdminTheme(aliceID))
	}
	// The change itself is audited.
	found := false
	for _, r := range auditRows(t, a) {
		if r.Action == auditSettingsUpdate && r.TargetID == "theme" {
			found = true
		}
	}
	if !found {
		t.Fatal("主题变更未记审计")
	}
	// stampTheme only accepts known themes.
	if out := string(stampTheme([]byte(`<html lang="zh-CN">`), "dark")); !strings.Contains(out, `data-theme="dark"`) {
		t.Fatalf("stampTheme dark 失败: %s", out)
	}
	if out := string(stampTheme([]byte(`<html lang="zh-CN">`), "evil")); !strings.Contains(out, `data-theme="cream"`) {
		t.Fatalf("stampTheme 非法值应回落 cream: %s", out)
	}
}

// CSV export honours the same filters as the list, escapes formulas,
// audits itself, and stays super-admin only.
func TestAuditExportCSV(t *testing.T) {
	a := setupAuditApp(t)
	ins := `INSERT INTO "AuditLog" ("Actor","ActorId","Action","TargetType","TargetId","Detail","Ip","CreatedAt") VALUES (?,?,?,?,?,?,?,?)`
	rows := []struct{ actor, action, detail, at string }{
		{"alice", "link.create", "新建链接", "2026-12-11T02:00:00.000000000Z"},
		{"alice", "link.delete", "=HYPERLINK(evil)", "2026-12-11T03:00:00.000000000Z"},
		{"bob", "link.create", "新建链接", "2026-12-12T02:00:00.000000000Z"},
	}
	for _, r := range rows {
		if _, err := a.db.sql.Exec(ins, r.actor, 7, r.action, "link", "42", r.detail, "1.2.3.4", r.at); err != nil {
			t.Fatal(err)
		}
	}
	export := superAdminOnly(a.handleExportAuditLogs)

	rec := httptest.NewRecorder()
	export(rec, auditClaimsReq("GET", "/api/admin/audit-logs/export?actor=alice&from=2026-12-11&to=2026-12-11", "", "boss", "SuperAdmin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("导出状态码=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("Content-Type=%q", ct)
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, "\ufeff时间,操作者,动作,对象,详情,IP") {
		t.Fatalf("CSV 头不对: %q", body[:min(60, len(body))])
	}
	if strings.Count(strings.TrimSpace(body), "\n") != 2 {
		t.Fatalf("筛选后应 2 条数据行:\n%s", body)
	}
	if !strings.Contains(body, "'=HYPERLINK(evil)") {
		t.Fatalf("公式注入未转义:\n%s", body)
	}
	if strings.Contains(body, "bob") {
		t.Fatalf("筛选外记录混入:\n%s", body)
	}
	// Export audited itself.
	found := false
	for _, r := range auditRows(t, a) {
		if r.Action == auditExportAudit {
			found = true
		}
	}
	if !found {
		t.Fatal("导出未记审计")
	}
	// Ordinary admin forbidden; bad date 400.
	rec = httptest.NewRecorder()
	export(rec, auditClaimsReq("GET", "/api/admin/audit-logs/export", "", "alice", "Admin"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("普通管理员导出状态码=%d，期望 403", rec.Code)
	}
	rec = httptest.NewRecorder()
	export(rec, auditClaimsReq("GET", "/api/admin/audit-logs/export?from=nope", "", "boss", "SuperAdmin"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法日期状态码=%d，期望 400", rec.Code)
	}
}
