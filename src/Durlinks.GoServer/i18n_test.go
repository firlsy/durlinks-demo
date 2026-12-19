package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Every front-site message must exist in all three languages; a
// missing en/tw entry would silently fall back to Chinese.
func TestI18nTableComplete(t *testing.T) {
	for key, m := range i18nMessages {
		if m.zh == "" || m.en == "" || m.tw == "" {
			t.Errorf("文案 %q 三语不全: %+v", key, m)
		}
	}
}

func TestI18nNormalize(t *testing.T) {
	cases := map[string]string{
		"zh-CN": langZhCN, "zh": langZhCN, "zh-Hans-CN": langZhCN,
		"en": langEn, "en-US": langEn, "EN": langEn,
		"zh-TW": langZhTW, "zh-HK": langZhTW, "zh-Hant": langZhTW,
		"fr": "", "": "", "de-DE": "",
	}
	for in, want := range cases {
		if got := normalizeLang(in); got != want {
			t.Errorf("normalizeLang(%q)=%q want %q", in, got, want)
		}
	}
}

// Page language: cookie choice > site default > zh-CN.
func TestI18nPageLangResolution(t *testing.T) {
	a := newTestApp(t)
	req := func(cookie string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: langCookieName, Value: cookie})
		}
		return r
	}
	if got := a.pageLang(req("")); got != langZhCN {
		t.Fatalf("无 cookie 无默认=%q want zh-CN", got)
	}
	if err := a.saveDefaultLanguage(langEn); err != nil {
		t.Fatal(err)
	}
	if got := a.loadDefaultLanguage(); got != langEn {
		t.Fatalf("保存默认语言后读回=%q", got)
	}
	if got := a.pageLang(req("")); got != langEn {
		t.Fatalf("无 cookie 应跟随站点默认=%q", got)
	}
	if got := a.pageLang(req("zh-TW")); got != langZhTW {
		t.Fatalf("cookie 应优先于站点默认=%q", got)
	}
	if got := a.pageLang(req("bogus")); got != langEn {
		t.Fatalf("非法 cookie 应回落站点默认=%q", got)
	}
}

// API language: cookie > Accept-Language > site default.
func TestI18nAPILangResolution(t *testing.T) {
	a := newTestApp(t)
	if err := a.saveDefaultLanguage(langZhTW); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/feedback", nil)
	if got := a.apiLang(r); got != langZhTW {
		t.Fatalf("无 cookie/Accept-Language 应跟随默认=%q", got)
	}
	r.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if got := a.apiLang(r); got != langEn {
		t.Fatalf("Accept-Language 应优先于默认=%q", got)
	}
	r.AddCookie(&http.Cookie{Name: langCookieName, Value: "zh-CN"})
	if got := a.apiLang(r); got != langZhCN {
		t.Fatalf("cookie 应优先于 Accept-Language=%q", got)
	}
}

