package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Download direct links return no usable page (a "Thanks for downloading"
// trigger page, a binary, or nothing at all). Recognition must then infer
// from the URL itself instead of echoing the thank-you page or giving up.

// mockRecognizeLLM captures the prompt and answers with canned JSON.
func mockRecognizeLLM(t *testing.T, content string) (srv *httptest.Server, prompt *string) {
	t.Helper()
	var mu sync.Mutex
	captured := ""
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = string(body)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + jsonString(content) + `}}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &captured
}

func jsonString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func TestRecognizeDownloadInterstitialFallsBackToURL(t *testing.T) {
	a := newTestApp(t)
	srv, prompt := mockRecognizeLLM(t, `{"title":"Visual Studio Code Windows 版安装包","linkType":"下载直链","groupName":"开发工具","platform":"Windows","tags":["VS Code"],"summary":"点击下载 VS Code Windows 稳定版安装包"}`)
	insertTestLlmConfig(t, a, srv.URL, "k")
	cfg, err := a.defaultLLMConfig()
	if err != nil || cfg == nil {
		t.Fatalf("取模型配置失败: %v", err)
	}

	rawURL := "https://code.visualstudio.com/thank-you?dv=win&build=stable"
	// Seed the page cache with the thank-you page the real fetch returns.
	pageMetaCache.Put(strings.ToLower(rawURL), &pageMeta{
		Title:       "Thanks for downloading",
		Description: "Thanks for downloading Visual Studio Code. Get started with setup guides, tutorials, and the documentation.",
	})

	info := a.recognizeLink(context.Background(), cfg, rawURL)
	if !info.Recognized {
		t.Fatalf("应识别成功，实际 %+v", info)
	}
	if info.Title != "Visual Studio Code Windows 版安装包" || info.LinkType != "下载直链" || info.Platform != "Windows" {
		t.Errorf("识别结果 = %+v", info)
	}
	if !strings.Contains(*prompt, "根据 URL 本身推断") {
		t.Errorf("提示词应要求按 URL 推断，实际未包含")
	}
	if strings.Contains(*prompt, "Get started with setup guides") {
		t.Errorf("感谢页内容不应进提示词")
	}
	if info.SummaryFrom != "ai" {
		t.Errorf("SummaryFrom = %q, want ai（URL 推断）", info.SummaryFrom)
	}
}

// A magnet link has no page at all: same URL-inference path (dn= carries
// the name), and a model that still echoes thank-you wording gets blanked.
func TestRecognizeNoPageInfersFromURLAndGuardsEcho(t *testing.T) {
	a := newTestApp(t)
	srv, prompt := mockRecognizeLLM(t, `{"title":"Thanks for downloading","linkType":"磁力","groupName":"","platform":"","tags":[],"summary":"Thanks for downloading this file"}`)
	insertTestLlmConfig(t, a, srv.URL, "k")
	cfg, err := a.defaultLLMConfig()
	if err != nil || cfg == nil {
		t.Fatalf("取模型配置失败: %v", err)
	}

	info := a.recognizeLink(context.Background(), cfg, "magnet:?xt=urn:btih:0123456789abcdef&dn=Ubuntu-24.04.iso")
	if !strings.Contains(*prompt, "根据 URL 本身推断") {
		t.Errorf("无页面时提示词应要求按 URL 推断")
	}
	if info.Title != "" || info.Summary != "" {
		t.Errorf("感谢页回声应被清空，实际 title=%q summary=%q", info.Title, info.Summary)
	}
	if info.LinkType != "磁力" {
		t.Errorf("linkType 应保留模型判断，实际 %q", info.LinkType)
	}
}

func TestIsDownloadInterstitial(t *testing.T) {
	cases := []struct {
		meta *pageMeta
		want bool
	}{
		{&pageMeta{Title: "Thanks for downloading"}, true},
		{&pageMeta{Title: "Thank you for downloading Visual Studio Code"}, true},
		{&pageMeta{Title: "感谢下载", Description: "下载即将开始"}, true},
		{&pageMeta{Title: "Download Visual Studio Code - Mac, Linux, Windows"}, false},
		{&pageMeta{Title: "Visual Studio Code - Code Editing. Redefined", Description: "Free. Built on open source."}, false},
		{&pageMeta{Title: "软件下载中心", Description: "提供常用软件的官方下载链接与更新日志"}, false},
		// Weak phrases in the description alone must not condemn a real
		// product page (download manager describing its own feature).
		{&pageMeta{Title: "极速下载管理器", Description: "支持查看正在下载的任务进度，感谢下载使用本软件"}, false},
		{&pageMeta{Title: "正在下载", Description: "文件马上就好"}, true},
		{nil, false},
	}
	for i, c := range cases {
		if got := c.meta.isDownloadInterstitial(); got != c.want {
			t.Errorf("case %d: isDownloadInterstitial = %v, want %v (%+v)", i, got, c.want, c.meta)
		}
	}
}
