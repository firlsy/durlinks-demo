package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Recognition used to report every failure as a bare "识别失败"; the admin could
// not tell a timeout from a wrong key or an unreachable host. Each classified
// failure must now carry an actionable sentence.
func TestDescribeLLMError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"deadline", context.DeadlineExceeded, "超时"},
		{"canceled", context.Canceled, "中断"},
		{"timeout-category", &llmCallError{category: "timeout", err: errors.New("请求失败")}, "超时"},
		{"network-category", &llmCallError{category: "network", err: errors.New("请求失败")}, "无法连接模型接口"},
		{"rate-limit", &llmCallError{category: "rate_limit", err: errors.New("上游限流")}, "限流"},
		{"quota", &llmCallError{category: "quota", err: errors.New("额度不足")}, "额度"},
		{"server", &llmCallError{category: "server", err: errors.New("上游服务异常（HTTP 502）")}, "上游服务异常"},
		{"empty", errLLMEmpty, "空内容"},
		{"format", errLLMFormat, "不是合法 JSON"},
	}
	for _, c := range cases {
		got := describeLLMError(c.err, llmRecognizeTimeout)
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: describeLLMError = %q, want it to mention %q", c.name, got, c.want)
		}
	}
	if got := describeLLMError(nil, llmRecognizeTimeout); got != "" {
		t.Errorf("nil error = %q, want empty", got)
	}
	// A deadline message names the budget so the admin knows what to tune.
	if got := describeLLMError(context.DeadlineExceeded, 25*time.Second); !strings.Contains(got, "25 秒") {
		t.Errorf("deadline message should state the budget, got %q", got)
	}
}

// The parse endpoint must return the reason with the failed row, not only log it.
func TestParseLinksReturnsFailureReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	a := newTestApp(t)
	id := insertTestLlmConfig(t, a, srv.URL+"/v1", "k")
	// No retries: keep the test fast and make the first 500 the final answer.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "LlmConfigs" SET "MaxRetries" = 0 WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/admin/import/links/parse",
		strings.NewReader(`{"text":"https://example.com/download"}`))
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
	reason, _ := items[0]["reason"].(string)
	if reason == "" {
		t.Fatalf("失败行没有 reason 字段: %+v", items[0])
	}
	if !strings.Contains(reason, "500") {
		t.Errorf("reason = %q, want it to mention HTTP 500", reason)
	}
	if recognized, _ := items[0]["recognized"].(bool); recognized {
		t.Error("上游失败时 recognized 不应为 true")
	}
}

// Without an LLM the row is simply unrecognized (the import still works), and a
// reason would be misleading — the frontend must not blame the model for that.
func TestParseLinksWithoutLLMHasNoReason(t *testing.T) {
	a := newTestApp(t)
	req := httptest.NewRequest(http.MethodPost, "/api/admin/import/links/parse",
		strings.NewReader(`{"text":"https://example.com/download"}`))
	rec := httptest.NewRecorder()
	a.handleParseLinks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	if _, has := items[0]["reason"]; has {
		t.Errorf("未配置 LLM 时不应带失败原因: %+v", items[0])
	}
}

// The screenshot that triggered this work: a GitHub link whose model call fails.
// The row must still get the repository name and About, plus the failure reason,
// instead of "github.com" + a bare "识别失败".
func TestParseLinksFallsBackToGitHubAboutWhenModelFails(t *testing.T) {
	withGitHubTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/guliacer/SuYan" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"full_name":   "guliacer/SuYan",
			"description": "本地 AI 提示词与图像素材管理工具。",
		})
	}))

	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer llm.Close()

	a := newTestApp(t)
	id := insertTestLlmConfig(t, a, llm.URL+"/v1", "k")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "LlmConfigs" SET "MaxRetries" = 0 WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/admin/import/links/parse",
		strings.NewReader(`{"text":"https://github.com/guliacer/SuYan"}`))
	rec := httptest.NewRecorder()
	a.handleParseLinks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	item := items[0]
	if got, _ := item["title"].(string); got != "SuYan" {
		t.Errorf("title = %q, want the repository name", got)
	}
	if got, _ := item["summary"].(string); !strings.Contains(got, "本地 AI") {
		t.Errorf("summary = %q, want the repo About", got)
	}
	if got, _ := item["summaryFrom"].(string); got != "github" {
		t.Errorf("summaryFrom = %q, want github", got)
	}
	if got, _ := item["reason"].(string); !strings.Contains(got, "500") {
		t.Errorf("reason = %q, want HTTP 500", got)
	}
	if recognized, _ := item["recognized"].(bool); recognized {
		t.Error("识别失败时 recognized 不应为 true")
	}
}

// L1 (global logic 2026-12-10): a slow model must not hang the sync parse
// endpoint past the total budget — the request returns 200 with a fallback
// row instead of being cut off by the proxy.
func TestParseLinksTotalBudget(t *testing.T) {
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Sleep longer than the test budget (but only a few seconds, so
		// Close() does not wait long): without the total budget the request
		// would take the whole sleep and come back recognized.
		select {
		case <-time.After(3 * time.Second):
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{"content": "{}"}}}})
		case <-r.Context().Done():
		}
	}))
	defer llm.Close()

	a := newTestApp(t)
	id := insertTestLlmConfig(t, a, llm.URL+"/v1", "k")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "LlmConfigs" SET "MaxRetries" = 0 WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}
	old := recognizeTotalBudget
	recognizeTotalBudget = 500 * time.Millisecond
	defer func() { recognizeTotalBudget = old }()

	start := time.Now()
	req := httptest.NewRequest(http.MethodPost, "/api/admin/import/links/parse",
		strings.NewReader(`{"text":"https://example.com/slow"}`))
	rec := httptest.NewRecorder()
	a.handleParseLinks(rec, req)
	elapsed := time.Since(start)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if elapsed > 2*time.Second {
		t.Errorf("慢模型下解析耗时 %v，应在总时限内返回", elapsed)
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("应返回 1 行，实际 %d", len(items))
	}
	if recognized, _ := items[0]["recognized"].(bool); recognized {
		t.Error("超时的行不应标记为已识别")
	}
}
