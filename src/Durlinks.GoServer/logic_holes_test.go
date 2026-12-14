package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// linkField reads one text column of a link row.
func linkField(t *testing.T, a *App, id int, col string) string {
	t.Helper()
	var v sql.NullString
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "`+col+`" FROM "Links" WHERE "Id" = ?`), id).Scan(&v); err != nil {
		t.Fatalf("读链接 %s 失败: %v", col, err)
	}
	return v.String
}

// createLinkJSON creates a link with the given JSON fields and returns its id.
func createLinkJSON(t *testing.T, a *App, fields map[string]any) int {
	t.Helper()
	body, _ := json.Marshal(fields)
	rec := httptest.NewRecorder()
	a.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(string(body))))
	if rec.Code != http.StatusOK {
		t.Fatalf("创建链接失败: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ID == 0 {
		t.Fatalf("响应解析失败: %v %s", err, rec.Body.String())
	}
	return out.ID
}

// L1: batch delete over the 1000 cap must be rejected, not silently truncated.
func TestBatchDeleteLinksOverLimitRejected(t *testing.T) {
	a := newTestApp(t)
	ids := make([]int, 0, 1001)
	for i := 1; i <= 1001; i++ {
		ids = append(ids, i)
	}
	body, _ := json.Marshal(map[string]any{"ids": ids})
	rec := httptest.NewRecorder()
	a.handleBatchDelete(rec, httptest.NewRequest("DELETE", "/api/admin/links/batch", strings.NewReader(string(body))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "1000") {
		t.Errorf("应提示 1000 上限: %s", rec.Body.String())
	}

	// Exactly 1000 is still accepted (the ids do not exist, so affected is 0).
	ids = ids[:1000]
	body, _ = json.Marshal(map[string]any{"ids": ids})
	rec2 := httptest.NewRecorder()
	a.handleBatchDelete(rec2, httptest.NewRequest("DELETE", "/api/admin/links/batch", strings.NewReader(string(body))))
	if rec2.Code != http.StatusOK {
		t.Fatalf("1000 项状态码 = %d, want 200: %s", rec2.Code, rec2.Body.String())
	}
}

// L1: batch hide/show over the 1000 cap must be rejected too.
func TestBatchHiddenOverLimitRejected(t *testing.T) {
	a := newTestApp(t)
	ids := make([]int, 0, 1001)
	for i := 1; i <= 1001; i++ {
		ids = append(ids, i)
	}
	body, _ := json.Marshal(map[string]any{"ids": ids, "hidden": true})
	rec := httptest.NewRecorder()
	a.handleBatchHidden(rec, httptest.NewRequest("PATCH", "/api/admin/links/batch/hidden", strings.NewReader(string(body))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "1000") {
		t.Errorf("应提示 1000 上限: %s", rec.Body.String())
	}

	ids = ids[:1000]
	body, _ = json.Marshal(map[string]any{"ids": ids, "hidden": true})
	rec2 := httptest.NewRecorder()
	a.handleBatchHidden(rec2, httptest.NewRequest("PATCH", "/api/admin/links/batch/hidden", strings.NewReader(string(body))))
	if rec2.Code != http.StatusOK {
		t.Fatalf("1000 项状态码 = %d, want 200: %s", rec2.Code, rec2.Body.String())
	}
}

// L1: when some ids do not exist, affected reports the real count so the
// frontend can tell the user part of the selection was skipped.
func TestBatchDeleteLinksPartialAffected(t *testing.T) {
	a := newTestApp(t)
	id := createLinkViaAPI(t, a, "t", "https://example.com/x")
	body, _ := json.Marshal(map[string]any{"ids": []int{id, 999999}})
	rec := httptest.NewRecorder()
	a.handleBatchDelete(rec, httptest.NewRequest("DELETE", "/api/admin/links/batch", strings.NewReader(string(body))))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Affected int `json:"affected"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if out.Affected != 1 {
		t.Errorf("affected = %d, want 1", out.Affected)
	}
}

