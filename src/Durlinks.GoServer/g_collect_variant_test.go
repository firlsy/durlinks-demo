package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// G2 variant key: scheme/www/port/fragment/tracking spellings of the
// same page share a key; different content never does.
func TestVariantURLKeyEquivalence(t *testing.T) {
	same := [][2]string{
		{"https://example.com/a", "http://example.com/a"},
		{"https://www.example.com/a", "https://example.com/a"},
		{"https://EXAMPLE.com/A/", "http://www.example.com/a"},
		{"https://example.com/a?utm_source=x&utm_medium=y", "https://example.com/a"},
		{"https://example.com/a?fbclid=zzz&id=1", "https://example.com/a?id=1"},
		{"https://example.com/a?gclid=zzz", "http://www.example.com/a/"},
		{"https://example.com:443/a", "http://example.com:80/a"},
		{"https://example.com/a#section", "https://example.com/a"},
		{"https://example.com/a?b=2&a=1", "https://example.com/a?a=1&b=2"},
		{"https://user:pass@example.com/a", "https://example.com/a"},
		{"https://example.com", "http://www.example.com/"},
	}
	for _, pair := range same {
		ka, kb := variantURLKey(pair[0]), variantURLKey(pair[1])
		if ka == "" || ka != kb {
			t.Errorf("variantURLKey(%q)=%q, (%q)=%q, want equal non-empty", pair[0], ka, pair[1], kb)
		}
	}
	different := [][2]string{
		{"https://example.com/a?id=1", "https://example.com/a?id=2"},
		{"https://example.com/a", "https://example.com/b"},
		{"https://example.com/a", "https://other.example.com/a"},
		{"https://example.com:8443/a", "https://example.com/a"},
		{"https://example.com/a?ref=home", "https://example.com/a"},
	}
	for _, pair := range different {
		if variantURLKey(pair[0]) == variantURLKey(pair[1]) {
			t.Errorf("variantURLKey(%q) == (%q) = %q, want different", pair[0], pair[1], variantURLKey(pair[0]))
		}
	}
	for _, raw := range []string{"", "magnet:?xt=urn:btih:abc", "ftp://example.com/a", "javascript:alert(1)", "not a url"} {
		if k := variantURLKey(raw); k != "" {
			t.Errorf("variantURLKey(%q) = %q, want empty", raw, k)
		}
	}
}

// Import pipeline: variant rows import as usual and are hinted;
// exact duplicates still skip with no hint; a variant of an earlier
// row in the same file hints against that row.
func TestImportSuspectedDuplicates(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	seedLink(t, a, "未分类", "", "已有页面", "https://example.com/page")
	links := []*parsedLink{
		{Title: "变体一", URL: "http://www.example.com/page?utm_source=news", LinkType: "普通网址", GroupName: "未分类"},
		{Title: "精确重复", URL: "https://example.com/page", LinkType: "普通网址", GroupName: "未分类"},
		{Title: "全新", URL: "https://example.com/fresh", LinkType: "普通网址", GroupName: "未分类"},
		{Title: "同文件变体", URL: "http://example.com/fresh#top", LinkType: "普通网址", GroupName: "未分类"},
	}
	rep := a.importParsedLinksReport(links, *libID, ImportManual, nil, nil)
	if rep.Imported != 3 || rep.Skipped != 1 || rep.Failed != 0 {
		t.Fatalf("imported=%d skipped=%d failed=%d, want 3/1/0", rep.Imported, rep.Skipped, rep.Failed)
	}
	if rep.SuspectedDuplicateCount != 2 || len(rep.SuspectedDuplicates) != 2 {
		t.Fatalf("suspected count=%d list=%v, want 2", rep.SuspectedDuplicateCount, rep.SuspectedDuplicates)
	}
	first := rep.SuspectedDuplicates[0]
	if first.Title != "变体一" || first.ExistingTitle != "已有页面" || first.ExistingURL != "https://example.com/page" || first.Exact {
		t.Errorf("first hint = %+v", first)
	}
	second := rep.SuspectedDuplicates[1]
	if second.Title != "同文件变体" || second.ExistingTitle != "全新" {
		t.Errorf("second hint = %+v", second)
	}
}

