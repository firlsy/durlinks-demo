package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// readLinkAutoHide reads the Phase 3 columns for one row.
func readLinkAutoHide(t *testing.T, a *App, id int) (streak int, hidden bool, autoHidden sql.NullString) {
	t.Helper()
	var hiddenRaw any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckFailStreak", "IsHidden", "AutoHiddenAt" FROM "Links" WHERE "Id" = ?`), id).
		Scan(&streak, &hiddenRaw, &autoHidden); err != nil {
		t.Fatalf("读链接 #%d 自动隐藏列失败：%v", id, err)
	}
	hidden = scanBool(hiddenRaw)
	return
}

func failLinkNTimes(t *testing.T, a *App, id, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		a.storeCheckResultSource(id, checkResult{Status: checkBroken, HTTP: 404, Err: "HTTP 404"}, checkTaskSourceServer)
	}
}

// Three consecutive failed probes hide the link from the public list; a
// fourth failure keeps the original hide time; a healthy verdict brings
// it back with the streak reset.
func TestAutoHideAfterThreeConsecutiveFailures(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "dead", "https://example.com/dead", "", nil)
	// The public list only shows rows in a web-visible library; put the
	// row in the default library so the visibility assertions mean
	// something (a NULL LibraryId never appears in the public list).
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), *libID, id); err != nil {
		t.Fatalf("设置发布库失败：%v", err)
	}

	failLinkNTimes(t, a, id, 1)
	if streak, hidden, autoHidden := readLinkAutoHide(t, a, id); streak != 1 || hidden || autoHidden.Valid {
		t.Errorf("1 次失效后 streak=%d hidden=%v autoHidden=%q, want 1/false/NULL", streak, hidden, autoHidden.String)
	}
	failLinkNTimes(t, a, id, 1)
	if streak, hidden, autoHidden := readLinkAutoHide(t, a, id); streak != 2 || hidden || autoHidden.Valid {
		t.Errorf("2 次失效后 streak=%d hidden=%v autoHidden=%q, want 2/false/NULL", streak, hidden, autoHidden.String)
	}
	failLinkNTimes(t, a, id, 1)
	streak, hidden, autoHidden := readLinkAutoHide(t, a, id)
	if streak != 3 || !hidden || !autoHidden.Valid || autoHidden.String == "" {
		t.Fatalf("3 次失效后 streak=%d hidden=%v autoHidden=%q, want 3/true/已设置", streak, hidden, autoHidden.String)
	}
	hiddenAt := autoHidden.String

	// A fourth failure keeps counting but must not move the hide time.
	failLinkNTimes(t, a, id, 1)
	if streak, hidden, autoHidden := readLinkAutoHide(t, a, id); streak != 4 || !hidden || autoHidden.String != hiddenAt {
		t.Errorf("4 次失效后 streak=%d hidden=%v autoHidden=%q, want 4/true/%q", streak, hidden, autoHidden.String, hiddenAt)
	}

	// While hidden, the public list must not show the row.
	if items, _, err := a.db.queryLinks(LinkQuery{Page: 1, PageSize: 10}, true); err != nil {
		t.Fatalf("查前台列表失败：%v", err)
	} else {
		for _, it := range items {
			if it.ID == id {
				t.Errorf("自动隐藏后前台列表仍有 #%d", id)
			}
		}
	}

	// A healthy verdict (e.g. a manual re-check) recovers the link.
	a.storeCheckResultSource(id, checkResult{Status: checkOK, HTTP: 200}, checkTaskSourceServer)
	if streak, hidden, autoHidden := readLinkAutoHide(t, a, id); streak != 0 || hidden || autoHidden.Valid {
		t.Errorf("恢复后 streak=%d hidden=%v autoHidden=%q, want 0/false/NULL", streak, hidden, autoHidden.String)
	}
	if got := readLinkFailedAt(t, a, id); got.Valid {
		t.Errorf("恢复后 CheckFailedAt=%q, want NULL", got.String)
	}
	if items, _, err := a.db.queryLinks(LinkQuery{Page: 1, PageSize: 10}, true); err != nil {
		t.Fatalf("查前台列表失败：%v", err)
	} else {
		found := false
		for _, it := range items {
			if it.ID == id {
				found = true
			}
		}
		if !found {
			t.Errorf("恢复后前台列表没有 #%d", id)
		}
	}
}

