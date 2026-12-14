package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// F round: featured count badges, batch star/unstar, manual order,
// public card star badge.

func insertLibraryFlags(t *testing.T, a *App, name string, visibleWeb, siteHidden bool) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","IsSiteHidden","CreatedAt") VALUES (?,?,?,?,?,?,?,?)`),
		name, nil, a.db.BoolValue(visibleWeb), a.db.BoolValue(visibleWeb), 99, a.db.BoolValue(false), a.db.BoolValue(siteHidden), a.db.now())
	if err != nil {
		t.Fatalf("插入发布库 %s 失败: %v", name, err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

func readStarredSort(t *testing.T, a *App, id int) int {
	t.Helper()
	var sortVal int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "StarredSort" FROM "Links" WHERE "Id" = ?`), id).Scan(&sortVal); err != nil {
		t.Fatalf("读链接 %d 的 StarredSort 失败: %v", id, err)
	}
	return sortVal
}

func featuredIDs(t *testing.T, a *App, public bool) []int {
	t.Helper()
	items, _, _, _, err := a.db.queryLinksClamped(LinkQuery{StarredOnly: true, Page: 1, PageSize: 50}, public, adminMaxPageSize)
	if err != nil {
		t.Fatalf("精选查询失败: %v", err)
	}
	ids := make([]int, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	return ids
}

func postJSON(t *testing.T, handler func(http.ResponseWriter, *http.Request), path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	handler(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// Badge counts follow the list scopes: public counts only publicly
// visible starred links; admin counts the featured view scope (hidden
// and pending included, site-hidden-library and deleted excluded).
func TestFeaturedCountScopes(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	webHiddenLib := insertLibraryFlags(t, a, "web隐藏库", false, false)
	siteHiddenLib := insertLibraryFlags(t, a, "全站隐藏库", true, true)

	insertFeaturedLink(t, a, "cnt-visible", libID, true, "2026-01-01T10:00:00Z", false, 0)
	insertFeaturedLink(t, a, "cnt-hidden", libID, true, "2026-01-01T10:00:00Z", true, 0)
	insertFeaturedLink(t, a, "cnt-pending", libID, true, "2026-01-01T10:00:00Z", false, SubmissionPending)
	insertFeaturedLink(t, a, "cnt-webhidden-lib", &webHiddenLib, true, "2026-01-01T10:00:00Z", false, 0)
	insertFeaturedLink(t, a, "cnt-sitehidden-lib", &siteHiddenLib, true, "2026-01-01T10:00:00Z", false, 0)
	deleted := insertFeaturedLink(t, a, "cnt-deleted", libID, true, "2026-01-01T10:00:00Z", false, 0)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ? WHERE "Id" = ?`), a.db.BoolValue(true), deleted); err != nil {
		t.Fatal(err)
	}
	insertFeaturedLink(t, a, "cnt-unstarred", libID, false, "", false, 0)

	if n, err := a.db.countFeatured(true); err != nil || n != 1 {
		t.Fatalf("前台精选角标应为 1（仅公开可见），实际 %d err=%v", n, err)
	}
	// Admin scope: visible + hidden + pending + web-hidden-library = 4;
	// site-hidden-library and deleted excluded.
	if n, err := a.db.countFeatured(false); err != nil || n != 4 {
		t.Fatalf("管理端精选角标应为 4，实际 %d err=%v", n, err)
	}
}

