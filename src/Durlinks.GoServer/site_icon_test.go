package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// 26px 的方格用 180x180 的 apple-touch-icon 比 16x16 的 .ico 清楚，向量图更好；
// 候选顺序错了就会出现「明明有高清图标，列表里却是糊的」。
func TestParseIconCandidatesOrder(t *testing.T) {
	base := mustParseURL(t, "https://example.com/some/page.html")
	page := `<html><head>
		<link rel="icon" href="/favicon.ico" sizes="16x16">
		<link rel="shortcut icon" href="//cdn.example.com/icon.png" type="image/png" sizes="64x64">
		<link rel="apple-touch-icon" sizes="180x180" href="/apple-touch-icon.png">
		<link rel="icon" type="image/svg+xml" href="../assets/logo.svg">
		<link rel="stylesheet" href="/site.css">
		<link rel="icon" href="data:image/png;base64,AAAA">
	</head></html>`

	got := parseIconCandidates(page, base)
	if len(got) != 4 {
		t.Fatalf("应解析出 4 个候选（样式表与 data URI 不算），实际 %d：%v", len(got), got)
	}
	// 顺序：向量 → 180x180 apple-touch → 64x64 png → 16x16 ico
	want := []string{
		"https://example.com/assets/logo.svg",
		"https://example.com/apple-touch-icon.png",
		"https://cdn.example.com/icon.png",
		"https://example.com/favicon.ico",
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("候选顺序第 %d 个应为 %s，实际 %s（全部：%v）", i+1, want[i], got[i], got)
		}
	}
	for _, u := range got {
		if strings.HasPrefix(u, "data:") || strings.HasSuffix(u, "site.css") {
			t.Fatalf("候选里混入了非图标地址：%s", u)
		}
	}
}

// URL 无效（协议不支持 / 缺主机 / 空值）不能发请求：既省一次无意义的外网访问，
// 也避免把 magnet、ed2k 这类链接当网页去抓。
func TestIconTargetURLRejectsNonWebLinks(t *testing.T) {
	for _, raw := range []string{
		"", "   ", "magnet:?xt=urn:btih:abc", "thunder://QUFodHRwOi8v", "ed2k://|file|x|",
		"ftp://example.com/a.zip", "javascript:alert(1)", "https://",
	} {
		if _, ok := iconTargetURL(raw); ok {
			t.Fatalf("%q 不应被当成可取图标的网页", raw)
		}
	}
	if u, ok := iconTargetURL("example.com/path"); !ok || u.String() != "https://example.com/path" {
		t.Fatalf("无协议地址应补成 https，实际 %v %v", u, ok)
	}
	// 多行 URL 字段用第一行，和行本身指向的地址一致
	u, ok := iconTargetURL("https://a.example.com/x\nhttps://b.example.com/y")
	if !ok || !strings.HasPrefix(u.String(), "https://a.example.com/") {
		t.Fatalf("多行 URL 应取第一行，实际 %v %v", u, ok)
	}
}

// 不少站点对不存在的 favicon.ico 回 200 + 一张 HTML 错误页；只看状态码会把 HTML
// 存成图标，列表里就是一个破图方块。
func TestIconBytesAreImage(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n0000000000000000")
	if !iconBytesAreImage(png, "image/png") {
		t.Fatal("PNG magic 应识别为图片")
	}
	if !iconBytesAreImage([]byte("\x00\x00\x01\x00\x01\x00"), "image/x-icon") {
		t.Fatal("ICO magic 应识别为图片")
	}
	if !iconBytesAreImage([]byte("<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>"), "image/svg+xml") {
		t.Fatal("SVG 应识别为图片")
	}
	if iconBytesAreImage([]byte("<!doctype html><html><body>404</body></html>"), "text/html") {
		t.Fatal("HTML 错误页不能当图标")
	}
	if iconBytesAreImage([]byte("<!doctype html><html></html>"), "image/png") {
		t.Fatal("声明成 image/png 的 HTML 也不能当图标")
	}
	if iconBytesAreImage([]byte{}, "image/png") {
		t.Fatal("空响应不能当图标")
	}
}

// 端到端：页面里声明了图标 → 保存的就是那个绝对地址；页面没有声明时退回
// /favicon.ico，且真的拿到图片字节才算成功。
func TestResolveSiteIconFromPageAndFallback(t *testing.T) {
	siteIconCache.Reset()
	withPlainHTTPClient(t)

	var iconHits int
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><link rel="icon" type="image/png" href="/media/icon-64.png"></head><body>x</body></html>`))
	})
	mux.HandleFunc("/media/icon-64.png", func(w http.ResponseWriter, r *http.Request) {
		iconHits++
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 32)))
	})
	// 没有声明图标的站点：/favicon.ico 才是真的
	mux.HandleFunc("/plain", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>no icon link</title></head><body>x</body></html>`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	a := &App{}
	res := a.resolveSiteIcon(t.Context(), srv.URL+"/")
	if !res.ok() {
		t.Fatalf("页面声明了图标却解析失败：%+v", res)
	}
	if res.URL != srv.URL+"/media/icon-64.png" {
		t.Fatalf("应保存图标绝对地址，实际 %s", res.URL)
	}
	if iconHits != 1 {
		t.Fatalf("图标应只抓一次，实际 %d 次", iconHits)
	}

	// 同一主机的第二次解析走缓存，不再出网
	iconHits = 0
	if again := a.resolveSiteIcon(t.Context(), srv.URL+"/whatever"); !again.ok() || again.URL != res.URL {
		t.Fatalf("同主机应命中缓存，实际 %+v", again)
	}
	if iconHits != 0 {
		t.Fatalf("缓存命中不应再抓图标，实际抓了 %d 次", iconHits)
	}

	// 页面没有 icon 声明、favicon.ico 也是 404 → 没有图标，交给占位。
	// 清缓存：主机级缓存（含成功结果）是刻意设计的，不清就还是上一个页面的图标。
	siteIconCache.Reset()
	res = a.resolveSiteIcon(t.Context(), srv.URL+"/plain")
	if res.Status != iconNone || res.URL != "" {
		t.Fatalf("没有可用图标时应返回 none，实际 %+v", res)
	}
}

