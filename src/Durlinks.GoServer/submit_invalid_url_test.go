package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Stage 1: invalid domain input on the public frontend redirects to the
// homepage. The frontend keys off a machine-readable error code, so these
// tests pin the backend contract: URL-caused 400s carry
// code "invalid_url" with status/message unchanged, and nothing else does.

// postSubmitItems posts a batch submission and returns the recorder.
func postSubmitItems(t *testing.T, a *App, items []map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"libraryId": 1, "items": items})
	req := httptest.NewRequest("POST", "/api/submit", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.handleSubmitLink(rec, req)
	return rec
}

func TestSubmitInvalidURLReturnsCode(t *testing.T) {
	a := newTestApp(t)
	longURL := "https://example.com/" + strings.Repeat("a", 2100)
	cases := []struct {
		name string
		url  string
	}{
		{"no-dot host", "https://exa"},
		{"space in host", "https://exa mple.com/"},
		{"ftp scheme", "ftp://example.com/x"},
		{"javascript scheme", "javascript:alert(1)"},
		{"empty url", ""},
		{"overlong url", longURL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postSubmitItems(t, a, []map[string]any{{"title": "t", "url": tc.url}})
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"code":"invalid_url"`) {
				t.Errorf("应带 code invalid_url: %s", rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "第 1 条") {
				t.Errorf("应保留第 N 条提示: %s", rec.Body.String())
			}
		})
	}
}

// A batch mixed with one bad entry fails as a whole (existing atomicity):
// the good entry must not land in the library either.
func TestSubmitMixedBatchInvalidURLFailsWholeBatch(t *testing.T) {
	a := newTestApp(t)
	rec := postSubmitItems(t, a, []map[string]any{
		{"title": "good", "url": "https://example.com/stage1-mixed-good"},
		{"title": "bad", "url": "https://exa"},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"code":"invalid_url"`) {
		t.Errorf("应带 code invalid_url: %s", rec.Body.String())
	}
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links" WHERE "Url" = ?`,
		"https://example.com/stage1-mixed-good").Scan(&n); err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if n != 0 {
		t.Errorf("混有非法条目的整批应全部失败，好条目不应入库，count = %d", n)
	}
}

// A bare domain (no scheme) is legal: the backend auto-completes https://,
// so the frontend must not treat it as invalid input.
func TestSubmitBareDomainAccepted(t *testing.T) {
	a := newTestApp(t)
	rec := postSubmitItems(t, a, []map[string]any{
		{"title": "bare", "url": "example.com/stage1-test-bare"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "invalid_url") {
		t.Errorf("合法裸域名不应带 invalid_url: %s", rec.Body.String())
	}
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links" WHERE "Url" = ?`,
		"https://example.com/stage1-test-bare").Scan(&n); err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if n != 1 {
		t.Errorf("裸域名应补全为 https 入库，count = %d", n)
	}
}

// Non-URL 400s must NOT carry the code, otherwise the frontend would bounce
// to the homepage for problems that should stay in the dialog.
func TestSubmitNonURL400HasNoInvalidURLCode(t *testing.T) {
	a := newTestApp(t)
	rec := postSubmitItems(t, a, []map[string]any{
		{"title": strings.Repeat("名", 201), "url": "https://example.com/stage1-long-title"},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "invalid_url") {
		t.Errorf("名称过长不应带 invalid_url: %s", rec.Body.String())
	}
}

// A duplicate submission (409) is not an invalid URL either: it stays in the
// dialog with an inline error.
func TestSubmitDuplicateHasNoInvalidURLCode(t *testing.T) {
	a := newTestApp(t)
	item := []map[string]any{{"title": "dup", "url": "https://example.com/stage1-dup"}}
	if rec := postSubmitItems(t, a, item); rec.Code != http.StatusOK {
		t.Fatalf("首次提交状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	rec := postSubmitItems(t, a, item)
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复提交状态码 = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "invalid_url") {
		t.Errorf("重复提交不应带 invalid_url: %s", rec.Body.String())
	}
}
