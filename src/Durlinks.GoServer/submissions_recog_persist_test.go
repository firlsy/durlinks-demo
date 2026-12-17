package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// setupRecogPersistApp builds an app with the mock LLM wired as default.
func setupRecogPersistApp(t *testing.T) (*App, int) {
	t.Helper()
	llm := mockLLM(t)
	t.Cleanup(llm.Close)
	a := newTestApp(t)
	id := insertTestLlmConfig(t, a, llm.URL+"/v1", "k")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "LlmConfigs" SET "MaxRetries" = 0 WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}
	return a, defaultTestLibrary(t, a)
}

func detailItem(t *testing.T, a *App, sid, idx int) SubmissionItemDto {
	t.Helper()
	d, err := a.getSubmissionDetail(sid)
	if err != nil || d == nil {
		t.Fatalf("读批次详情失败: %v", err)
	}
	if idx >= len(d.Items) {
		t.Fatalf("条目 %d 不存在（共 %d）", idx, len(d.Items))
	}
	return d.Items[idx]
}

// Recognition archives pending results server-side: reopening the batch
// (a fresh detail read) restores the preview; a no-info entry archives
// nothing.
func TestRecognizeArchivesPendingResult(t *testing.T) {
	a, libID := setupRecogPersistApp(t)
	sid := seedTestBatchItems(t, a, libID, "203.0.113.8", []string{
		"https://nonexistent.invalid/online-tool",
		"https://nonexistent.invalid/noinfo-page",
	})
	if code, _ := callRecognizeBatch(t, a, sid); code != http.StatusOK {
		t.Fatalf("recognize status = %d", code)
	}
	it := detailItem(t, a, sid, 0)
	if it.AiRecog == nil || !it.AiRecog.HasInfo {
		t.Fatalf("第一条应有存档预览: %+v", it.AiRecog)
	}
	if it.AiRecog.Title != "示例在线工具" || len(it.AiRecog.Tags) != 2 {
		t.Errorf("存档内容不对: %+v", it.AiRecog)
	}
	if it.AiRecogAt == "" || it.AiRecog.RecognizedAt == "" {
		t.Errorf("存档应带识别时间: at=%q recognizedAt=%q", it.AiRecogAt, it.AiRecog.RecognizedAt)
	}
	if it.AiRecogStale {
		t.Errorf("URL 未变不应失效")
	}
	if it2 := detailItem(t, a, sid, 1); it2.AiRecog != nil {
		t.Errorf("未识别出信息的条目不应有存档: %+v", it2.AiRecog)
	}
}

// Re-recognizing overwrites the archive; a later no-info round clears it
// so the reopened dialog matches the last run.
func TestRecognizeOverwritesAndClearsArchive(t *testing.T) {
	a, libID := setupRecogPersistApp(t)
	sid := seedTestBatchItems(t, a, libID, "203.0.113.8", []string{
		"https://nonexistent.invalid/online-tool",
	})
	linkID := detailItem(t, a, sid, 0).ID
	// Pre-seed a stale-looking archive from an earlier run.
	old, _ := json.Marshal(submissionRecognizeItem{
		LinkID: linkID, URL: "https://nonexistent.invalid/online-tool",
		Title: "旧标题", HasInfo: true, State: SubmissionPending,
	})
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "AiRecogJson" = ?, "AiRecogAt" = ? WHERE "Id" = ?`),
		string(old), a.db.now(), linkID); err != nil {
		t.Fatal(err)
	}
	if code, _ := callRecognizeBatch(t, a, sid); code != http.StatusOK {
		t.Fatalf("recognize status = %d", code)
	}
	if it := detailItem(t, a, sid, 0); it.AiRecog == nil || it.AiRecog.Title != "示例在线工具" {
		t.Fatalf("重新识别应覆盖旧存档: %+v", it.AiRecog)
	}
	// Point the entry at a no-info URL directly (as if edited outside
	// the dialog) and recognize again: the archive must clear.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "Url" = ? WHERE "Id" = ?`),
		"https://nonexistent.invalid/noinfo-page", linkID); err != nil {
		t.Fatal(err)
	}
	if code, _ := callRecognizeBatch(t, a, sid); code != http.StatusOK {
		t.Fatalf("recognize status = %d", code)
	}
	if it := detailItem(t, a, sid, 0); it.AiRecog != nil {
		t.Errorf("无信息轮次应清掉旧存档: %+v", it.AiRecog)
	}
}

