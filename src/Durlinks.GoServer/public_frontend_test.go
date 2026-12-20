package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// Keyword search must also match the multi-URL field (LinkUrls) and the
// sub-links (LinkSubLinks Url + Title): a visitor searching for a word that
// only appears in a sub-link (e.g. "irm" inside "irm https://get.activated.win | iex")
// must find the link instead of getting "没有匹配的链接".
func TestPublicSearchMatchesSubLinks(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	linkID, err := a.insertLink(tx, &Link{
		SortOrder: 0, LinkType: "普通网址", GroupName: "未分类",
		Title: "Microsoft-Activation-Scripts", URL: "https://github.com/massgravel/Microsoft-Activation-Scripts", LibraryID: libID,
	})
	if err != nil {
		t.Fatalf("插入测试链接失败: %v", err)
	}
	if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkUrls" ("LinkId","Url","SortOrder") VALUES (?,?,?)`),
		linkID, "https://example.com/uniqurlskeyword", 0); err != nil {
		t.Fatalf("插入附属 URL 失败: %v", err)
	}
	title := "activation helper"
	if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkSubLinks" ("LinkId","Url","Title","SortOrder") VALUES (?,?,?,?)`),
		linkID, "irm https://get.activated.win | iex", title, 0); err != nil {
		t.Fatalf("插入附属链接失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		q    string
		want int
	}{
		{"irm", 1},                  // only in the sub-link Url
		{"uniqurlskeyword", 1},      // only in the multi-URL field
		{"helper", 1},               // only in the sub-link Title
		{"Microsoft-Activation", 1}, // title (already worked)
		{"nosuchkeyword", 0},
	}
	for _, tc := range cases {
		_, total, _, _, err := a.db.queryLinksClamped(LinkQuery{Q: tc.q, Page: 1, PageSize: 20}, true, publicMaxPageSize)
		if err != nil {
			t.Fatalf("搜索 %q 失败: %v", tc.q, err)
		}
		if total != tc.want {
			t.Errorf("搜索 %q 得 %d 条，期望 %d 条", tc.q, total, tc.want)
		}
	}
}

// P2-2 (global review 2026-12-10): LIKE wildcards in the main keyword
// search must be escaped — "100%" matches only the literal "100%", and "_"
// matches only a literal underscore, not every row.
func TestPublicSearchEscapesLikeWildcards(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i, title := range []string{"100% 折扣", "100x 折扣", "under_score", "plain"} {
		if _, err := a.insertLink(tx, &Link{
			SortOrder: i, LinkType: "普通网址", GroupName: "未分类",
			Title: title, URL: "https://example.com/wild" + string(rune('a'+i)), LibraryID: libID,
		}); err != nil {
			t.Fatalf("插入测试链接失败: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		q    string
		want int
	}{
		{"100%", 1}, // without escaping, "%" would match "100x" too
		{"_", 1},    // without escaping, "_" matches any single character
		{"100", 2},  // plain substring still matches both "100" rows
	}
	for _, tc := range cases {
		_, total, _, _, err := a.db.queryLinksClamped(LinkQuery{Q: tc.q, Page: 1, PageSize: 20}, true, publicMaxPageSize)
		if err != nil {
			t.Fatalf("搜索 %q 失败: %v", tc.q, err)
		}
		if total != tc.want {
			t.Errorf("搜索 %q 得 %d 条，期望 %d 条", tc.q, total, tc.want)
		}
	}
}

// An unknown frontend path must redirect to the homepage instead of a bare
// 404: e.g. an admin /console URL typed on the public port.
func TestPublicUnknownPathRedirectsHome(t *testing.T) {
	a := newTestApp(t)
	a.webMode = "go"
	dir := t.TempDir()
	a.userSite = dir
	// A real static file still wins over the redirect.
	if err := os.WriteFile(filepath.Join(dir, "robots.txt"), []byte("User-agent: *\n"), 0644); err != nil {
		t.Fatal(err)
	}
	h := a.publicHandler()

	// The user's case: /console?lib=12&view=publish on the public port.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/console?lib=12&view=publish", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("/console 应 302 跳首页，实际 %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Fatalf("Location 应为 /，实际 %q", loc)
	}

	// Homepage still renders.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/ 应 200，实际 %d", rec.Code)
	}

	// Real static file still served, not redirected.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/robots.txt", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/robots.txt 应 200，实际 %d", rec.Code)
	}

	// Unknown API path is never redirected (portGuard rejects it with 403).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/nope", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("/api/nope 应 403，实际 %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Fatalf("/api/nope 不应跳转，Location 为 %q", loc)
	}
}