// A manual hide is sticky: no probe — healthy or failed — may undo it, and
// three failures on a manually hidden row must not stamp the auto-hide
// marker (that stamp would let a later healthy probe unhide it).
func TestManualHideSurvivesProbes(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "manual", "https://example.com/manual", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = ? WHERE "Id" = ?`), a.db.BoolValue(true), id); err != nil {
		t.Fatalf("手动隐藏失败：%v", err)
	}

	a.storeCheckResultSource(id, checkResult{Status: checkOK, HTTP: 200}, checkTaskSourceServer)
	if streak, hidden, autoHidden := readLinkAutoHide(t, a, id); streak != 0 || !hidden || autoHidden.Valid {
		t.Errorf("手动隐藏 + 有效探测后 streak=%d hidden=%v autoHidden=%q, want 0/true/NULL", streak, hidden, autoHidden.String)
	}
	failLinkNTimes(t, a, id, 3)
	if streak, hidden, autoHidden := readLinkAutoHide(t, a, id); streak != 3 || !hidden || autoHidden.Valid {
		t.Errorf("手动隐藏 + 3 次失效后 streak=%d hidden=%v autoHidden=%q, want 3/true/NULL", streak, hidden, autoHidden.String)
	}
	a.storeCheckResultSource(id, checkResult{Status: checkOK, HTTP: 200}, checkTaskSourceServer)
	if _, hidden, _ := readLinkAutoHide(t, a, id); !hidden {
		t.Errorf("手动隐藏的链接在有效探测后被恢复了，want 保持隐藏")
	}
}

// Manually unhiding an auto-hidden link clears the marker and resets the
// streak: the admin looked at it and chose to show it again, so one more
// failed probe must not hide it immediately — it needs 3 fresh failures.
func TestManualUnhideResetsStreak(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "dead", "https://example.com/dead", "", nil)
	failLinkNTimes(t, a, id, 3)
	if _, hidden, _ := readLinkAutoHide(t, a, id); !hidden {
		t.Fatalf("3 次失效后未隐藏")
	}

	req := httptest.NewRequest("PATCH", "/api/admin/links/"+strconv.Itoa(id)+"/hidden", strings.NewReader(`{"hidden":false}`))
	req.SetPathValue("id", strconv.Itoa(id))
	rec := httptest.NewRecorder()
	a.handleSetHidden(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("手动显示失败: %d %s", rec.Code, rec.Body.String())
	}
	if streak, hidden, autoHidden := readLinkAutoHide(t, a, id); streak != 0 || hidden || autoHidden.Valid {
		t.Fatalf("手动显示后 streak=%d hidden=%v autoHidden=%q, want 0/false/NULL", streak, hidden, autoHidden.String)
	}
	failLinkNTimes(t, a, id, 1)
	if streak, hidden, _ := readLinkAutoHide(t, a, id); streak != 1 || hidden {
		t.Errorf("手动显示后 1 次失效 streak=%d hidden=%v, want 1/false", streak, hidden)
	}
	failLinkNTimes(t, a, id, 2)
	if streak, hidden, _ := readLinkAutoHide(t, a, id); streak != 3 || !hidden {
		t.Errorf("手动显示后累计 3 次失效 streak=%d hidden=%v, want 3/true", streak, hidden)
	}
}

// Adding a URL that already exists as an auto-hidden link comes back 409
// auto_hidden_exists; confirming with replaceId replaces the old row in
// place (same Id, new content, failure state reset) instead of creating
// a duplicate. A plain duplicate (not auto-hidden) still creates a new row.
func TestCreateLinkReplaceAutoHidden(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "旧标题", "https://example.com/dead", "", nil)
	failLinkNTimes(t, a, id, 3)

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(body)))
		return rec
	}
	rec := post(`{"title":"新标题","url":"https://example.com/dead","linkType":"普通网址"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("首次新增自动隐藏链接状态码 = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	var conflict struct {
		Code       string `json:"code"`
		ExistingID int    `json:"existingId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &conflict); err != nil {
		t.Fatalf("409 响应解析失败：%v %s", err, rec.Body.String())
	}
	if conflict.Code != "auto_hidden_exists" || conflict.ExistingID != id {
		t.Fatalf("409 响应 code=%q existingId=%d, want auto_hidden_exists/%d: %s", conflict.Code, conflict.ExistingID, id, rec.Body.String())
	}

	rec = post(fmt.Sprintf(`{"title":"新标题","url":"https://example.com/dead","linkType":"普通网址","replaceId":%d}`, id))
	if rec.Code != http.StatusOK {
		t.Fatalf("确认替换失败: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ID != id {
		t.Fatalf("替换响应 id=%d, want %d: %v %s", out.ID, id, err, rec.Body.String())
	}
	var title, status string
	var hiddenRaw any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title", "CheckStatus", "IsHidden" FROM "Links" WHERE "Id" = ?`), id).
		Scan(&title, &status, &hiddenRaw); err != nil {
		t.Fatalf("读替换后行失败：%v", err)
	}
	if title != "新标题" || status != "" || scanBool(hiddenRaw) {
		t.Errorf("替换后 title=%q status=%q hidden=%v, want 新标题/\"\"/false", title, status, scanBool(hiddenRaw))
	}
	if streak, _, autoHidden := readLinkAutoHide(t, a, id); streak != 0 || autoHidden.Valid {
		t.Errorf("替换后 streak=%d autoHidden=%q, want 0/NULL", streak, autoHidden.String)
	}

	// A wrong replaceId is rejected rather than replacing a row the
	// admin never saw.
	rec = post(`{"title":"x","url":"https://example.com/dead","linkType":"普通网址","replaceId":999999}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("错误 replaceId 状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	// A plain duplicate (visible, healthy) is out of scope for the
	// replace prompt: it still creates a new row, as before.
	other := testLink(t, a, "普通", "https://example.com/plain", checkOK, nil)
	_ = other
	rec = post(`{"title":"又一条","url":"https://example.com/plain","linkType":"普通网址"}`)
	if rec.Code != http.StatusOK {
		t.Errorf("普通重复新增状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// An import that skips an auto-hidden URL reports it as a replace
// candidate (still counted as skipped — it was not imported this time),
// with the imported content attached so the frontend can send it back.
func TestImportReportsAutoHiddenReplaceable(t *testing.T) {
	a := newTestApp(t)
	waitIconJobIdle(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := testLink(t, a, "旧标题", "https://example.com/dead", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), *libID, id); err != nil {
		t.Fatalf("设置发布库失败：%v", err)
	}
	failLinkNTimes(t, a, id, 3)

	imported, skipped, failed, replaceable := a.importParsedLinks([]*parsedLink{
		{SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: "新标题", URL: "https://example.com/dead"},
		{SortOrder: 2, LinkType: "普通网址", GroupName: "未分类", Title: "全新", URL: "https://example.com/fresh"},
	}, *libID, ImportAI, nil, nil)
	if imported != 1 || skipped != 1 || failed != 0 {
		t.Fatalf("导入结果 = %d/%d/%d, want 1/1/0", imported, skipped, failed)
	}
	if len(replaceable) != 1 {
		t.Fatalf("replaceable = %d 条, want 1", len(replaceable))
	}
	c := replaceable[0]
	if c.ExistingID != id || c.ExistingTitle != "旧标题" || c.Title != "新标题" || c.URL != "https://example.com/dead" {
		t.Errorf("候选 = %+v, want existingId=%d/旧标题 + 新标题/dead", c, id)
	}
}

// The replace endpoint swaps the old auto-hidden row in place; a second
// call with the same item is skipped (the row is no longer auto-hidden).
func TestReplaceHiddenEndpoint(t *testing.T) {
	a := newTestApp(t)
	waitIconJobIdle(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := testLink(t, a, "旧标题", "https://example.com/dead", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), *libID, id); err != nil {
		t.Fatalf("设置发布库失败：%v", err)
	}
	failLinkNTimes(t, a, id, 3)

	_, _, _, replaceable := a.importParsedLinks([]*parsedLink{
		{SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: "新标题", URL: "https://example.com/dead"},
	}, *libID, ImportAI, nil, nil)
	if len(replaceable) != 1 {
		t.Fatalf("replaceable = %d 条, want 1", len(replaceable))
	}
	post := func() *httptest.ResponseRecorder {
		// No libraryId: the frontend sends only {items} (P1) — the row
		// keeps its own library.
		body, _ := json.Marshal(map[string]any{"items": replaceable})
		rec := httptest.NewRecorder()
		a.handleReplaceHiddenLinks(rec, httptest.NewRequest("POST", "/api/admin/import/replace-hidden", strings.NewReader(string(body))))
		return rec
	}
	rec := post()
	if rec.Code != http.StatusOK {
		t.Fatalf("替换状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Replaced int `json:"replaced"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Replaced != 1 {
		t.Fatalf("替换响应 replaced=%d, want 1: %v %s", out.Replaced, err, rec.Body.String())
	}
	var title, status string
	var hiddenRaw any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title", "CheckStatus", "IsHidden" FROM "Links" WHERE "Id" = ?`), id).
		Scan(&title, &status, &hiddenRaw); err != nil {
		t.Fatalf("读替换后行失败：%v", err)
	}
	if title != "新标题" || status != "" || scanBool(hiddenRaw) {
		t.Errorf("替换后 title=%q status=%q hidden=%v, want 新标题/\"\"/false", title, status, scanBool(hiddenRaw))
	}
	rec = post()
	if rec.Code != http.StatusOK {
		t.Fatalf("二次替换状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Replaced != 0 {
		t.Errorf("二次替换 replaced=%d, want 0（行已不再自动隐藏）: %v %s", out.Replaced, err, rec.Body.String())
	}
}

// P2-1 (global review 2026-12-10): replacing an auto-hidden row with an
// empty title keeps the old title — it must not fall back to the bare
// domain and destroy the real title.
func TestReplaceHiddenEmptyTitleKeepsOldTitle(t *testing.T) {
	a := newTestApp(t)
	waitIconJobIdle(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := testLink(t, a, "旧标题", "https://example.com/dead", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), *libID, id); err != nil {
		t.Fatalf("设置发布库失败：%v", err)
	}
	failLinkNTimes(t, a, id, 3)

	body, _ := json.Marshal(map[string]any{"items": []map[string]any{
		{"existingId": id, "existingTitle": "旧标题", "url": "https://example.com/dead", "title": "",
			"linkType": "普通网址", "groupName": "未分类"},
	}})
	rec := httptest.NewRecorder()
	a.handleReplaceHiddenLinks(rec, httptest.NewRequest("POST", "/api/admin/import/replace-hidden", strings.NewReader(string(body))))
	if rec.Code != http.StatusOK {
		t.Fatalf("替换状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Replaced int `json:"replaced"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Replaced != 1 {
		t.Fatalf("替换响应 replaced=%d, want 1: %v %s", out.Replaced, err, rec.Body.String())
	}
	var title string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title" FROM "Links" WHERE "Id" = ?`), id).Scan(&title); err != nil {
		t.Fatalf("读替换后行失败：%v", err)
	}
	if title != "旧标题" {
		t.Errorf("空标题替换后 title=%q, want 旧标题（不应被裸域名覆盖）", title)
	}
}

// A re-submitted URL that matches an auto-hidden link is skipped with a
// distinct reason, so the visitor knows it is not a plain duplicate.
func TestSubmitAutoHiddenSkipReason(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "dead", "https://example.com/dead", "", nil)
	failLinkNTimes(t, a, id, 3)

	rec := postSubmitItems(t, a, []map[string]any{
		{"title": "新链接", "url": "https://example.com/fresh"},
		{"title": "旧链接", "url": "https://example.com/dead"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("投稿状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Accepted int `json:"accepted"`
		Skipped  []struct {
			URL    string `json:"url"`
			Reason string `json:"reason"`
		} `json:"skipped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("投稿响应解析失败：%v %s", err, rec.Body.String())
	}
	if out.Accepted != 1 || len(out.Skipped) != 1 {
		t.Fatalf("accepted=%d skipped=%d, want 1/1: %s", out.Accepted, len(out.Skipped), rec.Body.String())
	}
	if !strings.Contains(out.Skipped[0].Reason, "自动隐藏") {
		t.Errorf("跳过原因 = %q, want 提到自动隐藏", out.Skipped[0].Reason)
	}
}

// M3 (global logic 2026-12-10): submission dedup is scoped to the target
// library — the same URL may legitimately live in two libraries, so a URL
// that exists in library A must not block a submission to library B.
func TestSubmitDedupScopedToLibrary(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := testLink(t, a, "shared", "https://example.com/shared", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), *libID, id); err != nil {
		t.Fatalf("设置发布库失败：%v", err)
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"第二库", "", a.db.BoolValue(true), a.db.BoolValue(true), 2, a.db.BoolValue(false), isoTime(time.Now()))
	if err != nil {
		t.Fatalf("新建第二发布库失败：%v", err)
	}
	lib2, _ := res.LastInsertId()

	submitTo := func(lib int64) (int, int) {
		body, _ := json.Marshal(map[string]any{"libraryId": lib, "items": []map[string]any{
			{"title": "同 URL", "url": "https://example.com/shared"},
		}})
		req := httptest.NewRequest("POST", "/api/submit", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		a.handleSubmitLink(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("投稿到库 %d 返回 %d（%s）", lib, rec.Code, rec.Body.String())
		}
		var out struct {
			Accepted int `json:"accepted"`
			Skipped  []struct {
				URL    string `json:"url"`
				Reason string `json:"reason"`
			} `json:"skipped"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("投稿响应解析失败：%v %s", err, rec.Body.String())
		}
		return out.Accepted, len(out.Skipped)
	}

	// Same URL, other library: accepted.
	if accepted, skipped := submitTo(lib2); accepted != 1 || skipped != 0 {
		t.Errorf("向第二库投稿 accepted=%d skipped=%d, want 1/0", accepted, skipped)
	}
	// Same URL, same library: still a duplicate (mixed with a fresh URL so
	// the batch is not rejected wholesale with 409).
	body, _ := json.Marshal(map[string]any{"libraryId": *libID, "items": []map[string]any{
		{"title": "同 URL", "url": "https://example.com/shared"},
		{"title": "新链接", "url": "https://example.com/fresh2"},
	}})
	req := httptest.NewRequest("POST", "/api/submit", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.handleSubmitLink(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("向原库投稿返回 %d（%s）", rec.Code, rec.Body.String())
	}
	var out struct {
		Accepted int `json:"accepted"`
		Skipped  []struct {
			URL    string `json:"url"`
			Reason string `json:"reason"`
		} `json:"skipped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("投稿响应解析失败：%v %s", err, rec.Body.String())
	}
	if out.Accepted != 1 || len(out.Skipped) != 1 || out.Skipped[0].URL != "https://example.com/shared" {
		t.Errorf("向原库投稿 accepted=%d skipped=%d, want 1/1（同 URL 被跳过）: %s", out.Accepted, len(out.Skipped), rec.Body.String())
	}
}

// P1/H1 regression: an import replace keeps the old row in its own
// library. The frontend never sends libraryId, and the old fallback to
// the first library silently relocated the row on a multi-library
// install — the previous test used the default (first) library, so it
// could not see the move.
func TestReplaceHiddenKeepsLibrary(t *testing.T) {
	a := newTestApp(t)
	waitIconJobIdle(t)
	// A second library (SortOrder 2) — not the first, so a fallback to
	// the first library would be visible.
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"论坛好帖子", "", a.db.BoolValue(true), a.db.BoolValue(true), 2, a.db.BoolValue(false), isoTime(time.Now()))
	if err != nil {
		t.Fatalf("新建第二发布库失败：%v", err)
	}
	secondLib, _ := res.LastInsertId()

	id := testLink(t, a, "旧标题", "https://example.com/dead", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), secondLib, id); err != nil {
		t.Fatalf("设置发布库失败：%v", err)
	}
	failLinkNTimes(t, a, id, 3)

	_, _, _, replaceable := a.importParsedLinks([]*parsedLink{
		{SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: "新标题", URL: "https://example.com/dead"},
	}, int(secondLib), ImportAI, nil, nil)
	if len(replaceable) != 1 {
		t.Fatalf("replaceable = %d 条, want 1", len(replaceable))
	}
	// The frontend sends only {items} — no libraryId (P1).
	body, _ := json.Marshal(map[string]any{"items": replaceable})
	rec := httptest.NewRecorder()
	a.handleReplaceHiddenLinks(rec, httptest.NewRequest("POST", "/api/admin/import/replace-hidden", strings.NewReader(string(body))))
	if rec.Code != http.StatusOK {
		t.Fatalf("替换状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var libRaw any
	var title string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "LibraryId", "Title" FROM "Links" WHERE "Id" = ?`), id).Scan(&libRaw, &title); err != nil {
		t.Fatalf("读替换后行失败：%v", err)
	}
	if libID, ok := libRaw.(int64); !ok || libID != secondLib {
		t.Errorf("替换后 LibraryId=%v, want %d（行被搬进了别的库）", libRaw, secondLib)
	}
	if title != "新标题" {
		t.Errorf("替换后 title=%q, want 新标题", title)
	}
}

// The review's test gap 1: a browser verdict must never recover a row a
// server verdict auto-hid (source strength, 3A/7A) — neither an ok nor a
// failure moves the streak or the marker.
func TestBrowserVerdictCannotRecoverAutoHidden(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "dead", "https://example.com/dead", "", nil)
	failLinkNTimes(t, a, id, 3)
	if _, hidden, _ := readLinkAutoHide(t, a, id); !hidden {
		t.Fatalf("3 次服务端失效后未隐藏")
	}

	a.storeCheckResultSource(id, checkResult{Status: checkOK, HTTP: 200}, checkTaskSourceBrowser)
	if streak, hidden, autoHidden := readLinkAutoHide(t, a, id); streak != 3 || !hidden || !autoHidden.Valid {
		t.Errorf("浏览器有效探测后 streak=%d hidden=%v autoHidden=%q, want 3/true/已设置", streak, hidden, autoHidden.String)
	}
	a.storeCheckResultSource(id, checkResult{Status: checkBroken, HTTP: 404, Err: "HTTP 404"}, checkTaskSourceBrowser)
	if streak, hidden, autoHidden := readLinkAutoHide(t, a, id); streak != 3 || !hidden || !autoHidden.Valid {
		t.Errorf("浏览器失效探测后 streak=%d hidden=%v autoHidden=%q, want 3/true/已设置", streak, hidden, autoHidden.String)
	}
	// The server verdict still recovers it (sanity: the row is not stuck).
	a.storeCheckResultSource(id, checkResult{Status: checkOK, HTTP: 200}, checkTaskSourceServer)
	if streak, hidden, autoHidden := readLinkAutoHide(t, a, id); streak != 0 || hidden || autoHidden.Valid {
		t.Errorf("服务端有效探测后 streak=%d hidden=%v autoHidden=%q, want 0/false/NULL", streak, hidden, autoHidden.String)
	}
}

// M1: the import candidate lookup is keyed by first URL, like the 409
// prompt — a multi-line row matches on its first line, and a row whose
// sub-URL (LinkUrls) matches the import is a duplicate too.
func TestImportReportsAutoHiddenMultiLineAndSubURL(t *testing.T) {
	a := newTestApp(t)
	waitIconJobIdle(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	// Row A: a multi-line Url (main + mirror), auto-hidden.
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links" ("SortOrder","LinkType","GroupName","Title","Url","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","PendingTags","CheckStatus","LibraryId") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`),
		1, "普通网址", "未分类", "多行旧标题", "https://example.com/multi\nhttps://example.com/mirror", isoTime(time.Now()), int(ImportManual),
		a.db.BoolValue(false), a.db.BoolValue(false), 0, "", "", *libID)
	if err != nil {
		t.Fatalf("插入多行链接失败：%v", err)
	}
	multiID, _ := res.LastInsertId()
	// Row B: a single-line Url with a sub-URL in LinkUrls, auto-hidden.
	subID := testLink(t, a, "附属旧标题", "https://example.com/main", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), *libID, subID); err != nil {
		t.Fatalf("设置发布库失败：%v", err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "LinkUrls" ("LinkId","Url","SortOrder") VALUES (?,?,?)`), subID, "https://example.com/alias", 0); err != nil {
		t.Fatalf("插入附属地址失败：%v", err)
	}
	failLinkNTimes(t, a, int(multiID), 3)
	failLinkNTimes(t, a, subID, 3)

	_, skipped, _, replaceable := a.importParsedLinks([]*parsedLink{
		{SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: "多行新", URL: "https://example.com/multi"},
		{SortOrder: 2, LinkType: "普通网址", GroupName: "未分类", Title: "附属新", URL: "https://example.com/alias"},
		{SortOrder: 3, LinkType: "普通网址", GroupName: "未分类", Title: "全新", URL: "https://example.com/fresh"},
	}, *libID, ImportAI, nil, nil)
	if skipped != 2 {
		t.Fatalf("skipped = %d, want 2", skipped)
	}
	if len(replaceable) != 2 {
		t.Fatalf("replaceable = %d 条, want 2", len(replaceable))
	}
	got := map[int]bool{}
	for _, c := range replaceable {
		got[c.ExistingID] = true
	}
	if !got[int(multiID)] || !got[subID] {
		t.Errorf("候选 existingId = %v, want %d 与 %d", got, multiID, subID)
	}
}

// M3: editing a link to a new first URL resets the probe state — the old
// verdict, streak and digest streak start belong to the old address. An
// auto-hidden row comes back visible with it; a manual hide stays.
func TestEditURLResetsCheckState(t *testing.T) {
	a := newTestApp(t)
	putURL := func(id int, url string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("PUT", "/api/admin/links/"+strconv.Itoa(id), strings.NewReader(`{"url":`+strconv.Quote(url)+`}`))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleUpdateLink(rec, req)
		return rec
	}
	readState := func(id int) (status string, streak int, hidden bool, autoHidden sql.NullString) {
		t.Helper()
		var hiddenRaw, failedAtRaw any
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckStatus", "CheckFailStreak", "IsHidden", "AutoHiddenAt", "CheckFailedAt" FROM "Links" WHERE "Id" = ?`), id).
			Scan(&status, &streak, &hiddenRaw, &autoHidden, &failedAtRaw); err != nil {
			t.Fatalf("读链接 #%d 失败：%v", id, err)
		}
		hidden = scanBool(hiddenRaw)
		if !scanTime(failedAtRaw).IsZero() {
			t.Errorf("CheckFailedAt 应为空，实际 %v", failedAtRaw)
		}
		return
	}

	// 2 failures, then a new address: one more failure must not hide it.
	flaky := testLink(t, a, "摇摆", "https://example.com/old", "", nil)
	failLinkNTimes(t, a, flaky, 2)
	if rec := putURL(flaky, "https://example.com/new"); rec.Code != http.StatusOK {
		t.Fatalf("改地址失败: %d %s", rec.Code, rec.Body.String())
	}
	if status, streak, hidden, autoHidden := readState(flaky); status != "" || streak != 0 || hidden || autoHidden.Valid {
		t.Errorf("改地址后 status=%q streak=%d hidden=%v autoHidden=%q, want \"\"/0/false/NULL", status, streak, hidden, autoHidden.String)
	}
	failLinkNTimes(t, a, flaky, 1)
	if _, hidden, _ := readLinkAutoHide(t, a, flaky); hidden {
		t.Errorf("改地址后 1 次失效就隐藏了，want 再给 3 次机会")
	}

	// Auto-hidden, then a new address: the hide goes with the old address.
	dead := testLink(t, a, "失效", "https://example.com/dead", "", nil)
	failLinkNTimes(t, a, dead, 3)
	if rec := putURL(dead, "https://example.com/alive"); rec.Code != http.StatusOK {
		t.Fatalf("改地址失败: %d %s", rec.Code, rec.Body.String())
	}
	if status, streak, hidden, autoHidden := readState(dead); status != "" || streak != 0 || hidden || autoHidden.Valid {
		t.Errorf("自动隐藏行改地址后 status=%q streak=%d hidden=%v autoHidden=%q, want \"\"/0/false/NULL", status, streak, hidden, autoHidden.String)
	}

	// Manually hidden + a new address: the manual hide is the admin's own
	// choice and stays, even though the probe state resets.
	manual := testLink(t, a, "手动", "https://example.com/manual", "", nil)
	failLinkNTimes(t, a, manual, 2)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = ? WHERE "Id" = ?`), a.db.BoolValue(true), manual); err != nil {
		t.Fatalf("手动隐藏失败：%v", err)
	}
	if rec := putURL(manual, "https://example.com/manual-new"); rec.Code != http.StatusOK {
		t.Fatalf("改地址失败: %d %s", rec.Code, rec.Body.String())
	}
	if status, streak, hidden, autoHidden := readState(manual); status != "" || streak != 0 || !hidden || autoHidden.Valid {
		t.Errorf("手动隐藏行改地址后 status=%q streak=%d hidden=%v autoHidden=%q, want \"\"/0/true/NULL", status, streak, hidden, autoHidden.String)
	}
}

// P2-4: the direct import endpoint now goes through importParsedLinks —
// a repeated URL is skipped, and an auto-hidden URL comes back as a
// replace candidate instead of a visible duplicate row.
func TestImportLinksDedupAndReplaceable(t *testing.T) {
	a := newTestApp(t)
	waitIconJobIdle(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	post := func(items []LinkInfoDto) *httptest.ResponseRecorder {
		body, _ := json.Marshal(items)
		rec := httptest.NewRecorder()
		a.handleImportLinks(rec, httptest.NewRequest("POST", "/api/admin/import/links?libraryId="+strconv.Itoa(*libID), strings.NewReader(string(body))))
		return rec
	}
	var out struct {
		Imported    int               `json:"imported"`
		Skipped     int               `json:"skipped"`
		Replaceable []ReplaceLinkItem `json:"replaceable"`
	}
	rec := post([]LinkInfoDto{{Title: "直达", URL: "https://example.com/direct"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("首次导入状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Imported != 1 || out.Skipped != 0 {
		t.Fatalf("首次导入 = %+v, want imported=1 skipped=0: %v", out, err)
	}
	rec = post([]LinkInfoDto{{Title: "直达又来", URL: "https://example.com/direct"}})
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Imported != 0 || out.Skipped != 1 {
		t.Fatalf("重复导入 = %+v, want imported=0 skipped=1: %v", out, err)
	}

	id := testLink(t, a, "旧标题", "https://example.com/dead", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), *libID, id); err != nil {
		t.Fatalf("设置发布库失败：%v", err)
	}
	failLinkNTimes(t, a, id, 3)
	rec = post([]LinkInfoDto{{Title: "新标题", URL: "https://example.com/dead"}})
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Imported != 0 || out.Skipped != 1 || len(out.Replaceable) != 1 || out.Replaceable[0].ExistingID != id {
		t.Fatalf("自动隐藏导入 = %+v, want imported=0 skipped=1 replaceable=[%d]: %v", out, id, err)
	}
}

// Grey-link batch re-check (Phase 6 #2): the autohidden scope covers only
// auto-hidden links — not manual hides, not other failed links — and a
// healthy verdict brings them back. The button count comes from
// checkCounts; with no grey links left, submitting the scope is an error.
func TestCheckAutohiddenScope(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	startTestCheckWorker(t, a)

	grey1 := testLink(t, a, "grey1", "https://example.com/grey1", "", nil)
	grey2 := testLink(t, a, "grey2", "https://example.com/grey2", "", nil)
	failLinkNTimes(t, a, grey1, 3)
	failLinkNTimes(t, a, grey2, 3)
	// Neither of these is grey: a manually hidden failed link and a
	// visible failed link must stay out of the scope.
	manual := testLink(t, a, "manual", "https://example.com/manual", checkBroken, nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = ? WHERE "Id" = ?`), a.db.BoolValue(true), manual); err != nil {
		t.Fatalf("设置手动隐藏失败: %v", err)
	}
	testLink(t, a, "bad", "https://example.com/bad", checkBroken, nil)

	counts, err := a.checkCounts()
	if err != nil || counts["autohidden"] != 2 {
		t.Fatalf("checkCounts autohidden = %d (err %v), want 2", counts["autohidden"], err)
	}

	_, dto := submitCheckRun(t, a, `{"scope":"autohidden"}`)
	if dto.Total != 2 {
		t.Fatalf("灰链任务 total = %d, want 2", dto.Total)
	}
	task := waitCheckTaskDone(t, a, dto.ID, 10*time.Second)
	if task.Ok != 2 || task.Failed != 0 {
		t.Fatalf("灰链任务 ok=%d failed=%d, want 2/0", task.Ok, task.Failed)
	}
	for _, id := range []int{grey1, grey2} {
		if _, hidden, autoHidden := readLinkAutoHide(t, a, id); hidden || autoHidden.Valid {
			t.Errorf("灰链 #%d 应恢复可见, hidden=%v autoHidden=%q", id, hidden, autoHidden.String)
		}
	}
	if _, hidden, _ := readLinkAutoHide(t, a, manual); !hidden {
		t.Errorf("手动隐藏的链接不应被灰链重检碰")
	}

	counts, err = a.checkCounts()
	if err != nil || counts["autohidden"] != 0 {
		t.Fatalf("恢复后 checkCounts autohidden = %d (err %v), want 0", counts["autohidden"], err)
	}
	if _, err := a.submitCheckTask("autohidden", "server", "manual", nil, false); err == nil {
		t.Fatalf("无灰链时提交 autohidden 应报错")
	}
}