// L3: saving a link folds the row's category spellings to the dictionary.
func TestSaveLinkFoldsCategorySpelling(t *testing.T) {
	a := newTestApp(t)
	seedDict(t, a, "Groups", "Web")
	seedDict(t, a, "Platforms", "PlatFold")
	seedDict(t, a, "LinkTypes", "TypeFold")
	id := createLinkJSON(t, a, map[string]any{
		"title": "t", "url": "https://example.com/x",
		"groupName": "web", "platform": "platfold", "linkType": "typefold",
	})
	if got := linkField(t, a, id, "GroupName"); got != "Web" {
		t.Errorf("链接分组 = %q, want %q", got, "Web")
	}
	if got := linkField(t, a, id, "Platform"); got != "PlatFold" {
		t.Errorf("链接平台 = %q, want %q", got, "PlatFold")
	}
	if got := linkField(t, a, id, "LinkType"); got != "TypeFold" {
		t.Errorf("链接形式 = %q, want %q", got, "TypeFold")
	}
	if dictHas(t, a, "Groups", "web") || dictHas(t, a, "Platforms", "platfold") || dictHas(t, a, "LinkTypes", "typefold") {
		t.Error("不应新建大小写变体字典行")
	}
}

// L3: updating a link folds the row spelling too.
func TestUpdateLinkFoldsCategorySpelling(t *testing.T) {
	a := newTestApp(t)
	seedDict(t, a, "Groups", "Web")
	id := createLinkViaAPI(t, a, "t", "https://example.com/x")
	body, _ := json.Marshal(map[string]any{"groupName": "WEB"})
	req := httptest.NewRequest("PUT", fmt.Sprintf("/api/admin/links/%d", id), strings.NewReader(string(body)))
	req.SetPathValue("id", fmt.Sprint(id))
	rec := httptest.NewRecorder()
	a.handleUpdateLink(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("更新链接失败: %d %s", rec.Code, rec.Body.String())
	}
	if got := linkField(t, a, id, "GroupName"); got != "Web" {
		t.Errorf("链接分组 = %q, want %q", got, "Web")
	}
}

// L3 (report regression test): save "web" first, then "Web" — the row and the
// dictionary must end up with a single spelling.
func TestSaveLinkSecondSpellingStaysFolded(t *testing.T) {
	a := newTestApp(t)
	id1 := createLinkJSON(t, a, map[string]any{"title": "one", "url": "https://example.com/1", "groupName": "web"})
	id2 := createLinkJSON(t, a, map[string]any{"title": "two", "url": "https://example.com/2", "groupName": "Web"})
	if got := linkField(t, a, id1, "GroupName"); got != "web" {
		t.Errorf("第一条链接分组 = %q, want %q", got, "web")
	}
	if got := linkField(t, a, id2, "GroupName"); got != "web" {
		t.Errorf("第二条链接分组 = %q, want %q", got, "web")
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "Groups" WHERE "Name" = 'web' OR "Name" = 'Web'`); n != 1 {
		t.Errorf("Groups 中 web/Web 行数 = %d, want 1", n)
	}
}

// L3: import folds the row spelling like the save path does.
func TestImportFoldsCategorySpelling(t *testing.T) {
	a := newTestApp(t)
	seedDict(t, a, "Groups", "Web")
	seedDict(t, a, "LinkTypes", "TypeFold")
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	plat := "platfold"
	imported, _, failed, _ := a.importParsedLinks([]*parsedLink{{
		SortOrder: 1, LinkType: "typefold", GroupName: "web", Title: "t",
		URL: "https://example.com/x", Platform: &plat,
	}}, *libID, ImportManual, nil, nil)
	if imported != 1 || failed != 0 {
		t.Fatalf("imported = %d, failed = %d, want 1/0", imported, failed)
	}
	var id int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "Url" = 'https://example.com/x'`)).Scan(&id); err != nil {
		t.Fatalf("读导入链接失败: %v", err)
	}
	if got := linkField(t, a, id, "GroupName"); got != "Web" {
		t.Errorf("导入链接分组 = %q, want %q", got, "Web")
	}
	if got := linkField(t, a, id, "LinkType"); got != "TypeFold" {
		t.Errorf("导入链接形式 = %q, want %q", got, "TypeFold")
	}
	if dictHas(t, a, "Groups", "web") {
		t.Error("不应新建 web 分组行")
	}
}

