package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Public site-info / version (native client 7A) and the click
// beacon's client channel.

func getPublicJSON(t *testing.T, h http.HandlerFunc, url string) (int, map[string]any, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest("GET", url, nil))
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("GET %s 响应不是 JSON: %v %s", url, err, rec.Body.String())
	}
	return rec.Code, out, rec.Body.String()
}

func TestPublicSiteInfoDefaultsAndConfig(t *testing.T) {
	a := newTestApp(t)

	code, out, _ := getPublicJSON(t, a.handlePublicSiteInfo, "/api/site-info")
	if code != http.StatusOK {
		t.Fatalf("site-info=%d 期望 200", code)
	}
	// Untouched install: built-in branding filled in for rendering,
	// built-in icon paths, every feature on.
	if out["name"] != defaultSiteName || out["subtitle"] != defaultSiteSubtitle {
		t.Errorf("默认品牌=%v/%v", out["name"], out["subtitle"])
	}
	if out["logoUrl"] != "/assets/logo.png" || out["faviconUrl"] != "/assets/favicon.ico" {
		t.Errorf("默认图标=%v %v", out["logoUrl"], out["faviconUrl"])
	}
	if out["defaultLanguage"] != langZhCN || out["pageSize"] != float64(frontPageSizeDefault) ||
		out["defaultSort"] != frontSortLatest || out["shareExpireDays"] != float64(shareExpireDaysDefault) {
		t.Errorf("默认语言/分页/排序/分享有效期=%v %v %v %v",
			out["defaultLanguage"], out["pageSize"], out["defaultSort"], out["shareExpireDays"])
	}
	features, _ := out["features"].(map[string]any)
	for _, k := range []string{"submitEnabled", "feedbackEnabled", "featuredTabEnabled",
		"hotTabEnabled", "rssEnabled", "shareBoxEnabled"} {
		if features[k] != true {
			t.Errorf("默认开关 %s=%v 期望 true", k, features[k])
		}
	}
	ann, _ := out["announcement"].(map[string]any)
	maint, _ := out["maintenance"].(map[string]any)
	if ann["enabled"] != false || ann["text"] != "" || maint["enabled"] != false || maint["text"] != "" {
		t.Errorf("默认公告/维护=%v %v", ann, maint)
	}

	// Configured values are reflected; announcement text shows only
	// while enabled.
	if err := a.saveSiteInfo(siteInfo{Name: "我的站", ShortName: "我站", Subtitle: "副题",
		Contact: "c@example.com", Icp: "ICP-1", Copyright: "© me"}); err != nil {
		t.Fatal(err)
	}
	fc := defaultFrontControls()
	fc.SubmitEnabled = false
	fc.RssEnabled = false
	fc.AnnouncementEnabled = true
	fc.Announcement = "公告正文"
	fc.PageSize = 30
	fc.DefaultSort = frontSortHot
	fc.ShareExpireDays = 7
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	if err := a.saveShareBoxEnabled(false); err != nil {
		t.Fatal(err)
	}
	if err := a.saveFeedbackEnabled(false); err != nil {
		t.Fatal(err)
	}
	if err := a.saveDefaultLanguage(langEn); err != nil {
		t.Fatal(err)
	}

	_, out, body := getPublicJSON(t, a.handlePublicSiteInfo, "/api/site-info")
	if out["name"] != "我的站" || out["shortName"] != "我站" || out["subtitle"] != "副题" ||
		out["contact"] != "c@example.com" || out["icp"] != "ICP-1" || out["copyright"] != "© me" {
		t.Errorf("站点信息未反映配置: %s", body)
	}
	if out["defaultLanguage"] != langEn || out["pageSize"] != float64(30) ||
		out["defaultSort"] != frontSortHot || out["shareExpireDays"] != float64(7) {
		t.Errorf("语言/分页/排序/有效期未反映配置: %s", body)
	}
	features, _ = out["features"].(map[string]any)
	if features["submitEnabled"] != false || features["rssEnabled"] != false ||
		features["shareBoxEnabled"] != false || features["feedbackEnabled"] != false ||
		features["featuredTabEnabled"] != true || features["hotTabEnabled"] != true {
		t.Errorf("开关未反映配置: %v", features)
	}
	ann, _ = out["announcement"].(map[string]any)
	if ann["enabled"] != true || ann["text"] != "公告正文" {
		t.Errorf("公告=%v", ann)
	}
	// No management values ride along: rate limits and anything
	// secret-shaped stay behind the admin endpoint.
	for _, bad := range []string{"shareDailyLimit", "feedbackHourlyLimit",
		"notify", "secret", "password", "token", "webhook", "smtp"} {
		if strings.Contains(strings.ToLower(body), bad) {
			t.Errorf("site-info 不应含 %q: %s", bad, body)
		}
	}

	// Disabling the announcement hides its stored draft text.
	fc.AnnouncementEnabled = false
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	_, out, _ = getPublicJSON(t, a.handlePublicSiteInfo, "/api/site-info")
	ann, _ = out["announcement"].(map[string]any)
	if ann["enabled"] != false || ann["text"] != "" {
		t.Errorf("公告关闭后不应暴露正文: %v", ann)
	}
}