// A grey link that still fails the re-check stays hidden with its original
// hide time; only the streak grows.
func TestCheckAutohiddenStillFailing(t *testing.T) {
	a := newTestApp(t)
	old := linkCheckClient
	linkCheckClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("gone")), Header: http.Header{}, Request: r}, nil
	})}
	t.Cleanup(func() { linkCheckClient = old })
	startTestCheckWorker(t, a)

	id := testLink(t, a, "grey", "https://example.com/grey", "", nil)
	failLinkNTimes(t, a, id, 3)
	_, hidden, autoHidden := readLinkAutoHide(t, a, id)
	if !hidden || !autoHidden.Valid {
		t.Fatalf("种子灰链状态不对: hidden=%v autoHidden=%q", hidden, autoHidden.String)
	}

	_, dto := submitCheckRun(t, a, `{"scope":"autohidden"}`)
	task := waitCheckTaskDone(t, a, dto.ID, 10*time.Second)
	if task.Ok != 0 || task.Failed != 1 {
		t.Fatalf("灰链任务 ok=%d failed=%d, want 0/1", task.Ok, task.Failed)
	}
	streak, hidden, after := readLinkAutoHide(t, a, id)
	if !hidden || after.String != autoHidden.String || streak != 4 {
		t.Errorf("仍失败的灰链 hidden=%v autoHidden=%q streak=%d, want true/%q/4", hidden, after.String, streak, autoHidden.String)
	}
}

