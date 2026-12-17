package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// seedTestBatchItems creates one pending batch with one link per URL and
// returns the batch id.
func seedTestBatchItems(t *testing.T, a *App, libID int, ip string, urls []string) int {
	t.Helper()
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	sid, _, err := a.createSubmission(tx, ip, "test-agent", libID, len(urls), "[]")
	if err != nil {
		t.Fatalf("创建投稿失败: %v", err)
	}
	for i, u := range urls {
		if _, err := a.insertLink(tx, &Link{
			SortOrder: i + 1, LinkType: "普通网址", GroupName: "未分类", Title: u,
			URL: u, LibraryID: &libID,
			SubmissionID: &sid, SubmissionState: SubmissionPending,
		}); err != nil {
			t.Fatalf("创建投稿条目失败: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return sid
}

// recognizeResp is the wire shape of the recognize endpoint.
type recognizeResp struct {
	ID    int `json:"id"`
	Items []struct {
		LinkID     int      `json:"linkId"`
		URL        string   `json:"url"`
		Title      string   `json:"title"`
		Summary    string   `json:"summary"`
		Platform   string   `json:"platform"`
		Tags       []string `json:"tags"`
		Recognized bool     `json:"recognized"`
		Reason     string   `json:"reason"`
		HasInfo    bool     `json:"hasInfo"`
	} `json:"items"`
}

func callRecognizeBatch(t *testing.T, a *App, sid int) (int, recognizeResp) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/admin/submissions/batches/"+fmt.Sprint(sid)+"/recognize", nil)
	req.SetPathValue("id", fmt.Sprint(sid))
	rec := httptest.NewRecorder()
	a.handleRecognizeSubmissionBatch(rec, req)
	var resp recognizeResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("识别响应解析失败: %v (%s)", err, rec.Body.String())
		}
	}
	return rec.Code, resp
}

