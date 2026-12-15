package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRecognizeVSCodeThankYouWithoutModelUsesLocalInference(t *testing.T) {
	a := newTestApp(t)
	cases := []struct {
		url      string
		title    string
		platform string
	}{
		{"https://code.visualstudio.com/thank-you?dv=win&build=stable", "Visual Studio Code（Windows 版）", "Windows"},
		{"https://code.visualstudio.com/thank-you?dv=linux64_deb&build=stable", "Visual Studio Code（Linux .deb 版）", "Linux"},
	}
	for _, c := range cases {
		item := a.recognizeTaskLine(context.Background(), nil, c.url)
		if !item.Recognized {
			t.Fatalf("%s 无模型时应本地推断成功，实际 %+v", c.url, item)
		}
		if item.Title != c.title || item.Platform != c.platform || item.LinkType != "下载直链" {
			t.Errorf("%s 推断结果 = %+v，want title=%q platform=%q", c.url, item, c.title, c.platform)
		}
		if item.GroupName != "开发工具" || !strings.Contains(item.Summary, "官方下载") {
			t.Errorf("%s 分组/摘要不合理：%+v", c.url, item)
		}
		if !strings.Contains(item.Reason, "本地推断") {
			t.Errorf("%s Reason 应注明本地推断，实际 %q", c.url, item.Reason)
		}
	}
}