// Batch star is idempotent: already-starred rows keep StarredAt and
// StarredSort; pending rows may be starred; site-hidden-library rows
// are skipped and reported; batch unstar clears sort.
func TestBatchStarIdempotent(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	siteHiddenLib := insertLibraryFlags(t, a, "全站隐藏库", true, true)
	already := insertFeaturedLink(t, a, "batch-already", libID, true, "2026-01-01T10:00:00Z", false, 0)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "StarredSort" = 7 WHERE "Id" = ?`), already); err != nil {
		t.Fatal(err)
	}
	fresh := insertFeaturedLink(t, a, "batch-fresh", libID, false, "", false, 0)
	pending := insertFeaturedLink(t, a, "batch-pending", libID, false, "", true, SubmissionPending)
	inHidden := insertFeaturedLink(t, a, "batch-sitehidden", &siteHiddenLib, false, "", false, 0)

	body := fmt.Sprintf(`{"ids":[%d,%d,%d,%d,999999],"starred":true}`, already, fresh, pending, inHidden)
	code, out := postJSON(t, a.handleBatchStarred, "/api/admin/links/batch/star", body)
	if code != http.StatusOK {
		t.Fatalf("批量加星应 200，实际 %d %v", code, out)
	}
	if out["affected"] != float64(2) || out["unchanged"] != float64(1) || out["skippedSiteHidden"] != float64(1) {
		t.Fatalf("批量加星计数应 affected=2 unchanged=1 skippedSiteHidden=1，实际 %v", out)
	}
	if _, at := readLinkStar(t, a, already); !strings.HasPrefix(at, "2026-01-01T10:00:00") {
		t.Fatalf("已精选行的 StarredAt 不应被批量加星刷新，实际 %q", at)
	}
	if got := readStarredSort(t, a, already); got != 7 {
		t.Fatalf("已精选行的 StarredSort 应保持 7，实际 %d", got)
	}
	// Manual order exists (sort 7), so fresh/pending append after it.
	if got := readStarredSort(t, a, fresh); got != 8 {
		t.Fatalf("新加星应追加到手动序末尾 8，实际 %d", got)
	}
	if got := readStarredSort(t, a, pending); got != 9 {
		t.Fatalf("待审核新加星应追加 9，实际 %d", got)
	}
	if starred, _ := readLinkStar(t, a, inHidden); starred {
		t.Fatalf("全站隐藏库链接不应被批量加星")
	}

	// Repeat: everything already starred, nothing changes.
	code, out = postJSON(t, a.handleBatchStarred, "/api/admin/links/batch/star", body)
	if code != http.StatusOK || out["affected"] != float64(0) || out["unchanged"] != float64(3) {
		t.Fatalf("重复批量加星应 affected=0 unchanged=3，实际 %d %v", code, out)
	}
	if got := readStarredSort(t, a, fresh); got != 8 {
		t.Fatalf("重复批量加星不应改 StarredSort，实际 %d", got)
	}

	// Missing starred field: 400, not a silent batch unstar.
	if code, _ := postJSON(t, a.handleBatchStarred, "/api/admin/links/batch/star", fmt.Sprintf(`{"ids":[%d]}`, fresh)); code != http.StatusBadRequest {
		t.Fatalf("缺 starred 应 400，实际 %d", code)
	}

	// Batch unstar clears star + sort; repeat is unchanged.
	unbody := fmt.Sprintf(`{"ids":[%d,%d],"starred":false}`, already, fresh)
	code, out = postJSON(t, a.handleBatchStarred, "/api/admin/links/batch/star", unbody)
	if code != http.StatusOK || out["affected"] != float64(2) {
		t.Fatalf("批量取消精选应 affected=2，实际 %d %v", code, out)
	}
	if starred, at := readLinkStar(t, a, fresh); starred || at != "" || readStarredSort(t, a, fresh) != 0 {
		t.Fatalf("取消精选应清 IsStarred/StarredAt/StarredSort，实际 %v %q sort=%d", starred, at, readStarredSort(t, a, fresh))
	}
	code, out = postJSON(t, a.handleBatchStarred, "/api/admin/links/batch/star", unbody)
	if code != http.StatusOK || out["affected"] != float64(0) || out["unchanged"] != float64(2) {
		t.Fatalf("重复批量取消应 affected=0 unchanged=2，实际 %d %v", code, out)
	}
}

// Manual order: a page-relative reorder merges into the global order,
// renumbers 1..N, and SSR/API/RSS agree; new stars append after the
// manual block; a stale id is a 409 with no partial write.
func TestFeaturedManualOrder(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	// StarredAt desc order before any manual sort: d, c, b, a.
	ia := insertFeaturedLink(t, a, "ord-a", libID, true, "2026-01-01T10:00:00Z", false, 0)
	ib := insertFeaturedLink(t, a, "ord-b", libID, true, "2026-01-02T10:00:00Z", false, 0)
	ic := insertFeaturedLink(t, a, "ord-c", libID, true, "2026-01-03T10:00:00Z", false, 0)
	id := insertFeaturedLink(t, a, "ord-d", libID, true, "2026-01-04T10:00:00Z", false, 0)
	if got := featuredIDs(t, a, true); fmt.Sprint(got) != fmt.Sprint([]int{id, ic, ib, ia}) {
		t.Fatalf("手动排序前应按 StarredAt 倒序，实际 %v", got)
	}

	// Reorder only the middle pair (as one admin page would submit):
	// relative order b before c; slots 2,3 keep their occupants' places
	// swapped, d and a do not move.
	code, out := postJSON(t, a.handleFeaturedOrder, "/api/admin/links/featured/order",
		fmt.Sprintf(`{"ids":[%d,%d]}`, ib, ic))
	if code != http.StatusOK || out["affected"] != float64(4) {
		t.Fatalf("精选排序应 200 affected=4，实际 %d %v", code, out)
	}
	want := []int{id, ib, ic, ia}
	if got := featuredIDs(t, a, true); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("合并后公开精选序应 %v，实际 %v", want, got)
	}
	if got := featuredIDs(t, a, false); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("合并后管理端精选序应 %v，实际 %v", want, got)
	}
	for i, linkID := range want {
		if got := readStarredSort(t, a, linkID); got != i+1 {
			t.Fatalf("StarredSort 应重编号 1..N，链接 %d 应 %d 实际 %d", linkID, i+1, got)
		}
	}

	// RSS featured feed follows the same order.
	req := httptest.NewRequest("GET", "/rss.xml?featured=1", nil)
	rec := httptest.NewRecorder()
	a.handleRSS(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("精选 RSS 应 200，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	pos := []int{strings.Index(body, "ord-d"), strings.Index(body, "ord-b"), strings.Index(body, "ord-c"), strings.Index(body, "ord-a")}
	for i := 1; i < len(pos); i++ {
		if pos[i-1] < 0 || pos[i] <= pos[i-1] {
			t.Fatalf("精选 RSS 顺序应 d>b>c>a，位置 %v", pos)
		}
	}

	// A new star appends after the manual block instead of jumping top.
	late := insertFeaturedLink(t, a, "ord-late", libID, false, "", false, 0)
	sreq := httptest.NewRequest("POST", "/api/admin/links/"+strconv.Itoa(late)+"/star", strings.NewReader(`{"starred":true}`))
	sreq.SetPathValue("id", strconv.Itoa(late))
	srec := httptest.NewRecorder()
	a.handleSetStarred(srec, sreq)
	if srec.Code != http.StatusOK {
		t.Fatalf("新加星应 200，实际 %d %s", srec.Code, srec.Body.String())
	}
	if got := readStarredSort(t, a, late); got != 5 {
		t.Fatalf("已有手动序时新加星应追加末尾 5，实际 %d", got)
	}
	if got := featuredIDs(t, a, true); got[len(got)-1] != late {
		t.Fatalf("新加星应在精选末尾，实际 %v", got)
	}

	// Stale id (not featured): 409 and the order is untouched.
	plain := insertFeaturedLink(t, a, "ord-plain", libID, false, "", false, 0)
	code, _ = postJSON(t, a.handleFeaturedOrder, "/api/admin/links/featured/order",
		fmt.Sprintf(`{"ids":[%d,%d]}`, ia, plain))
	if code != http.StatusConflict {
		t.Fatalf("含非精选 id 的排序应 409，实际 %d", code)
	}
	if got := readStarredSort(t, a, ia); got != 4 {
		t.Fatalf("409 后顺序不应变化，ord-a sort 应仍 4，实际 %d", got)
	}
	// Duplicate ids: 400.
	if code, _ := postJSON(t, a.handleFeaturedOrder, "/api/admin/links/featured/order",
		fmt.Sprintf(`{"ids":[%d,%d]}`, ia, ia)); code != http.StatusBadRequest {
		t.Fatalf("重复 id 应 400，实际 %d", code)
	}
}

// Public cards carry the ⭐ badge outside the featured tab, the tab
// shows the count, and the featured tab does not repeat the badge.
func TestFeaturedBadgeAndCountRender(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	insertFeaturedLink(t, a, "badge-starred", libID, true, "2026-01-01T10:00:00Z", false, 0)
	insertFeaturedLink(t, a, "badge-plain", libID, false, "", false, 0)

	get := func(rawurl string) string {
		req := httptest.NewRequest("GET", rawurl, nil)
		rec := httptest.NewRecorder()
		a.handleWebIndex(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 应 200，实际 %d", rawurl, rec.Code)
		}
		return rec.Body.String()
	}
	plain := get("/")
	if !strings.Contains(plain, "bd-star") || !strings.Contains(plain, "⭐ 精选</span>") {
		t.Fatalf("普通列表精选卡片应带 ⭐ 精选徽记")
	}
	if !strings.Contains(plain, `class="lib-num" title="精选链接 1 条">1</span>`) {
		t.Fatalf("前台精选 Tab 应带数量角标 1")
	}
	featured := get("/?featured=1")
	if strings.Contains(featured, "bd-star") {
		t.Fatalf("精选 Tab 内不应重复星标徽记")
	}
	// Search results keep the badge too.
	search := get("/?q=badge-starred")
	if !strings.Contains(search, "bd-star") {
		t.Fatalf("搜索结果精选卡片应带 ⭐ 精选徽记")
	}
}

// Admin sidebar badge + featured-view sort buttons render.
func TestFeaturedAdminBadgeAndSortButtons(t *testing.T) {
	libName := "默认发布库"
	starred := LinkDto{ID: 1, Title: "已精选", URL: "https://example.com", IsStarred: true, StarredSort: 1, LibraryName: &libName, LinkType: "网页", CheckStatusLabel: "未检测"}
	var out bytes.Buffer
	data := adminData{View: "featured", Links: []LinkDto{starred}, Total: 1, FeaturedCount: 3, Page: 1, PageSize: 20, MaxPage: 1, PrevPage: 1, NextPage: 1, PageNums: []int{1}, PageSizes: adminPageSizes}
	if err := adminTemplate.Execute(&out, data); err != nil {
		t.Fatalf("管理端精选页渲染失败：%v", err)
	}
	html := out.String()
	for _, want := range []string{`title="精选链接 3 条">3</span>`, "moveStarred( 1 ,-1,this)", "moveStarred( 1 ,1,this)"} {
		if !strings.Contains(html, want) {
			t.Fatalf("管理端精选页应含 %q", want)
		}
	}
}

// Review L2: an empty (or all-invalid) batch-star id list is a 400,
// not a 200 that writes a meaningless audit row.
func TestBatchStarEmptyIDs400(t *testing.T) {
	a := newTestApp(t)
	for _, body := range []string{`{"ids":[],"starred":true}`, `{"ids":[0,-3],"starred":false}`, `{"starred":true}`} {
		if code, out := postJSON(t, a.handleBatchStarred, "/api/admin/links/batch/star", body); code != http.StatusBadRequest {
			t.Fatalf("空 ids 批量加星应 400，body=%s 实际 %d %v", body, code, out)
		}
	}
}

// Review L1: a site-hidden library's starred row keeps its manual
// slot through a reorder of the visible rows and reappears in place
// when the library is unhidden; the append max also spans hidden
// rows, so a new star never collides with a hidden slot.
func TestFeaturedOrderKeepsSiteHiddenSlot(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	siteHiddenLib := insertLibraryFlags(t, a, "全站隐藏库", true, true)
	ia := insertFeaturedLink(t, a, "slot-a", libID, true, "2026-01-01T10:00:00Z", false, 0)
	ih := insertFeaturedLink(t, a, "slot-hidden", &siteHiddenLib, true, "2026-01-02T10:00:00Z", false, 0)
	ib := insertFeaturedLink(t, a, "slot-b", libID, true, "2026-01-03T10:00:00Z", false, 0)
	for id, sortVal := range map[int]int{ia: 1, ih: 2, ib: 3} {
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "StarredSort" = ? WHERE "Id" = ?`), sortVal, id); err != nil {
			t.Fatal(err)
		}
	}

	// Reorder the visible pair; the hidden row's slot (2) is untouched.
	code, out := postJSON(t, a.handleFeaturedOrder, "/api/admin/links/featured/order",
		fmt.Sprintf(`{"ids":[%d,%d]}`, ib, ia))
	if code != http.StatusOK {
		t.Fatalf("精选排序应 200，实际 %d %v", code, out)
	}
	if got := readStarredSort(t, a, ih); got != 2 {
		t.Fatalf("全站隐藏行应保留槽位 2，实际 %d", got)
	}
	if got := readStarredSort(t, a, ib); got != 1 {
		t.Fatalf("slot-b 应排到 1，实际 %d", got)
	}
	if got := readStarredSort(t, a, ia); got != 3 {
		t.Fatalf("slot-a 应排到 3，实际 %d", got)
	}

	// Unhide: the row reappears in its original place.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "PublishLibraries" SET "IsSiteHidden" = ? WHERE "Id" = ?`), a.db.BoolValue(false), siteHiddenLib); err != nil {
		t.Fatal(err)
	}
	if got := featuredIDs(t, a, false); fmt.Sprint(got) != fmt.Sprint([]int{ib, ih, ia}) {
		t.Fatalf("取消全站隐藏后精选序应 [b hidden a]，实际 %v", got)
	}

	// Hide again with a large hidden slot: a new star appends after
	// the hidden max, not after the visible max.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "PublishLibraries" SET "IsSiteHidden" = ? WHERE "Id" = ?`), a.db.BoolValue(true), siteHiddenLib); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "StarredSort" = 9 WHERE "Id" = ?`), ih); err != nil {
		t.Fatal(err)
	}
	late := insertFeaturedLink(t, a, "slot-late", libID, false, "", false, 0)
	code, out = postJSON(t, a.handleBatchStarred, "/api/admin/links/batch/star",
		fmt.Sprintf(`{"ids":[%d],"starred":true}`, late))
	if code != http.StatusOK || out["affected"] != float64(1) {
		t.Fatalf("新加星应 affected=1，实际 %d %v", code, out)
	}
	if got := readStarredSort(t, a, late); got != 10 {
		t.Fatalf("新加星应追加到含隐藏行的 max 之后（10），实际 %d", got)
	}
}