// assertBatchUnchanged verifies the recognize call wrote no link content:
// the batch status, every item's stored fields and the ImportTasks table
// are untouched. (The AiRecog archive is the one intended write; see
// submissions_recog_persist_test.go.)
func assertBatchUnchanged(t *testing.T, a *App, sid int, before *SubmissionBatchDetail) {
	t.Helper()
	after, err := a.getSubmissionDetail(sid)
	if err != nil {
		t.Fatalf("重读批次失败: %v", err)
	}
	if after == nil {
		t.Fatalf("批次 %d 在识别后消失了", sid)
	}
	if after.Batch.Status != before.Batch.Status {
		t.Errorf("批次状态被改动: %d -> %d", before.Batch.Status, after.Batch.Status)
	}
	if len(after.Items) != len(before.Items) {
		t.Fatalf("条目数被改动: %d -> %d", len(before.Items), len(after.Items))
	}
	for i := range before.Items {
		b, g := before.Items[i], after.Items[i]
		if b.Title != g.Title || b.URL != g.URL || b.State != g.State ||
			strings.Join(b.Tags, ",") != strings.Join(g.Tags, ",") ||
			strings.Join(b.SubLinks, ",") != strings.Join(g.SubLinks, ",") {
			t.Errorf("条目 %d 被改动: %+v -> %+v", b.ID, b, g)
		}
	}
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "ImportTasks"`).Scan(&n); err != nil {
		t.Fatalf("查询识别任务数失败: %v", err)
	}
	if n != 0 {
		t.Errorf("识别不应建识别任务行，ImportTasks 有 %d 行", n)
	}
}

func defaultTestLibrary(t *testing.T, a *App) int {
	t.Helper()
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	return *libID
}

// mockLLM returns an OpenAI-compatible chat/completions server: a full
// recognition JSON for ordinary URLs, an empty JSON object (the model knows
// nothing) when the prompt mentions "noinfo", and HTTP 500 when it mentions
// "boom". The page fetch for .invalid hosts fails fast (NXDOMAIN), so no
// real network is involved.
func mockLLM(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var content string
		var status int
		switch {
		case strings.Contains(string(body), "boom"):
			status = http.StatusInternalServerError
		case strings.Contains(string(body), "noinfo"):
			content = `{}` // 模型成功返回，但什么都不知道
			status = http.StatusOK
		default:
			content = `{"title":"示例在线工具","linkType":"普通网址","groupName":"工具","platform":"Web","tags":["工具","在线"],"summary":"一个在线工具站。"}`
			status = http.StatusOK
		}
		if status != http.StatusOK {
			http.Error(w, "boom", status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
	}))
}

func TestRecognizeSubmissionBatchNotFound(t *testing.T) {
	a := newTestApp(t)
	code, _ := callRecognizeBatch(t, a, 999999)
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", code)
	}
}

// The happy path: the model recognizes one URL, knows nothing about the
// other, and nothing is written to the database either way.
func TestRecognizeSubmissionBatchWithLLM(t *testing.T) {
	llm := mockLLM(t)
	defer llm.Close()

	a := newTestApp(t)
	id := insertTestLlmConfig(t, a, llm.URL+"/v1", "k")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "LlmConfigs" SET "MaxRetries" = 0 WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}
	libID := defaultTestLibrary(t, a)
	sid := seedTestBatchItems(t, a, libID, "203.0.113.7", []string{
		"https://nonexistent.invalid/online-tool",
		"https://nonexistent.invalid/noinfo-page",
	})
	before, err := a.getSubmissionDetail(sid)
	if err != nil {
		t.Fatal(err)
	}

	code, resp := callRecognizeBatch(t, a, sid)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if resp.ID != sid {
		t.Errorf("id = %d, want %d", resp.ID, sid)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(resp.Items))
	}
	first := resp.Items[0]
	if !first.Recognized || !first.HasInfo {
		t.Errorf("第一条应识别出内容: %+v", first)
	}
	if first.Title != "示例在线工具" || first.Platform != "Web" || first.Summary != "一个在线工具站。" {
		t.Errorf("第一条识别内容不对: %+v", first)
	}
	if len(first.Tags) != 2 || first.Tags[0] != "工具" || first.Tags[1] != "在线" {
		t.Errorf("第一条标签不对: %v", first.Tags)
	}
	if first.LinkID != before.Items[0].ID {
		t.Errorf("linkId = %d, want %d", first.LinkID, before.Items[0].ID)
	}
	second := resp.Items[1]
	if second.HasInfo {
		t.Errorf("第二条模型什么都不知道，应 hasInfo=false: %+v", second)
	}
	assertBatchUnchanged(t, a, sid, before)
}

// Without an LLM the page-meta fallback runs: an unresolvable domain and a
// non-URL line both come back as fallback items instead of failing the batch.
func TestRecognizeSubmissionBatchWithoutLLM(t *testing.T) {
	a := newTestApp(t)
	libID := defaultTestLibrary(t, a)
	sid := seedTestBatchItems(t, a, libID, "203.0.113.7", []string{
		"https://nonexistent.invalid/unreachable",
		"not-a-url",
	})
	before, err := a.getSubmissionDetail(sid)
	if err != nil {
		t.Fatal(err)
	}

	code, resp := callRecognizeBatch(t, a, sid)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(resp.Items))
	}
	for i, it := range resp.Items {
		if it.Recognized || it.HasInfo {
			t.Errorf("第 %d 条无 LLM 时不应识别出内容: %+v", i, it)
		}
		if it.Reason != "" {
			t.Errorf("第 %d 条无 LLM 时不应带失败原因: %+v", i, it)
		}
	}
	assertBatchUnchanged(t, a, sid, before)
}

// A failing model call carries its reason on the row and still returns 200;
// the batch is untouched.
func TestRecognizeSubmissionBatchLLMFailureKeepsBatch(t *testing.T) {
	llm := mockLLM(t)
	defer llm.Close()

	a := newTestApp(t)
	id := insertTestLlmConfig(t, a, llm.URL+"/v1", "k")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "LlmConfigs" SET "MaxRetries" = 0 WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}
	libID := defaultTestLibrary(t, a)
	sid := seedTestBatchItems(t, a, libID, "203.0.113.7", []string{
		"https://nonexistent.invalid/boom-page",
	})
	before, err := a.getSubmissionDetail(sid)
	if err != nil {
		t.Fatal(err)
	}

	code, resp := callRecognizeBatch(t, a, sid)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(resp.Items))
	}
	it := resp.Items[0]
	if it.Recognized || it.HasInfo {
		t.Errorf("模型失败时不应识别出内容: %+v", it)
	}
	if it.Reason == "" {
		t.Errorf("模型失败时应带失败原因: %+v", it)
	}
	assertBatchUnchanged(t, a, sid, before)
}
