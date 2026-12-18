package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// 四查第 3 组（及第 8 组 webui sort 旁路）: share daily cap is an
// atomic reservation, POST /api/share-box requires a JSON
// Content-Type, expiry copy follows the configured ShareExpireDays,
// and ?sort=hot|featured cannot bypass a disabled tab.

func fourChecksMintShareBox(t *testing.T, a *App, ids []int, contentType string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(shareBoxCreateRequest{LinkIDs: ids})
	req := httptest.NewRequest("POST", "/api/share-box", strings.NewReader(string(body)))
	req.RemoteAddr = "203.0.113.9:12345"
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	a.handleCreateShareBox(rec, req)
	return rec.Code, rec.Body.String()
}

// Concurrent reservations from one IP never overshoot the cap;
// releasing returns the slot (idempotently), other IPs and the
// unlimited setting are unaffected, and stale days are swept.
func TestFourChecksShareDailyTryAcquireConcurrent(t *testing.T) {
	l := newShareBoxDailyLimiter()
	now := time.Now()
	const limit, workers = 10, 64
	var mu sync.Mutex
	var releases []func()
	okCount := 0
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, ok := l.tryAcquire("198.51.100.7", now, limit)
			if !ok {
				return
			}
			mu.Lock()
			okCount++
			releases = append(releases, release)
			mu.Unlock()
		}()
	}
	wg.Wait()
	if okCount != limit {
		t.Fatalf("并发预留成功 %d 次，期望恰好日限 %d", okCount, limit)
	}
	// Full: same IP refused, another IP still has its own quota.
	if _, ok := l.tryAcquire("198.51.100.7", now, limit); ok {
		t.Fatal("达上限后同 IP 不应再预留成功")
	}
	if release, ok := l.tryAcquire("198.51.100.8", now, limit); !ok {
		t.Fatal("其他 IP 不应受影响")
	} else {
		release()
	}
	// Releasing one slot (twice — idempotent) frees exactly one.
	releases[0]()
	releases[0]()
	release, ok := l.tryAcquire("198.51.100.7", now, limit)
	if !ok {
		t.Fatal("释放后应能再预留")
	}
	if _, ok := l.tryAcquire("198.51.100.7", now, limit); ok {
		t.Fatal("重复 release 不应多放出一个名额")
	}
	release()
	for _, r := range releases[1:] {
		r()
	}
	// Unlimited reserves nothing: its release must not eat quota.
	for i := 0; i < 3; i++ {
		release, ok := l.tryAcquire("198.51.100.9", now, 0)
		if !ok {
			t.Fatal("不限额应始终成功")
		}
		release()
	}
	if _, ok := l.tryAcquire("198.51.100.9", now, 1); !ok {
		t.Fatal("不限额的 release 不应扣掉后续名额")
	}
	// A stale day's entries are swept on the next day's acquire.
	stale := newShareBoxDailyLimiter()
	if _, ok := stale.tryAcquire("198.51.100.7", now.Add(-48*time.Hour), 1); !ok {
		t.Fatal("前天预留应成功")
	}
	if _, ok := stale.tryAcquire("198.51.100.7", now, 1); !ok {
		t.Fatal("新一天应有新名额")
	}
	if len(stale.counts) != 1 {
		t.Fatalf("过期天应被扫掉，counts=%v", stale.counts)
	}
}

// Concurrent mint requests from one IP: exactly the daily cap
// succeeds, the rest get the daily 429 (no peek-then-record race).
func TestFourChecksShareBoxConcurrentMintsDailyCap(t *testing.T) {
	a := newTestApp(t)
	a.shareBoxDaily = newShareBoxDailyLimiter()
	if err := a.saveShareDailyLimit(3); err != nil {
		t.Fatal(err)
	}
	libID, _ := a.db.resolveLibraryID(nil)
	id := insertClickLink(t, a, "fc-concurrent", libID, 0, false, 0, false)

	const workers = 12
	codes := make([]int, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body, _ := json.Marshal(shareBoxCreateRequest{LinkIDs: []int{id}})
			req := httptest.NewRequest("POST", "/api/share-box", strings.NewReader(string(body)))
			req.RemoteAddr = "203.0.113.9:12345"
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			a.handleCreateShareBox(rec, req)
			codes[i] = rec.Code
		}(i)
	}
	wg.Wait()
	okCount, limited := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			okCount++
		case http.StatusTooManyRequests:
			limited++
		default:
			t.Errorf("并发铸造出现意外状态码 %d", c)
		}
	}
	if okCount != 3 || limited != workers-3 {
		t.Fatalf("并发铸造成功 %d / 限流 %d，期望 3 / %d", okCount, limited, workers-3)
	}
}