// Review M4: a no-op reorder writes nothing and leaves no audit row;
// a real adjacent swap reports only the changed rows.
func TestFeaturedOrderNoopAndChangedCount(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	ia := insertFeaturedLink(t, a, "noop-a", libID, true, "2026-01-01T10:00:00Z", false, 0)
	ib := insertFeaturedLink(t, a, "noop-b", libID, true, "2026-01-02T10:00:00Z", false, 0)
	ic := insertFeaturedLink(t, a, "noop-c", libID, true, "2026-01-03T10:00:00Z", false, 0)
	for id, sortVal := range map[int]int{ia: 1, ib: 2, ic: 3} {
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "StarredSort" = ? WHERE "Id" = ?`), sortVal, id); err != nil {
			t.Fatal(err)
		}
	}
	auditCount := func() int {
		var n int
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "AuditLog" WHERE "Action" = ?`), auditLinkFeaturedOrd).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	code, out := postJSON(t, a.handleFeaturedOrder, "/api/admin/links/featured/order",
		fmt.Sprintf(`{"ids":[%d,%d,%d]}`, ia, ib, ic))
	if code != http.StatusOK || out["changed"] != float64(0) {
		t.Fatalf("无变化排序应 changed=0，实际 %d %v", code, out)
	}
	if n := auditCount(); n != 0 {
		t.Fatalf("无变化排序不应记审计，实际 %d 条", n)
	}

	// Adjacent swap in a renumbered channel changes exactly two rows.
	code, out = postJSON(t, a.handleFeaturedOrder, "/api/admin/links/featured/order",
		fmt.Sprintf(`{"ids":[%d,%d]}`, ib, ia))
	if code != http.StatusOK || out["changed"] != float64(2) {
		t.Fatalf("相邻交换应 changed=2，实际 %d %v", code, out)
	}
	if n := auditCount(); n != 1 {
		t.Fatalf("真实排序应记 1 条审计，实际 %d 条", n)
	}
	if got := featuredIDs(t, a, false); fmt.Sprint(got) != fmt.Sprint([]int{ib, ia, ic}) {
		t.Fatalf("交换后精选序应 [b a c]，实际 %v", got)
	}
}

// Review M3: while a search filter is active the featured view hides
// the up/down buttons and explains why.
func TestFeaturedSearchDisablesSortButtons(t *testing.T) {
	libName := "默认发布库"
	starred := LinkDto{ID: 1, Title: "已精选", URL: "https://example.com", IsStarred: true, StarredSort: 1, LibraryName: &libName, LinkType: "网页", CheckStatusLabel: "未检测"}
	var out bytes.Buffer
	data := adminData{View: "featured", Q: "精选", Links: []LinkDto{starred}, Total: 1, FeaturedCount: 3, Page: 1, PageSize: 20, MaxPage: 1, PrevPage: 1, NextPage: 1, PageNums: []int{1}, PageSizes: adminPageSizes}
	if err := adminTemplate.Execute(&out, data); err != nil {
		t.Fatalf("管理端精选搜索页渲染失败：%v", err)
	}
	html := out.String()
	if strings.Contains(html, "moveStarred(") {
		t.Fatalf("搜索过滤中不应渲染精选排序按钮")
	}
	if !strings.Contains(html, "搜索过滤中，精选排序已禁用；清除搜索后可调整顺序。") {
		t.Fatalf("搜索过滤中应提示排序已禁用")
	}
}
