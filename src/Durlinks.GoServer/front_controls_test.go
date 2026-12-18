package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 前台管控 1–8: defaults, super-admin save/validation, and each
// switch's public effect.

func getFront(t *testing.T, a *App, url string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	a.handleWebIndex(rec, httptest.NewRequest("GET", url, nil))
	return rec.Code, rec.Body.String()
}

func TestFrontControlsDefaultsAndSave(t *testing.T) {
	a := setupAuditApp(t)
	if fc := a.loadFrontControls(); fc != defaultFrontControls() {
		t.Fatalf("默认前台管控=%+v", fc)
	}
	put := superAdminOnly(a.handleSaveSiteInfo)
	rec := httptest.NewRecorder()
	put(rec, auditClaimsReq("PUT", "/api/admin/site-info",
		`{"name":"站","frontControls":{"submitEnabled":false,"pageSize":30,"defaultSort":"hot","shareExpireDays":7}}`,
		"boss", "SuperAdmin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("保存前台管控=%d %s", rec.Code, rec.Body.String())
	}
	fc := a.loadFrontControls()
	if fc.SubmitEnabled || fc.PageSize != 30 || fc.DefaultSort != frontSortHot || fc.ShareExpireDays != 7 {
		t.Fatalf("保存后=%+v", fc)
	}
	if !fc.RssEnabled || !fc.FeaturedTabEnabled {
		t.Fatalf("省略字段应保持原值: %+v", fc)
	}
	if !strings.Contains(rec.Body.String(), `"frontControls"`) {
		t.Errorf("响应应带 frontControls: %s", rec.Body.String())
	}
	// Invalid values rejected, previous kept.
	for _, body := range []string{
		`{"frontControls":{"pageSize":9}}`,
		`{"frontControls":{"pageSize":101}}`,
		`{"frontControls":{"defaultSort":"bogus"}}`,
		`{"frontControls":{"shareExpireDays":0}}`,
		`{"frontControls":{"shareExpireDays":3651}}`,
		`{"frontControls":{"announcement":"` + strings.Repeat("长", 301) + `"}}`,
	} {
		rec = httptest.NewRecorder()
		put(rec, auditClaimsReq("PUT", "/api/admin/site-info", body, "boss", "SuperAdmin"))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("非法前台管控 %s 状态码=%d 期望 400", body, rec.Code)
		}
	}
	if fc := a.loadFrontControls(); fc.PageSize != 30 {
		t.Fatalf("非法保存不应改值: %+v", fc)
	}
	// Ordinary admin cannot write.
	rec = httptest.NewRecorder()
	put(rec, auditClaimsReq("PUT", "/api/admin/site-info",
		`{"frontControls":{"submitEnabled":true}}`, "alice", "Admin"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("普通管理员改前台管控=%d 期望 403", rec.Code)
	}
}

func TestFrontControlsPublicEffects(t *testing.T) {
	a := newTestApp(t)
	libID, _ := a.db.resolveLibraryID(nil)
	old := insertClickLink(t, a, "fc-old", libID, 5, false, 0, false)
	newer := insertClickLink(t, a, "fc-new", libID, 0, false, 0, false)
	// Make fc-old genuinely older and fc-new starred.
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "Links" SET "CreatedAt" = ? WHERE "Id" = ?`),
		isoTime(time.Now().Add(-48*time.Hour)), old); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "Links" SET "IsStarred" = `+a.db.True()+`, "StarredAt" = ? WHERE "Id" = ?`),
		a.db.now(), newer); err != nil {
		t.Fatal(err)
	}

	// Default sort latest: newer first. Explicit ?sort=hot: clicks first.
	_, page := getFront(t, a, "/")
	if strings.Index(page, "fc-new") > strings.Index(page, "fc-old") {
		t.Errorf("默认最新排序应 fc-new 在前")
	}
	_, page = getFront(t, a, "/?sort=hot")
	if strings.Index(page, "fc-old") > strings.Index(page, "fc-new") {
		t.Errorf("?sort=hot 应 fc-old（5 点击）在前")
	}
	// Configured default sort featured: starred first even with fewer clicks.
	fc := defaultFrontControls()
	fc.DefaultSort = frontSortFeatured
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	_, page = getFront(t, a, "/")
	if strings.Index(page, "fc-new") > strings.Index(page, "fc-old") {
		t.Errorf("精选优先应 fc-new 在前")
	}

	// Announcement (escaped) + submit/tab/rss switches off.
	fc.AnnouncementEnabled = true
	fc.Announcement = "<script>alert(1)</script>维护通知"
	fc.SubmitEnabled = false
	fc.FeaturedTabEnabled = false
	fc.HotTabEnabled = false
	fc.RssEnabled = false
	fc.PageSize = 10
	fc.ShareExpireDays = 7
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	_, page = getFront(t, a, "/")
	if strings.Contains(page, "<script>alert(1)</script>") || !strings.Contains(page, "&lt;script&gt;") {
		t.Errorf("公告应转义显示")
	}
	if !strings.Contains(page, "维护通知") {
		t.Errorf("公告文字应显示")
	}
	for _, banned := range []string{`id="openSubmit"`, "featured=1", "🔥 热门", `rel="alternate"`} {
		if strings.Contains(page, banned) {
			t.Errorf("关闭后前台不应出现 %q", banned)
		}
	}
	if !strings.Contains(page, "7 天后过期") {
		t.Errorf("收纳箱副标题应动态显示 7 天")
	}
	// Disabled tab params are ignored (normal list, not featured-only).
	_, page = getFront(t, a, "/?featured=1")
	if !strings.Contains(page, "fc-old") {
		t.Errorf("精选 Tab 关闭时 ?featured=1 应落到普通列表")
	}
	// RSS off -> 404.
	rec := httptest.NewRecorder()
	a.handleRSS(rec, httptest.NewRequest("GET", "/rss.xml", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("RSS 关闭应 404，实际 %d", rec.Code)
	}
	// Submit off -> 403 with explicit message.
	req := httptest.NewRequest("POST", "/api/submit", strings.NewReader(`{"items":[]}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	a.handleSubmitLink(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "投稿功能已关闭") {
		t.Errorf("投稿关闭应 403 明示，实际 %d %s", rec.Code, rec.Body.String())
	}
	// Share expiry follows the configured days.
	code, resp, _ := mintShareBox(t, a, []int{old})
	if code != http.StatusOK {
		t.Fatalf("生成分享=%d", code)
	}
	exp := parseTimeString(resp.ExpiresAt)
	if d := time.Until(exp); d < 6*24*time.Hour || d > 8*24*time.Hour {
		t.Errorf("分享有效期应约 7 天，实际 %v", d)
	}
}

func TestFrontControlsPageSizeAndMaintenance(t *testing.T) {
	a := newTestApp(t)
	libID, _ := a.db.resolveLibraryID(nil)
	for i := 0; i < 15; i++ {
		insertClickLink(t, a, fmt.Sprintf("fc-page-%02d", i), libID, 0, false, 0, false)
	}
	fc := defaultFrontControls()
	fc.PageSize = 10
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	_, page := getFront(t, a, "/")
	if !strings.Contains(page, "第 1/2 页") {
		t.Errorf("每页 10 条、15 条应 2 页")
	}
	// Explicit ?size= still wins.
	_, page = getFront(t, a, "/?size=20")
	if !strings.Contains(page, "第 1/1 页") {
		t.Errorf("?size=20 应 1 页")
	}

	// Maintenance: front/share/RSS 503 page, submit/mint/API refused.
	fc.MaintenanceEnabled = true
	fc.MaintenanceText = "升级中 <b>勿扰</b>"
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	status, page := getFront(t, a, "/")
	if status != http.StatusServiceUnavailable || !strings.Contains(page, "维护中") ||
		strings.Contains(page, "<b>勿扰</b>") || !strings.Contains(page, "&lt;b&gt;") {
		t.Errorf("维护页异常 status=%d", status)
	}
	if status, _ := getSharePage(t, a, "Whatever1234"); status != http.StatusServiceUnavailable {
		t.Errorf("维护时分享页应 503，实际 %d", status)
	}
	rec := httptest.NewRecorder()
	a.handleRSS(rec, httptest.NewRequest("GET", "/rss.xml", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("维护时 RSS 应 503，实际 %d", rec.Code)
	}
	req := httptest.NewRequest("POST", "/api/submit", strings.NewReader(`{"items":[]}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	a.handleSubmitLink(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("维护时投稿应 503，实际 %d", rec.Code)
	}
	if code, _, _ := mintShareBox(t, a, []int{1}); code != http.StatusServiceUnavailable {
		t.Errorf("维护时生成分享应 503，实际 %d", code)
	}
	rec = httptest.NewRecorder()
	a.handlePublicLinks(rec, httptest.NewRequest("GET", "/api/links", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("维护时公开 API 应 503，实际 %d", rec.Code)
	}
}
