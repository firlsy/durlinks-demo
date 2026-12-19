package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// insertFeaturedLink inserts one link row with the featured-relevant flags set
// explicitly, so each visibility dimension can be varied independently.
func insertFeaturedLink(t *testing.T, a *App, title string, libID *int, starred bool, starredAt string, hidden bool, subState int) int {
	t.Helper()
	var lib any
	if libID != nil {
		lib = *libID
	}
	var starAt any
	if starredAt != "" {
		starAt = starredAt
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links" ("SortOrder","LinkType","GroupName","Title","Url","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","LibraryId","IsStarred","StarredAt") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`),
		1, "普通网址", "未分类", title, "https://example.com/"+title, isoTime(time.Now()), int(ImportManual),
		a.db.BoolValue(hidden), a.db.BoolValue(false), subState, lib, a.db.BoolValue(starred), starAt)
	if err != nil {
		t.Fatalf("插入精选测试链接 %s 失败: %v", title, err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

func readLinkStar(t *testing.T, a *App, id int) (bool, string) {
	t.Helper()
	var starred any
	var starredAt any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "IsStarred","StarredAt" FROM "Links" WHERE "Id" = ?`), id).Scan(&starred, &starredAt); err != nil {
		t.Fatalf("读链接 %d 的星标失败: %v", id, err)
	}
	at := scanTime(starredAt)
	if at.IsZero() {
		return scanBool(starred), ""
	}
	return scanBool(starred), isoTime(at)
}

// (a) The star API sets IsStarred + StarredAt, unstar clears both, and
// re-starring keeps the value but refreshes StarredAt (explicit value, not
// a toggle).
func TestSetStarredAPI(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := insertFeaturedLink(t, a, "star-api", libID, false, "", false, 0)

	star := func(starred bool) (int, map[string]any) {
		body := `{"starred":false}`
		if starred {
			body = `{"starred":true}`
		}
		req := httptest.NewRequest("POST", "/api/admin/links/"+strconv.Itoa(id)+"/star", strings.NewReader(body))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleSetStarred(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	if code, out := star(true); code != http.StatusOK || out["isStarred"] != true {
		t.Fatalf("加星应 200 + isStarred=true，实际 %d %v", code, out)
	}
	if starred, at := readLinkStar(t, a, id); !starred || at == "" {
		t.Fatalf("加星后 IsStarred=%v StarredAt=%q，期望 true/非空", starred, at)
	}
	// Re-starring is a success with the same value, not a second flip —
	// but it refreshes StarredAt, so the link moves to the top of
	// featured (it is not a no-op).
	_, at1 := readLinkStar(t, a, id)
	time.Sleep(50 * time.Millisecond)
	if code, out := star(true); code != http.StatusOK || out["isStarred"] != true {
		t.Fatalf("重复加星应 200 + isStarred=true，实际 %d %v", code, out)
	}
	_, at2 := readLinkStar(t, a, id)
	t1, err1 := time.Parse(time.RFC3339Nano, at1)
	t2, err2 := time.Parse(time.RFC3339Nano, at2)
	if err1 != nil || err2 != nil || !t2.After(t1) {
		t.Fatalf("重复加星应刷新 StarredAt，实际 %q -> %q", at1, at2)
	}
	if code, out := star(false); code != http.StatusOK || out["isStarred"] != false {
		t.Fatalf("取消加星应 200 + isStarred=false，实际 %d %v", code, out)
	}
	if starred, at := readLinkStar(t, a, id); starred || at != "" {
		t.Fatalf("取消加星后 IsStarred=%v StarredAt=%q，期望 false/空", starred, at)
	}
	// Missing link: 404.
	req := httptest.NewRequest("POST", "/api/admin/links/999999/star", strings.NewReader(`{"starred":true}`))
	req.SetPathValue("id", "999999")
	rec := httptest.NewRecorder()
	a.handleSetStarred(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在的链接加星应 404，实际 %d", rec.Code)
	}
}

// (b) The featured public query only returns starred links that are visible:
// hidden, pending-review and web-invisible-library rows are excluded even
// though they are starred.
func TestFeaturedPublicQueryExcludesInvisible(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	// A web-invisible library: starred links in it must not appear.
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"隐藏库", nil, a.db.BoolValue(false), a.db.BoolValue(false), 99, a.db.BoolValue(false), a.db.now())
	if err != nil {
		t.Fatalf("插入隐藏库失败: %v", err)
	}
	hiddenLibID, _ := res.LastInsertId()
	hiddenLib := int(hiddenLibID)

	visibleStarred := insertFeaturedLink(t, a, "visible-starred", libID, true, "2026-01-01T10:00:00Z", false, 0)
	insertFeaturedLink(t, a, "hidden-starred", libID, true, "2026-01-01T10:00:00Z", true, 0)
	insertFeaturedLink(t, a, "pending-starred", libID, true, "2026-01-01T10:00:00Z", false, SubmissionPending)
	insertFeaturedLink(t, a, "invisible-lib-starred", &hiddenLib, true, "2026-01-01T10:00:00Z", false, 0)
	insertFeaturedLink(t, a, "visible-unstarred", libID, false, "", false, 0)

	items, total, _, _, err := a.db.queryLinksClamped(LinkQuery{StarredOnly: true, Page: 1, PageSize: 20}, true, publicMaxPageSize)
	if err != nil {
		t.Fatalf("精选公开查询失败: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].ID != visibleStarred {
		t.Fatalf("精选应只含 visible-starred 1 条，实际 total=%d items=%v", total, items)
	}
	if !items[0].IsStarred || items[0].StarredAt == nil {
		t.Fatalf("精选返回的行应带 isStarred=true 与 starredAt，实际 %+v", items[0])
	}

	// Sanity: the plain public list still sees both visible links.
	_, total, _, _, err = a.db.queryLinksClamped(LinkQuery{Page: 1, PageSize: 20}, true, publicMaxPageSize)
	if err != nil {
		t.Fatalf("普通公开查询失败: %v", err)
	}
	if total != 2 {
		t.Fatalf("普通公开列表应 2 条（visible-starred + visible-unstarred），实际 %d", total)
	}
}

// (c) Featured ordering is StarredAt DESC, not SortOrder: the three links
// are inserted with SortOrder 1/2/3 in one order and StarredAt in another.
func TestFeaturedOrderingStarredAtDesc(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	// SortOrder asc would give jan1, jan2, jan3; StarredAt desc must give the reverse.
	jan1 := insertFeaturedLink(t, a, "jan1", libID, true, "2026-01-01T10:00:00Z", false, 0)
	jan3 := insertFeaturedLink(t, a, "jan3", libID, true, "2026-01-03T10:00:00Z", false, 0)
	jan2 := insertFeaturedLink(t, a, "jan2", libID, true, "2026-01-02T10:00:00Z", false, 0)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "SortOrder" = ? WHERE "Id" = ?`), 1, jan1); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "SortOrder" = ? WHERE "Id" = ?`), 2, jan3); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "SortOrder" = ? WHERE "Id" = ?`), 3, jan2); err != nil {
		t.Fatal(err)
	}
	items, total, _, _, err := a.db.queryLinksClamped(LinkQuery{StarredOnly: true, Page: 1, PageSize: 20}, true, publicMaxPageSize)
	if err != nil {
		t.Fatalf("精选公开查询失败: %v", err)
	}
	if total != 3 {
		t.Fatalf("精选应 3 条，实际 %d", total)
	}
	want := []int{jan3, jan2, jan1}
	for i, id := range want {
		if items[i].ID != id {
			t.Fatalf("精选第 %d 条应是 %d，实际 %d（应按 StarredAt 倒序）", i+1, id, items[i].ID)
		}
	}
}

