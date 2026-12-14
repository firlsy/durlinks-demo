package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// D fix round, lane C: featured/hot parameter retention + mutual exclusion,
// click-beacon quota charged by UPDATE outcome, ordinary export and dedupe
// excluding pending submissions.

func insertDFixCLink(t *testing.T, a *App, title, url string, libID *int, starred bool, clicks int, hidden bool, subState int) int {
	t.Helper()
	var starAt any
	if starred {
		starAt = isoTime(time.Now())
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links"
		("SortOrder","LinkType","GroupName","Title","Url","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","PendingTags","CheckStatus","LibraryId","ClickCount","IsStarred","StarredAt")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`),
		1, "普通网址", "未分类", title, url, a.db.now(), int(ImportManual),
		a.db.BoolValue(hidden), a.db.BoolValue(false), subState, "", "", libID, clicks,
		a.db.BoolValue(starred), starAt)
	if err != nil {
		t.Fatalf("插入链接 %s 失败: %v", title, err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

func dFixCLib(t *testing.T, a *App) *int {
	t.Helper()
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	return libID
}

// Searching/filtering inside the hot tab must keep hot=1 (the search form
// carries it as a hidden field, like featured already did), and a search
// submitted from the hot tab stays within clicked links.
func TestDFixCHotSearchFormKeepsHot(t *testing.T) {
	a := newTestApp(t)
	libID := dFixCLib(t, a)
	insertDFixCLink(t, a, "dfixc-hot-match", "https://example.com/hot-match", libID, false, 3, false, 0)
	insertDFixCLink(t, a, "dfixc-cold-match", "https://example.com/cold-match", libID, false, 0, false, 0)

	get := func(rawurl string) string {
		rec := httptest.NewRecorder()
		a.handleWebIndex(rec, httptest.NewRequest("GET", rawurl, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 应 200，实际 %d", rawurl, rec.Code)
		}
		return rec.Body.String()
	}

	hot := get("/?hot=1")
	if !strings.Contains(hot, `<input type="hidden" name="hot" value="1">`) {
		t.Errorf("热门页搜索表单应带 hidden hot=1，搜索/筛选后才不丢热门 Tab")
	}
	if strings.Contains(hot, `<input type="hidden" name="featured" value="1">`) {
		t.Errorf("热门页不应带 hidden featured")
	}
	featured := get("/?featured=1")
	if !strings.Contains(featured, `<input type="hidden" name="featured" value="1">`) {
		t.Errorf("精选页搜索表单应带 hidden featured=1")
	}
	if strings.Contains(featured, `<input type="hidden" name="hot" value="1">`) {
		t.Errorf("精选页不应带 hidden hot")
	}
	// The form submission from the hot tab: ?hot=1&q=... stays hot-only.
	searched := get("/?hot=1&q=dfixc")
	if !strings.Contains(searched, "dfixc-hot-match") || strings.Contains(searched, "dfixc-cold-match") {
		t.Errorf("热门 Tab 内搜索应只含被点击过的匹配链接")
	}
}

// featured=1&hot=1 is mutually exclusive with featured winning — in the
// shared parser, so the admin list agrees with SSR / public API / RSS.
func TestDFixCFeaturedHotMutualExclusion(t *testing.T) {
	q, err := parseLinkQuery(httptest.NewRequest("GET", "/api/admin/links?featured=1&hot=1", nil))
	if err != nil {
		t.Fatal(err)
	}
	if !q.StarredOnly || q.HotOnly {
		t.Fatalf("featured+hot 应只保留精选，实际 StarredOnly=%v HotOnly=%v", q.StarredOnly, q.HotOnly)
	}
	q, err = parseLinkQuery(httptest.NewRequest("GET", "/api/admin/links?hot=1", nil))
	if err != nil {
		t.Fatal(err)
	}
	if q.StarredOnly || !q.HotOnly {
		t.Fatalf("单独 hot=1 应保留热门，实际 StarredOnly=%v HotOnly=%v", q.StarredOnly, q.HotOnly)
	}

	a := newTestApp(t)
	libID := dFixCLib(t, a)
	starredCold := insertDFixCLink(t, a, "dfixc-starred-cold", "https://example.com/sc", libID, true, 0, false, 0)
	starredHot := insertDFixCLink(t, a, "dfixc-starred-hot", "https://example.com/sh", libID, true, 9, false, 0)
	unstarredHot := insertDFixCLink(t, a, "dfixc-unstarred-hot", "https://example.com/uh", libID, false, 9, false, 0)

	listIDs := func(handler func(http.ResponseWriter, *http.Request), rawurl string) map[int]bool {
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest("GET", rawurl, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 应 200，实际 %d %s", rawurl, rec.Code, rec.Body.String())
		}
		var out PagedResult
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		ids := map[int]bool{}
		for _, it := range out.Items {
			ids[it.ID] = true
		}
		return ids
	}

	for name, handler := range map[string]func(http.ResponseWriter, *http.Request){
		"admin":  a.handleAdminLinks,
		"public": a.handlePublicLinks,
	} {
		ids := listIDs(handler, "/x?featured=1&hot=1&pageSize=50")
		if !ids[starredCold] || !ids[starredHot] || ids[unstarredHot] {
			t.Errorf("%s featured=1&hot=1 应为精选口径（含未点击精选、不含未精选热门），实际 %v", name, ids)
		}
		ids = listIDs(handler, "/x?hot=1&pageSize=50")
		if ids[starredCold] || !ids[starredHot] || !ids[unstarredHot] {
			t.Errorf("%s hot=1 应为热门口径，实际 %v", name, ids)
		}
	}
}

func swapClickLimiter(t *testing.T, l *clickLimiter) {
	t.Helper()
	old := clickWrites
	clickWrites = l
	t.Cleanup(func() { clickWrites = old })
}

func postClickFrom(t *testing.T, a *App, ip string, id int) int {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/links/"+itoa(id)+"/click", nil)
	req.SetPathValue("id", itoa(id))
	req.RemoteAddr = ip + ":12345"
	rec := httptest.NewRecorder()
	a.handleLinkClick(rec, req)
	return rec.Code
}

// Invalid/hidden ids charge the invalid bucket, not the counted-click
// quota: an id-guessing burst cannot starve real clicks, and the counted
// cap still applies to real clicks.
func TestDFixCClickQuotaChargedByOutcome(t *testing.T) {
	a := newTestApp(t)
	libID := dFixCLib(t, a)
	id := insertDFixCLink(t, a, "dfixc-click", "https://example.com/click", libID, false, 0, false, 0)
	hidden := insertDFixCLink(t, a, "dfixc-click-hidden", "https://example.com/click-hidden", libID, false, 0, true, 0)
	swapClickLimiter(t, newClickLimiter(2, 10, 100, 10))

	for i := 0; i < 5; i++ {
		if code := postClickFrom(t, a, "203.0.113.1", 999999); code != http.StatusNoContent {
			t.Fatalf("无效 id 信标应 204，实际 %d", code)
		}
	}
	if code := postClickFrom(t, a, "203.0.113.1", hidden); code != http.StatusNoContent {
		t.Fatalf("隐藏 id 信标应 204，实际 %d", code)
	}
	// Six invalid beacons must not have consumed the valid quota of 2.
	postClickFrom(t, a, "203.0.113.1", id)
	postClickFrom(t, a, "203.0.113.1", id)
	if count, _ := readClicks(t, a, id); count != 2 {
		t.Fatalf("无效信标不应消耗有效配额：两次真实点击后 count=%d, want 2", count)
	}
	// Third real click exceeds the counted cap: answered 204, uncounted.
	if code := postClickFrom(t, a, "203.0.113.1", id); code != http.StatusNoContent {
		t.Fatalf("超配额信标应 204，实际 %d", code)
	}
	if count, _ := readClicks(t, a, id); count != 2 {
		t.Errorf("超有效配额的点击不应计数，实际 %d", count)
	}
	if count, _ := readClicks(t, a, hidden); count != 0 {
		t.Errorf("隐藏链接不应计数，实际 %d", count)
	}
}

// The invalid bucket is the flood bound: once it is exhausted the gate
// stops beacons from that IP reaching the database at all (a would-be
// valid click in the same window is answered 204 uncounted — counting
// loss only), and the global invalid cap bounds distributed floods.
func TestDFixCClickInvalidFloodBounded(t *testing.T) {
	a := newTestApp(t)
	libID := dFixCLib(t, a)
	id := insertDFixCLink(t, a, "dfixc-flood", "https://example.com/flood", libID, false, 0, false, 0)

	swapClickLimiter(t, newClickLimiter(10, 2, 100, 10))
	postClickFrom(t, a, "203.0.113.2", 999991)
	postClickFrom(t, a, "203.0.113.2", 999992)
	if code := postClickFrom(t, a, "203.0.113.2", id); code != http.StatusNoContent {
		t.Fatalf("无效配额耗尽后信标应 204，实际 %d", code)
	}
	if count, _ := readClicks(t, a, id); count != 0 {
		t.Errorf("无效配额耗尽后不应再打 DB 计数，实际 %d", count)
	}
	// Another IP is unaffected by the first IP's invalid bucket.
	postClickFrom(t, a, "203.0.113.3", id)
	if count, _ := readClicks(t, a, id); count != 1 {
		t.Errorf("其他 IP 的真实点击应计数，实际 %d", count)
	}

	// Global invalid cap: two IPs exhaust it, a third IP is gated too.
	swapClickLimiter(t, newClickLimiter(10, 10, 2, 10))
	postClickFrom(t, a, "203.0.113.4", 999993)
	postClickFrom(t, a, "203.0.113.5", 999994)
	postClickFrom(t, a, "203.0.113.6", id)
	if count, _ := readClicks(t, a, id); count != 1 {
		t.Errorf("全局无效配额耗尽后不应再计数，实际 %d", count)
	}
}

// In-flight cap: a simultaneous burst cannot overshoot the buckets by
// more than maxInFlight writes before outcomes are charged.
func TestDFixCClickLimiterInFlightCap(t *testing.T) {
	l := newClickLimiter(10, 10, 10, 1)
	if !l.begin("198.51.100.1") {
		t.Fatal("第一个 begin 应放行")
	}
	if l.begin("198.51.100.2") {
		t.Fatal("在飞已满时 begin 应拒绝")
	}
	l.finish("198.51.100.1", true)
	if !l.begin("198.51.100.2") {
		t.Fatal("finish 释放后 begin 应放行")
	}
	l.finish("198.51.100.2", false)
}

// Ordinary export excludes pending submissions; collectAllLinks (shared
// with the data-package export) keeps its historical semantics.
func TestDFixCExportExcludesPending(t *testing.T) {
	a := newTestApp(t)
	libID := dFixCLib(t, a)
	normal := insertDFixCLink(t, a, "dfixc-export-normal", "https://example.com/en", libID, false, 0, false, 0)
	pending := insertDFixCLink(t, a, "dfixc-export-pending", "https://example.com/ep", libID, false, 0, true, SubmissionPending)
	approved := insertDFixCLink(t, a, "dfixc-export-approved", "https://example.com/ea", libID, false, 0, false, SubmissionApproved)

	idsOf := func(items []LinkDto) map[int]bool {
		ids := map[int]bool{}
		for _, it := range items {
			ids[it.ID] = true
		}
		return ids
	}
	exportable, err := a.collectExportableLinks(100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ids := idsOf(exportable); !ids[normal] || !ids[approved] || ids[pending] {
		t.Errorf("普通导出应含正常/已通过、不含待审核，实际 %v", ids)
	}
	all, err := a.collectAllLinks(100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ids := idsOf(all); !ids[pending] {
		t.Errorf("collectAllLinks（数据包共用）应保持原语义含待审核，实际 %v", ids)
	}
	// Limit counts kept rows: pending rows must not eat the limit.
	limited, err := a.collectExportableLinks(2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 2 {
		t.Errorf("collectExportableLinks(2) 应返回 2 条可导出行，实际 %d", len(limited))
	}

	// The enriched-export handler serves a sheet without the pending row.
	rec := httptest.NewRecorder()
	a.handleExportEnriched(rec, httptest.NewRequest("GET", "/api/admin/ai/enrich/export", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("导出应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var sheetText strings.Builder
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		sheetText.Write(b)
	}
	if !strings.Contains(sheetText.String(), "dfixc-export-normal") {
		t.Errorf("导出表应含正常链接")
	}
	if strings.Contains(sheetText.String(), "dfixc-export-pending") {
		t.Errorf("导出表不应含待审核投稿")
	}
}

// Dedupe never deletes (or scans) pending submissions, and reports how
// many were skipped; normal duplicates are still cleaned.
func TestDFixCDedupeSkipsPending(t *testing.T) {
	a := newTestApp(t)
	libID := dFixCLib(t, a)
	keep := insertDFixCLink(t, a, "dfixc-dup-keep", "https://example.com/dup", libID, false, 0, false, 0)
	dup := insertDFixCLink(t, a, "dfixc-dup-extra", "https://example.com/dup", libID, false, 0, false, 0)
	pendingSame := insertDFixCLink(t, a, "dfixc-dup-pending", "https://example.com/dup", libID, false, 0, true, SubmissionPending)
	pendingA := insertDFixCLink(t, a, "dfixc-pending-a", "https://example.com/pending-dup", libID, false, 0, true, SubmissionPending)
	pendingB := insertDFixCLink(t, a, "dfixc-pending-b", "https://example.com/pending-dup", libID, false, 0, true, SubmissionPending)

	run := func(dryRun bool) DedupeResult {
		body := `{"scope":"all","dryRun":false}`
		if dryRun {
			body = `{"scope":"all","dryRun":true}`
		}
		rec := httptest.NewRecorder()
		a.handleDedupe(rec, httptest.NewRequest("POST", "/api/admin/links/dedupe", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("去重应 200，实际 %d %s", rec.Code, rec.Body.String())
		}
		var out DedupeResult
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	deleted := func(id int) bool {
		var v any
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "IsDeleted" FROM "Links" WHERE "Id" = ?`), id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return scanBool(v)
	}

	preview := run(true)
	if preview.Duplicates != 1 || preview.Groups != 1 {
		t.Errorf("预览应只发现正常链接 1 组 1 条可清理，实际 groups=%d duplicates=%d", preview.Groups, preview.Duplicates)
	}
	if !strings.Contains(preview.Message, "3 条待审核投稿未参与去重") {
		t.Errorf("预览消息应报告跳过的待审核数，实际 %q", preview.Message)
	}
	for _, s := range preview.Samples {
		for _, title := range s.Titles {
			if strings.Contains(title, "pending") {
				t.Errorf("预览样本不应泄露待审核标题 %q", title)
			}
		}
	}

	result := run(false)
	if result.Removed != 1 {
		t.Errorf("应只删除 1 条正常重复，实际 removed=%d message=%q", result.Removed, result.Message)
	}
	if deleted(keep) || !deleted(dup) {
		t.Errorf("正常重复应保留先行者、删除后行者 keep.deleted=%v dup.deleted=%v", deleted(keep), deleted(dup))
	}
	for _, id := range []int{pendingSame, pendingA, pendingB} {
		if deleted(id) {
			t.Errorf("待审核投稿 #%d 不应被去重删除", id)
		}
	}
	if !strings.Contains(result.Message, "3 条待审核投稿未参与去重") {
		t.Errorf("完成消息应报告跳过的待审核数，实际 %q", result.Message)
	}
}