// Guards around the autohidden scope: browser source is rejected (it could
// never recover a server-verdict grey link), a soft-deleted grey link is
// not counted, candidates come oldest-hidden first, and the scope label
// used in notifications names the grey set.
func TestCheckAutohiddenGuards(t *testing.T) {
	a := newTestApp(t)

	if _, err := a.submitCheckTask("autohidden", "browser", "manual", nil, false); err == nil {
		t.Fatalf("autohidden + browser 应被拒绝")
	}
	if got := checkScopeLabel("autohidden"); got != "手动检测（灰链）" {
		t.Errorf("checkScopeLabel(autohidden) = %q, want 手动检测（灰链）", got)
	}

	now := time.Now().UTC()
	mkGrey := func(title string, hiddenAgo time.Duration) int {
		id := testLink(t, a, title, "https://example.com/"+title, checkBroken, nil)
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = ?, "AutoHiddenAt" = ? WHERE "Id" = ?`),
			a.db.BoolValue(true), isoTime(now.Add(-hiddenAgo)), id); err != nil {
			t.Fatalf("种灰链失败: %v", err)
		}
		return id
	}
	newest := mkGrey("newest", time.Hour)
	oldest := mkGrey("oldest", 72*time.Hour)
	middle := mkGrey("middle", 24*time.Hour)
	deleted := mkGrey("deleted", 48*time.Hour)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ? WHERE "Id" = ?`), a.db.BoolValue(true), deleted); err != nil {
		t.Fatalf("软删灰链失败: %v", err)
	}

	counts, err := a.checkCounts()
	if err != nil || counts["autohidden"] != 3 {
		t.Fatalf("checkCounts autohidden = %d (err %v), want 3（软删不计）", counts["autohidden"], err)
	}
	targets, err := a.checkCandidatesFiltered(nil, "autohidden", 500, time.Time{}, nil)
	if err != nil {
		t.Fatalf("取灰链候选失败: %v", err)
	}
	want := []int{oldest, middle, newest}
	if len(targets) != len(want) {
		t.Fatalf("灰链候选 %d 条, want %d", len(targets), len(want))
	}
	for i, id := range want {
		if targets[i].ID != id {
			t.Errorf("候选[%d] = #%d, want #%d（隐藏最久优先）", i, targets[i].ID, id)
		}
	}
}
