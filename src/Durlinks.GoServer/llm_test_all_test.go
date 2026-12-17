package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 一键检测：每个已保存服务商用其当前选定模型各测一次，逐条返回结果。
func TestHandleTestAllLlm(t *testing.T) {
	a := newTestApp(t)
	a.cfg.BatchEnrich.MinIntervalMs = 1

	var gotModel string
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"ok\":true}"}}]}`))
	}))
	defer okSrv.Close()
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"chat_completions_disabled"}}`))
	}))
	defer failSrv.Close()

	if _, err := a.db.sql.Exec(`DELETE FROM "LlmConfigs"`); err != nil {
		t.Fatal(err)
	}
	insert := func(name, endpoint, key, model string, isDefault bool) {
		t.Helper()
		_, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "LlmConfigs"
			("Name","Protocol","RetryPolicy","MaxRetries","RetryOn","ApiEndpoint","ApiKey","Model","ModelsJson","IsConfigured","IsDefault","UpdatedAt")
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`),
			name, "openai", "default", 8, "empty,rate_limit,server,timeout,network",
			endpoint, key, model, "", a.db.BoolValue(true), a.db.BoolValue(isDefault), a.db.now())
		if err != nil {
			t.Fatal(err)
		}
	}
	insert("good", okSrv.URL+"/v1", "k1", "model-a", true)
	insert("bad", failSrv.URL+"/v1", "k2", "model-b", false)
	insert("incomplete", "", "", "", false)

	req := httptest.NewRequest("POST", "/api/admin/llm/test-all", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	a.handleTestAllLlm(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Total   int              `json:"total"`
		OkCount int              `json:"okCount"`
		Results []llmTestAllItem `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Total != 3 || out.OkCount != 1 || len(out.Results) != 3 {
		t.Fatalf("total=%d ok=%d results=%+v", out.Total, out.OkCount, out.Results)
	}
	byName := map[string]llmTestAllItem{}
	for _, r := range out.Results {
		byName[r.Name] = r
	}
	if r := byName["good"]; !r.Ok || r.Model != "model-a" {
		t.Errorf("good 应成功且带当前模型: %+v", r)
	}
	if gotModel != "model-a" {
		t.Errorf("上游收到的 model=%q, want model-a（当前选定模型）", gotModel)
	}
	if r := byName["bad"]; r.Ok || !strings.Contains(r.Message, "chat_completions_disabled") {
		t.Errorf("bad 应失败并带上游原因: %+v", r)
	}
	if r := byName["incomplete"]; r.Ok || !strings.Contains(r.Message, "未完成") {
		t.Errorf("incomplete 应报未完成: %+v", r)
	}
	// Default provider first, order preserved.
	if out.Results[0].Name != "good" {
		t.Errorf("默认服务商应排第一: %+v", out.Results)
	}
}