// L3: startup backfill must not revive case duplicates from link rows, and
// splitting a combined dictionary row must not insert a case variant either.
func TestBackfillFoldsCaseDuplicates(t *testing.T) {
	a := newTestApp(t)
	seedLink(t, a, "web", "", "one", "https://example.com/1")
	seedLink(t, a, "Web", "", "two", "https://example.com/2")
	seedDict(t, a, "Groups", "web,音乐")
	if err := a.db.backfillCategories(); err != nil {
		t.Fatalf("回填失败: %v", err)
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "Groups" WHERE "Name" = 'web' OR "Name" = 'Web'`); n != 1 {
		t.Errorf("Groups 中 web/Web 行数 = %d, want 1", n)
	}
	if !dictHas(t, a, "Groups", "音乐") {
		t.Error("应拆出 音乐 分组")
	}
	if dictHas(t, a, "Groups", "web,音乐") {
		t.Error("合并行 web,音乐 应被拆掉")
	}
}

// L4: AI enrichment reuses the dictionary spelling instead of creating a case duplicate.
func TestApplyEnrichFoldsTags(t *testing.T) {
	a := newTestApp(t)
	seedTag(t, a, "AI")
	id := createLinkViaAPI(t, a, "t", "https://example.com/x")
	if err := a.applyEnrich(id, enrichResult{Tags: []string{"ai", "AI", "New"}}, true); err != nil {
		t.Fatalf("补料失败: %v", err)
	}
	if dictHas(t, a, "Tags", "ai") {
		t.Error("不应新建 ai 标签行")
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "LinkTags" WHERE "LinkId" = ?`, id); n != 2 {
		t.Errorf("标签关联数 = %d, want 2", n)
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id" = lt."TagId" WHERE lt."LinkId" = ? AND tg."Name" = 'AI'`, id); n != 1 {
		t.Errorf("AI 关联数 = %d, want 1", n)
	}
}

// L4: AI-generated summaries are truncated to the admin 2000-rune cap, not rejected.
func TestApplyEnrichTruncatesSummary(t *testing.T) {
	a := newTestApp(t)
	id := createLinkViaAPI(t, a, "t", "https://example.com/x")
	if err := a.applyEnrich(id, enrichResult{Summary: strings.Repeat("摘", 2001)}, true); err != nil {
		t.Fatalf("补料失败: %v", err)
	}
	var s string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COALESCE("Summary",'') FROM "Links" WHERE "Id" = ?`), id).Scan(&s); err != nil {
		t.Fatalf("读摘要失败: %v", err)
	}
	if n := len([]rune(s)); n != 2000 {
		t.Errorf("摘要长度 = %d runes, want 2000", n)
	}
}

// L7: the admin list API clamps an out-of-range page like the SSR pages do.
func TestAdminLinksPageClamped(t *testing.T) {
	a := newTestApp(t)
	for i := 0; i < 3; i++ {
		createLinkViaAPI(t, a, fmt.Sprintf("t%d", i), fmt.Sprintf("https://example.com/%d", i))
	}
	rec := httptest.NewRecorder()
	a.handleAdminLinks(rec, httptest.NewRequest("GET", "/api/admin/links?page=5000&pageSize=2", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Total      int `json:"total"`
		Page       int `json:"page"`
		TotalPages int `json:"totalPages"`
		Items      []struct {
			ID int `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if out.Total != 3 || out.TotalPages != 2 || out.Page != 2 || len(out.Items) != 1 {
		t.Errorf("total/page/totalPages/items = %d/%d/%d/%d, want 3/2/2/1", out.Total, out.Page, out.TotalPages, len(out.Items))
	}
}

