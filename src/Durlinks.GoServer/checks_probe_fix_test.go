package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// placeholders is the shared IN-list builder (checks.go); the exact
// signature is part of the cross-file contract with check_tasks.go and
// check_browser.go.
func TestInPlaceholders(t *testing.T) {
	cases := []struct {
		n    int
		want string
	}{
		{-1, ""},
		{0, ""},
		{1, "?"},
		{2, "?,?"},
		{3, "?,?,?"},
	}
	for _, c := range cases {
		if got := placeholders(c.n); got != c.want {
			t.Errorf("placeholders(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

// insertCheckLink inserts a link row with explicit CreatedAt / CheckedAt so
// the candidate filter's timestamp comparisons can be tested at exact
// boundaries. A zero checkedAt leaves the column NULL (never checked).
func insertCheckLink(t *testing.T, a *App, title, url, status string, checkedAt, createdAt time.Time) int {
	t.Helper()
	var checked any
	if !checkedAt.IsZero() {
		checked = isoTime(checkedAt)
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links"
		("SortOrder","LinkType","GroupName","Title","Url","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","PendingTags","CheckStatus","CheckedAt")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`),
		1, "普通网址", "未分类", title, url, isoTime(createdAt), int(ImportManual),
		a.db.BoolValue(false), a.db.BoolValue(false), 0, "", status, checked)
	if err != nil {
		t.Fatalf("插入链接失败: %v", err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

func checkCandidateIDs(t *testing.T, got []checkTarget) map[int]bool {
	t.Helper()
	ids := make(map[int]bool, len(got))
	for _, c := range got {
		ids[c.ID] = true
	}
	return ids
}

// A link probed in the exact same millisecond as the task's StartedAt must
// still be taken by the task (inclusive <=, not strict <), and a link created
// after the task started must wait for the next task (snapshot on CreatedAt).
func TestCheckCandidatesMillisecondTieAndSnapshot(t *testing.T) {
	a := newTestApp(t)
	started := time.Now().UTC().Truncate(time.Millisecond)
	before := started.Add(-time.Hour)

	tieID := insertCheckLink(t, a, "tie", "https://example.com/tie", checkOK, started, before)
	failedTieID := insertCheckLink(t, a, "failed-tie", "https://example.com/failed-tie", checkBroken, started, before)
	oldID := insertCheckLink(t, a, "old", "https://example.com/old", checkOK, started.Add(-72*time.Hour), started.Add(-72*time.Hour))
	neverID := insertCheckLink(t, a, "never", "https://example.com/never", "", time.Time{}, before)
	newID := insertCheckLink(t, a, "new", "https://example.com/new", "", time.Time{}, started.Add(time.Hour))
	failedNewID := insertCheckLink(t, a, "failed-new", "https://example.com/failed-new", checkBroken, time.Time{}, started.Add(time.Hour))

	all, err := a.checkCandidatesFiltered(nil, "all", 100, started, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := checkCandidateIDs(t, all)
	for _, want := range []int{tieID, failedTieID, oldID, neverID} {
		if !got[want] {
			t.Errorf("all candidates missing #%d (want it included)", want)
		}
	}
	if got[newID] {
		t.Errorf("all candidates include #%d, a link created after the task started (want snapshot)", newID)
	}

	failed, err := a.checkCandidatesFiltered(nil, "failed", 100, started, nil)
	if err != nil {
		t.Fatal(err)
	}
	gotFailed := checkCandidateIDs(t, failed)
	if !gotFailed[failedTieID] {
		t.Errorf("failed candidates missing #%d (CheckedAt == StartedAt, want it included)", failedTieID)
	}
	if gotFailed[failedNewID] {
		t.Errorf("failed candidates include #%d, a link created after the task started (want snapshot)", failedNewID)
	}
}

// readLinkCheckRow reads the probe columns of one link row back.
func readLinkCheckRow(t *testing.T, a *App, id int) (status, source string, httpCode int, checkedAt string) {
	t.Helper()
	var ca sql.NullString
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckStatus","CheckSource","CheckHttp","CheckedAt" FROM "Links" WHERE "Id" = ?`), id).
		Scan(&status, &source, &httpCode, &ca)
	if err != nil {
		t.Fatalf("读链接 #%d 检测列失败: %v", id, err)
	}
	return status, source, httpCode, ca.String
}

// A browser verdict never overwrites a server verdict on the same row, in
// either direction of strength; a server verdict always overwrites a browser
// one, and a browser verdict overwrites an older browser one.
func TestStoreCheckResultSourceStrength(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "x", "https://example.com/x", "", nil)

	// Server blocked, then browser ok: the row keeps the server verdict.
	a.storeCheckResultSource(id, checkResult{Status: checkBlocked, HTTP: 403, Err: "HTTP 403 Forbidden"}, checkTaskSourceServer)
	status, source, code, checkedAt := readLinkCheckRow(t, a, id)
	if status != checkBlocked || source != checkTaskSourceServer || code != 403 {
		t.Fatalf("after server blocked: status=%s source=%s http=%d, want blocked/server/403", status, source, code)
	}
	a.storeCheckResultSource(id, checkResult{Status: checkOK}, checkTaskSourceBrowser)
	status, source, code, checkedAt2 := readLinkCheckRow(t, a, id)
	if status != checkBlocked || source != checkTaskSourceServer || code != 403 {
		t.Errorf("browser ok overwrote server blocked: status=%s source=%s http=%d, want blocked/server/403", status, source, code)
	}
	// DISPUTED #7: the verdict is kept, but CheckedAt is stamped to the
	// probe time (the browser did probe the link) — it must never move
	// backwards. Asserting equality here would be wrong and racy: the two
	// stamps are 1 ms apart whenever they straddle a millisecond boundary.
	if checkedAt2 < checkedAt {
		t.Errorf("browser ok moved CheckedAt backwards %q -> %q, want it kept or stamped forward", checkedAt, checkedAt2)
	}

	// Server ok, then browser unreachable: the row keeps the server verdict.
	a.storeCheckResultSource(id, checkResult{Status: checkOK, HTTP: 200}, checkTaskSourceServer)
	a.storeCheckResultSource(id, checkResult{Status: checkUnreachable, Err: "浏览器检测：无法访问"}, checkTaskSourceBrowser)
	status, source, code, _ = readLinkCheckRow(t, a, id)
	if status != checkOK || source != checkTaskSourceServer || code != 200 {
		t.Errorf("browser unreachable overwrote server ok: status=%s source=%s http=%d, want ok/server/200", status, source, code)
	}

	// Browser ok first, then server blocked: the server verdict overwrites.
	id2 := testLink(t, a, "y", "https://example.com/y", "", nil)
	a.storeCheckResultSource(id2, checkResult{Status: checkOK}, checkTaskSourceBrowser)
	status, source, code, _ = readLinkCheckRow(t, a, id2)
	if status != checkOK || source != checkTaskSourceBrowser {
		t.Fatalf("browser ok did not land on a fresh row: status=%s source=%s, want ok/browser", status, source)
	}
	a.storeCheckResultSource(id2, checkResult{Status: checkBlocked, HTTP: 403, Err: "HTTP 403 Forbidden"}, checkTaskSourceServer)
	status, source, code, _ = readLinkCheckRow(t, a, id2)
	if status != checkBlocked || source != checkTaskSourceServer || code != 403 {
		t.Errorf("server blocked did not overwrite browser ok: status=%s source=%s http=%d, want blocked/server/403", status, source, code)
	}

	// Browser overwrites browser (a row that never had a server verdict).
	id3 := testLink(t, a, "z", "https://example.com/z", "", nil)
	a.storeCheckResultSource(id3, checkResult{Status: checkBlocked, HTTP: 403, Err: "HTTP 403 Forbidden"}, checkTaskSourceBrowser)
	a.storeCheckResultSource(id3, checkResult{Status: checkUnreachable, Err: "浏览器检测：无法访问"}, checkTaskSourceBrowser)
	status, source, _, _ = readLinkCheckRow(t, a, id3)
	if status != checkUnreachable || source != checkTaskSourceBrowser {
		t.Errorf("browser unreachable did not overwrite browser blocked: status=%s source=%s, want unreachable/browser", status, source)
	}
}

// A 200 verification page is blocked (server side); a Turnstile-only form page
// is ok now (1B: turnstile no longer a standalone marker); a normal 200 page
// stays ok; 403 is blocked; a 503 with challenge markers is blocked while a
// 503 without markers is warn (2C); a non-HTML 200 is not sniffed at all. A
// sniff failure (GET error) keeps the original ok verdict.
func TestCheckOneLinkChallengePage(t *testing.T) {
	gets := map[string]int{}
	ranges := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets[r.URL.Path]++
			ranges[r.URL.Path] = r.Header.Get("Range")
		}
		switch r.URL.Path {
		case "/challenge":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`<html><head><title>Attention Required | Cloudflare</title></head><body><div class="cf-challenge">Verify you are human</div><script src="https://challenges.cloudflare.com/turnstile/v0/api.js"></script></body></html>`))
			}
		case "/turnstile":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`<html><body><div class="cf-turnstile" data-sitekey="x"></div><script src="https://challenges.cloudflare.com/turnstile/v0/api.js"></script></body></html>`))
			}
		case "/turnstile-script":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`<html><body><script src="https://challenges.cloudflare.com/turnstile/v0/api.js"></script></body></html>`))
			}
		case "/challenge-padded":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`<html><head><style>` + strings.Repeat("/* padding */", 200) + `</style></head><body><div class="cf-challenge">Verify you are human</div></body></html>`))
			}
		case "/normal":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`<html><body><h1>Hello</h1><p>A normal page.</p></body></html>`))
			}
		case "/binary":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
		case "/forbidden":
			w.WriteHeader(http.StatusForbidden)
		case "/unavailable":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/unavailable-challenge":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`<html><head><title>Attention Required | Cloudflare</title></head><body><div class="cf-challenge">Verify you are human</div></body></html>`))
			}
		case "/unavailable-plain":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`<html><body><h1>Service Unavailable</h1><p>Please try again later.</p></body></html>`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	old := linkCheckClient
	linkCheckClient = server.Client()
	t.Cleanup(func() { linkCheckClient = old })

	app := &App{}
	cases := []struct {
		path       string
		wantStatus string
		wantHTTP   int
		wantGET    bool
	}{
		{"/challenge", checkBlocked, 200, true},
		{"/challenge-padded", checkBlocked, 200, true}, // P2-1: strong markers past the old 2 KB window still hit
		{"/turnstile", checkOK, 200, true},             // 1B: Turnstile-only form page is ok now
		{"/turnstile-script", checkOK, 200, true},      // L4: only the Turnstile api.js host, no other signal
		{"/normal", checkOK, 200, true},
		{"/binary", checkOK, 200, false},
		{"/forbidden", checkBlocked, 403, true},             // 403 falls back to GET
		{"/unavailable", checkBlocked, 503, false},          // no Content-Type: sniff skipped, stays blocked
		{"/unavailable-challenge", checkBlocked, 503, true}, // 2C: 503 + challenge markers
		{"/unavailable-plain", checkWarn, 503, true},        // 2C: 503 without markers
	}
	for _, c := range cases {
		res := app.checkOneLink(context.Background(), server.URL+c.path)
		if res.Status != c.wantStatus || res.HTTP != c.wantHTTP {
			t.Errorf("checkOneLink(%s) = status %s http %d, want %s/%d (err %q)", c.path, res.Status, res.HTTP, c.wantStatus, c.wantHTTP, res.Err)
		}
		if (gets[c.path] > 0) != c.wantGET {
			t.Errorf("checkOneLink(%s) made %d GET requests, wantGET=%v", c.path, gets[c.path], c.wantGET)
		}
	}
	if ranges["/challenge"] != "bytes=0-65535" {
		t.Errorf("sniff GET Range = %q, want bytes=0-65535", ranges["/challenge"])
	}
	if ranges["/unavailable-plain"] != "bytes=0-65535" {
		t.Errorf("503 sniff GET Range = %q, want bytes=0-65535", ranges["/unavailable-plain"])
	}
	if res := app.checkOneLink(context.Background(), server.URL+"/challenge"); res.Status != checkBlocked || !strings.Contains(res.Err, "人机验证") {
		t.Errorf("challenge-page error = %q, want it to explain the verification page", res.Err)
	}
}