// (d) The admin list response carries IsStarred, so the console row can
// render the star button state.
func TestAdminListIncludesIsStarred(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	starredID := insertFeaturedLink(t, a, "admin-starred", libID, true, "2026-01-01T10:00:00Z", false, 0)
	insertFeaturedLink(t, a, "admin-plain", libID, false, "", false, 0)

	req := httptest.NewRequest("GET", "/api/admin/links", nil)
	rec := httptest.NewRecorder()
	a.handleAdminLinks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("管理端列表应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var page PagedResult
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("解析管理端列表失败: %v", err)
	}
	seen := map[int]bool{}
	for _, it := range page.Items {
		seen[it.ID] = it.IsStarred
	}
	if !seen[starredID] {
		t.Fatalf("管理端列表里 admin-starred 的 isStarred 应为 true，实际 %+v", page.Items)
	}
}

// The SSR featured tab (?featured=1) renders only the starred visible link
// and marks the tab active; the plain homepage shows both visible links.
func TestFeaturedSSRTab(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	insertFeaturedLink(t, a, "ssr-starred", libID, true, "2026-01-01T10:00:00Z", false, 0)
	insertFeaturedLink(t, a, "ssr-hidden-starred", libID, true, "2026-01-01T10:00:00Z", true, 0)
	insertFeaturedLink(t, a, "ssr-plain", libID, false, "", false, 0)

	get := func(rawurl string) string {
		req := httptest.NewRequest("GET", rawurl, nil)
		rec := httptest.NewRecorder()
		a.handleWebIndex(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 应 200，实际 %d %s", rawurl, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	featured := get("/?featured=1")
	if !strings.Contains(featured, "ssr-starred") {
		t.Fatalf("精选页应含 ssr-starred")
	}
	if strings.Contains(featured, "ssr-hidden-starred") || strings.Contains(featured, "ssr-plain") {
		t.Fatalf("精选页不应含隐藏或未加星的链接")
	}
	if !strings.Contains(featured, `class="lib on"`) || !strings.Contains(featured, "⭐ 精选") {
		t.Fatalf("精选页应把「精选」Tab 标为激活")
	}
	plain := get("/")
	if !strings.Contains(plain, "ssr-starred") || !strings.Contains(plain, "ssr-plain") {
		t.Fatalf("首页应含两条可见链接")
	}
	if strings.Contains(plain, "ssr-hidden-starred") {
		t.Fatalf("首页不应含隐藏链接")
	}
}

// Review P3-1: a star request without the starred field (empty body or {})
// must be a 400, not a silent unstar. Before the fix, StarredDto.Starred
// was a plain bool, so decodeJSON left it false and the request unstarred.
func TestSetStarredRejectsMissingStarred(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := insertFeaturedLink(t, a, "star-missing", libID, true, "2026-01-01T10:00:00Z", false, 0)

	call := func(body string) int {
		req := httptest.NewRequest("POST", "/api/admin/links/"+strconv.Itoa(id)+"/star", strings.NewReader(body))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleSetStarred(rec, req)
		return rec.Code
	}
	if code := call(`{}`); code != http.StatusBadRequest {
		t.Fatalf("空对象加星应 400，实际 %d", code)
	}
	if code := call(``); code != http.StatusBadRequest {
		t.Fatalf("空体加星应 400，实际 %d", code)
	}
	if starred, _ := readLinkStar(t, a, id); !starred {
		t.Fatal("被拒的加星请求不应取消星标")
	}
}

// Logic Should-1: the 4A round trip, driven through the real handlers —
// star → in featured → hide → out of featured with the star kept → unhide
// → back in featured. The earlier tests only covered the static cases.
func TestFeaturedRoundTripHideUnhide(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := insertFeaturedLink(t, a, "roundtrip", libID, false, "", false, 0)

	callStar := func(starred bool) int {
		body := `{"starred":false}`
		if starred {
			body = `{"starred":true}`
		}
		req := httptest.NewRequest("POST", "/api/admin/links/"+strconv.Itoa(id)+"/star", strings.NewReader(body))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleSetStarred(rec, req)
		return rec.Code
	}
	callHide := func(hidden bool) int {
		body := `{"hidden":false}`
		if hidden {
			body = `{"hidden":true}`
		}
		req := httptest.NewRequest("PATCH", "/api/admin/links/"+strconv.Itoa(id)+"/hidden", strings.NewReader(body))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleSetHidden(rec, req)
		return rec.Code
	}
	inFeatured := func() bool {
		t.Helper()
		items, total, _, _, err := a.db.queryLinksClamped(LinkQuery{StarredOnly: true, Page: 1, PageSize: 20}, true, publicMaxPageSize)
		if err != nil {
			t.Fatalf("精选公开查询失败: %v", err)
		}
		if total == 0 {
			return false
		}
		if total != 1 || len(items) != 1 || items[0].ID != id {
			t.Fatalf("精选应恰好 1 条 roundtrip，实际 total=%d items=%v", total, items)
		}
		return true
	}

	if code := callStar(true); code != http.StatusOK {
		t.Fatalf("加星应 200，实际 %d", code)
	}
	if !inFeatured() {
		t.Fatal("加星后应在精选里")
	}
	if code := callHide(true); code != http.StatusOK {
		t.Fatalf("隐藏应 200，实际 %d", code)
	}
	if inFeatured() {
		t.Fatal("隐藏后应退出精选")
	}
	if starred, _ := readLinkStar(t, a, id); !starred {
		t.Fatal("隐藏后星标应保留")
	}
	if code := callHide(false); code != http.StatusOK {
		t.Fatalf("取消隐藏应 200，实际 %d", code)
	}
	if !inFeatured() {
		t.Fatal("取消隐藏后应自动回到精选")
	}
}

// Review P3-3a: the public JSON API maps ?featured=1 to StarredOnly; any
// other value is ignored and must not empty the list.
func TestFeaturedPublicAPIMapping(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	starredID := insertFeaturedLink(t, a, "api-starred", libID, true, "2026-01-01T10:00:00Z", false, 0)
	insertFeaturedLink(t, a, "api-plain", libID, false, "", false, 0)

	get := func(rawurl string) PagedResult {
		t.Helper()
		req := httptest.NewRequest("GET", rawurl, nil)
		rec := httptest.NewRecorder()
		a.handlePublicLinks(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 应 200，实际 %d %s", rawurl, rec.Code, rec.Body.String())
		}
		var page PagedResult
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("解析 %s 失败: %v", rawurl, err)
		}
		return page
	}

	page := get("/api/links?featured=1")
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != starredID {
		t.Fatalf("?featured=1 应只返回 api-starred 1 条，实际 total=%d items=%v", page.Total, page.Items)
	}
	page = get("/api/links")
	if page.Total != 2 {
		t.Fatalf("不带 featured 的公开列表应 2 条，实际 %d", page.Total)
	}
	page = get("/api/links?featured=yes")
	if page.Total != 2 {
		t.Fatalf("非法的 featured 值应被忽略、列表仍 2 条，实际 %d", page.Total)
	}
}

// Review P3-3b: the admin publish page renders the star button with its
// state (filled + data-starred=1 when starred, outline + 0 when not).
func TestAdminStarButtonRenders(t *testing.T) {
	starred := LinkDto{ID: 1, Title: "已精选", URL: "https://example.com", IsStarred: true, LinkType: "网页"}
	plain := LinkDto{ID: 2, Title: "普通", URL: "https://example.com", IsStarred: false, LinkType: "网页"}
	var out bytes.Buffer
	if err := adminTemplate.Execute(&out, adminData{View: "publish", Links: []LinkDto{starred, plain}}); err != nil {
		t.Fatalf("管理端发布页渲染失败：%v", err)
	}
	html := out.String()
	if !strings.Contains(html, `class="star-btn on"`) || !strings.Contains(html, "★ 精选") || !strings.Contains(html, "☆ 精选") {
		t.Fatalf("管理端发布页应含两种星标按钮状态")
	}
	if !strings.Contains(html, `data-starred="1"`) || !strings.Contains(html, `data-starred="0"`) {
		t.Fatalf("星标按钮应带 data-starred 状态")
	}
	if !strings.Contains(html, `onclick="setStar( 1 ,this)"`) || !strings.Contains(html, `onclick="setStar( 2 ,this)"`) {
		t.Fatalf("星标按钮应绑定 setStar")
	}
}

// Review P3-2 + P3-3c: the featured empty-state copy. With no starred links
// at all it says there are no featured links yet; with a starred link
// present but filtered out by a search, it falls back to the generic
// "no matches" copy instead of claiming there are no featured links.
func TestFeaturedEmptyStateCopy(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	get := func(rawurl string) string {
		t.Helper()
		req := httptest.NewRequest("GET", rawurl, nil)
		rec := httptest.NewRecorder()
		a.handleWebIndex(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 应 200，实际 %d %s", rawurl, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	if html := get("/?featured=1"); !strings.Contains(html, `<p class="empty">还没有精选链接`) {
		t.Fatal("精选为空时应显示“还没有精选链接”")
	}
	insertFeaturedLink(t, a, "empty-copy-starred", libID, true, "2026-01-01T10:00:00Z", false, 0)
	filtered := get("/?featured=1&q=不存在的关键词")
	if strings.Contains(filtered, `<p class="empty">还没有精选链接`) {
		t.Fatal("精选有链接但被搜索筛空时不应显示“还没有精选链接”")
	}
	if !strings.Contains(filtered, `<p class="empty">没有匹配的链接`) {
		t.Fatal("精选被搜索筛空时应显示通用空态文案")
	}
}

// Regression guard for the 2026-12-11 featured deploy failure: the first
// version put IX_Links_IsStarred in schemaStatements(), which Init runs
// BEFORE migrate(). On a fresh database the CREATE TABLE already has the
// columns, so the index builds fine — but on the live database, whose Links
// table predates the columns, the index statement failed with `column
// "IsStarred" does not exist` and the service crash-looped until it was
// rolled back. SQLite cannot catch this (it happily creates an index on a
// missing column — verified), so this test pins the rule directly:
// migrate-added columns and their indexes belong in migrate() only, never
// in schemaStatements(). The live failure was reproduced and the fix was
// verified against a local PostgreSQL 16 legacy database (see
// ~/workspace/durlinks-pg-legacy).
func TestSchemaStatementsHasNoIndexOnMigrateAddedColumns(t *testing.T) {
	a := newTestApp(t)
	for _, stmt := range a.db.schemaStatements() {
		if !strings.Contains(stmt, "CREATE INDEX") {
			continue
		}
		if strings.Contains(stmt, `"IsStarred"`) || strings.Contains(stmt, `"StarredAt"`) ||
			strings.Contains(stmt, `"ClickCount"`) || strings.Contains(stmt, `"LastClickedAt"`) {
			t.Fatalf("schemaStatements 不应含 migrate 才加的列的索引（应只在 migrate() 里、加列之后建）: %s", stmt)
		}
	}
}

// star only takes effect once the submission is approved, so a pending
// starred link enters featured automatically on approval. This locks that
// flow end to end through the real handlers (seedTestBatch + approve).
func TestFeaturedPendingStarEntersOnApprove(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	sid := seedTestBatch(t, a, *libID, "203.0.113.9", "待审精选", "https://pending-featured.example.com/")
	var linkID int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "SubmissionId" = ?`), sid).Scan(&linkID); err != nil {
		t.Fatalf("查待审链接失败: %v", err)
	}
	inFeatured := func() bool {
		t.Helper()
		_, total, _, _, err := a.db.queryLinksClamped(LinkQuery{StarredOnly: true, Page: 1, PageSize: 20}, true, publicMaxPageSize)
		if err != nil {
			t.Fatalf("精选公开查询失败: %v", err)
		}
		return total == 1
	}

	// Star the pending link: allowed (200), but it must not appear yet.
	req := httptest.NewRequest("POST", "/api/admin/links/"+strconv.Itoa(linkID)+"/star", strings.NewReader(`{"starred":true}`))
	req.SetPathValue("id", strconv.Itoa(linkID))
	rec := httptest.NewRecorder()
	a.handleSetStarred(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("待审链接加星应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	if inFeatured() {
		t.Fatal("待审链接加星后不应进精选")
	}
	// Approve the submission: the star survives and the link enters featured.
	approveReq := httptest.NewRequest("POST", "/api/admin/submissions/"+strconv.Itoa(linkID)+"/approve", strings.NewReader(`{}`))
	approveReq.SetPathValue("id", strconv.Itoa(linkID))
	approveRec := httptest.NewRecorder()
	a.handleApproveSubmission(approveRec, approveReq)
	if approveRec.Code != http.StatusOK {
		t.Fatalf("审核通过应 200，实际 %d %s", approveRec.Code, approveRec.Body.String())
	}
	if starred, _ := readLinkStar(t, a, linkID); !starred {
		t.Fatal("审核通过后星标应保留")
	}
	if !inFeatured() {
		t.Fatal("审核通过后加星链接应进精选")
	}
}

// (f) The admin featured list (public=false) includes starred links that
// are hidden or pending review: the console shows why a starred link is
// not on the public featured tab. Ordering is still StarredAt DESC.
func TestFeaturedAdminQueryIncludesHiddenAndPending(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	jan1 := insertFeaturedLink(t, a, "admin-jan1", libID, true, "2026-01-01T10:00:00Z", false, 0)
	jan3 := insertFeaturedLink(t, a, "admin-jan3-hidden", libID, true, "2026-01-03T10:00:00Z", true, 0)
	jan2 := insertFeaturedLink(t, a, "admin-jan2-pending", libID, true, "2026-01-02T10:00:00Z", false, SubmissionPending)
	insertFeaturedLink(t, a, "admin-plain", libID, false, "", false, 0)

	items, total, _, _, err := a.db.queryLinksClamped(LinkQuery{StarredOnly: true, Page: 1, PageSize: 20}, false, adminMaxPageSize)
	if err != nil {
		t.Fatalf("管理端精选查询失败: %v", err)
	}
	if total != 3 {
		t.Fatalf("管理端精选应 3 条（可见+隐藏+待审核），实际 %d", total)
	}
	want := []int{jan3, jan2, jan1}
	for i, id := range want {
		if items[i].ID != id {
			t.Fatalf("管理端精选第 %d 条应是 %d，实际 %d（应按 StarredAt 倒序）", i+1, id, items[i].ID)
		}
	}
}

// (h) The admin featured query filters by Q, clamps an out-of-range page,
// and excludes a soft-deleted starred row (review S5 gaps).
func TestFeaturedAdminQueryFiltersClampsAndExcludesDeleted(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	first := insertFeaturedLink(t, a, "admin-q-alpha", libID, true, "2026-01-01T10:00:00Z", false, 0)
	second := insertFeaturedLink(t, a, "admin-q-beta", libID, true, "2026-01-02T10:00:00Z", false, 0)
	deleted := insertFeaturedLink(t, a, "admin-q-gone", libID, true, "2026-01-03T10:00:00Z", false, 0)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ? WHERE "Id" = ?`), a.db.BoolValue(true), deleted); err != nil {
		t.Fatalf("软删除测试链接失败: %v", err)
	}

	// Q narrows to the matching starred row only.
	items, total, _, _, err := a.db.queryLinksClamped(LinkQuery{StarredOnly: true, Q: "beta", Page: 1, PageSize: 20}, false, adminMaxPageSize)
	if err != nil {
		t.Fatalf("带 Q 的管理端精选查询失败: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].ID != second {
		t.Fatalf("Q=beta 应只返回 %d，实际 total=%d items=%v", second, total, items)
	}

	// Page 99 clamps back to the last page (2 rows at size 1), and the
	// deleted row never appears.
	items, total, page, _, err := a.db.queryLinksClamped(LinkQuery{StarredOnly: true, Page: 99, PageSize: 1}, false, adminMaxPageSize)
	if err != nil {
		t.Fatalf("越界页码查询失败: %v", err)
	}
	if total != 2 || page != 2 || len(items) != 1 || items[0].ID != first {
		t.Fatalf("越界页应钳回第 2 页返回 %d，实际 total=%d page=%d items=%v", first, total, page, items)
	}
}

// (i) The admin list carries the library's web visibility (logic S2): a
// starred link in a web-invisible library reports LibraryVisible=false,
// one with no library reports nil, and a normal one reports true — so the
// status column can say "库不可见" / "无发布库" instead of "可见".
func TestFeaturedAdminLibraryVisibility(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"隐藏库", nil, a.db.BoolValue(false), a.db.BoolValue(false), 99, a.db.BoolValue(false), a.db.now())
	if err != nil {
		t.Fatalf("插入隐藏库失败: %v", err)
	}
	hiddenLibID, _ := res.LastInsertId()
	hiddenLib := int(hiddenLibID)

	visibleID := insertFeaturedLink(t, a, "libvis-visible", libID, true, "2026-01-01T10:00:00Z", false, 0)
	hiddenLibID2 := insertFeaturedLink(t, a, "libvis-hiddenlib", &hiddenLib, true, "2026-01-02T10:00:00Z", false, 0)
	noLibID := insertFeaturedLink(t, a, "libvis-nolib", nil, true, "2026-01-03T10:00:00Z", false, 0)

	items, total, _, _, err := a.db.queryLinksClamped(LinkQuery{StarredOnly: true, Page: 1, PageSize: 20}, false, adminMaxPageSize)
	if err != nil {
		t.Fatalf("管理端精选查询失败: %v", err)
	}
	if total != 3 {
		t.Fatalf("管理端精选应 3 条，实际 %d", total)
	}
	byID := map[int]LinkDto{}
	for _, it := range items {
		byID[it.ID] = it
	}
	if v := byID[visibleID].LibraryVisible; v == nil || !*v {
		t.Fatalf("可见库链接的 LibraryVisible 应为 true，实际 %v", v)
	}
	if v := byID[hiddenLibID2].LibraryVisible; v == nil || *v {
		t.Fatalf("隐藏库链接的 LibraryVisible 应为 false，实际 %v", v)
	}
	if v := byID[noLibID].LibraryVisible; v != nil {
		t.Fatalf("无库链接的 LibraryVisible 应为 nil，实际 %v", *v)
	}
	if byID[noLibID].LibraryID != nil {
		t.Fatalf("无库链接的 LibraryID 应为 nil")
	}
}

