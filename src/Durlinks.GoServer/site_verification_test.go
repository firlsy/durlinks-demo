package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The screenshot that triggered this work: a link whose site sits behind a
// security-verification interstitial. The fetched page is the challenge, so
// the model used to recognize the row as "安全验证". The challenge page must
// be detected and dropped, and the model must answer from its own knowledge
// of the site instead.

func TestIsSecurityVerification(t *testing.T) {
	cases := []struct {
		name string
		html string
		want bool
	}{
		{"cloudflare-interstitial", `<html><head><title>Just a moment...</title></head><body>Checking your browser</body></html>`, true},
		{"chinese-challenge", `<html><head><title>安全验证</title><meta name="description" content="请完成安全验证后继续访问"></head></html>`, true},
		{"captcha-title", `<html><head><title>人机验证 - 请滑动完成验证</title></head></html>`, true},
		{"waf-vendor-title", `<html><head><title>Attention Required! | Cloudflare</title></head></html>`, true},
		{"normal-page", `<html><head><title>夸克号</title><meta name="description" content="夸克网盘影视资源聚合。"></head></html>`, false},
		// A normal article may mention a vendor in its long description; only
		// the short fields (title/site name/heading) count for vendor names.
		{"article-about-cloudflare", `<html><head><title>CDN 入门指南</title><meta name="description" content="介绍 Cloudflare 等 CDN 的工作原理与配置方法。"></head></html>`, false},
		{"nil-meta", ``, false},
	}
	for _, c := range cases {
		var m *pageMeta
		if c.html != "" {
			parsed := parsePageMeta(c.html)
			m = &parsed
		}
		if got := m.isSecurityVerification(); got != c.want {
			t.Errorf("%s: isSecurityVerification() = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestLooksLikeVerificationText(t *testing.T) {
	for _, s := range []string{"安全验证", "Just a moment...", "请完成人机验证", "Cloudflare 验证码"} {
		if !looksLikeVerificationText(s) {
			t.Errorf("looksLikeVerificationText(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"", "夸克网盘", "本地 AI 提示词管理工具"} {
		if looksLikeVerificationText(s) {
			t.Errorf("looksLikeVerificationText(%q) = true, want false", s)
		}
	}
}

// With the challenge page detected, the model receives no page source and must
// describe the site from its own knowledge; the row keeps the normal data
// shape so the import flow consumes it unchanged.
func TestParseLinksSiteKnowledgeOnVerification(t *testing.T) {
	withPageMetaStub(t, `<html><head><title>安全验证</title>
		<meta name="description" content="请完成安全验证后继续访问"></head></html>`)

	var llmBody []byte
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"title\":\"夸克网盘\",\"linkType\":\"网盘\",\"groupName\":\"网盘资源\",\"platform\":\"Web\",\"tags\":[\"网盘\",\"云存储\"],\"summary\":\"夸克网盘是夸克推出的云存储与文件分享服务。\"}"}}]}`))
	}))
	defer llm.Close()

	a := newTestApp(t)
	id := insertTestLlmConfig(t, a, llm.URL+"/v1", "k")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "LlmConfigs" SET "MaxRetries" = 0 WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/admin/import/links/parse",
		strings.NewReader(`{"text":"https://pan.quark-verify.example/s/abc123"}`))
	rec := httptest.NewRecorder()
	a.handleParseLinks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("响应不是数组: %v (%s)", err, rec.Body.String())
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	item := items[0]
	if got, _ := item["title"].(string); got != "夸克网盘" {
		t.Errorf("title = %q, want AI 站点知识结果", got)
	}
	if got, _ := item["summary"].(string); !strings.Contains(got, "云存储") {
		t.Errorf("summary = %q, want AI 查询到的站点用途", got)
	}
	if recognized, _ := item["recognized"].(bool); !recognized {
		t.Error("AI 站点知识识别成功时 recognized 应为 true")
	}
	if got, _ := item["summaryFrom"].(string); got != "ai" {
		t.Errorf("summaryFrom = %q, want ai（站点用途来自模型知识）", got)
	}
	// The prompt must not carry the challenge page's source block (its title /
	// description), and must tell the model the site is behind a verification.
	// Note: the hint rule itself mentions "网页源码信息", so assert on the block
	// header and the page's own description text instead.
	body := string(llmBody)
	if strings.Contains(body, "抓取自该链接的页面") {
		t.Error("验证页内容不应作为网页源码信息发给模型")
	}
	if strings.Contains(body, "请完成安全验证后继续访问") {
		t.Error("验证页描述不应出现在提示词中")
	}
	if !strings.Contains(body, "安全验证") {
		t.Error("提示词应说明该链接启用了安全验证")
	}
}

// Even if the model echoes the challenge wording, it must never be stored:
// the title falls back to the domain and the verification summary is dropped.
func TestParseLinksVerificationWordingIsScrubbed(t *testing.T) {
	withPageMetaStub(t, `<html><head><title>Just a moment...</title></head></html>`)

	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"title\":\"安全验证\",\"summary\":\"该页面需要完成安全验证后才能访问。\"}"}}]}`))
	}))
	defer llm.Close()

	a := newTestApp(t)
	id := insertTestLlmConfig(t, a, llm.URL+"/v1", "k")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "LlmConfigs" SET "MaxRetries" = 0 WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/admin/import/links/parse",
		strings.NewReader(`{"text":"https://echo-verify.example/x"}`))
	rec := httptest.NewRecorder()
	a.handleParseLinks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("响应不是数组: %v", err)
	}
	if got, _ := items[0]["title"].(string); looksLikeVerificationText(got) {
		t.Errorf("title = %q, 验证页措辞不应写入标题", got)
	}
	if got, _ := items[0]["summary"].(string); looksLikeVerificationText(got) {
		t.Errorf("summary = %q, 验证页措辞不应写入摘要", got)
	}
}

// Without an LLM the task path fills rows from page metadata; a challenge page
// must be skipped there too, leaving the fallback title instead of "安全验证".
func TestRecognizeTaskLineDropsVerificationMetaWithoutLLM(t *testing.T) {
	withPageMetaStub(t, `<html><head><title>安全验证</title>
		<meta name="description" content="请完成安全验证后继续访问"></head></html>`)
	a := newTestApp(t)

	item := a.recognizeTaskLine(context.Background(), nil, "https://blocked-verify.example/download")
	if looksLikeVerificationText(item.Title) || looksLikeVerificationText(item.Summary) {
		t.Errorf("验证页内容不应进入任务行: %+v", item)
	}
	// P3-5 (global review 2026-12-10): the fallback is the full URL, not
	// the bare domain — the intent (no verification text) is unchanged.
	if item.Title != "https://blocked-verify.example/download" {
		t.Errorf("title = %q, want 完整 URL 回退", item.Title)
	}
	if item.Summary != "" {
		t.Errorf("summary = %q, want 空（无可信来源）", item.Summary)
	}
}