// Multi-keyword search (2026-12-19): whitespace-separated terms are
// ANDed, each term may hit any searchable field, order does not
// matter — "麒麟 桌面" and "桌面 麒麟" both find a title that contains
// neither phrase, and a term that only appears in the summary or a
// sub-link still counts. A single character must not widen into a
// match-everything (the LIKE escaping still applies per term).
func TestPublicSearchMultiKeyword(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	summary := "国产桌面操作系统"
	linkID, err := a.insertLink(tx, &Link{
		SortOrder: 0, LinkType: "普通网址", GroupName: "操作系统",
		Title: "银河麒麟 V10 Desktop", URL: "https://example.com/kylin", LibraryID: libID,
		Summary: &summary,
	})
	if err != nil {
		t.Fatalf("插入测试链接失败: %v", err)
	}
	if _, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "麒麟芯片介绍", URL: "https://example.com/chip", LibraryID: libID,
	}); err != nil {
		t.Fatalf("插入第二条链接失败: %v", err)
	}
	subTitle := "下载镜像"
	if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkSubLinks" ("LinkId","Url","Title","SortOrder") VALUES (?,?,?,?)`),
		linkID, "https://example.com/kylin-iso", subTitle, 0); err != nil {
		t.Fatalf("插入附属链接失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		q    string
		want int
	}{
		{"麒麟 桌面", 1},       // terms split across title + summary
		{"桌面 麒麟", 1},       // reversed order still hits
		{"Desktop 麒麟", 1},  // both in the title, any order
		{"麒麟 镜像", 1},       // second term only in the sub-link title
		{"麒麟", 2},          // single term unchanged
		{"麒麟 不存在的词", 0},    // AND: one missing term kills the match
		{"%", 0},           // single wildcard char stays escaped, no match-all
		{"麒麟 %", 0},        // escaping applies to every term
		{"  麒麟   桌面  ", 1}, // extra whitespace is just a separator
	}
	for _, tc := range cases {
		_, total, _, _, err := a.db.queryLinksClamped(LinkQuery{Q: tc.q, Page: 1, PageSize: 20}, true, publicMaxPageSize)
		if err != nil {
			t.Fatalf("搜索 %q 失败: %v", tc.q, err)
		}
		if total != tc.want {
			t.Errorf("搜索 %q 得 %d 条，期望 %d 条", tc.q, total, tc.want)
		}
	}
}

// Card title truncation: titles over 50 runes render the first 50
// plus an expand toggle; exactly-50 titles stay whole.
func TestLinkViewTitleTruncation(t *testing.T) {
	long := ""
	for i := 0; i < 60; i++ {
		long += "长"
	}
	v := toLinkView(LinkDto{Title: long}, langZhCN)
	if !v.TitleLong {
		t.Fatal("60 字标题应标记 TitleLong")
	}
	if got := len([]rune(v.TitleShort)); got != 51 { // 50 runes + …
		t.Fatalf("TitleShort 应为 50 字加省略号，实际 %d runes: %q", got, v.TitleShort)
	}
	exact := long[:len(long)-30] // 50 runes
	v = toLinkView(LinkDto{Title: exact}, langZhCN)
	if v.TitleLong || v.TitleShort != exact {
		t.Fatalf("50 字标题不应截断: long=%v short=%q", v.TitleLong, v.TitleShort)
	}
}