func TestRecognizeVSCodeThankYouModelFailureUsesLocalInference(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"chat_completions_disabled: use /v1/responses instead; api_key=sk-secretvalue123456"}}`))
	}))
	defer srv.Close()

	a := newTestApp(t)
	id := insertTestLlmConfig(t, a, srv.URL+"/v1", "k")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "LlmConfigs" SET "MaxRetries" = 0 WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}
	cfg, err := a.defaultLLMConfig()
	if err != nil || cfg == nil {
		t.Fatalf("取模型配置失败: %v", err)
	}
	rawURL := "https://code.visualstudio.com/thank-you?dv=linux64_deb&build=stable"
	pageMetaCache.Put(strings.ToLower(rawURL), &pageMeta{Title: "Thanks for downloading Visual Studio Code"})

	info := a.recognizeLink(context.Background(), cfg, rawURL)
	if !info.Recognized || info.Title != "Visual Studio Code（Linux .deb 版）" {
		t.Fatalf("模型失败时应本地推断成功，实际 %+v", info)
	}
	if info.SummaryFrom != "local" || !strings.Contains(info.Reason, "本地推断") {
		t.Errorf("应注明本地推断，实际 SummaryFrom=%q Reason=%q", info.SummaryFrom, info.Reason)
	}
	if !strings.Contains(info.Reason, "chat_completions_disabled") {
		t.Errorf("Reason 应带上游 message，实际 %q", info.Reason)
	}
	if strings.Contains(info.Reason, "sk-secretvalue") {
		t.Errorf("Reason 未脱敏：%q", info.Reason)
	}
}

func TestRecognizeGenericThankYouWithoutModelUsesLocalInference(t *testing.T) {
	a := newTestApp(t)
	item := a.recognizeTaskLine(context.Background(), nil, "https://downloads.example.com/widget-pro/thank-you?os=darwin_arm64&build=insider")
	if !item.Recognized {
		t.Fatalf("通用 thank-you 应本地推断成功，实际 %+v", item)
	}
	if item.Title != "Widget Pro（macOS Apple Silicon Insider 版）" || item.Platform != "Mac" || item.LinkType != "下载直链" {
		t.Errorf("通用推断结果不合理：%+v", item)
	}
	if !strings.Contains(item.Reason, "本地推断") {
		t.Errorf("Reason 应注明本地推断，实际 %q", item.Reason)
	}
}

func TestParseLinksVSCodeThankYouWithoutModelUsesLocalInference(t *testing.T) {
	a := newTestApp(t)
	body := `{"text":"https://code.visualstudio.com/thank-you?dv=win&build=stable\nhttps://code.visualstudio.com/thank-you?dv=linux64_deb&build=stable"}`
	req := httptest.NewRequest(http.MethodPost, "/api/admin/import/links/parse", strings.NewReader(body))
	rec := httptest.NewRecorder()
	a.handleParseLinks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	wantTitles := []string{"Visual Studio Code（Windows 版）", "Visual Studio Code（Linux .deb 版）"}
	if len(items) != len(wantTitles) {
		t.Fatalf("items = %d, want %d: %+v", len(items), len(wantTitles), items)
	}
	for i, want := range wantTitles {
		if got, _ := items[i]["title"].(string); got != want {
			t.Errorf("items[%d].title = %q, want %q", i, got, want)
		}
		if recognized, _ := items[i]["recognized"].(bool); !recognized {
			t.Errorf("items[%d] 应标记 recognized: %+v", i, items[i])
		}
		if reason, _ := items[i]["reason"].(string); !strings.Contains(reason, "本地推断") {
			t.Errorf("items[%d].reason 应注明本地推断，实际 %q", i, reason)
		}
		if from, _ := items[i]["summaryFrom"].(string); from != "local" {
			t.Errorf("items[%d].summaryFrom = %q, want local", i, from)
		}
	}
}

func TestLocalDownloadInferenceVariantMapping(t *testing.T) {
	cases := map[string]string{
		"win":          "Visual Studio Code（Windows 版）",
		"win32":        "Visual Studio Code（Windows 32 位版）",
		"win64":        "Visual Studio Code（Windows 64 位版）",
		"linux64_deb":  "Visual Studio Code（Linux .deb 版）",
		"linux64_rpm":  "Visual Studio Code（Linux .rpm 版）",
		"darwin":       "Visual Studio Code（macOS 版）",
		"darwin_arm64": "Visual Studio Code（macOS Apple Silicon 版）",
	}
	for dv, want := range cases {
		info, ok := localDownloadInference("https://code.visualstudio.com/thank-you?dv="+dv+"&build=stable", false)
		if !ok || info.Title != want {
			t.Errorf("dv=%s 推断 = %+v ok=%v, want title %q", dv, info, ok, want)
		}
	}
	if llmBackgroundRecognizeTimeout != 60*time.Second {
		t.Errorf("后台模型超时 = %v, want 60s", llmBackgroundRecognizeTimeout)
	}
	if llmRecognizeTimeout != 25*time.Second {
		t.Errorf("同步模型超时 = %v, want 25s", llmRecognizeTimeout)
	}
}

func TestTaskPreviewPassesReasonToDraftRows(t *testing.T) {
	b, err := os.ReadFile("webadmin/static/admin.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	for _, want := range []string{"reason: it.reason", "opt.reason", "draft-reason"} {
		if !strings.Contains(js, want) {
			t.Errorf("admin.js 应包含 %q 以在任务预览显示每行 Reason", want)
		}
	}
}

// Review M1: a bare /download landing page or a lone thanks segment is
// ordinary content, not a download. Thanks needs corroborating evidence
// (variant / extension / download segment / download host).
func TestLocalDownloadInferenceTriggerTightening(t *testing.T) {
	negative := []string{
		"https://example.com/download",
		"https://example.com/downloads",
		"https://example.com/products/download",
		"https://example.com/newsletter/thanks",
		"https://example.com/thank-you",
		"https://example.com/thanks?build=stable",
		"https://example.com/newsletter/thank-you?build=stable",
	}
	for _, raw := range negative {
		if info, ok := localDownloadInference(raw, false); ok {
			t.Errorf("%s 不应本地推断，实际 %+v", raw, info)
		}
	}
	positive := []string{
		"https://example.com/widget/download",
		"https://example.com/widget/thank-you?os=win",
		"https://downloads.example.com/thank-you",
		"https://example.com/download?os=linux",
		"https://example.com/files/widget-setup.exe",
	}
	for _, raw := range positive {
		if _, ok := localDownloadInference(raw, false); !ok {
			t.Errorf("%s 应本地推断", raw)
		}
	}
}

// Review M1: two-label public suffixes and section subdomains must not
// become the product name.
func TestLocalDownloadInferenceHostProductName(t *testing.T) {
	cases := map[string]string{
		"https://widget.co.uk/thank-you?os=win":            "Widget（Windows 版）",
		"https://downloads.widget.com.cn/thank-you?os=win": "Widget（Windows 版）",
		"https://docs.widget.com/widget/download":          "Widget",
		"https://blog.widget.co.uk/widget/download":        "Widget",
		"https://widget.example.com/download?os=win":       "Widget（Windows 版）",
		"https://www.widget.com.cn/download?os=linux":      "Widget（Linux 版）",
	}
	for raw, want := range cases {
		info, ok := localDownloadInference(raw, false)
		if !ok || info.Title != want {
			t.Errorf("%s 推断 = %+v ok=%v, want title %q", raw, info, ok, want)
		}
	}
}

func failingModelConfig(t *testing.T, a *App) *LlmConfig {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	id := insertTestLlmConfig(t, a, srv.URL+"/v1", "k")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "LlmConfigs" SET "MaxRetries" = 0 WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}
	cfg, err := a.defaultLLMConfig()
	if err != nil || cfg == nil {
		t.Fatalf("取模型配置失败: %v", err)
	}
	return cfg
}

// Review M1: a fetched page with normal content outranks URL inference,
// even on a /download path with a variant, and even when the model fails.
func TestRecognizeNormalDownloadLandingPageBeatsLocalInference(t *testing.T) {
	a := newTestApp(t)
	cfg := failingModelConfig(t, a)
	rawURL := "https://landing.example.org/widget/download?os=win"
	pageMetaCache.Put(strings.ToLower(rawURL), &pageMeta{
		Title: "Widget 下载中心", Description: "Widget 官方下载页，提供各平台安装包与更新说明。",
	})

	info := a.recognizeLink(context.Background(), cfg, rawURL)
	if info.Recognized || info.SummaryFrom == "local" || strings.Contains(info.Reason, "本地推断") {
		t.Fatalf("正常页面不应本地推断，实际 %+v", info)
	}
	if info.Title != "Widget 下载中心" || !strings.Contains(info.Summary, "官方下载页") {
		t.Errorf("应保留页面标题/简介，实际 %+v", info)
	}

	item := a.recognizeTaskLine(context.Background(), nil, rawURL)
	if item.Recognized || item.SummaryFrom == "local" || strings.Contains(item.Reason, "本地推断") {
		t.Fatalf("无模型正常页面不应本地推断，实际 %+v", item)
	}
	if item.Title != "Widget 下载中心" {
		t.Errorf("任务行应保留页面标题，实际 %+v", item)
	}
}

// Review M1: GitHub About outranks local inference on release asset URLs.
func TestRecognizeGitHubReleaseBeatsLocalInference(t *testing.T) {
	withGitHubTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/widget" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"full_name":   "acme/widget",
			"description": "Widget 桌面工具。",
		})
	}))
	a := newTestApp(t)
	cfg := failingModelConfig(t, a)

	info := a.recognizeLink(context.Background(), cfg,
		"https://github.com/acme/widget/releases/download/v1.2.3/widget-win64.zip")
	if info.Recognized || info.SummaryFrom != "github" || strings.Contains(info.Reason, "本地推断") {
		t.Fatalf("GitHub release 应走 About 而非本地推断，实际 %+v", info)
	}
	if info.Title != "widget" || !strings.Contains(info.Summary, "桌面工具") {
		t.Errorf("应保留仓库名/About，实际 %+v", info)
	}
}

// Review M1/M2: a verification page suppresses local inference on the
// synchronous path too, and the sync fallback must not resurrect it when
// a model is configured.
func TestParseLinksVerificationPageNoLocalInference(t *testing.T) {
	a := newTestApp(t)
	_ = failingModelConfig(t, a)
	rawURL := "https://verify.example.net/widget/download?os=win"
	pageMetaCache.Put(strings.ToLower(rawURL), &pageMeta{Title: "安全验证"})

	req := httptest.NewRequest(http.MethodPost, "/api/admin/import/links/parse",
		strings.NewReader(`{"text":"`+rawURL+`"}`))
	rec := httptest.NewRecorder()
	a.handleParseLinks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	if recognized, _ := items[0]["recognized"].(bool); recognized {
		t.Errorf("验证页不应本地推断为已识别: %+v", items[0])
	}
	if from, _ := items[0]["summaryFrom"].(string); from == "local" {
		t.Errorf("验证页 summaryFrom 不应为 local: %+v", items[0])
	}
	if reason, _ := items[0]["reason"].(string); strings.Contains(reason, "本地推断") || !strings.Contains(reason, "500") {
		t.Errorf("reason 应为模型失败原因，实际 %q", reason)
	}
}

// Review M2: with a model configured, local inference reaches the sync
// response only through recognizeLink, and the merge keeps its
// Reason/SummaryFrom annotation.
func TestParseLinksModelFailureKeepsLocalAnnotation(t *testing.T) {
	a := newTestApp(t)
	_ = failingModelConfig(t, a)
	rawURL := "https://code.visualstudio.com/thank-you?dv=win&build=stable"
	pageMetaCache.Put(strings.ToLower(rawURL), &pageMeta{Title: "Thanks for downloading Visual Studio Code"})

	req := httptest.NewRequest(http.MethodPost, "/api/admin/import/links/parse",
		strings.NewReader(`{"text":"`+rawURL+`"}`))
	rec := httptest.NewRecorder()
	a.handleParseLinks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	if recognized, _ := items[0]["recognized"].(bool); !recognized {
		t.Errorf("模型失败时应经 recognizeLink 本地推断: %+v", items[0])
	}
	if from, _ := items[0]["summaryFrom"].(string); from != "local" {
		t.Errorf("summaryFrom = %q, want local", from)
	}
	if reason, _ := items[0]["reason"].(string); !strings.Contains(reason, "本地推断") {
		t.Errorf("reason 应保留本地推断标注，实际 %q", reason)
	}
}

// Review M3: Reason sanitization covers JSON-quoted, space-form,
// query-string, JWT and well-known key-prefix secret shapes.
func TestSanitizeUpstreamMessageSecretShapes(t *testing.T) {
	secrets := []string{
		"plainsecretvalue123", "hunter2hunter2", "spaceformsecret99",
		"querysecretvalue42", "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
		"AKIAIOSFODNN7EXAMPLE", "ghp_1234567890abcdefghijklmnopqrstuv",
		"AIzaSyA1234567890abcdefghijklmnopqrstu",
		"github_pat_11ABCDEFG0abcdefghijklmnopqrstuvwxyz",
		"xoxb-123456789012-abcdefghijkl",
	}
	cases := []string{
		`{"api_key": "plainsecretvalue123"}`,
		`{'password': 'hunter2hunter2'}`,
		"invalid API key spaceformsecret99 provided",
		"GET https://api.example.com/v1?key=querysecretvalue42&x=1 failed",
		"token eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signaturepart123456 expired",
		"aws key AKIAIOSFODNN7EXAMPLE rejected",
		"github token ghp_1234567890abcdefghijklmnopqrstuv revoked",
		"google key AIzaSyA1234567890abcdefghijklmnopqrstu invalid",
		"pat github_pat_11ABCDEFG0abcdefghijklmnopqrstuvwxyz denied",
		"slack xoxb-123456789012-abcdefghijkl failed",
	}
	for _, c := range cases {
		got := sanitizeUpstreamMessage(c)
		for _, secret := range secrets {
			if strings.Contains(got, secret) {
				t.Errorf("sanitize(%q) = %q, still contains secret %q", c, got, secret)
			}
		}
		if !strings.Contains(got, "<redacted>") {
			t.Errorf("sanitize(%q) = %q, want a redaction marker", c, got)
		}
	}
	// The actionable upstream wording survives.
	if got := sanitizeUpstreamMessage("chat_completions_disabled: use /v1/responses instead"); !strings.Contains(got, "chat_completions_disabled") {
		t.Errorf("正常上游信息不应被脱敏吞掉，实际 %q", got)
	}
}