// Deciding an entry clears its archive (single approve, batch reject),
// and recognizing an already-decided batch does not resurrect one.
func TestDecideClearsRecogArchive(t *testing.T) {
	a, libID := setupRecogPersistApp(t)
	sid := seedTestBatchItems(t, a, libID, "203.0.113.8", []string{
		"https://nonexistent.invalid/online-tool",
		"https://nonexistent.invalid/other-tool",
	})
	if code, _ := callRecognizeBatch(t, a, sid); code != http.StatusOK {
		t.Fatalf("recognize status = %d", code)
	}
	first := detailItem(t, a, sid, 0)
	if first.AiRecog == nil {
		t.Fatal("识别后应有存档")
	}
	// Single approve clears.
	req := httptest.NewRequest(http.MethodPost, "/api/admin/submissions/"+strconv.Itoa(first.ID)+"/approve", nil)
	req.SetPathValue("id", strconv.Itoa(first.ID))
	rec := httptest.NewRecorder()
	a.handleApproveSubmission(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve status = %d body=%s", rec.Code, rec.Body.String())
	}
	if it := detailItem(t, a, sid, 0); it.AiRecog != nil {
		t.Errorf("通过后存档应清除: %+v", it.AiRecog)
	}
	// Batch reject clears the remaining pending entry.
	if _, _, err := a.decideSubmissionBatch(sid, false, nil); err != nil {
		t.Fatal(err)
	}
	if it := detailItem(t, a, sid, 1); it.AiRecog != nil {
		t.Errorf("拒绝后存档应清除: %+v", it.AiRecog)
	}
	// Recognizing the decided batch displays results but archives none.
	if code, _ := callRecognizeBatch(t, a, sid); code != http.StatusOK {
		t.Fatalf("recognize status = %d", code)
	}
	for i := 0; i < 2; i++ {
		if it := detailItem(t, a, sid, i); it.AiRecog != nil {
			t.Errorf("已决定条目 %d 不应重新存档: %+v", i, it.AiRecog)
		}
	}
}

// A manual edit save (URL unchanged) clears the archive — 手工为准 —
// while a URL change keeps it and the detail marks it stale.
func TestEditSaveClearsArchiveURLChangeStale(t *testing.T) {
	a, libID := setupRecogPersistApp(t)
	sid := seedTestBatchItems(t, a, libID, "203.0.113.8", []string{
		"https://nonexistent.invalid/online-tool",
		"https://nonexistent.invalid/other-tool",
	})
	if code, _ := callRecognizeBatch(t, a, sid); code != http.StatusOK {
		t.Fatalf("recognize status = %d", code)
	}
	put := func(id int, body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/admin/links/"+strconv.Itoa(id), strings.NewReader(body))
		req.SetPathValue("id", strconv.Itoa(id))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey,
			&JWTClaims{UniqueName: "alice", Role: "Admin", NameID: "7"}))
		rec := httptest.NewRecorder()
		a.handleUpdateLink(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("编辑 %d code=%d body=%s", id, rec.Code, rec.Body.String())
		}
	}
	first := detailItem(t, a, sid, 0)
	put(first.ID, `{"title":"手工标题","url":"https://nonexistent.invalid/online-tool"}`)
	if it := detailItem(t, a, sid, 0); it.AiRecog != nil {
		t.Errorf("手工保存后存档应清除: %+v", it.AiRecog)
	}
	second := detailItem(t, a, sid, 1)
	put(second.ID, `{"url":"https://nonexistent.invalid/changed-tool"}`)
	it := detailItem(t, a, sid, 1)
	if it.AiRecog == nil {
		t.Fatal("URL 变更后存档应保留以提示失效")
	}
	if !it.AiRecogStale {
		t.Errorf("URL 变更后存档应标失效: %+v", it.AiRecog)
	}
}
