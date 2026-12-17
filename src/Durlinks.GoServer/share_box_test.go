package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 收纳箱分享: mint filters to publicly visible ids, the share page
// re-checks visibility per view, expired/unknown codes 404 friendly.

func mintShareBox(t *testing.T, a *App, ids []int) (int, shareBoxCreateResponse, string) {
	t.Helper()
	body, _ := json.Marshal(shareBoxCreateRequest{LinkIDs: ids})
	req := httptest.NewRequest("POST", "/api/share-box", strings.NewReader(string(body)))
	req.RemoteAddr = "203.0.113.9:12345"
	rec := httptest.NewRecorder()
	a.handleCreateShareBox(rec, req)
	var resp shareBoxCreateResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp, rec.Body.String()
}

func getSharePage(t *testing.T, a *App, code string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("GET", "/s/"+code, nil)
	rec := httptest.NewRecorder()
	a.handleSharePage(rec, req)
	return rec.Code, rec.Body.String()
}

func TestShareBoxMintAndView(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	one := insertClickLink(t, a, "box-one", libID, 0, false, 0, false)
	two := insertClickLink(t, a, "box-two", libID, 0, false, 0, false)
	hidden := insertClickLink(t, a, "box-hidden", libID, 0, true, 0, false)
	pending := insertClickLink(t, a, "box-pending", libID, 0, true, SubmissionPending, false)
	deleted := insertClickLink(t, a, "box-deleted", libID, 0, false, 0, true)

	// Order preserved, dupes/unknown/hidden/pending/deleted filtered.
	code, resp, body := mintShareBox(t, a, []int{two, hidden, one, two, 999999, pending, deleted})
	if code != http.StatusOK {
		t.Fatalf("生成分享应 200，实际 %d: %s", code, body)
	}
	if resp.Count != 2 || resp.Requested != 6 {
		t.Errorf("count=%d requested=%d, want 2/6", resp.Count, resp.Requested)
	}
	if len(resp.Code) != shareBoxCodeLen || resp.URL != "/s/"+resp.Code {
		t.Errorf("短码异常: %+v", resp)
	}
	if resp.ExpiresAt == "" {
		t.Errorf("应带过期时间")
	}

	status, page := getSharePage(t, a, resp.Code)
	if status != http.StatusOK {
		t.Fatalf("分享页应 200，实际 %d", status)
	}
	for _, want := range []string{"box-one", "box-two", "有人分享了 2 条链接"} {
		if !strings.Contains(page, want) {
			t.Errorf("分享页缺 %q", want)
		}
	}
	for _, banned := range []string{"box-hidden", "box-pending", "box-deleted"} {
		if strings.Contains(page, banned) {
			t.Errorf("分享页不应出现 %q", banned)
		}
	}
	// Collector order: two before one.
	if strings.Index(page, "box-two") > strings.Index(page, "box-one") {
		t.Errorf("分享页应保持收纳顺序")
	}

	// Hiding a link after minting drops it from the page.
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "Links" SET "IsHidden" = `+a.db.True()+` WHERE "Id" = ?`), two); err != nil {
		t.Fatal(err)
	}
	_, page = getSharePage(t, a, resp.Code)
	if strings.Contains(page, "box-two") || !strings.Contains(page, "box-one") {
		t.Errorf("隐藏后分享页应只剩 box-one")
	}
}

func TestShareBoxRejects(t *testing.T) {
	a := newTestApp(t)
	libID, _ := a.db.resolveLibraryID(nil)
	hidden := insertClickLink(t, a, "only-hidden", libID, 0, true, 0, false)

	if code, _, _ := mintShareBox(t, a, nil); code != http.StatusBadRequest {
		t.Errorf("空收纳箱应 400，实际 %d", code)
	}
	if code, _, _ := mintShareBox(t, a, []int{hidden}); code != http.StatusBadRequest {
		t.Errorf("全部不可见应 400，实际 %d", code)
	}
	many := make([]int, shareBoxMaxLinks+1)
	for i := range many {
		many[i] = i + 1
	}
	if code, _, _ := mintShareBox(t, a, many); code != http.StatusBadRequest {
		t.Errorf("超上限应 400，实际 %d", code)
	}
}

func TestShareBoxMissingAndExpired(t *testing.T) {
	a := newTestApp(t)
	status, page := getSharePage(t, a, "NoSuchCode12")
	if status != http.StatusNotFound || !strings.Contains(page, "这个分享链接不存在") {
		t.Errorf("不存在短码应友好 404，实际 %d", status)
	}

	// Expired row: friendly expired page, still 404.
	past := isoTime(time.Now().UTC().Add(-time.Hour))
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`INSERT INTO "ShareBoxes" ("Code", "LinkIds", "CreatedAt", "ExpiresAt") VALUES (?, ?, ?, ?)`),
		"ExpiredCode1", "[1]", past, past); err != nil {
		t.Fatal(err)
	}
	status, page = getSharePage(t, a, "ExpiredCode1")
	if status != http.StatusNotFound || !strings.Contains(page, "已过期") {
		t.Errorf("过期短码应友好 404，实际 %d", status)
	}
}

func TestShareBoxRateLimit(t *testing.T) {
	a := newTestApp(t)
	a.shareBoxGuard = newQueryLimiter(10*time.Minute, 2)
	libID, _ := a.db.resolveLibraryID(nil)
	id := insertClickLink(t, a, "rl-one", libID, 0, false, 0, false)
	for i := 0; i < 2; i++ {
		if code, _, body := mintShareBox(t, a, []int{id}); code != http.StatusOK {
			t.Fatalf("第 %d 次生成应 200，实际 %d: %s", i+1, code, body)
		}
	}
	if code, _, _ := mintShareBox(t, a, []int{id}); code != http.StatusTooManyRequests {
		t.Errorf("超限流应 429，实际 %d", code)
	}
}

// The public home page carries the box button on cards plus the
// floating box + panel markup the front-end script drives.
func TestShareBoxHomeMarkup(t *testing.T) {
	a := newTestApp(t)
	libID, _ := a.db.resolveLibraryID(nil)
	insertClickLink(t, a, "markup-one", libID, 0, false, 0, false)
	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()
	a.handleWebIndex(rec, req)
	page := rec.Body.String()
	for _, want := range []string{"box-btn", "＋ 收纳", "boxFab", "boxDialog", "durlinks_box_v1", "/api/share-box"} {
		if !strings.Contains(page, want) {
			t.Errorf("首页缺收纳箱标记 %q", want)
		}
	}
}

// Daily cap: shareBoxDailyMax successful mints per IP per day;
// validation failures do not consume quota, over-cap answers 429
// with the explicit daily message.
func TestShareBoxDailyCap(t *testing.T) {
	a := newTestApp(t)
	a.shareBoxDaily = newShareBoxDailyLimiter(2)
	libID, _ := a.db.resolveLibraryID(nil)
	id := insertClickLink(t, a, "daily-one", libID, 0, false, 0, false)
	hidden := insertClickLink(t, a, "daily-hidden", libID, 0, true, 0, false)

	// A rejected mint must not burn daily quota.
	if code, _, _ := mintShareBox(t, a, []int{hidden}); code != http.StatusBadRequest {
		t.Fatalf("不可见应 400，实际 %d", code)
	}
	for i := 0; i < 2; i++ {
		if code, _, body := mintShareBox(t, a, []int{id}); code != http.StatusOK {
			t.Fatalf("第 %d 次生成应 200，实际 %d: %s", i+1, code, body)
		}
	}
	code, _, body := mintShareBox(t, a, []int{id})
	if code != http.StatusTooManyRequests || !strings.Contains(body, "每天 20 次") {
		t.Errorf("超每日上限应 429 并明示，实际 %d: %s", code, body)
	}
}

// The share page offers bookmark-HTML and text export of the shared
// links.
func TestSharePageExportButtons(t *testing.T) {
	a := newTestApp(t)
	libID, _ := a.db.resolveLibraryID(nil)
	id := insertClickLink(t, a, "export-one", libID, 0, false, 0, false)
	_, resp, _ := mintShareBox(t, a, []int{id})
	_, page := getSharePage(t, a, resp.Code)
	for _, want := range []string{"shareExportHtml", "导出书签文件", "shareExportTxt", "导出文本清单", "NETSCAPE-Bookmark-file-1"} {
		if !strings.Contains(page, want) {
			t.Errorf("分享页缺导出标记 %q", want)
		}
	}
}

// End-to-end through publicHandler: portGuard must let the exact
// POST /api/share-box through (and /s/{code} render), while other
// writes stay 403 on the read-only port.
func TestShareBoxPublicHandler(t *testing.T) {
	a := newTestApp(t)
	a.webMode = "go"
	libID, _ := a.db.resolveLibraryID(nil)
	id := insertClickLink(t, a, "handler-one", libID, 0, false, 0, false)
	h := a.publicHandler()

	body, _ := json.Marshal(shareBoxCreateRequest{LinkIDs: []int{id}})
	req := httptest.NewRequest("POST", "/api/share-box", strings.NewReader(string(body)))
	req.RemoteAddr = "203.0.113.10:12345"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("公开端口生成分享应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var resp shareBoxCreateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Code == "" {
		t.Fatalf("响应异常: %v %s", err, rec.Body.String())
	}
	req = httptest.NewRequest("GET", resp.URL, nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "handler-one") {
		t.Errorf("分享页应 200 且含链接，实际 %d", rec.Code)
	}
	// Other writes remain blocked on the public port.
	req = httptest.NewRequest("POST", "/api/admin/links", strings.NewReader("{}"))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("公开端口其他写应 403，实际 %d", rec.Code)
	}
}
