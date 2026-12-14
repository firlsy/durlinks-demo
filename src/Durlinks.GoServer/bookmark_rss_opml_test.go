package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const sampleBookmarks = `<!DOCTYPE NETSCAPE-Bookmark-file-1>
<META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=UTF-8">
<TITLE>Bookmarks</TITLE>
<H1>Bookmarks</H1>
<DL><p>
    <DT><H3 ADD_DATE="1700000000">开发</H3>
    <DL><p>
        <DT><H3>前端</H3>
        <DL><p>
            <DT><A HREF="https://example.com/vue?a=1&amp;b=2" ADD_DATE="1700000100" ICON="data:image/png;base64,iVBORw0KGgo=">Vue &amp; 朋友</A>
            <DT><A HREF="javascript:alert(1)">书签脚本</A>
            <DT><A HREF="place:folder=1">智能文件夹</A>
        </DL><p>
        <DT><A HREF="https://example.com/go">Go</A>
    </DL><p>
    <DT><A HREF="https://root.example.com/"></A>
    <DT><A HREF="file:///etc/passwd">本地文件</A>
</DL><p>`

func TestParseBookmarksNestedAndSkips(t *testing.T) {
	res, err := parseBookmarks(strings.NewReader(sampleBookmarks))
	if err != nil {
		t.Fatal(err)
	}
	if res.total != 6 || len(res.links) != 3 || res.skippedNonHTTP != 3 {
		t.Fatalf("total=%d links=%d nonHTTP=%d", res.total, len(res.links), res.skippedNonHTTP)
	}
	vue := res.links[0]
	if vue.GroupName != "开发/前端" || vue.Title != "Vue & 朋友" || vue.URL != "https://example.com/vue?a=1&b=2" {
		t.Fatalf("vue = %+v", vue)
	}
	if vue.CreatedAt.Unix() != 1700000100 {
		t.Fatalf("ADD_DATE 未保留: %v", vue.CreatedAt)
	}
	if res.links[1].GroupName != "开发" {
		t.Fatalf("go group = %q", res.links[1].GroupName)
	}
	if res.links[2].GroupName != "" || res.links[2].Title != "root.example.com" {
		t.Fatalf("root = %+v", res.links[2])
	}
}

func TestParseBookmarksMalformedAndDegraded(t *testing.T) {
	// Unclosed tags, a folder name with the multi-value separator, a
	// userinfo URL and an over-long title must not crash or write bad data.
	long := strings.Repeat("长", 250)
	html := `<DL><DT><H3>工具,合集/子</H3><DL><DT><A HREF="https://user:pass@example.com/x">` + long + `</A><DT><A HREF="https://example.com/y">未闭合`
	res, err := parseBookmarks(strings.NewReader(html))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.links) != 2 {
		t.Fatalf("links=%d", len(res.links))
	}
	first := res.links[0]
	if strings.Contains(first.URL, "pass") || strings.Contains(first.GroupName, ",") {
		t.Fatalf("凭据/分隔符未处理: %+v", first)
	}
	if first.GroupName != "工具，合集／子" {
		t.Fatalf("group = %q", first.GroupName)
	}
	if len([]rune(first.Title)) > linkCapTitle {
		t.Fatalf("标题未截断: %d", len([]rune(first.Title)))
	}
	if res.degraded == 0 {
		t.Fatal("降级未计数")
	}
	// Garbage input parses to zero entries, no error, no panic.
	res, err = parseBookmarks(strings.NewReader("\x00\x01 not html <<<"))
	if err != nil || res.total != 0 {
		t.Fatalf("garbage: %+v %v", res, err)
	}
}