// 503 嗅探失败也降级为 warn：HEAD 返回 503 + text/html，ranged GET 出错。
func TestCheckOneLink503SniffFailureDowngradesToWarn(t *testing.T) {
	old := linkCheckClient
	linkCheckClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return nil, errors.New("connection reset by peer")
		}
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    r,
		}, nil
	})}
	t.Cleanup(func() { linkCheckClient = old })

	res := (&App{}).checkOneLink(context.Background(), "https://example.com/unavailable")
	if res.Status != checkWarn || res.HTTP != 503 {
		t.Errorf("503 sniff failure result = %+v, want warn/503", res)
	}
}

// Sniff failure must not change the ok verdict: HEAD says 200 text/html, the
// ranged GET errors out.
func TestCheckOneLinkChallengeSniffFailureKeepsOK(t *testing.T) {
	old := linkCheckClient
	linkCheckClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return nil, errors.New("connection reset by peer")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    r,
		}, nil
	})}
	t.Cleanup(func() { linkCheckClient = old })

	res := (&App{}).checkOneLink(context.Background(), "https://example.com/challenge")
	if res.Status != checkOK || res.HTTP != 200 {
		t.Errorf("sniff failure result = %+v, want ok/200", res)
	}
}

// 0 links + scheduled checks enabled: the tick must not log a failure every
// minute. It advances LastRunAt once (submit-failure side of the LastRunAt
// rule) and creates no task; a second tick stays quiet for a full interval.
func TestCheckScheduleTickEmptyLibraryAdvancesLastRun(t *testing.T) {
	a := newTestApp(t)
	cs, _ := a.loadCheckSettings()
	cs.Enabled = true
	cs.IntervalHours = 24
	cs.Notify = false
	if err := a.saveCheckSettings(cs); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckSettings" SET "LastRunAt" = ? WHERE "Id" = 1`),
		isoTime(time.Now().Add(-25*time.Hour))); err != nil {
		t.Fatal(err)
	}

	a.checkScheduleTick()
	got, _ := a.loadCheckSettings()
	if got.LastRunAt == nil || time.Since(*got.LastRunAt) > time.Minute {
		t.Fatalf("after empty-library tick LastRunAt = %v, want within the last minute", got.LastRunAt)
	}
	if got.LastRunStatus != "没有需要检测的链接" {
		t.Errorf("LastRunStatus = %q, want 没有需要检测的链接", got.LastRunStatus)
	}
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "CheckTasks"`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("tick created %d tasks (err %v), want 0", n, err)
	}

	a.checkScheduleTick()
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "CheckTasks"`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("second tick created %d tasks (err %v), want 0", n, err)
	}
}