// Non-JSON Content-Type is 415 and burns no quota; a validation
// failure releases its reservation; only the minted box counts.
func TestFourChecksShareBoxContentTypeAndRelease(t *testing.T) {
	a := newTestApp(t)
	a.shareBoxDaily = newShareBoxDailyLimiter()
	if err := a.saveShareDailyLimit(1); err != nil {
		t.Fatal(err)
	}
	libID, _ := a.db.resolveLibraryID(nil)
	id := insertClickLink(t, a, "fc-ct", libID, 0, false, 0, false)
	hidden := insertClickLink(t, a, "fc-ct-hidden", libID, 0, true, 0, false)

	for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded", ""} {
		if code, body := fourChecksMintShareBox(t, a, []int{id}, ct); code != http.StatusUnsupportedMediaType {
			t.Errorf("Content-Type %q 应 415，实际 %d: %s", ct, code, body)
		}
	}
	// Validation failure (all ids invisible) releases the slot.
	if code, _ := fourChecksMintShareBox(t, a, []int{hidden}, "application/json"); code != http.StatusBadRequest {
		t.Fatalf("全部不可见应 400，实际 %d", code)
	}
	// Case-insensitive JSON with charset mints fine — proving the
	// 415s and the 400 above consumed none of the single slot.
	if code, body := fourChecksMintShareBox(t, a, []int{id}, "Application/JSON; charset=utf-8"); code != http.StatusOK {
		t.Fatalf("JSON 生成应 200，实际 %d: %s", code, body)
	}
	if code, _ := fourChecksMintShareBox(t, a, []int{id}, "application/json"); code != http.StatusTooManyRequests {
		t.Errorf("成功铸造后应达日限 429，实际 %d", code)
	}
}

// Expiry copy follows the configured ShareExpireDays on both the
// home dialog label and the expired share page.
func TestFourChecksShareExpireDaysDynamic(t *testing.T) {
	a := newTestApp(t)
	fc := defaultFrontControls()
	fc.ShareExpireDays = 30
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	_, page := getFront(t, a, "/")
	if !strings.Contains(page, "分享链接（30 天内有效）") || strings.Contains(page, "90 天内有效") {
		t.Error("首页分享标签应动态显示 30 天")
	}
	past := isoTime(time.Now().UTC().Add(-time.Hour))
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`INSERT INTO "ShareBoxes" ("Code", "LinkIds", "CreatedAt", "ExpiresAt") VALUES (?, ?, ?, ?)`),
		"FcExpired001", "[1]", past, past); err != nil {
		t.Fatal(err)
	}
	status, page := getSharePage(t, a, "FcExpired001")
	if status != http.StatusNotFound || !strings.Contains(page, "有效期为 30 天") {
		t.Errorf("过期页应动态显示 30 天，实际 %d", status)
	}
}

// ?sort=hot|featured reproduces the tab ranking only while that
// tab is enabled; disabled, it falls back to the default sort.
func TestFourChecksSortParamTabGate(t *testing.T) {
	a := newTestApp(t)
	libID, _ := a.db.resolveLibraryID(nil)
	old := insertClickLink(t, a, "sortgate-old", libID, 5, false, 0, false)
	insertClickLink(t, a, "sortgate-new", libID, 0, false, 0, false)
	// sortgate-old is older, most-clicked and starred: it leads
	// under hot/featured, trails under the latest default.
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "Links" SET "CreatedAt" = ?, "IsStarred" = `+a.db.True()+`, "StarredAt" = ? WHERE "Id" = ?`),
		isoTime(time.Now().Add(-48*time.Hour)), a.db.now(), old); err != nil {
		t.Fatal(err)
	}
	oldFirst := func(url string) bool {
		_, page := getFront(t, a, url)
		return strings.Index(page, "sortgate-old") < strings.Index(page, "sortgate-new")
	}
	if oldFirst("/") {
		t.Fatal("默认最新排序应 sortgate-new 在前")
	}
	if !oldFirst("/?sort=hot") || !oldFirst("/?sort=featured") {
		t.Fatal("Tab 开启时 ?sort=hot|featured 应 sortgate-old 在前")
	}
	fc := defaultFrontControls()
	fc.FeaturedTabEnabled = false
	fc.HotTabEnabled = false
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	if oldFirst("/?sort=hot") {
		t.Error("热门 Tab 关闭时 ?sort=hot 不应旁路到热门排序")
	}
	if oldFirst("/?sort=featured") {
		t.Error("精选 Tab 关闭时 ?sort=featured 不应旁路到精选排序")
	}
}