// L7: same clamping on the public list API.
func TestPublicLinksPageClamped(t *testing.T) {
	a := newTestApp(t)
	for i := 0; i < 3; i++ {
		createLinkViaAPI(t, a, fmt.Sprintf("t%d", i), fmt.Sprintf("https://example.com/%d", i))
	}
	rec := httptest.NewRecorder()
	a.handlePublicLinks(rec, httptest.NewRequest("GET", "/api/links?page=5000&pageSize=2", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Total      int `json:"total"`
		Page       int `json:"page"`
		TotalPages int `json:"totalPages"`
		Items      []struct {
			ID int `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if out.Total != 3 || out.TotalPages != 2 || out.Page != 2 || len(out.Items) != 1 {
		t.Errorf("total/page/totalPages/items = %d/%d/%d/%d, want 3/2/2/1", out.Total, out.Page, out.TotalPages, len(out.Items))
	}
}

// L9: deleting a category accepts a case-variant name.
func TestDeleteCategoryCaseVariant(t *testing.T) {
	a := newTestApp(t)
	seedDict(t, a, "Groups", "Web")
	req := httptest.NewRequest("DELETE", "/api/admin/categories/group?name=web", nil)
	req.SetPathValue("kind", "group")
	rec := httptest.NewRecorder()
	a.handleDeleteCategory(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("状态码 = %d, want 204: %s", rec.Code, rec.Body.String())
	}
	if dictHas(t, a, "Groups", "Web") {
		t.Error("Web 分组应已被删除")
	}

	// Exact name still works, and a missing name still 404s.
	seedDict(t, a, "Groups", "Mac")
	req2 := httptest.NewRequest("DELETE", "/api/admin/categories/group?name=Mac", nil)
	req2.SetPathValue("kind", "group")
	rec2 := httptest.NewRecorder()
	a.handleDeleteCategory(rec2, req2)
	if rec2.Code != http.StatusNoContent {
		t.Fatalf("精确删除状态码 = %d, want 204: %s", rec2.Code, rec2.Body.String())
	}
	req3 := httptest.NewRequest("DELETE", "/api/admin/categories/group?name=nope", nil)
	req3.SetPathValue("kind", "group")
	rec3 := httptest.NewRecorder()
	a.handleDeleteCategory(rec3, req3)
	if rec3.Code != http.StatusNotFound {
		t.Fatalf("不存在项状态码 = %d, want 404: %s", rec3.Code, rec3.Body.String())
	}
}

// L6 (comma rule): LinkType with a comma is rejected on create and update.
func TestCreateLinkRejectsCommaLinkType(t *testing.T) {
	a := newTestApp(t)
	body, _ := json.Marshal(map[string]any{"title": "t", "url": "https://example.com/x", "linkType": "a,b"})
	rec := httptest.NewRecorder()
	a.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(string(body))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "逗号") {
		t.Errorf("应提示逗号: %s", rec.Body.String())
	}
}

func TestUpdateLinkRejectsCommaLinkType(t *testing.T) {
	a := newTestApp(t)
	id := createLinkViaAPI(t, a, "t", "https://example.com/x")
	body, _ := json.Marshal(map[string]any{"linkType": "a,b"})
	req := httptest.NewRequest("PUT", fmt.Sprintf("/api/admin/links/%d", id), strings.NewReader(string(body)))
	req.SetPathValue("id", fmt.Sprint(id))
	rec := httptest.NewRecorder()
	a.handleUpdateLink(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "逗号") {
		t.Errorf("应提示逗号: %s", rec.Body.String())
	}
}

// ---- L2 / L5 / L8 回归测试（用户定夺 2026-12-08）----

// setCheckStatus writes a check status straight onto a link row.
func setCheckStatus(t *testing.T, a *App, id int, status string) {
	t.Helper()
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckStatus" = ? WHERE "Id" = ?`), status, id); err != nil {
		t.Fatalf("设置检测状态失败: %v", err)
	}
}

// submitLink posts one legacy single-item submission and returns the recorder.
func submitLink(t *testing.T, a *App, fields map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(fields)
	req := httptest.NewRequest("POST", "/api/submit", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.handleSubmitLink(rec, req)
	return rec
}

// consoleGet renders a console page as the seeded admin (same pattern as
// TestAdminConsoleRendersTasksView).
func consoleGet(t *testing.T, a *App, rawURL string) *httptest.ResponseRecorder {
	t.Helper()
	a.auth = NewAuth("test-secret-console-alias")
	var username string
	var tokenVersion int
	if err := a.db.sql.QueryRow(`SELECT "Username","TokenVersion" FROM "Users" ORDER BY "Id" LIMIT 1`).Scan(&username, &tokenVersion); err != nil {
		t.Fatalf("读取用户名失败: %v", err)
	}
	token := a.auth.IssueToken(&User{ID: 1, Username: username, Role: RoleSuperAdmin, TokenVersion: tokenVersion})
	req := httptest.NewRequest(http.MethodGet, rawURL, nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: token})
	rec := httptest.NewRecorder()
	a.handleConsole(rec, req)
	return rec
}

// L2 (user decision B): blocked counts as failed — the dlinks
// checkStatus=failed filter includes it, and the detection panel's failed
// count agrees with the filter count.
func TestBlockedCountsAsFailed(t *testing.T) {
	a := newTestApp(t)
	brokenID := createLinkViaAPI(t, a, "broken", "https://example.com/broken")
	blockedID := createLinkViaAPI(t, a, "blocked", "https://example.com/blocked")
	okID := createLinkViaAPI(t, a, "ok", "https://example.com/ok")
	createLinkViaAPI(t, a, "new", "https://example.com/new")
	setCheckStatus(t, a, brokenID, checkBroken)
	setCheckStatus(t, a, blockedID, checkBlocked)
	setCheckStatus(t, a, okID, checkOK)

	total, ids := queryAdminLinks(t, a, "/api/admin/links?checkStatus=failed")
	if total != 2 || len(ids) != 2 {
		t.Fatalf("failed 筛选 total = %d (%v), want 2", total, ids)
	}
	want := map[int]bool{brokenID: true, blockedID: true}
	for _, id := range ids {
		if !want[id] {
			t.Errorf("failed 筛选不应包含 id %d", id)
		}
	}

	rec := httptest.NewRecorder()
	a.handleListChecks(rec, httptest.NewRequest("GET", "/api/admin/checks?pageSize=50", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("检测列表状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if page.Counts["failed"] != 2 {
		t.Errorf("检测面板 failed = %d, want 2（应与 dlinks 筛选数一致）", page.Counts["failed"])
	}
}

// L2: a blocked link greys out on the public page but keeps its own "受限"
// pill; broken keeps the "已失效" pill and ok keeps "检测可用".
func TestBlockedLinkGreysOutOnPublicPage(t *testing.T) {
	a := newTestApp(t)
	brokenID := createLinkViaAPI(t, a, "broken", "https://example.com/broken")
	blockedID := createLinkViaAPI(t, a, "blocked", "https://example.com/blocked")
	okID := createLinkViaAPI(t, a, "ok", "https://example.com/ok")
	createLinkViaAPI(t, a, "new", "https://example.com/new")
	setCheckStatus(t, a, brokenID, checkBroken)
	setCheckStatus(t, a, blockedID, checkBlocked)
	setCheckStatus(t, a, okID, checkOK)

	rec := httptest.NewRecorder()
	a.handleWebIndex(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("前台状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	if n := strings.Count(html, `class="dl dl-dead"`); n != 2 {
		t.Errorf("灰化卡片 = %d, want 2（broken + blocked）", n)
	}
	if !strings.Contains(html, `>受限<`) {
		t.Errorf("blocked 链接应保留“受限” pill")
	}
	if !strings.Contains(html, `>已失效<`) {
		t.Errorf("broken 链接应显示“已失效” pill")
	}
	if !strings.Contains(html, `检测可用`) {
		t.Errorf("ok 链接应显示“检测可用”")
	}
}

// L5 (user decision A): over-long submission text is rejected with 400, not
// silently truncated. The unified cap is 2000 runes (linkCapRemark), so the
// boundary is 2000/2001 — not the old 500-char truncation point.
func TestSubmitRejectsOverlongSummary(t *testing.T) {
	a := newTestApp(t)
	rec := submitLink(t, a, map[string]any{
		"title": "t", "url": "https://example.com/x",
		"summary": strings.Repeat("摘", 2001),
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("2001 字摘要状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	rec2 := submitLink(t, a, map[string]any{
		"title": "t", "url": "https://example.com/y",
		"summary": strings.Repeat("摘", 2000),
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("2000 字摘要状态码 = %d, want 200: %s", rec2.Code, rec2.Body.String())
	}
}

// L5: the admin side accepts a 2000-rune summary and rejects 2001.
func TestAdminSummaryCap2000(t *testing.T) {
	a := newTestApp(t)
	createLinkJSON(t, a, map[string]any{
		"title": "t", "url": "https://example.com/x",
		"summary": strings.Repeat("摘", 2000),
	})
	body, _ := json.Marshal(map[string]any{
		"title": "t", "url": "https://example.com/y",
		"summary": strings.Repeat("摘", 2001),
	})
	rec := httptest.NewRecorder()
	a.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(string(body))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("2001 字摘要状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// L8: an invalid importSource is a 400 on both list APIs (single and plural).
func TestImportSourceInvalidRejected(t *testing.T) {
	a := newTestApp(t)
	createLinkViaAPI(t, a, "t", "https://example.com/x")
	for _, u := range []string{
		"/api/admin/links?importSource=99",
		"/api/admin/links?importSource=abc",
		"/api/admin/links?importSources=1&importSources=99",
		"/api/admin/links?importSources=abc",
	} {
		rec := httptest.NewRecorder()
		a.handleAdminLinks(rec, httptest.NewRequest("GET", u, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s 状态码 = %d, want 400: %s", u, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	a.handlePublicLinks(rec, httptest.NewRequest("GET", "/api/links?importSource=-1", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("公开列表 importSource=-1 状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	// Valid values still pass.
	for _, u := range []string{
		"/api/admin/links?importSource=1",
		"/api/admin/links?importSources=0&importSources=2",
	} {
		rec := httptest.NewRecorder()
		a.handleAdminLinks(rec, httptest.NewRequest("GET", u, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s 状态码 = %d, want 200: %s", u, rec.Code, rec.Body.String())
		}
	}
}

// L8: the SSR category page accepts both the canonical group param and the
// legacy fgroup alias, and an invalid importSource is a 400 there too.
func TestConsoleCategoryFilterParamAliases(t *testing.T) {
	a := newTestApp(t)
	tagID := seedTag(t, a, "AI")
	idA := seedLink(t, a, "Web", "PlatA", "筛甲", "https://example.com/a")
	idB := seedLink(t, a, "Other", "PlatB", "筛乙", "https://example.com/b")
	_ = idA
	_ = idB
	linkTag(t, a, idA, tagID)
	linkTag(t, a, idB, tagID)

	for _, param := range []string{"fgroup=Web", "group=Web"} {
		rec := consoleGet(t, a, "/console?view=categories&kind=tag&term=AI&"+param)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET categories&%s 状态码 = %d, want 200: %s", param, rec.Code, rec.Body.String())
		}
		html := rec.Body.String()
		if !strings.Contains(html, "筛甲") {
			t.Errorf("?&%s 应显示分组 Web 的链接“筛甲”", param)
		}
		if strings.Contains(html, "筛乙") {
			t.Errorf("?&%s 不应显示分组 Other 的链接“筛乙”", param)
		}
	}

	for _, u := range []string{
		"/console?view=categories&kind=tag&term=AI&importSource=99",
		"/console?view=categories&kind=tag&term=AI&src=99",
		"/console?view=publish&importSource=99",
	} {
		rec := consoleGet(t, a, u)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s 状态码 = %d, want 400: %s", u, rec.Code, rec.Body.String())
		}
	}
}

// L8: the checks list clamps pageSize to 1000 instead of silently resetting
// to 50; size stays as a fallback alias, pageSize wins when both are given.
func TestCheckListPageSizeClamped(t *testing.T) {
	a := newTestApp(t)
	createLinkViaAPI(t, a, "t", "https://example.com/x")
	getPageSize := func(rawURL string) int {
		t.Helper()
		rec := httptest.NewRecorder()
		a.handleListChecks(rec, httptest.NewRequest("GET", rawURL, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 状态码 = %d, want 200: %s", rawURL, rec.Code, rec.Body.String())
		}
		var out struct {
			PageSize int `json:"pageSize"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("响应解析失败: %v", err)
		}
		return out.PageSize
	}
	if got := getPageSize("/api/admin/checks?pageSize=1500"); got != 1000 {
		t.Errorf("pageSize=1500 → %d, want 1000", got)
	}
	if got := getPageSize("/api/admin/checks?size=25"); got != 25 {
		t.Errorf("size=25（别名）→ %d, want 25", got)
	}
	if got := getPageSize("/api/admin/checks?pageSize=30&size=25"); got != 30 {
		t.Errorf("pageSize=30&size=25 → %d, want 30（pageSize 优先）", got)
	}
	if got := getPageSize("/api/admin/checks"); got != 50 {
		t.Errorf("默认 pageSize → %d, want 50", got)
	}
}
