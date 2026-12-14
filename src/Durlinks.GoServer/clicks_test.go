package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Click statistics + hot list (Phase 6 item 4): the public page beacons
// main-URL clicks to POST /api/links/{id}/click; the hot tab ranks clicked
// links by total. Sub-links never count (no data-click-id on them).

func insertClickLink(t *testing.T, a *App, title string, libID *int, clicks int, hidden bool, subState int, deleted bool) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links"
		("SortOrder","LinkType","GroupName","Title","Url","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","PendingTags","CheckStatus","LibraryId","ClickCount")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`),
		1, "普通网址", "未分类", title, "https://example.com/"+title, a.db.now(), int(ImportManual),
		a.db.BoolValue(hidden), a.db.BoolValue(deleted), subState, "", "", libID, clicks)
	if err != nil {
		t.Fatalf("插入链接 %s 失败: %v", title, err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

func readClicks(t *testing.T, a *App, id int) (int, bool) {
	t.Helper()
	var count int
	var last any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "ClickCount", "LastClickedAt" FROM "Links" WHERE "Id" = ?`), id).Scan(&count, &last); err != nil {
		t.Fatalf("读链接 #%d 点击数失败: %v", id, err)
	}
	return count, last != nil
}

// The beacon counts one click per POST and stamps LastClickedAt; deleted
// and pending rows never count; a malformed id is a 400, a missing id a
// quiet 204 (the beacon must not learn which ids exist).
func TestLinkClickBeacon(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := insertClickLink(t, a, "beacon", libID, 0, false, 0, false)
	deleted := insertClickLink(t, a, "beacon-deleted", libID, 0, false, 0, true)
	pending := insertClickLink(t, a, "beacon-pending", libID, 0, true, SubmissionPending, false)
	hidden := insertClickLink(t, a, "beacon-hidden", libID, 0, true, 0, false)

	post := func(idStr string) int {
		req := httptest.NewRequest("POST", "/api/links/"+idStr+"/click", nil)
		req.SetPathValue("id", idStr)
		rec := httptest.NewRecorder()
		a.handleLinkClick(rec, req)
		return rec.Code
	}

	if code := post(itoa(id)); code != http.StatusNoContent {
		t.Fatalf("点击信标应 204，实际 %d", code)
	}
	if code := post(itoa(id)); code != http.StatusNoContent {
		t.Fatalf("第二次点击信标应 204，实际 %d", code)
	}
	if count, stamped := readClicks(t, a, id); count != 2 || !stamped {
		t.Errorf("两次点击后 count=%d stamped=%v, want 2/true", count, stamped)
	}
	if code := post(itoa(deleted)); code != http.StatusNoContent {
		t.Fatalf("已删除链接信标应 204，实际 %d", code)
	}
	if count, _ := readClicks(t, a, deleted); count != 0 {
		t.Errorf("已删除链接不应计数，实际 %d", count)
	}
	if code := post(itoa(pending)); code != http.StatusNoContent {
		t.Fatalf("待审核链接信标应 204，实际 %d", code)
	}
	if count, _ := readClicks(t, a, pending); count != 0 {
		t.Errorf("待审核链接不应计数，实际 %d", count)
	}
	// Hidden rows must not be pre-inflatable by guessing ids.
	if code := post(itoa(hidden)); code != http.StatusNoContent {
		t.Fatalf("隐藏链接信标应 204，实际 %d", code)
	}
	if count, _ := readClicks(t, a, hidden); count != 0 {
		t.Errorf("隐藏链接不应计数，实际 %d", count)
	}
	if code := post("999999"); code != http.StatusNoContent {
		t.Errorf("不存在的链接信标应 204（不泄漏存在性），实际 %d", code)
	}
	if code := post("abc"); code != http.StatusBadRequest {
		t.Errorf("非法 id 应 400，实际 %d", code)
	}
}

// The hot public query ranks by click total and only returns clicked,
// publicly visible links: zero-click, hidden and pending rows stay out
// however large their stored count.
func TestHotPublicQueryOrderingAndExclusions(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	hot5 := insertClickLink(t, a, "hot-5", libID, 5, false, 0, false)
	hot9 := insertClickLink(t, a, "hot-9", libID, 9, false, 0, false)
	insertClickLink(t, a, "hot-0", libID, 0, false, 0, false)
	insertClickLink(t, a, "hot-hidden", libID, 99, true, 0, false)
	insertClickLink(t, a, "hot-pending", libID, 50, true, SubmissionPending, false)

	items, total, _, _, err := a.db.queryLinksClamped(LinkQuery{HotOnly: true, Page: 1, PageSize: 20}, true, publicMaxPageSize)
	if err != nil {
		t.Fatalf("热门公开查询失败: %v", err)
	}
	if total != 2 || len(items) != 2 || items[0].ID != hot9 || items[1].ID != hot5 {
		t.Fatalf("热门应为 [hot-9 hot-5]，实际 total=%d items=%v", total, items)
	}
	// Counts rank the list server-side but never reach the public DTO (3A:
	// 前台不显示计数；LastClickedAt 是访客活动时间，同探针细节待遇）。
	if items[0].ClickCount != 0 || items[0].LastClickedAt != nil {
		t.Errorf("公开 DTO 不应带点击数/最近点击，实际 %d/%v", items[0].ClickCount, items[0].LastClickedAt)
	}
	adminItems, _, _, _, err := a.db.queryLinksClamped(LinkQuery{HotOnly: true, Page: 1, PageSize: 20}, false, publicMaxPageSize)
	if err != nil {
		t.Fatalf("管理端热门查询失败: %v", err)
	}
	found := false
	for _, it := range adminItems {
		if it.ID == hot9 {
			found = it.ClickCount == 9
		}
	}
	if !found {
		t.Errorf("管理端查询应带 clickCount=9，实际 items=%v", adminItems)
	}
}

// The SSR hot tab renders clicked links only, marks the tab active, carries
// the beacon attribute on main-URL anchors, and shows its own empty state.
func TestHotSSRTab(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	clicked := insertClickLink(t, a, "ssr-hot", libID, 3, false, 0, false)
	insertClickLink(t, a, "ssr-cold", libID, 0, false, 0, false)

	get := func(rawurl string) string {
		req := httptest.NewRequest("GET", rawurl, nil)
		rec := httptest.NewRecorder()
		a.handleWebIndex(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 应 200，实际 %d %s", rawurl, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	hot := get("/?hot=1")
	if !strings.Contains(hot, "ssr-hot") || strings.Contains(hot, "ssr-cold") {
		t.Fatalf("热门页应只含被点击过的链接")
	}
	if !strings.Contains(hot, "🔥 热门") {
		t.Fatalf("热门页应含「🔥 热门」Tab")
	}
	if !strings.Contains(hot, `data-click-id="`+itoa(clicked)+`"`) {
		t.Fatalf("卡片主链接应带 data-click-id 信标属性")
	}
	plain := get("/")
	if !strings.Contains(plain, "ssr-hot") || !strings.Contains(plain, "ssr-cold") {
		t.Fatalf("首页应含两条可见链接")
	}

	// Empty state: a fresh app with no clicks at all.
	a2 := newTestApp(t)
	req := httptest.NewRequest("GET", "/?hot=1", nil)
	rec := httptest.NewRecorder()
	a2.handleWebIndex(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "还没有链接被点击过") {
		t.Fatalf("无点击时热门页应显示专属空态，实际 %d", rec.Code)
	}
}