func TestPublicSiteInfoAndVersionDuringMaintenance(t *testing.T) {
	a := newTestApp(t)
	fc := defaultFrontControls()
	fc.MaintenanceEnabled = true
	fc.MaintenanceText = "维护中，稍后再来"
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}

	// site-info and version stay up so the client can show the
	// maintenance notice; the public data read still 503s.
	code, out, _ := getPublicJSON(t, a.handlePublicSiteInfo, "/api/site-info")
	if code != http.StatusOK {
		t.Fatalf("维护模式 site-info=%d 期望 200", code)
	}
	maint, _ := out["maintenance"].(map[string]any)
	if maint["enabled"] != true || maint["text"] != "维护中，稍后再来" {
		t.Errorf("维护状态=%v", maint)
	}
	code, out, _ = getPublicJSON(t, a.handlePublicVersion, "/api/version")
	if code != http.StatusOK {
		t.Fatalf("维护模式 version=%d 期望 200", code)
	}
	if out["name"] != defaultSiteName || out["version"] != AppVersion ||
		out["apiVersion"] != float64(apiContractVersion) {
		t.Errorf("version 形状=%v", out)
	}
	rec := httptest.NewRecorder()
	a.handlePublicLinks(rec, httptest.NewRequest("GET", "/api/links", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("维护模式公开列表=%d 期望 503", rec.Code)
	}
}

func TestPublicSiteInfoPortGuard(t *testing.T) {
	a := newTestApp(t)
	guard := a.portGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/api/site-info", http.StatusOK},
		{"GET", "/api/version", http.StatusOK},
		{"POST", "/api/site-info", http.StatusForbidden},
		{"POST", "/api/version", http.StatusForbidden},
		{"GET", "/api/site-info/extra", http.StatusForbidden},
		{"GET", "/api/version/extra", http.StatusForbidden},
	} {
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != tc.want {
			t.Errorf("portGuard %s %s=%d 期望 %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}
}

// The click beacon counts by channel visibility: ?channel=client
// counts client-visible libraries (incl. client-only), the default
// keeps counting web-visible only.
func TestLinkClickClientChannel(t *testing.T) {
	a := newTestApp(t)
	mkLib := func(name string, web, client bool) int {
		res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries"
			("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","CreatedAt")
			VALUES (?,?,?,?,?,?,?)`),
			name, "", a.db.BoolValue(web), a.db.BoolValue(client), 99, a.db.BoolValue(false), a.db.now())
		if err != nil {
			t.Fatalf("建发布库 %s: %v", name, err)
		}
		id, _ := res.LastInsertId()
		return int(id)
	}
	clientOnly := mkLib("client-only", false, true)
	webOnly := mkLib("web-only", true, false)
	clientLink := insertClickLink(t, a, "client-link", &clientOnly, 0, false, 0, false)
	webLink := insertClickLink(t, a, "web-link", &webOnly, 0, false, 0, false)

	post := func(id int, query string) int {
		req := httptest.NewRequest("POST", "/api/links/"+itoa(id)+"/click"+query, nil)
		req.SetPathValue("id", itoa(id))
		rec := httptest.NewRecorder()
		a.handleLinkClick(rec, req)
		return rec.Code
	}

	// Client-only link: web beacon does not count, client beacon does.
	if code := post(clientLink, ""); code != http.StatusNoContent {
		t.Fatalf("信标应 204，实际 %d", code)
	}
	if n, _ := readClicks(t, a, clientLink); n != 0 {
		t.Errorf("仅 client 可见链接被 web 信标计数: %d", n)
	}
	if code := post(clientLink, "?channel=client"); code != http.StatusNoContent {
		t.Fatalf("client 信标应 204，实际 %d", code)
	}
	if n, stamped := readClicks(t, a, clientLink); n != 1 || !stamped {
		t.Errorf("client 渠道点击未计数: count=%d stamped=%v", n, stamped)
	}
	// Web-only link: client beacon does not count, default does;
	// an unknown channel value keeps web behaviour.
	post(webLink, "?channel=client")
	if n, _ := readClicks(t, a, webLink); n != 0 {
		t.Errorf("仅 web 可见链接被 client 信标计数: %d", n)
	}
	post(webLink, "")
	post(webLink, "?channel=bogus")
	if n, _ := readClicks(t, a, webLink); n != 2 {
		t.Errorf("web 默认行为变化: count=%d 期望 2", n)
	}
}