// (g) The admin featured view renders: title, + Add button, search box,
// star button bound to setStar, and the empty state when nothing is starred.
func TestFeaturedAdminViewRenders(t *testing.T) {
	libName := "默认发布库"
	starred := LinkDto{ID: 1, Title: "已精选", URL: "https://example.com", IsStarred: true, LibraryName: &libName, LinkType: "网页", CheckStatusLabel: "未检测"}
	var out bytes.Buffer
	if err := adminTemplate.Execute(&out, adminData{View: "featured", Links: []LinkDto{starred}, Total: 1, Page: 1, PageSize: 20, MaxPage: 1, PrevPage: 1, NextPage: 1, PageNums: []int{1}, PageSizes: adminPageSizes}); err != nil {
		t.Fatalf("管理端精选页渲染失败：%v", err)
	}
	html := out.String()
	if strings.Contains(html, "<no value>") {
		t.Fatalf("管理端精选页出现 <no value>")
	}
	for _, want := range []string{"精选频道", "＋ 添加", "★ 精选", "setStar( 1 ,this)", "featuredSearchInput", "featuredAddModal", "管理前台精选频道"} {
		if !strings.Contains(html, want) {
			t.Fatalf("管理端精选页应含 %q", want)
		}
	}
	// Empty list: the empty state, not a bare table.
	out.Reset()
	if err := adminTemplate.Execute(&out, adminData{View: "featured", Links: nil, Total: 0, Page: 1, PageSize: 20, MaxPage: 1, PrevPage: 1, NextPage: 1, PageNums: []int{1}, PageSizes: adminPageSizes}); err != nil {
		t.Fatalf("管理端精选空页渲染失败：%v", err)
	}
	if !strings.Contains(out.String(), "还没有精选链接") {
		t.Fatalf("管理端精选空页应含空态文案")
	}
	// A search that matches nothing says so, instead of claiming there are
	// no featured links at all (same rule as the public featured empty state).
	out.Reset()
	if err := adminTemplate.Execute(&out, adminData{View: "featured", Q: "不存在的词", Links: nil, Total: 0, Page: 1, PageSize: 20, MaxPage: 1, PrevPage: 1, NextPage: 1, PageNums: []int{1}, PageSizes: adminPageSizes}); err != nil {
		t.Fatalf("管理端精选搜索空页渲染失败：%v", err)
	}
	searchEmpty := out.String()
	if !strings.Contains(searchEmpty, "没有匹配的链接") || strings.Contains(searchEmpty, "还没有精选链接") {
		t.Fatalf("带 Q 的空页应用搜索空态文案：%s", searchEmpty)
	}
	// Pager line, Cats datalists for the shared edit dialog (review P1-2),
	// and no checkbox column — the featured list has no bulk bar (P2-1).
	if !strings.Contains(html, "共 1 条") {
		t.Fatalf("管理端精选页应含分页总数")
	}
	if strings.Contains(html, "row-check") {
		t.Fatalf("管理端精选页不应渲染复选框")
	}
	out.Reset()
	cats := CategoryOptionsDto{Groups: []string{"未分类"}, Platforms: []string{"网页"}, Tags: []string{"工具"}, LinkTypes: []string{"普通网址"}}
	if err := adminTemplate.Execute(&out, adminData{View: "featured", Links: []LinkDto{starred}, Total: 1, Page: 1, PageSize: 20, MaxPage: 1, PrevPage: 1, NextPage: 1, PageNums: []int{1}, PageSizes: adminPageSizes, Cats: cats}); err != nil {
		t.Fatalf("带 Cats 的管理端精选页渲染失败：%v", err)
	}
	for _, want := range []string{`id="cat-group-list"`, `<option value="未分类">`, `<option value="网页">`, `<option value="工具">`, `<option value="普通网址">`} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("带 Cats 的精选页应含 %q", want)
		}
	}
	// Status column: a starred link with no library says so instead of
	// claiming it is visible (logic S2).
	out.Reset()
	noLib := LinkDto{ID: 2, Title: "无库链接", URL: "https://example.com/nolib", IsStarred: true, LinkType: "网页", CheckStatusLabel: "未检测"}
	if err := adminTemplate.Execute(&out, adminData{View: "featured", Links: []LinkDto{noLib}, Total: 1, Page: 1, PageSize: 20, MaxPage: 1, PrevPage: 1, NextPage: 1, PageNums: []int{1}, PageSizes: adminPageSizes}); err != nil {
		t.Fatalf("无库链接的精选页渲染失败：%v", err)
	}
	if !strings.Contains(out.String(), "无发布库") {
		t.Fatalf("无库链接的状态列应显示「无发布库」")
	}
}