// 超时不能一直占着 goroutine，也不能把上次的图标当成这次的结果。
func TestResolveSiteIconTimeout(t *testing.T) {
	siteIconCache.Reset()
	withPlainHTTPClient(t)

	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-time.After(3 * time.Second):
		}
	}))
	defer srv.Close()
	defer close(block)

	start := time.Now()
	res := (&App{}).resolveSiteIcon(t.Context(), srv.URL)
	if res.ok() {
		t.Fatalf("站点不响应时不应返回图标：%+v", res)
	}
	if elapsed := time.Since(start); elapsed > iconFetchTimeout+2*time.Second {
		t.Fatalf("解析应在预算内放弃，实际耗时 %v", elapsed)
	}
}

// 图标写回必须按「当前 URL」做条件：解析期间用户改了链接地址，这次的结果就属于
// 一个已经不在行上的页面，不能覆盖。
func TestSaveLinkIconRespectsCurrentURL(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "图标测试", URL: "https://example.com/page", LibraryID: libID,
	})
	if err != nil {
		t.Fatalf("插入测试链接失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	a.saveLinkIcon(id, "https://example.com/page", "https://example.com/favicon.ico")
	items, _, err := a.db.queryLinks(LinkQuery{ID: id, Page: 1, PageSize: 10}, false)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(items) != 1 || items[0].IconURL != "https://example.com/favicon.ico" {
		t.Fatalf("图标未写入（或未随列表返回）：%+v", items)
	}

	// URL 已经不同：这次结果必须丢掉
	a.saveLinkIcon(id, "https://example.com/old-page", "https://cdn.example.com/wrong.png")
	items, _, err = a.db.queryLinks(LinkQuery{ID: id, Page: 1, PageSize: 10}, false)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if items[0].IconURL != "https://example.com/favicon.ico" {
		t.Fatalf("过期解析结果覆盖了新图标：%s", items[0].IconURL)
	}
}

// 只有换站点才算图标失效；同站点的编辑（改标题、补摘要）不该把图标清掉。
func TestSameSite(t *testing.T) {
	cases := []struct {
		oldURL, newURL string
		want           bool
	}{
		{"https://example.com/a", "https://www.example.com/b", true},
		{"https://example.com/a\nhttps://other.com/b", "https://example.com/c", true},
		{"https://example.com/a", "https://example.org/a", false},
		{"", "https://example.com/a", false},
	}
	for _, c := range cases {
		if got := sameSite(c.oldURL, c.newURL); got != c.want {
			t.Fatalf("sameSite(%q, %q)=%v，期望 %v", c.oldURL, c.newURL, got, c.want)
		}
	}
}

// 已经拿到图标的行不该再被「补图标」抓一遍。
func TestIconCandidatesSkipRowsWithIcon(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	withIcon, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "有图标", URL: "https://a.example.com/", LibraryID: libID,
	})
	if err != nil {
		t.Fatal(err)
	}
	noIcon, err := a.insertLink(tx, &Link{
		SortOrder: 2, LinkType: "普通网址", GroupName: "未分类",
		Title: "没图标", URL: "https://b.example.com/", LibraryID: libID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	a.saveLinkIcon(withIcon, "https://a.example.com/", "https://a.example.com/favicon.ico")

	targets, err := a.iconCandidates(nil, "all", 100, true)
	if err != nil {
		t.Fatalf("取候选失败: %v", err)
	}
	for _, tg := range targets {
		if tg.ID == withIcon {
			t.Fatalf("已有图标的行不应进入补图标队列")
		}
	}
	found := false
	for _, tg := range targets {
		if tg.ID == noIcon {
			found = true
		}
	}
	if !found {
		t.Fatalf("缺图标的行应进入补图标队列")
	}
}

// ---------- helpers ----------

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("解析 URL 失败: %v", err)
	}
	return u
}

// withPlainHTTPClient lets the tests talk to an httptest server on loopback: the
// production client refuses non-public addresses by design.
func withPlainHTTPClient(t *testing.T) {
	t.Helper()
	prev := iconHTTPClient
	iconHTTPClient = &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(func() {
		iconHTTPClient = prev
		siteIconCache.Reset()
	})
}