// Create link: variant (and exact) duplicates are created as usual
// with a hint in the response, never blocked.
func TestCreateLinkSuspectedHint(t *testing.T) {
	a := newTestApp(t)
	seedLink(t, a, "未分类", "", "已有页面", "https://example.com/page")
	create := func(title, rawURL string) map[string]any {
		body, _ := json.Marshal(map[string]any{"title": title, "url": rawURL})
		rec := httptest.NewRecorder()
		a.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(string(body))))
		if rec.Code != http.StatusOK {
			t.Fatalf("建链 %s 返回 %d（%s）", rawURL, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("响应解析失败: %v", err)
		}
		return out
	}
	out := create("变体", "http://www.example.com/page?utm_campaign=x")
	if out["suspectedDuplicateCount"] != float64(1) {
		t.Errorf("变体建链 suspectedDuplicateCount = %v, want 1 (%v)", out["suspectedDuplicateCount"], out)
	}
	out = create("精确", "https://example.com/page")
	if out["suspectedDuplicateCount"] == nil {
		t.Errorf("精确重复建链应提示: %v", out)
	}
	out = create("全新", "https://example.com/brand-new")
	if out["suspectedDuplicateCount"] != nil {
		t.Errorf("全新链接不应提示: %v", out)
	}
}

// Submission: variant of a public row hints; variant of a hidden row
// must not leak to the visitor.
func TestSubmitSuspectedHintPublicOnly(t *testing.T) {
	a := newTestApp(t)
	seedLink(t, a, "未分类", "", "公开页面", "https://example.com/public")
	hiddenID := seedLink(t, a, "未分类", "", "隐藏页面", "https://example.com/secret")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = ? WHERE "Id" = ?`), a.db.BoolValue(true), hiddenID); err != nil {
		t.Fatal(err)
	}
	submit := func(rawURL string) map[string]any {
		body, _ := json.Marshal(map[string]any{"items": []map[string]any{{"title": "投稿", "url": rawURL}}})
		req := httptest.NewRequest("POST", "/api/submit", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		a.handleSubmitLink(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("投稿 %s 返回 %d（%s）", rawURL, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := submit("http://www.example.com/public?utm_source=x")
	if out["accepted"] != float64(1) || out["suspectedDuplicateCount"] != float64(1) {
		t.Errorf("公开变体投稿 = %v, want accepted=1 suspected=1", out)
	}
	out = submit("http://www.example.com/secret?utm_source=x")
	if out["suspectedDuplicateCount"] != nil {
		t.Errorf("隐藏行变体不应向访客提示: %v", out)
	}
}

func collectTestToken(t *testing.T, a *App) string {
	t.Helper()
	a.auth = NewAuth("test-secret-collect")
	var username string
	var tokenVersion int
	var id int
	if err := a.db.sql.QueryRow(`SELECT "Id","Username","TokenVersion" FROM "Users" ORDER BY "Id" LIMIT 1`).Scan(&id, &username, &tokenVersion); err != nil {
		t.Fatalf("读取用户失败: %v", err)
	}
	return a.auth.IssueToken(&User{ID: id, Username: username, TokenVersion: tokenVersion})
}

// Collect page: unauthenticated visits bounce to login with the
// collect URL preserved in ?next=; authenticated visits render the
// prefilled form plus duplicate warnings.
func TestCollectPageAuthAndRender(t *testing.T) {
	a := newTestApp(t)
	a.adminWebMode = "go" // production default; newTestApp bypasses config defaults
	seedLink(t, a, "未分类", "", "已有页面", "https://example.com/page")
	target := "/collect?url=" + url.QueryEscape("http://www.example.com/page?utm_source=x") + "&title=" + url.QueryEscape("某页面")

	rec := httptest.NewRecorder()
	a.adminHandler().ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("未登录 status = %d, want 302", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/?next=") {
		t.Fatalf("未登录 Location = %q, want /?next=...", loc)
	}
	next, err := url.QueryUnescape(strings.TrimPrefix(loc, "/?next="))
	if err != nil || next != target {
		t.Fatalf("next = %q (err %v), want %q", next, err, target)
	}

	// Login page with a valid session returns straight to /collect.
	token := collectTestToken(t, a)
	req := httptest.NewRequest("GET", "/?next="+url.QueryEscape(target), nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: token})
	rec = httptest.NewRecorder()
	a.adminHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != target {
		t.Fatalf("已登录回跳 status=%d Location=%q, want 302 %q", rec.Code, rec.Header().Get("Location"), target)
	}
	// Open-redirect guard: external next is ignored.
	req = httptest.NewRequest("GET", "/?next="+url.QueryEscape("https://evil.example.com/collect"), nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: token})
	rec = httptest.NewRecorder()
	a.adminHandler().ServeHTTP(rec, req)
	if loc := rec.Header().Get("Location"); loc != "/console" {
		t.Fatalf("外部 next Location = %q, want /console", loc)
	}

	// Authenticated collect render: prefill + duplicate warning + libs.
	req = httptest.NewRequest("GET", target, nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: token})
	rec = httptest.NewRecorder()
	a.adminHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("收藏页 status = %d, body = %s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	for _, want := range []string{"收藏链接", "某页面", "疑似重复", "已有页面", "collectLib", "创建识别任务", "/api/admin/import/tasks"} {
		if !strings.Contains(html, want) {
			t.Errorf("收藏页缺少 %q", want)
		}
	}

	// Dangerous scheme is rejected on the page, not silently kept.
	req = httptest.NewRequest("GET", "/collect?url="+url.QueryEscape("javascript:alert(1)"), nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: token})
	rec = httptest.NewRecorder()
	a.adminHandler().ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "不允许的链接协议") {
		t.Errorf("javascript: 应在收藏页报错: %s", rec.Body.String())
	}
}

// Task center renders the bookmarklet card; admin.js generates the
// code from the current origin.
func TestBookmarkletCardRenders(t *testing.T) {
	a := newTestApp(t)
	token := collectTestToken(t, a)
	req := httptest.NewRequest("GET", "/console?view=tasks", nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: token})
	rec := httptest.NewRecorder()
	a.handleConsole(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	html := rec.Body.String()
	for _, want := range []string{"bookmarkletLink", "收藏到 DurLinks", "copyBookmarklet", "拖到浏览器书签栏"} {
		if !strings.Contains(html, want) {
			t.Errorf("任务中心缺少 %q", want)
		}
	}
	js, err := adminAssets.ReadFile("webadmin/static/admin.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"bookmarkletCode", "location.origin", "/collect?url=", "initBookmarklet"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("admin.js 缺少 %q", want)
		}
	}
}

// Hash routes are page identity: #/page1 vs #/page2 must not hint,
// while the same route under variant spellings still does.
func TestVariantURLKeyHashRoute(t *testing.T) {
	if variantURLKey("https://app.example.com/#/page1") == variantURLKey("https://app.example.com/#/page2") {
		t.Error("不同 hash 路由不应同键")
	}
	if variantURLKey("https://app.example.com/#/page1") == variantURLKey("https://app.example.com/") {
		t.Error("hash 路由与无 fragment 不应同键")
	}
	if a, b := variantURLKey("http://www.app.example.com/#/Page1"), variantURLKey("https://app.example.com/#/page1"); a == "" || a != b {
		t.Errorf("同一 hash 路由变体应同键: %q vs %q", a, b)
	}
}

// PublicOnly must match the public list exactly: a NULL-library
// legacy row is invisible publicly, so its title must not leak to
// a visitor through the suspected-duplicate hint.
func TestSubmitSuspectedHintNullLibraryNotLeaked(t *testing.T) {
	a := newTestApp(t)
	id := seedLink(t, a, "未分类", "", "遗留页面", "https://example.com/legacy")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = NULL WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"items": []map[string]any{{"title": "投稿", "url": "http://www.example.com/legacy?utm_source=x"}}})
	req := httptest.NewRequest("POST", "/api/submit", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.handleSubmitLink(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("投稿返回 %d（%s）", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "遗留页面") || strings.Contains(rec.Body.String(), "suspectedDuplicate") {
		t.Errorf("NULL 库行不应向访客提示: %s", rec.Body.String())
	}
}

// The reported count is the exact total even when the hint list is
// capped, and the create message names the exact match even when a
// variant row sorts before it.
func TestCreateLinkSuspectedCountExactAndExactMessage(t *testing.T) {
	a := newTestApp(t)
	for i := 0; i < 25; i++ {
		seedLink(t, a, "未分类", "", "变体行", "https://example.com/page?utm_source="+strings.Repeat("x", i+1))
	}
	create := func(title, rawURL string) map[string]any {
		body, _ := json.Marshal(map[string]any{"title": title, "url": rawURL})
		rec := httptest.NewRecorder()
		a.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(string(body))))
		if rec.Code != http.StatusOK {
			t.Fatalf("建链 %s 返回 %d（%s）", rawURL, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := create("新行", "http://www.example.com/page")
	if out["suspectedDuplicateCount"] != float64(25) {
		t.Errorf("suspectedDuplicateCount = %v, want exact 25", out["suspectedDuplicateCount"])
	}
	if list, _ := out["suspectedDuplicates"].([]any); len(list) != maxSuspectedReport {
		t.Errorf("hint list len = %d, want capped %d", len(list), maxSuspectedReport)
	}

	b := newTestApp(t)
	seedLink(t, b, "未分类", "", "变体先行", "http://www.example.com/page?utm_source=x")
	seedLink(t, b, "未分类", "", "精确行", "https://example.com/page")
	body, _ := json.Marshal(map[string]any{"title": "再建", "url": "https://example.com/page"})
	rec := httptest.NewRecorder()
	b.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(string(body))))
	var out2 map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out2); err != nil {
		t.Fatal(err)
	}
	if msg, _ := out2["message"].(string); !strings.Contains(msg, "已有相同链接「精确行」") {
		t.Errorf("exact 不在首位时 message = %q, want 已有相同链接「精确行」", msg)
	}
}

// Overlong collect URL: error shown, no byte-truncated mojibake
// prefilled.
func TestCollectPageOverlongURL(t *testing.T) {
	a := newTestApp(t)
	a.adminWebMode = "go"
	token := collectTestToken(t, a)
	long := "https://example.com/" + strings.Repeat("页", linkCapURLBytes)
	req := httptest.NewRequest("GET", "/collect?url="+url.QueryEscape(long), nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: token})
	rec := httptest.NewRecorder()
	a.adminHandler().ServeHTTP(rec, req)
	html := rec.Body.String()
	if !strings.Contains(html, "链接过长") {
		t.Errorf("超长 URL 应报错: %.200s", html)
	}
	if strings.Contains(html, "�") {
		t.Error("超长 URL 不应出现截断乱码")
	}
}

// Login/MFA return stash: same whitelist as safeNextPath plus a
// timestamp expiry, in both pages.
func TestLoginNextStashValidation(t *testing.T) {
	for _, name := range []string{"webadmin/templates/login.html", "webadmin/templates/mfa.html"} {
		raw, err := adminAssets.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		html := string(raw)
		for _, want := range []string{"'/collect?'", "stash.at", "10 * 60 * 1000"} {
			if !strings.Contains(html, want) {
				t.Errorf("%s 缺少回跳校验 %q", name, want)
			}
		}
		if strings.Contains(html, "indexOf('/collect') === 0 ?") {
			t.Errorf("%s 仍有弱回跳校验", name)
		}
	}
}