// Site-info save: defaultLanguage round-trips, invalid rejected,
// omitted keeps current.
func TestI18nDefaultLanguageSave(t *testing.T) {
	a := setupAuditApp(t)
	put := superAdminOnly(a.handleSaveSiteInfo)
	rec := httptest.NewRecorder()
	put(rec, auditClaimsReq("PUT", "/api/admin/site-info",
		`{"name":"站","defaultLanguage":"zh-TW"}`, "boss", "SuperAdmin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("保存默认语言=%d %s", rec.Code, rec.Body.String())
	}
	if got := a.loadDefaultLanguage(); got != langZhTW {
		t.Fatalf("保存后默认语言=%q", got)
	}
	if !strings.Contains(rec.Body.String(), `"defaultLanguage":"zh-TW"`) {
		t.Errorf("响应应带 defaultLanguage: %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	put(rec, auditClaimsReq("PUT", "/api/admin/site-info",
		`{"name":"站","defaultLanguage":"fr"}`, "boss", "SuperAdmin"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法默认语言状态码=%d 期望 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	put(rec, auditClaimsReq("PUT", "/api/admin/site-info",
		`{"name":"站2"}`, "boss", "SuperAdmin"))
	if rec.Code != http.StatusOK || a.loadDefaultLanguage() != langZhTW {
		t.Fatalf("省略 defaultLanguage 应保持原值: %d %q", rec.Code, a.loadDefaultLanguage())
	}
}

// Home page renders key copy in each language; cookie beats default.
func TestI18nHomeRendering(t *testing.T) {
	a := newTestApp(t)
	get := func(cookie string) string {
		r := httptest.NewRequest("GET", "/", nil)
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: langCookieName, Value: cookie})
		}
		rec := httptest.NewRecorder()
		a.handleWebIndex(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("首页状态码=%d", rec.Code)
		}
		return rec.Body.String()
	}
	zh := get("")
	for _, want := range []string{`lang="zh-CN"`, "问题反馈", "搜索名称、链接、摘要", "收纳箱"} {
		if !strings.Contains(zh, want) {
			t.Errorf("简体首页缺少 %q", want)
		}
	}
	en := get("en")
	for _, want := range []string{`lang="en"`, "Feedback", "Search names, links, summaries", "My collection box", "Link Repository"} {
		if !strings.Contains(en, want) {
			t.Errorf("英文首页缺少 %q", want)
		}
	}
	if strings.Contains(en, "问题反馈</span>") {
		t.Errorf("英文首页不应残留中文反馈按钮")
	}
	tw := get("zh-TW")
	for _, want := range []string{`lang="zh-TW"`, "問題回饋", "搜尋名稱、連結、摘要", "我的收納箱", "連結倉庫"} {
		if !strings.Contains(tw, want) {
			t.Errorf("繁体首页缺少 %q", want)
		}
	}
	// Site default applies when no cookie; cookie still wins.
	if err := a.saveDefaultLanguage(langEn); err != nil {
		t.Fatal(err)
	}
	if body := get(""); !strings.Contains(body, `lang="en"`) {
		t.Errorf("站点默认 en 时无 cookie 应渲染英文")
	}
	if body := get("zh-CN"); !strings.Contains(body, `lang="zh-CN"`) {
		t.Errorf("cookie zh-CN 应压过站点默认 en")
	}
}

// Share-missing and maintenance pages follow the page language.
func TestI18nShareAndMaintenanceRendering(t *testing.T) {
	a := newTestApp(t)
	r := httptest.NewRequest("GET", "/s/nope", nil)
	r.AddCookie(&http.Cookie{Name: langCookieName, Value: "en"})
	rec := httptest.NewRecorder()
	a.handleSharePage(rec, r)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "This share link does not exist") {
		t.Errorf("英文分享不存在页不对: %d %s", rec.Code, rec.Body.String()[:200])
	}
	fc := a.loadFrontControls()
	fc.MaintenanceEnabled = true
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	r = httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: langCookieName, Value: "zh-TW"})
	rec = httptest.NewRecorder()
	a.handleWebIndex(rec, r)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "站點維護中，請稍後再來") {
		t.Errorf("繁体维护页不对: %d %s", rec.Code, rec.Body.String()[:200])
	}
}

// Public API errors follow the request language.
func TestI18nAPIErrorLanguage(t *testing.T) {
	a := newTestApp(t)
	feedback := func(cookie, accept string) string {
		r := httptest.NewRequest("POST", "/api/feedback",
			strings.NewReader(`{"type":"other","content":""}`))
		r.Header.Set("Content-Type", "application/json")
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: langCookieName, Value: cookie})
		}
		if accept != "" {
			r.Header.Set("Accept-Language", accept)
		}
		rec := httptest.NewRecorder()
		a.handleCreateFeedback(rec, r)
		return rec.Body.String()
	}
	if body := feedback("en", ""); !strings.Contains(body, "Please describe the problem") {
		t.Errorf("英文反馈错误信息不对: %s", body)
	}
	if body := feedback("", "zh-TW"); !strings.Contains(body, "請填寫回饋內容") {
		t.Errorf("繁体反馈错误信息不对: %s", body)
	}
	if body := feedback("", ""); !strings.Contains(body, "请填写反馈内容") {
		t.Errorf("简体反馈错误信息不对: %s", body)
	}
	submit := func(cookie string) string {
		r := httptest.NewRequest("POST", "/api/submit",
			strings.NewReader(`{"items":[]}`))
		r.Header.Set("Content-Type", "application/json")
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: langCookieName, Value: cookie})
		}
		rec := httptest.NewRecorder()
		a.handleSubmitLink(rec, r)
		return rec.Body.String()
	}
	if body := submit("en"); !strings.Contains(body, "Please provide at least one link") {
		t.Errorf("英文投稿错误信息不对: %s", body)
	}
	if body := submit("zh-TW"); !strings.Contains(body, "請至少填寫一條連結") {
		t.Errorf("繁体投稿错误信息不对: %s", body)
	}
}