func uploadReq(t *testing.T, path, filename, content string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestImportBookmarksDedupeAndHiddenLibrary(t *testing.T) {
	a := newTestApp(t)
	libID := shSeedLib(t, a)
	hiddenID := shInsertLib(t, a, "隐藏库", 99, true)

	// Hidden library target is rejected.
	rec := httptest.NewRecorder()
	a.handleImportBookmarks(rec, uploadReq(t, "/api/admin/import/bookmarks?libraryId="+itoa(hiddenID), "b.html", sampleBookmarks))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("隐藏库应 400, got %d %s", rec.Code, rec.Body)
	}

	importOnce := func() map[string]any {
		rec := httptest.NewRecorder()
		a.handleImportBookmarks(rec, uploadReq(t, "/api/admin/import/bookmarks?libraryId="+itoa(libID), "b.html", sampleBookmarks))
		if rec.Code != http.StatusOK {
			t.Fatalf("导入失败 %d %s", rec.Code, rec.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := importOnce()
	if first["imported"] != float64(3) || first["skippedNonHTTP"] != float64(3) {
		t.Fatalf("first = %v", first)
	}
	second := importOnce()
	if second["imported"] != float64(0) || second["skipped"] != float64(3) {
		t.Fatalf("重复导入应全跳过: %v", second)
	}
	var group string
	if err := a.db.sql.QueryRow(`SELECT "GroupName" FROM "Links" WHERE "Url" LIKE 'https://example.com/vue%'`).Scan(&group); err != nil {
		t.Fatal(err)
	}
	if group != "开发/前端" {
		t.Fatalf("入库分组 = %q", group)
	}
}

func rssSeed(t *testing.T, a *App) (libID, hiddenLibID int) {
	t.Helper()
	libID = shSeedLib(t, a)
	hiddenLibID = shInsertLib(t, a, "隐藏库", 99, true)
	mk := func(title, url, group string, lib int, hidden bool, subState int, starred bool, clicks int, created time.Time) {
		res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links"
			("SortOrder","LinkType","GroupName","Title","Url","Summary","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","PendingTags","CheckStatus","CheckHttp","CheckError","LibraryId","IsStarred","StarredAt","ClickCount")
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`),
			1, "普通网址", group, title, url, "摘要 <b>&</b>", isoTime(created), int(ImportManual),
			a.db.BoolValue(hidden), a.db.BoolValue(false), subState, "", "ok", 200, "secret-probe-error", lib,
			a.db.BoolValue(starred), isoTime(created), clicks)
		if err != nil {
			t.Fatalf("seed %s: %v", title, err)
		}
		_ = res
	}
	now := time.Now()
	mk("最新<一>", "https://example.com/new?a=1&b=2", "开发/前端", libID, false, SubmissionNone, false, 0, now)
	mk("精选条", "https://example.com/star", "精选组", libID, false, SubmissionNone, true, 5, now.Add(-time.Hour))
	mk("热门条", "https://example.com/hot", "热门组", libID, false, SubmissionNone, false, 99, now.Add(-2*time.Hour))
	mk("隐藏条", "https://example.com/hidden", "组", libID, true, SubmissionNone, true, 100, now)
	mk("隐藏库条", "https://example.com/hiddenlib", "组", hiddenLibID, false, SubmissionNone, true, 100, now)
	mk("待审核条", "https://example.com/pending", "组", libID, false, SubmissionPending, true, 100, now)
	return libID, hiddenLibID
}

func getRSS(t *testing.T, a *App, path string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = "demo.example.com"
	a.handleRSS(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("RSS %s -> %d %s", path, rec.Code, rec.Body)
	}
	return rec, rec.Body.String()
}

func TestRSSFeedsVisibilityAndEscaping(t *testing.T) {
	a := newTestApp(t)
	rssSeed(t, a)

	rec, latest := getRSS(t, a, "/rss.xml")
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/rss+xml") {
		t.Fatalf("Content-Type = %q", ct)
	}
	if rec.Header().Get("ETag") == "" || !strings.Contains(rec.Header().Get("Cache-Control"), "max-age=300") {
		t.Fatalf("缓存头缺失: %v", rec.Header())
	}
	for _, want := range []string{"最新&lt;一&gt;", "https://example.com/new?a=1&amp;b=2", "摘要 &lt;b&gt;&amp;&lt;/b&gt;", "开发/前端", "精选条", "热门条"} {
		if !strings.Contains(latest, want) {
			t.Errorf("最新 feed 缺 %q", want)
		}
	}
	for _, banned := range []string{"隐藏条", "隐藏库条", "待审核条", "secret-probe-error", "clickCount", "99"} {
		if strings.Contains(latest, banned) {
			t.Errorf("最新 feed 泄露 %q", banned)
		}
	}
	// Latest first.
	if strings.Index(latest, "最新") > strings.Index(latest, "精选条") {
		t.Error("最新 feed 未按创建时间倒序")
	}

	_, featured := getRSS(t, a, "/rss.xml?featured=1")
	if !strings.Contains(featured, "精选条") || strings.Contains(featured, "热门条") || strings.Contains(featured, "隐藏条") {
		t.Errorf("精选 feed 口径错误:\n%s", featured)
	}
	_, hot := getRSS(t, a, "/rss.xml?hot=1")
	if !strings.Contains(hot, "热门条") || strings.Contains(hot, "最新") {
		t.Errorf("热门 feed 口径错误:\n%s", hot)
	}
	if strings.Index(hot, "热门条") > strings.Index(hot, "精选条") {
		t.Error("热门 feed 未按点击排序")
	}
	// Featured wins when both are present; junk params don't 500.
	_, both := getRSS(t, a, "/rss.xml?featured=1&hot=1&junk=%zz")
	if strings.Contains(both, "热门条") || !strings.Contains(both, "精选条") {
		t.Errorf("featured+hot 应精选优先:\n%s", both)
	}
	// ETag conditional request.
	etag := rec.Header().Get("ETag")
	rec2 := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/rss.xml", nil)
	req.Host = "demo.example.com"
	req.Header.Set("If-None-Match", etag)
	a.handleRSS(rec2, req)
	if rec2.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match 应 304, got %d", rec2.Code)
	}
}

const sampleOPML = `<?xml version="1.0" encoding="UTF-8"?>
<opml version="2.0"><head><title>订阅</title></head><body>
<outline text="技术"><outline text="博客">
<outline text="示例博客" title="示例博客" type="rss" xmlUrl="https://example.com/feed.xml" htmlUrl="https://example.com/blog"/>
<outline text="只有源" type="rss" xmlUrl="https://example.com/only.xml"/>
</outline></outline>
<outline text="根链接" type="link" htmlUrl="https://root.example.com/"/>
<outline text="脚本" type="link" htmlUrl="javascript:alert(1)"/>
</body></opml>`

func TestParseOPML(t *testing.T) {
	res, err := parseOPML(strings.NewReader(sampleOPML))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.links) != 3 || res.skippedNonHTTP != 1 || res.feedURLs != 1 {
		t.Fatalf("links=%d nonHTTP=%d feed=%d", len(res.links), res.skippedNonHTTP, res.feedURLs)
	}
	if res.links[0].GroupName != "技术/博客" || res.links[0].URL != "https://example.com/blog" {
		t.Fatalf("blog = %+v", res.links[0])
	}
	if res.links[1].URL != "https://example.com/only.xml" {
		t.Fatalf("xmlUrl 兜底失败: %+v", res.links[1])
	}
	if _, err := parseOPML(strings.NewReader("<html>no</html>")); err == nil {
		t.Fatal("非 OPML 应报错")
	}
	// Entity-expansion style payload: external entity must not resolve.
	evil := `<?xml version="1.0"?><!DOCTYPE opml [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><opml><body><outline text="&xxe;" htmlUrl="https://example.com/"/></body></opml>`
	res, err = parseOPML(strings.NewReader(evil))
	if err == nil && len(res.links) > 0 && strings.Contains(res.links[0].Title, "root:") {
		t.Fatal("XXE 被展开")
	}
}

func TestOPMLRoundTrip(t *testing.T) {
	a := newTestApp(t)
	libID, _ := rssSeed(t, a)

	// Export the visible library.
	rec := httptest.NewRecorder()
	a.handleExportOPML(rec, httptest.NewRequest(http.MethodGet, "/api/admin/export/opml?libraryId="+itoa(libID), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("导出失败 %d %s", rec.Code, rec.Body)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, ".opml") {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	exported := rec.Body.String()
	for _, want := range []string{`text="开发"`, `text="前端"`, "https://example.com/new?a=1&amp;b=2", "精选条"} {
		if !strings.Contains(exported, want) {
			t.Errorf("导出缺 %q", want)
		}
	}
	if strings.Contains(exported, "隐藏库条") || strings.Contains(exported, "待审核条") {
		t.Error("导出泄露隐藏库/待审核")
	}

	// Re-import into a fresh library: title/URL/group survive.
	lib2 := shInsertLib(t, a, "往返库", 50, false)
	rec2 := httptest.NewRecorder()
	a.handleImportOPML(rec2, uploadReq(t, "/api/admin/import/opml?libraryId="+itoa(lib2), "x.opml", exported))
	if rec2.Code != http.StatusOK {
		t.Fatalf("再导入失败 %d %s", rec2.Code, rec2.Body)
	}
	var title, group string
	if err := a.db.sql.QueryRow(a.db.Rebind(
		`SELECT "Title","GroupName" FROM "Links" WHERE "LibraryId" = ? AND "Url" LIKE 'https://example.com/new%'`), lib2).Scan(&title, &group); err != nil {
		t.Fatal(err)
	}
	if title != "最新<一>" || group != "开发/前端" {
		t.Fatalf("往返丢失: title=%q group=%q", title, group)
	}
	// Hidden library export target is rejected.
	hiddenID := shInsertLib(t, a, "又一隐藏库", 98, true)
	rec3 := httptest.NewRecorder()
	a.handleExportOPML(rec3, httptest.NewRequest(http.MethodGet, "/api/admin/export/opml?libraryId="+itoa(hiddenID), nil))
	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("隐藏库导出应 400, got %d", rec3.Code)
	}
}

// ---------- 四查修复回归 ----------

func TestBookmarkRootFolderStripped(t *testing.T) {
	html := `<DL><DT><H3>书签栏</H3><DL><DT><H3>开发</H3><DL><DT><A HREF="https://example.com/a">A</A></DL><DT><A HREF="https://example.com/b">B</A></DL>` +
		`<DT><H3>Other Bookmarks</H3><DL><DT><A HREF="https://example.com/c">C</A></DL>` +
		`<DT><H3>我的收藏</H3><DL><DT><A HREF="https://example.com/d">D</A></DL></DL>`
	res, err := parseBookmarks(strings.NewReader(html))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"开发", "", "", "我的收藏"}
	if len(res.links) != len(want) {
		t.Fatalf("links=%d", len(res.links))
	}
	for i, w := range want {
		if res.links[i].GroupName != w {
			t.Errorf("link %d group=%q want %q", i, res.links[i].GroupName, w)
		}
	}
	// Only the first level strips: a user folder named 书签栏 deeper stays.
	html2 := `<DL><DT><H3>工作</H3><DL><DT><H3>书签栏</H3><DL><DT><A HREF="https://example.com/e">E</A></DL></DL></DL>`
	res, err = parseBookmarks(strings.NewReader(html2))
	if err != nil || len(res.links) != 1 || res.links[0].GroupName != "工作/书签栏" {
		t.Fatalf("深层同名不应剥: %+v %v", res, err)
	}
	// OPML folders are the user's own structure: no stripping.
	opml := `<opml><body><outline text="书签栏"><outline text="X" htmlUrl="https://example.com/x"/></outline></body></opml>`
	res, err = parseOPML(strings.NewReader(opml))
	if err != nil || len(res.links) != 1 || res.links[0].GroupName != "书签栏" {
		t.Fatalf("OPML 不应剥根: %+v %v", res, err)
	}
}

func TestParseDeepNestingBounded(t *testing.T) {
	// 3万层嵌套 DL：frames 封顶、token 上限内，不崩不超时。
	var b strings.Builder
	b.WriteString("<DL>")
	for i := 0; i < 30000; i++ {
		b.WriteString("<DT><H3>层</H3><DL>")
	}
	b.WriteString(`<DT><A HREF="https://example.com/deep">深</A>`)
	res, err := parseBookmarks(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.links) != 1 {
		t.Fatalf("links=%d", len(res.links))
	}
	if n := len(strings.Split(res.links[0].GroupName, "/")); n > maxFolderDepth {
		t.Fatalf("分组层级未封顶: %d", n)
	}
	// OPML 同理：3万层 outline。
	b.Reset()
	b.WriteString("<opml><body>")
	for i := 0; i < 30000; i++ {
		b.WriteString(`<outline text="层">`)
	}
	b.WriteString(`<outline text="深" htmlUrl="https://example.com/deep2"/>`)
	res, err = parseOPML(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.links) != 1 {
		t.Fatalf("opml links=%d", len(res.links))
	}
	// 超 10000 条整单拒绝。
	b.Reset()
	b.WriteString("<DL>")
	for i := 0; i < maxBookmarkEntries+1; i++ {
		b.WriteString(`<DT><A HREF="https://example.com/` + itoa(i) + `">x</A>`)
	}
	b.WriteString("</DL>")
	if _, err := parseBookmarks(strings.NewReader(b.String())); err == nil {
		t.Fatal("超上限应报错")
	}
}

func TestOPMLCreatedWindowAndFeedCount(t *testing.T) {
	opml := `<opml><body>` +
		`<outline text="未来" htmlUrl="https://example.com/future" created="Fri, 01 Jan 9999 00:00:00 +0000"/>` +
		`<outline text="正常" htmlUrl="https://example.com/ok" created="Mon, 02 Jan 2023 15:04:05 +0000"/>` +
		`<outline text="坏源" type="rss" xmlUrl="javascript:alert(1)"/>` +
		`</body></opml>`
	res, err := parseOPML(strings.NewReader(opml))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.links) != 2 || res.feedURLs != 0 {
		t.Fatalf("links=%d feed=%d", len(res.links), res.feedURLs)
	}
	if !res.links[0].CreatedAt.IsZero() {
		t.Fatalf("未来 created 未忽略: %v", res.links[0].CreatedAt)
	}
	if res.links[1].CreatedAt.Year() != 2023 {
		t.Fatalf("正常 created 丢失: %v", res.links[1].CreatedAt)
	}
	if res.degraded == 0 {
		t.Fatal("异常时间未计 degraded")
	}
}

func TestTruncatedAndSelfClosing(t *testing.T) {
	// 自闭合 <A/> 收录；截断尾部标记 truncated。
	res, err := parseBookmarks(strings.NewReader(`<DL><DT><A HREF="https://example.com/self"/><DT><A HREF="https://example.com/tail">未闭合`))
	if err != nil || len(res.links) != 2 || !res.truncated {
		t.Fatalf("selfclosing/truncated: %+v %v", res, err)
	}
	res, err = parseOPML(strings.NewReader(`<opml><body><outline text="A" htmlUrl="https://example.com/a"/><outline text="坏`))
	if err != nil || len(res.links) != 1 || !res.truncated {
		t.Fatalf("opml truncated: %+v %v", res, err)
	}
	// pendingFolder 错位防护：H3 后隔了锚点，后续 DL 不继承该文件夹。
	res, err = parseBookmarks(strings.NewReader(
		`<DL><DT><H3>错位夹</H3><DT><A HREF="https://example.com/1">一</A><DL><DT><A HREF="https://example.com/2">二</A></DL></DL>`))
	if err != nil || len(res.links) != 2 || res.links[1].GroupName != "" {
		t.Fatalf("pendingFolder 错位: %+v %v", res, err)
	}
}

func TestImportSortOrderOffsetAndStrictLibraryID(t *testing.T) {
	a := newTestApp(t)
	libID := shSeedLib(t, a)
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links"
		("SortOrder","LinkType","GroupName","Title","Url","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","PendingTags","LibraryId")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`),
		41, "普通网址", "组", "存量", "https://example.com/old", isoTime(time.Now()), int(ImportManual),
		a.db.BoolValue(false), a.db.BoolValue(false), SubmissionNone, "", libID); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	a.handleImportBookmarks(rec, uploadReq(t, "/api/admin/import/bookmarks?libraryId="+itoa(libID), "b.html", sampleBookmarks))
	if rec.Code != http.StatusOK {
		t.Fatalf("导入失败 %d %s", rec.Code, rec.Body)
	}
	var minSort int
	if err := a.db.sql.QueryRow(`SELECT MIN("SortOrder") FROM "Links" WHERE "Url" LIKE 'https://example.com/vue%'`).Scan(&minSort); err != nil {
		t.Fatal(err)
	}
	if minSort <= 41 {
		t.Fatalf("SortOrder 未偏移: %d", minSort)
	}
	// libraryId 非法值 400，不回退默认库（导入+导出）。
	rec = httptest.NewRecorder()
	a.handleImportBookmarks(rec, uploadReq(t, "/api/admin/import/bookmarks?libraryId=abc", "b.html", sampleBookmarks))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("libraryId=abc 导入应 400, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	a.handleExportOPML(rec, httptest.NewRequest(http.MethodGet, "/api/admin/export/opml?libraryId=abc", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("libraryId=abc 导出应 400, got %d", rec.Code)
	}
	// 不存在/已删除库导出 400。
	rec = httptest.NewRecorder()
	a.handleExportOPML(rec, httptest.NewRequest(http.MethodGet, "/api/admin/export/opml?libraryId=999999", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("不存在库导出应 400, got %d", rec.Code)
	}
	// 解析信号量占用时 409。
	bookmarkParseSem <- struct{}{}
	rec = httptest.NewRecorder()
	a.handleImportBookmarks(rec, uploadReq(t, "/api/admin/import/bookmarks?libraryId="+itoa(libID), "b.html", sampleBookmarks))
	<-bookmarkParseSem
	if rec.Code != http.StatusConflict {
		t.Fatalf("并发解析应 409, got %d", rec.Code)
	}
}

func TestOPMLExportExcludesHidden(t *testing.T) {
	a := newTestApp(t)
	libID, _ := rssSeed(t, a)
	rec := httptest.NewRecorder()
	a.handleExportOPML(rec, httptest.NewRequest(http.MethodGet, "/api/admin/export/opml?libraryId="+itoa(libID), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("导出失败 %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "隐藏条") || strings.Contains(body, "example.com/hidden") {
		t.Error("隐藏链接被导出，往返会复活")
	}
	if rec.Header().Get("X-Export-Count") == "" || rec.Header().Get("X-Export-Truncated") != "" {
		t.Fatalf("导出头异常: %v", rec.Header())
	}
}

func TestRSSHeadWeakETagAndUserinfo(t *testing.T) {
	a := newTestApp(t)
	libID, _ := rssSeed(t, a)
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links"
		("SortOrder","LinkType","GroupName","Title","Url","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","PendingTags","LibraryId")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`),
		1, "普通网址", "组", "带凭据", "https://user:secretpass@example.com/cred", isoTime(time.Now()), int(ImportManual),
		a.db.BoolValue(false), a.db.BoolValue(false), SubmissionNone, "", libID); err != nil {
		t.Fatal(err)
	}
	rec, body := getRSS(t, a, "/rss.xml")
	if strings.Contains(body, "secretpass") || !strings.Contains(body, "https://example.com/cred") {
		t.Errorf("RSS userinfo 未剥除:\n%s", body)
	}
	if rec.Header().Get("Vary") != "Host" || rec.Header().Get("Last-Modified") == "" {
		t.Fatalf("Vary/Last-Modified 异常: %v", rec.Header())
	}
	etag := rec.Header().Get("ETag")
	// 弱校验 + 列表形式 If-None-Match。
	rec2 := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/rss.xml", nil)
	req.Host = "demo.example.com"
	req.Header.Set("If-None-Match", `"other", W/`+etag)
	a.handleRSS(rec2, req)
	if rec2.Code != http.StatusNotModified {
		t.Fatalf("弱 ETag 应 304, got %d", rec2.Code)
	}
	// HEAD：有头无体。
	rec3 := httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodHead, "/rss.xml", nil)
	req.Host = "demo.example.com"
	a.handleRSS(rec3, req)
	if rec3.Code != http.StatusOK || rec3.Body.Len() != 0 || rec3.Header().Get("Content-Length") == "" {
		t.Fatalf("HEAD 异常: %d body=%d headers=%v", rec3.Code, rec3.Body.Len(), rec3.Header())
	}
	// 热门/精选不发 Last-Modified。
	rec4, _ := getRSS(t, a, "/rss.xml?hot=1")
	if rec4.Header().Get("Last-Modified") != "" {
		t.Fatal("热门 feed 不应发 Last-Modified")
	}
}
