package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Four-checks fix round, group 8 (maintenance / tab-switch bypasses)
// and group 11 (dry-run replaceable wording). See
// FOUR-CHECKS-2026-12-19.md items 8 and 11.

// Maintenance mode closes every public catalogue surface, not just
// /api/links and the SSR pages: /api/filters and /api/libraries refuse
// with the same 503, the click beacon silently 204s without counting,
// and the admin console stays reachable.
func TestFourChecksMaintenanceFiltersLibrariesBeacon(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := insertClickLink(t, a, "fc8-maint", libID, 3, false, 0, false)

	fc := defaultFrontControls()
	fc.MaintenanceEnabled = true
	fc.MaintenanceText = "升级中"
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		fn   func(http.ResponseWriter, *http.Request)
		url  string
	}{
		{"filters", a.handleFilters, "/api/filters"},
		{"filters-client", a.handleFilters, "/api/filters?channel=client"},
		{"libraries", a.handlePublicLibraries, "/api/libraries"},
		{"libraries-client", a.handlePublicLibraries, "/api/libraries?channel=client"},
	} {
		rec := httptest.NewRecorder()
		tc.fn(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "维护") {
			t.Errorf("维护时 %s 应 503 明示，实际 %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}
	// Admin library list is not locked by maintenance.
	rec := httptest.NewRecorder()
	a.handleAdminLibraries(rec, httptest.NewRequest(http.MethodGet, "/api/admin/libraries", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("维护时管理端发布库应可用，实际 %d", rec.Code)
	}

	// Beacon: silent 204, no count, no LastClickedAt stamp.
	req := httptest.NewRequest(http.MethodPost, "/api/links/"+itoa(id)+"/click", nil)
	req.SetPathValue("id", itoa(id))
	rec = httptest.NewRecorder()
	a.handleLinkClick(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("维护时信标应静默 204，实际 %d", rec.Code)
	}
	if count, stamped := readClicks(t, a, id); count != 3 || stamped {
		t.Errorf("维护时信标不应计数，实际 count=%d stamped=%v", count, stamped)
	}

	// Maintenance off: the same surfaces work again and the beacon counts.
	fc.MaintenanceEnabled = false
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		fn   func(http.ResponseWriter, *http.Request)
		url  string
	}{
		{"filters", a.handleFilters, "/api/filters"},
		{"libraries", a.handlePublicLibraries, "/api/libraries"},
	} {
		rec := httptest.NewRecorder()
		tc.fn(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("维护关闭后 %s 应 200，实际 %d", tc.name, rec.Code)
		}
	}
	req = httptest.NewRequest(http.MethodPost, "/api/links/"+itoa(id)+"/click", nil)
	req.SetPathValue("id", itoa(id))
	rec = httptest.NewRecorder()
	a.handleLinkClick(rec, req)
	if count, stamped := readClicks(t, a, id); rec.Code != http.StatusNoContent || count != 4 || !stamped {
		t.Errorf("维护关闭后信标应计数，实际 code=%d count=%d stamped=%v", rec.Code, count, stamped)
	}
}

// With the featured/hot tabs off, no public parameter may recreate
// them: ?sort=hot|featured on /api/links falls back to the configured
// default sort, ?featured=1/?hot= return the ordinary list, and the
// RSS variants serve the ordinary latest feed (200 — distinct from
// the RSS master switch's 404 and maintenance's 503).
func TestFourChecksTabDisabledSortAndRSS(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	star := insertClickLink(t, a, "fc8-star", libID, 0, false, 0, false)
	hot := insertClickLink(t, a, "fc8-hot", libID, 9, false, 0, false)
	insertClickLink(t, a, "fc8-new", libID, 0, false, 0, false)
	now := time.Now()
	for id, at := range map[int]time.Time{star: now.Add(-72 * time.Hour), hot: now.Add(-24 * time.Hour)} {
		if _, err := a.db.sql.Exec(a.db.Rebind(
			`UPDATE "Links" SET "CreatedAt" = ? WHERE "Id" = ?`), isoTime(at), id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "Links" SET "IsStarred" = `+a.db.True()+`, "StarredAt" = ? WHERE "Id" = ?`),
		a.db.now(), star); err != nil {
		t.Fatal(err)
	}

	titles := func(url string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		a.handlePublicLinks(rec, httptest.NewRequest(http.MethodGet, url, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s -> %d %s", url, rec.Code, rec.Body.String())
		}
		var out struct {
			Items []struct {
				Title string `json:"title"`
			} `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		names := make([]string, len(out.Items))
		for i, it := range out.Items {
			names[i] = it.Title
		}
		return strings.Join(names, ",")
	}
	const (
		latestOrder   = "fc8-new,fc8-hot,fc8-star"
		hotOrder      = "fc8-hot,fc8-new,fc8-star"
		featuredOrder = "fc8-star,fc8-hot,fc8-new"
	)

	// Tabs on (defaults): explicit sorts work as before.
	if got := titles("/api/links?sort=hot"); got != hotOrder {
		t.Errorf("Tab 开时 ?sort=hot 应 %s，实际 %s", hotOrder, got)
	}
	if got := titles("/api/links?sort=featured"); got != featuredOrder {
		t.Errorf("Tab 开时 ?sort=featured 应 %s，实际 %s", featuredOrder, got)
	}

	// Both tabs off: sort/tab parameters are ignored, ordinary
	// latest list (zero-click rows included) every time.
	fc := defaultFrontControls()
	fc.FeaturedTabEnabled = false
	fc.HotTabEnabled = false
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{
		"/api/links?sort=hot", "/api/links?sort=featured",
		"/api/links?featured=1", "/api/links?hot=1", "/api/links?hot=week",
	} {
		if got := titles(url); got != latestOrder {
			t.Errorf("Tab 关时 %s 应回落普通列表 %s，实际 %s", url, latestOrder, got)
		}
	}
	for _, path := range []string{"/rss.xml?featured=1", "/rss.xml?hot=1", "/rss.xml?hot=week"} {
		_, body := getRSS(t, a, path)
		if !strings.Contains(body, "最新收录") || strings.Contains(body, "?featured=1") ||
			strings.Contains(body, "?hot=") {
			t.Errorf("Tab 关时 %s 应出普通最新源:\n%s", path, body)
		}
		if !(strings.Index(body, "fc8-new") < strings.Index(body, "fc8-hot") &&
			strings.Index(body, "fc8-hot") < strings.Index(body, "fc8-star")) {
			t.Errorf("Tab 关时 %s 应按最新排序:\n%s", path, body)
		}
	}

	// Ignored explicit sort falls back to the configured default
	// sort (the admin's own setting), not to the parameter.
	fc.DefaultSort = frontSortFeatured
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	if got := titles("/api/links?sort=hot"); got != featuredOrder {
		t.Errorf("?sort=hot 被忽略后应回落默认排序 %s，实际 %s", featuredOrder, got)
	}
	fc.DefaultSort = frontSortLatest

	// Featured off but hot on: a stray ?featured=1 must not block
	// the enabled hot tab, on the API or RSS (SSR semantics).
	fc.HotTabEnabled = true
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	if got := titles("/api/links?featured=1&hot=1"); got != "fc8-hot" {
		t.Errorf("精选关热门开时 featured+hot 应热门列表，实际 %s", got)
	}
	_, body := getRSS(t, a, "/rss.xml?featured=1&hot=1")
	if !strings.Contains(body, "fc8-hot") || strings.Contains(body, "fc8-new") ||
		strings.Contains(body, "fc8-star") {
		t.Errorf("精选关热门开时 RSS featured+hot 应热门源:\n%s", body)
	}

	// RSS master switch off is a different refusal: 404, even with
	// a tab parameter present.
	fc.RssEnabled = false
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	a.handleRSS(rec, httptest.NewRequest(http.MethodGet, "/rss.xml?featured=1", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("RSS 总开关关应 404，实际 %d", rec.Code)
	}
}

// Group 11: replaceable is a subset of skipped (suspected a subset of
// imported); the main three counts sum to the total, and both report
// surfaces (server message, admin.js HTML + text forms) present the
// subsets as subordinate 其中 items.
func TestFourChecksDryRunReplaceableSubset(t *testing.T) {
	a := newTestApp(t)
	libID := shSeedLib(t, a)
	seed := a.importParsedLinksReport([]*parsedLink{
		{Title: "已有", URL: "https://example.com/fc11-exist", LinkType: "普通网址", GroupName: "开发"},
		{Title: "灰链", URL: "https://example.com/fc11-grey", LinkType: "普通网址", GroupName: "开发"},
	}, libID, ImportManual, nil, nil)
	if seed.Imported != 2 {
		t.Fatalf("seed = %+v", seed)
	}
	if _, err := a.db.sql.Exec(`UPDATE "Links" SET "AutoHiddenAt" = '2026-12-01T00:00:00.000Z', "IsHidden" = 1 WHERE "Url" = 'https://example.com/fc11-grey'`); err != nil {
		t.Fatal(err)
	}

	plan := a.planParsedLinksReport([]*parsedLink{
		{Title: "新一", URL: "https://example.com/fc11-new", LinkType: "普通网址", GroupName: "开发"},
		{Title: "重复已有", URL: "https://example.com/fc11-exist", LinkType: "普通网址", GroupName: "开发"},
		{Title: "灰链替换", URL: "https://example.com/fc11-grey", LinkType: "普通网址", GroupName: "开发"},
		{Title: "变体", URL: "http://www.example.com/fc11-new?utm_source=x", LinkType: "普通网址", GroupName: "开发"},
		{Title: "坏链接", URL: "javascript:alert(1)", LinkType: "普通网址", GroupName: "开发"},
	}, libID, ImportManual)
	if plan.Total != 5 || plan.Imported != 2 || plan.Skipped != 2 || plan.Failed != 1 ||
		plan.ReplaceableCount != 1 || plan.SuspectedDuplicateCount != 1 {
		t.Fatalf("plan = %+v", plan)
	}
	if plan.ReplaceableCount > plan.Skipped || len(plan.Replaceable) > plan.Skipped {
		t.Errorf("replaceable 应为 skipped 子集: %+v", plan)
	}
	if plan.SuspectedDuplicateCount > plan.Imported {
		t.Errorf("suspected 应为 imported 子集: %+v", plan)
	}
	if plan.Imported+plan.Skipped+plan.Failed != plan.Total {
		t.Errorf("主三项应等于总数: %+v", plan)
	}

	// Server message (Excel dry-run): subordinate wording, no
	// parallel 将更新/替换 count.
	blob, err := a.buildLinksXLSX([]LinkDto{
		{SortOrder: 1, LinkType: "普通网址", GroupName: "开发", Title: "Excel新", URL: "https://example.com/fc11-excel-new"},
		{SortOrder: 2, LinkType: "普通网址", GroupName: "开发", Title: "灰链替换", URL: "https://example.com/fc11-grey"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	a.handleImportExcel(rec, uploadBytesReq(t, "/api/admin/import/excel?dryRun=1&libraryId="+itoa(libID), "x.xlsx", blob))
	out := decodeDry(t, rec)
	msg, _ := out["message"].(string)
	if !strings.Contains(msg, "其中可替换自动隐藏 1 条（导入后另行确认）") ||
		strings.Contains(msg, "将更新/替换") {
		t.Errorf("预演文案应为从属子项: %q", msg)
	}
	if out["imported"] != float64(1) || out["skipped"] != float64(1) ||
		out["replaceableCount"] != float64(1) || out["total"] != float64(2) {
		t.Errorf("Excel 预演计数 = %v", out)
	}

	// admin.js: both report forms carry the subordinate wording and
	// neither keeps the parallel 将更新/替换 cell/phrase.
	js, err := adminAssets.ReadFile("webadmin/static/admin.js")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(js), "其中可替换自动隐藏"); n < 2 {
		t.Errorf("admin.js 两入口都应有从属文案，实际 %d 处", n)
	}
	if strings.Contains(string(js), "将更新/替换") {
		t.Error("admin.js 不应再并列展示将更新/替换")
	}
}
