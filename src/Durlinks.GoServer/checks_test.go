package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Status classification drives the badge, the filter and the notification, so the
// mapping from HTTP code / error to status must not drift.
func TestClassifyCheckStatus(t *testing.T) {
	cases := []struct {
		code int
		want string
	}{
		{200, checkOK},
		{204, checkOK},
		{301, checkWarn}, // still a redirect after following them: loop or refused hop
		{401, checkBlocked},
		{403, checkBlocked},
		{451, checkBlocked},
		{404, checkBroken},
		{410, checkBroken},
		{400, checkBroken},
		{408, checkTimeout},
		{429, checkWarn},
		{500, checkWarn},
		{503, checkBlocked}, // 503 defaults to blocked; checkOneLink downgrades to warn when the body has no challenge markers (2C)
		{504, checkTimeout},
	}
	for _, c := range cases {
		if got := classifyCheckStatus(c.code).Status; got != c.want {
			t.Errorf("classifyCheckStatus(%d) = %s, want %s", c.code, got, c.want)
		}
	}
	if got := classifyCheckError(context.DeadlineExceeded, time.Second).Status; got != checkTimeout {
		t.Errorf("deadline = %s, want timeout", got)
	}
	if got := classifyCheckError(&tlsError{}, time.Second).Status; got != checkUnreachable {
		t.Errorf("tls failure = %s, want unreachable", got)
	}
}

type tlsError struct{}

func (e *tlsError) Error() string { return "tls: handshake failure" }

func TestCheckStatusLabels(t *testing.T) {
	want := map[string]string{
		"": checkStatusLabels[""], checkOK: "有效", checkBroken: "失效", checkBlocked: "受限",
		checkWarn: "异常", checkUnreachable: "无法访问", checkTimeout: "超时", checkUnsupported: "不支持",
	}
	for status, label := range want {
		if got := checkStatusLabel(status); got != label {
			t.Errorf("label(%q) = %q, want %q", status, got, label)
		}
	}
	// Healthy statuses keep the notification quiet; everything else wakes it.
	for _, s := range []string{checkOK, checkUnsupported, ""} {
		if !checkSuccess(s) {
			t.Errorf("%q should count as healthy", s)
		}
	}
	for _, s := range []string{checkBroken, checkBlocked, checkWarn, checkUnreachable, checkTimeout} {
		if checkSuccess(s) {
			t.Errorf("%q must count as failed", s)
		}
	}
}

// testLink inserts a minimal link row and returns its id.
func testLink(t *testing.T, a *App, title, url, status string, checkedAt *time.Time) int {
	t.Helper()
	var checked any
	if checkedAt != nil {
		checked = isoTime(*checkedAt)
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links"
		("SortOrder","LinkType","GroupName","Title","Url","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","PendingTags","CheckStatus","CheckedAt")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`),
		1, "普通网址", "未分类", title, url, isoTime(time.Now()), int(ImportManual),
		a.db.BoolValue(false), a.db.BoolValue(false), 0, "", status, checked)
	if err != nil {
		t.Fatalf("插入链接失败: %v", err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

// "失败项" must only include unhealthy rows, and "全部" must rotate from the
// least recently checked (never-checked first) so the scheduler covers the library.
func TestCheckCandidates(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	okID := testLink(t, a, "ok", "https://example.com/ok", checkOK, &now)
	badID := testLink(t, a, "bad", "https://example.com/bad", checkBroken, &now)
	old := now.Add(-72 * time.Hour)
	oldID := testLink(t, a, "old-ok", "https://example.com/old", checkOK, &old)
	newID := testLink(t, a, "never", "https://example.com/new", "", nil)

	failed, err := a.checkCandidates(nil, "failed", 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(failed) != 1 || failed[0].ID != badID {
		t.Fatalf("failed candidates = %+v, want only #%d", failed, badID)
	}

	all, err := a.checkCandidates(nil, "all", 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 {
		t.Fatalf("all candidates = %d, want 4", len(all))
	}
	if all[0].ID != newID {
		t.Errorf("first candidate = #%d, want the never-checked #%d", all[0].ID, newID)
	}
	if all[1].ID != oldID {
		t.Errorf("second candidate = #%d, want the oldest checked #%d", all[1].ID, oldID)
	}

	sel, err := a.checkCandidates([]int{okID, oldID}, "selected", 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(sel) != 2 {
		t.Fatalf("selected candidates = %d, want 2", len(sel))
	}
	if _, err := a.checkCandidates(nil, "selected", 100, nil); err == nil {
		t.Error("selected scope with no ids should fail")
	}
}

// M1 (global logic 2026-12-10): pending submissions are never probed — a
// pending row must not appear in any check scope, not even when explicitly
// selected, so it cannot accumulate probe state before approval.
func TestCheckCandidatesExcludePending(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	okID := testLink(t, a, "ok", "https://example.com/ok", checkOK, &now)
	// A pending submission with a failed probe state (as if probed before).
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links"
		("SortOrder","LinkType","GroupName","Title","Url","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","PendingTags","CheckStatus","CheckFailStreak")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`),
		1, "普通网址", "未分类", "pending", "https://example.com/pending", isoTime(now), int(ImportManual),
		a.db.BoolValue(true), a.db.BoolValue(false), SubmissionPending, "", checkBroken, 3)
	if err != nil {
		t.Fatalf("插入待审核链接失败: %v", err)
	}
	pendingID, _ := res.LastInsertId()

	for _, scope := range []string{"all", "failed", "selected"} {
		ids := []int{okID, int(pendingID)}
		if scope != "selected" {
			ids = nil
		}
		got, err := a.checkCandidates(ids, scope, 100, nil)
		if err != nil {
			t.Fatalf("%s 候选查询失败: %v", scope, err)
		}
		for _, c := range got {
			if c.ID == int(pendingID) {
				t.Errorf("%s 候选集不应包含待审核行 #%d", scope, pendingID)
			}
		}
	}
	if all, err := a.checkCandidates(nil, "all", 100, nil); err != nil {
		t.Fatal(err)
	} else if len(all) != 1 || all[0].ID != okID {
		t.Fatalf("all 候选集 = %+v, want 只有 #%d", all, okID)
	}
}

// A run must write each result back onto the link, and the counters must add up.
func TestCheckRunWritesStatus(t *testing.T) {
	old := linkCheckClient
	linkCheckClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/gone"):
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
		case strings.HasSuffix(r.URL.Path, "/blocked"):
			return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
		case strings.HasSuffix(r.URL.Path, "/slow"):
			return nil, context.DeadlineExceeded
		default:
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok")), Header: http.Header{}, Request: r}, nil
		}
	})}
	t.Cleanup(func() { linkCheckClient = old })
	globalCheckJob = &checkJob{}
	t.Cleanup(func() { globalCheckJob = &checkJob{} })

	a := newTestApp(t)
	// No notifications during the test: the channel config lives in the same DB,
	// which is closed as soon as the test returns.
	cs, _ := a.loadCheckSettings()
	cs.Notify = false
	if err := a.saveCheckSettings(cs); err != nil {
		t.Fatal(err)
	}
	okID := testLink(t, a, "ok", "https://example.com/ok", "", nil)
	goneID := testLink(t, a, "gone", "https://example.com/gone", "", nil)
	blockedID := testLink(t, a, "blocked", "https://example.com/blocked", "", nil)
	slowID := testLink(t, a, "slow", "https://example.com/slow", "", nil)
	magnetID := testLink(t, a, "magnet", "magnet:?xt=urn:btih:abc", "", nil)

	targets, err := a.checkCandidates(nil, "all", 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !a.startCheckRun(targets, "all") {
		t.Fatal("startCheckRun refused")
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if !globalCheckJob.snapshot().Running {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st := globalCheckJob.snapshot(); st.Running {
		t.Fatalf("job still running: %+v", st)
	}

	want := map[int]string{
		okID: checkOK, goneID: checkBroken, blockedID: checkBlocked,
		slowID: checkTimeout, magnetID: checkUnsupported,
	}
	for id, wantStatus := range want {
		var status string
		var checked any
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckStatus","CheckedAt" FROM "Links" WHERE "Id" = ?`), id).
			Scan(&status, &checked); err != nil {
			t.Fatalf("读取 #%d 失败: %v", id, err)
		}
		if status != wantStatus {
			t.Errorf("link #%d status = %q, want %q", id, status, wantStatus)
		}
		if scanTime(checked).IsZero() {
			t.Errorf("link #%d has no CheckedAt", id)
		}
	}

	st := globalCheckJob.snapshot()
	if st.Total != 5 || st.Done != 5 || st.Ok != 1 || st.Failed != 3 || st.Unsupported != 1 {
		t.Errorf("job counters = %+v, want total/done 5, ok 1, failed 3, unsupported 1", st)
	}
}

// Settings round-trip, and the list endpoint must filter + count by status.
func TestCheckSettingsAndListFilters(t *testing.T) {
	a := newTestApp(t)
	globalCheckJob = &checkJob{}
	t.Cleanup(func() { globalCheckJob = &checkJob{} })

	if s, err := a.loadCheckSettings(); err != nil || s.IntervalHours != 24 || !s.Notify || s.Enabled {
		t.Fatalf("defaults = %+v (err %v)", s, err)
	}
	s, _ := a.loadCheckSettings()
	s.Enabled = true
	s.IntervalHours = 6
	s.AiAuto = true
	if err := a.saveCheckSettings(s); err != nil {
		t.Fatal(err)
	}
	got, err := a.loadCheckSettings()
	if err != nil || !got.Enabled || got.IntervalHours != 6 || !got.AiAuto {
		t.Fatalf("saved settings = %+v (err %v)", got, err)
	}

	testLink(t, a, "ok", "https://example.com/a", checkOK, nil)
	testLink(t, a, "broken", "https://example.com/b", checkBroken, nil)
	testLink(t, a, "never", "https://example.com/c", "", nil)

	req := httptest.NewRequest(http.MethodGet, "/api/admin/checks?status=failed", nil)
	rec := httptest.NewRecorder()
	a.handleListChecks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d: %s", rec.Code, rec.Body.String())
	}
	var page CheckPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].Status != checkBroken {
		t.Fatalf("failed filter = %+v", page)
	}
	if len(page.Groups) != 1 || len(page.Groups[0].Items) != 1 {
		t.Fatalf("failed filter groups = %+v", page.Groups)
	}
	if page.Counts["total"] != 3 || page.Counts["ok"] != 1 || page.Counts["failed"] != 1 || page.Counts["unchecked"] != 1 {
		t.Errorf("counts = %+v", page.Counts)
	}
	if page.Items[0].StatusLabel != "失效" {
		t.Errorf("statusLabel = %q, want 失效", page.Items[0].StatusLabel)
	}

	// Search must hit the title too.
	req = httptest.NewRequest(http.MethodGet, "/api/admin/checks?q=never", nil)
	rec = httptest.NewRecorder()
	a.handleListChecks(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || page.Items[0].Title != "never" {
		t.Errorf("search result = %+v", page)
	}
}

// AI-assisted analysis stores one sentence pair next to the failing link.
func TestAnalyzeCheckRow(t *testing.T) {
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"cause\":\"下载页已改版，旧直链失效\",\"advice\":\"到官网重新获取下载地址并更新链接\"}"}}]}`))
	}))
	defer llm.Close()

	a := newTestApp(t)
	insertTestLlmConfig(t, a, llm.URL, "k")
	id := testLink(t, a, "旧直链", "https://example.com/gone", checkBroken, nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckHttp" = 404, "CheckError" = 'HTTP 404 Not Found' WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}

	req := httptestNewJSON(t, http.MethodPost, "/api/admin/checks/analyze", `{"ids":[`+itoa(id)+`]}`)
	rec := httptestRecord(a.handleAnalyzeChecks, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("analyze status = %d: %s", rec.Code, rec.Body.String())
	}
	var ai, aiAt any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckAi","CheckAiAt" FROM "Links" WHERE "Id" = ?`), id).Scan(&ai, &aiAt); err != nil {
		t.Fatal(err)
	}
	note, _ := ai.(string)
	if !strings.Contains(note, "原因：") || !strings.Contains(note, "建议：") {
		t.Errorf("stored AI note = %q", note)
	}
	if scanTime(aiAt).IsZero() {
		t.Error("CheckAiAt not set")
	}

	// A healthy row is not analyzed (the model would have nothing to explain).
	okID := testLink(t, a, "ok", "https://example.com/ok", checkOK, nil)
	req = httptestNewJSON(t, http.MethodPost, "/api/admin/checks/analyze", `{"ids":[`+itoa(okID)+`]}`)
	rec = httptestRecord(a.handleAnalyzeChecks, req)
	if rec.Code == http.StatusOK {
		t.Errorf("analyzing a healthy link should fail, got 200")
	}
}

// Regression: the check index used to be created together with the table, so a
// legacy database (Links without the Check* columns) failed at startup with
// `column "CheckStatus" does not exist` and the service refused to boot. The
// column must be added first, then indexed.
func TestInitUpgradesLegacyLinksWithoutCheckColumns(t *testing.T) {
	cfg := &Config{}
	cfg.Database.Provider = "sqlite"
	cfg.Database.Path = "legacy.db"
	db, err := OpenDB(cfg, t.TempDir())
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.sql.Exec(`CREATE TABLE "Links" (
		"Id" INTEGER NOT NULL CONSTRAINT "PK_Links" PRIMARY KEY AUTOINCREMENT,
		"SortOrder" INTEGER NOT NULL,
		"LinkType" TEXT NOT NULL,
		"GroupName" TEXT NOT NULL,
		"Title" TEXT NOT NULL,
		"Url" TEXT NOT NULL,
		"CreatedAt" TEXT NOT NULL,
		"ImportSource" INTEGER NOT NULL,
		"IsHidden" INTEGER NOT NULL,
		"IsDeleted" INTEGER NOT NULL
	)`); err != nil {
		t.Fatalf("创建旧版 Links 失败: %v", err)
	}
	if err := db.Init(func(string, ...any) {}); err != nil {
		t.Fatalf("旧库升级后启动失败: %v", err)
	}
	for _, col := range []string{"CheckStatus", "CheckHttp", "CheckError", "CheckLatency", "CheckedAt", "CheckAi", "CheckAiAt"} {
		if !db.columnExists("Links", col) {
			t.Errorf("升级后缺少列 %s", col)
		}
	}
	var idx string
	if err := db.sql.QueryRow(`SELECT name FROM sqlite_master WHERE type='index' AND name='IX_Links_CheckStatus'`).Scan(&idx); err != nil {
		t.Errorf("检测索引未创建: %v", err)
	}
}

func TestCheckOneLinkRejectsInvalidURLsWithoutNetwork(t *testing.T) {
	old := linkCheckClient
	requests := 0
	linkCheckClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("unexpected network request")
	})}
	t.Cleanup(func() { linkCheckClient = old })

	for _, raw := range []string{"", "example.com", "ftp://example.com/file", "http://", "http://%zz"} {
		res := (&App{}).checkOneLink(context.Background(), raw)
		if res.Status != checkUnsupported || res.Err == "" {
			t.Errorf("checkOneLink(%q) = %+v, want an explained unsupported result", raw, res)
		}
	}
	if requests != 0 {
		t.Fatalf("invalid URLs triggered %d network requests", requests)
	}
}

type checkTimeoutError struct{}

func (checkTimeoutError) Error() string   { return "i/o timeout" }
func (checkTimeoutError) Timeout() bool   { return true }
func (checkTimeoutError) Temporary() bool { return true }

func TestClassifyCheckErrorBoundaries(t *testing.T) {
	if got := classifyCheckError(checkTimeoutError{}, time.Second).Status; got != checkTimeout {
		t.Errorf("net.Error timeout = %s, want timeout", got)
	}
	if got := classifyCheckError(&net.DNSError{Err: "no such host", IsNotFound: true}, time.Second).Status; got != checkUnreachable {
		t.Errorf("DNS failure = %s, want unreachable", got)
	}
	if got := classifyCheckError(context.Canceled, time.Second); got.Status != checkWarn || got.Err != "检测已取消" {
		t.Errorf("cancellation = %+v", got)
	}

	wrapped := &url.Error{Op: "Head", URL: "https://user:pass@example.com/?token=secret", Err: errors.New("stopped after 10 redirects")}
	res := classifyCheckError(wrapped, time.Second)
	if res.Status != checkWarn || !strings.Contains(res.Err, "重定向") {
		t.Errorf("redirect failure = %+v", res)
	}
	if strings.Contains(res.Err, "secret") || strings.Contains(res.Err, "user:pass") {
		t.Errorf("stored error leaked URL credentials/query: %q", res.Err)
	}
}

func TestCheckOneLinkHeadFallbackAndRedirect(t *testing.T) {
	var headFallback, getFallback int
	var headRange, getRange string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fallback":
			if r.Method == http.MethodHead {
				headFallback++
				headRange = r.Header.Get("Range")
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			getFallback++
			getRange = r.Header.Get("Range")
			w.WriteHeader(http.StatusOK)
		case "/redirect":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	old := linkCheckClient
	linkCheckClient = server.Client()
	t.Cleanup(func() { linkCheckClient = old })

	res := (&App{}).checkOneLink(context.Background(), server.URL+"/fallback")
	if res.Status != checkOK || headFallback != 1 || getFallback != 1 {
		t.Fatalf("HEAD fallback = %+v, HEAD %d, GET %d", res, headFallback, getFallback)
	}
	if headRange != "" || getRange != "bytes=0-65535" {
		t.Errorf("Range headers: HEAD=%q GET=%q", headRange, getRange)
	}

	res = (&App{}).checkOneLink(context.Background(), server.URL+"/redirect")
	if res.Status != checkOK || res.FinalURL != server.URL+"/final" {
		t.Errorf("redirect result = %+v", res)
	}
	if getFallback != 1 {
		t.Errorf("successful redirect unexpectedly used GET fallback %d times", getFallback-1)
	}
}

func TestCheckOneLinkTimeoutDoesNotRetryWithGET(t *testing.T) {
	old := linkCheckClient
	getRequests := 0
	linkCheckClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			getRequests++
		}
		return nil, context.DeadlineExceeded
	})}
	t.Cleanup(func() { linkCheckClient = old })

	res := (&App{}).checkOneLink(context.Background(), "https://example.com/slow")
	if res.Status != checkTimeout || getRequests != 0 {
		t.Errorf("timeout result = %+v, GET requests = %d", res, getRequests)
	}
}

func TestCheckOneLinkRedirectFailureDoesNotRetryWithGET(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer server.Close()
	old := linkCheckClient
	getRequests := 0
	client := server.Client()
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("重定向次数过多")
		}
		return nil
	}
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			getRequests++
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	linkCheckClient = client
	t.Cleanup(func() { linkCheckClient = old })

	res := (&App{}).checkOneLink(context.Background(), server.URL+"/loop")
	if res.Status != checkWarn || res.HTTP != http.StatusFound || !strings.Contains(res.Err, "重定向") {
		t.Errorf("redirect loop result = %+v", res)
	}
	if getRequests != 0 {
		t.Errorf("redirect loop triggered %d GET requests", getRequests)
	}
}

func TestGroupCheckRows(t *testing.T) {
	one, two := 1, 2
	oneName, twoName := "开发工具", "资源影音"
	items := []CheckRowDto{
		{ID: 1, LibraryID: &one, LibraryName: &oneName},
		{ID: 2, LibraryID: &one, LibraryName: &oneName, Status: checkUnsupported},
		{ID: 3, LibraryID: &two, LibraryName: &twoName},
		{ID: 4},
	}
	groups := groupCheckRows(items)
	if len(groups) != 3 || len(groups[0].Items) != 2 || len(groups[1].Items) != 1 || len(groups[2].Items) != 1 {
		t.Fatalf("groups = %+v", groups)
	}
	if groups[0].LibraryName != "开发工具" || groups[1].LibraryName != "资源影音" || groups[2].LibraryName != "未分配发布库" {
		t.Errorf("group names = %+v", groups)
	}
	// P3-14: unsupported rows are counted in their own bucket, so the
	// per-group buckets always add up to Total.
	if groups[0].Unsupported != 1 || groups[0].Total != 2 {
		t.Errorf("unsupported group = %+v, want total=2 unsupported=1", groups[0])
	}
	if groups[0].OK+groups[0].Failed+groups[0].Unchecked+groups[0].Unsupported != groups[0].Total {
		t.Errorf("group buckets do not add up to total: %+v", groups[0])
	}
}

func TestCheckListGroupsByLibrary(t *testing.T) {
	a := newTestApp(t)
	var libID int
	var libName string
	if err := a.db.sql.QueryRow(`SELECT "Id","Name" FROM "PublishLibraries" ORDER BY "SortOrder","Id" LIMIT 1`).Scan(&libID, &libName); err != nil {
		t.Fatal(err)
	}
	assigned := testLink(t, a, "assigned", "https://example.com/assigned", checkOK, nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), libID, assigned); err != nil {
		t.Fatal(err)
	}
	testLink(t, a, "unassigned", "https://example.com/unassigned", checkOK, nil)

	rec := httptestRecord(a.handleListChecks, httptest.NewRequest(http.MethodGet, "/api/admin/checks", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d: %s", rec.Code, rec.Body.String())
	}
	var page CheckPage
	mustUnmarshal(t, rec.Body.Bytes(), &page)
	if page.Total != 2 || len(page.Items) != 2 || len(page.Groups) != 2 {
		t.Fatalf("grouped page = %+v", page)
	}
	counts := map[string]int{}
	for _, group := range page.Groups {
		counts[group.LibraryName] = len(group.Items)
	}
	if counts[libName] != 1 || counts["未分配发布库"] != 1 {
		t.Errorf("library groups = %+v", counts)
	}
}

func TestCheckListGroupedOverview(t *testing.T) {
	a := newTestApp(t)
	var libID int
	var libName string
	if err := a.db.sql.QueryRow(`SELECT "Id","Name" FROM "PublishLibraries" ORDER BY "SortOrder","Id" LIMIT 1`).Scan(&libID, &libName); err != nil {
		t.Fatal(err)
	}
	failedID := testLink(t, a, "failed", "https://example.com/failed", checkUnreachable, nil)
	uncheckedID := testLink(t, a, "unchecked", "https://example.com/unchecked", "", nil)
	unsupportedID := testLink(t, a, "unsupported", "magnet:?xt=urn:btih:abc", checkUnsupported, nil)
	testLink(t, a, "orphan", "https://example.com/orphan", "", nil)
	for _, id := range []int{failedID, uncheckedID, unsupportedID} {
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), libID, id); err != nil {
			t.Fatal(err)
		}
	}

	rec := httptestRecord(a.handleListChecks, httptest.NewRequest(http.MethodGet, "/api/admin/checks?grouped=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("grouped status = %d: %s", rec.Code, rec.Body.String())
	}
	var page CheckPage
	mustUnmarshal(t, rec.Body.Bytes(), &page)
	if !page.Grouped || page.Total != 4 || len(page.Groups) != 2 {
		t.Fatalf("grouped page = %+v", page)
	}
	byName := map[string]CheckGroup{}
	for _, group := range page.Groups {
		byName[group.LibraryName] = group
	}
	libGroup := byName[libName]
	// P3-14: unsupported is its own bucket; the buckets add up to Total.
	if libGroup.Total != 3 || libGroup.Failed != 1 || libGroup.Unchecked != 1 || libGroup.Unsupported != 1 || len(libGroup.Items) != 3 {
		t.Errorf("library group = %+v", libGroup)
	}
	if libGroup.OK+libGroup.Failed+libGroup.Unchecked+libGroup.Unsupported != libGroup.Total {
		t.Errorf("library group buckets do not add up to total: %+v", libGroup)
	}
	if len(libGroup.Items) > 0 && libGroup.Items[0].Status != checkUnreachable {
		t.Errorf("failed row must be previewed first, got %+v", libGroup.Items[0])
	}
	if byName["未分配发布库"].Total != 1 {
		t.Errorf("unassigned group = %+v", byName["未分配发布库"])
	}
}

func TestLinkListIncludesCheckResult(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "broken", "https://example.com/broken", checkUnreachable, nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckHttp" = 0, "CheckError" = ?, "CheckLatency" = 12, "CheckedAt" = ? WHERE "Id" = ?`),
		"域名解析失败", isoTime(time.Now()), id); err != nil {
		t.Fatal(err)
	}
	rec := httptestRecord(a.handleAdminLinks, httptest.NewRequest(http.MethodGet, "/api/admin/links?page=1&pageSize=20", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("links status = %d: %s", rec.Code, rec.Body.String())
	}
	var page PagedResult
	mustUnmarshal(t, rec.Body.Bytes(), &page)
	if len(page.Items) != 1 {
		t.Fatalf("items = %+v", page.Items)
	}
	it := page.Items[0]
	if it.CheckStatus != checkUnreachable || it.CheckStatusLabel != "无法访问" || it.CheckError != "域名解析失败" || it.CheckLatency != 12 || it.CheckedAt == nil {
		t.Errorf("publish link check fields = %+v", it)
	}
}

func TestPublishLinkRowsHaveCheckAction(t *testing.T) {
	var out bytes.Buffer
	err := adminTemplate.ExecuteTemplate(&out, "linkRows", linkRowsOf([]LinkDto{{
		ID: 42, Title: "示例", URL: "https://example.com",
		CheckStatus: checkUnreachable, CheckStatusLabel: "无法访问", CheckError: "域名解析失败",
	}}, true, true, false, false))
	if err != nil {
		t.Fatal(err)
	}
	html := out.String()
	if !strings.Contains(html, "runCheckOne(") || !strings.Contains(html, ",this)") || !strings.Contains(html, ">检测</button>") {
		t.Fatalf("publish row has no single-link check action: %s", html)
	}
	if !strings.Contains(html, "check-unreachable") || !strings.Contains(html, "无法访问") || !strings.Contains(html, "域名解析失败") {
		t.Fatalf("publish row does not render the check result: %s", html)
	}
}

// 分组页复用同一个行模板，只是不带检测列：漏了这个开关就会多出一个空 <td>，
// 十列的表头和行就对不上。
func TestGroupedLinkRowsOmitCheckColumn(t *testing.T) {
	var out bytes.Buffer
	err := adminTemplate.ExecuteTemplate(&out, "linkRows", linkRowsOf([]LinkDto{{
		ID: 7, Title: "分组页", URL: "https://example.com",
		CheckStatus: checkBroken, CheckStatusLabel: "失效",
	}}, false, true, false, true))
	if err != nil {
		t.Fatal(err)
	}
	html := out.String()
	// 「失效」本身会出现在 row-dead 的 title 提示里，所以只断言检测列特有的标记。
	for _, absent := range []string{"publish-check-cell", "runCheckOne(", "check-broken"} {
		if strings.Contains(html, absent) {
			t.Fatalf("分组页不应渲染检测列，出现了 %q：%s", absent, html)
		}
	}
	// 灰底与行内操作两组页面都要保留
	for _, want := range []string{`class="row-dead"`, "openLinkEdit(", "setHidden(", "delOne("} {
		if !strings.Contains(html, want) {
			t.Fatalf("分组页缺少 %s：%s", want, html)
		}
	}
}

// 表头与行共用同一个开关，但仍是两个 define：这里锁死列数一致，避免以后只改一边。
func TestLinkTableColumnParity(t *testing.T) {
	row := []LinkDto{{ID: 1, Title: "t", URL: "https://example.com", CheckStatusLabel: "未检测"}}
	for _, tc := range []struct {
		name       string
		withCheck  bool
		withSelect bool
		withRowAI  bool
		columns    int
	}{
		{"发布库", true, true, false, 13},
		{"分组页", false, true, true, 12},
		{"精选", true, true, true, 13},
	} {
		var head, body bytes.Buffer
		if err := adminTemplate.ExecuteTemplate(&head, "linksTableHead", linkRowsOf(row, tc.withCheck, tc.withSelect, false, tc.withRowAI)); err != nil {
			t.Fatalf("%s 表头渲染失败：%v", tc.name, err)
		}
		if err := adminTemplate.ExecuteTemplate(&body, "linkRows", linkRowsOf(row, tc.withCheck, tc.withSelect, false, tc.withRowAI)); err != nil {
			t.Fatalf("%s 行渲染失败：%v", tc.name, err)
		}
		// "<thead" 也以 "<th" 开头，所以分开数带属性与不带属性的单元格
		th := strings.Count(head.String(), "<th>") + strings.Count(head.String(), "<th ")
		td := strings.Count(body.String(), "<td")
		if th != tc.columns || td != tc.columns {
			t.Fatalf("%s 列数应为 %d，实际 th=%d td=%d", tc.name, tc.columns, th, td)
		}
		// 编辑独立成列、操作合并其余（2026-12-16）：两列的表头与单元格标记
		// 必须成对出现，sticky 定位靠 col-edit/col-ops 类名。
		for _, marker := range []string{"col-edit", "col-ops"} {
			if !strings.Contains(head.String(), marker) || !strings.Contains(body.String(), marker) {
				t.Fatalf("%s 缺少拆列标记 %s", tc.name, marker)
			}
		}
		// 单行 AI 补料按钮只从发布管理移除；精选与分组页保留并并入操作列。
		hasAI := strings.Contains(body.String(), "enrichOne(")
		if !tc.withRowAI && hasAI {
			t.Fatalf("%s 不应再渲染单行 AI 按钮", tc.name)
		}
		if tc.withRowAI && !hasAI {
			t.Fatalf("%s 应保留单行 AI 按钮", tc.name)
		}
		// 操作列只剩「更多 ▾」下拉（2026-12-16）：其余动作都在菜单里，
		// 删除是红色菜单项；未精选的行名称前不带星号。
		for _, marker := range []string{"toggleOpsMenu(this)", "ops-menu", ">删除</button>"} {
			if !strings.Contains(body.String(), marker) {
				t.Fatalf("%s 操作列缺少更多菜单标记 %s", tc.name, marker)
			}
		}
		if strings.Contains(body.String(), "star-mark") {
			t.Fatalf("%s 未精选行不应渲染名称星号", tc.name)
		}
	}
}

// 精选链接名称前带 ★（2026-12-16），三页共用行模板，口径一致。
func TestStarredRowNameMark(t *testing.T) {
	var out bytes.Buffer
	err := adminTemplate.ExecuteTemplate(&out, "linkRows", linkRowsOf([]LinkDto{{
		ID: 9, Title: "精选示例", URL: "https://example.com", IsStarred: true,
		CheckStatusLabel: "未检测",
	}}, true, true, false, false))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `<span class="star-mark" title="精选">★</span>精选示例`) {
		t.Fatalf("精选行名称前缺少星号：%s", out.String())
	}
}

// 失效链接整行浅灰底：5 状态（broken / blocked / warn / unreachable /
// timeout）都算失效，都标灰底；未检测 / 有效 / 不支持不涂灰。L2 用户定夺：
// blocked 算失败，口径与 dlinks「已失效」筛选、前台灰化一致，不再例外。
func TestCheckFailedDrivesDeadRow(t *testing.T) {
	for _, s := range []string{checkBroken, checkBlocked, checkWarn, checkUnreachable, checkTimeout} {
		if !checkFailed(s) {
			t.Fatalf("%s 应算失效，需要标灰底", s)
		}
	}
	for _, s := range []string{"", checkOK, checkUnsupported} {
		if checkFailed(s) {
			t.Fatalf("%q 不应标灰底", s)
		}
	}

	var out bytes.Buffer
	err := adminTemplate.ExecuteTemplate(&out, "linkRows", linkRowsOf([]LinkDto{
		{ID: 1, Title: "坏链", URL: "https://dead.example.com", IconURL: "https://dead.example.com/favicon.ico",
			CheckStatus: checkBroken, CheckStatusLabel: "失效"},
		{ID: 2, Title: "好链", URL: "https://ok.example.com", CheckStatus: checkOK, CheckStatusLabel: "有效"},
	}, true, true, false, false))
	if err != nil {
		t.Fatal(err)
	}
	html := out.String()
	if strings.Count(html, `class="row-dead"`) != 1 {
		t.Fatalf("应只给失效行加一个 row-dead，实际：%s", html)
	}
	if !strings.Contains(html, `<img class="cell-favicon" src="https://dead.example.com/favicon.ico"`) {
		t.Fatalf("有图标时应渲染 favicon 图片：%s", html)
	}
	if !strings.Contains(html, `data-icon-pending="1"`) || !strings.Contains(html, `<span class="cell-icon-txt">链</span>`) {
		t.Fatalf("没有图标的行仍要保留来源字母占位：%s", html)
	}
	// html/template 在 onclick 这类 JS 上下文里会给数值插值补空格（"runCheckOne( 1 ,this)"），
	// 所以只断言动作名仍然存在，不比对精确的空格。
	for _, action := range []string{"runCheckOne(", "openLinkEdit(", "setHidden(", "delOne("} {
		if !strings.Contains(html, action) {
			t.Fatalf("加灰底不能影响原有行内操作，缺少 %s：%s", action, html)
		}
	}
}

// Detection search must treat % and _ literally (P2-3): the submission search
// already escaped them, the check search did not.
func TestCheckSearchEscapesLikeWildcards(t *testing.T) {
	a := newTestApp(t)
	testLink(t, a, "100% 折扣", "https://example.com/pct", "", nil)
	testLink(t, a, "100x 折扣", "https://example.com/x", "", nil)
	testLink(t, a, "a_b", "https://example.com/under", "", nil)
	testLink(t, a, "axb", "https://example.com/axbx", "", nil)

	list := func(q string) CheckPage {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/checks?q="+url.QueryEscape(q)+"&grouped=0", nil)
		rec := httptest.NewRecorder()
		a.handleListChecks(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("q=%q list status = %d: %s", q, rec.Code, rec.Body.String())
		}
		var page CheckPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	if p := list("100%"); p.Total != 1 || len(p.Items) != 1 || p.Items[0].Title != "100% 折扣" {
		t.Errorf("搜 100%% 应只命中含 100%% 的行，实际 total=%d items=%+v", p.Total, p.Items)
	}
	if p := list("_"); p.Total != 1 || len(p.Items) != 1 || p.Items[0].Title != "a_b" {
		t.Errorf("搜 _ 应只命中含 _ 的行，实际 total=%d items=%+v", p.Total, p.Items)
	}
	if p := list("100"); p.Total != 2 {
		t.Errorf("搜 100 应命中 2 行，实际 total=%d", p.Total)
	}
}

// AI analysis caps at 20 rows per run; the overflow must be reported, not
// silently dropped (L1).
func TestAnalyzeChecksReportsSkipped(t *testing.T) {
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"cause\":\"下载页已改版，旧直链失效\",\"advice\":\"到官网重新获取下载地址并更新链接\"}"}}]}`))
	}))
	defer llm.Close()

	a := newTestApp(t)
	insertTestLlmConfig(t, a, llm.URL, "k")
	ids := make([]int, 0, 21)
	for i := 0; i < 21; i++ {
		ids = append(ids, testLink(t, a, "gone-"+itoa(i), "https://example.com/gone-"+itoa(i), checkBroken, nil))
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckHttp" = 404, "CheckError" = 'HTTP 404 Not Found'`)); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"ids": ids})
	req := httptestNewJSON(t, http.MethodPost, "/api/admin/checks/analyze", string(body))
	rec := httptestRecord(a.handleAnalyzeChecks, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("analyze status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Analyzed int    `json:"analyzed"`
		Skipped  int    `json:"skipped"`
		Message  string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Analyzed != 20 || resp.Skipped != 1 {
		t.Errorf("21 条输入应分析 20 条、跳过 1 条，实际 analyzed=%d skipped=%d message=%q", resp.Analyzed, resp.Skipped, resp.Message)
	}
	if !strings.Contains(resp.Message, "另有 1 条本次未分析") {
		t.Errorf("返回文案应说明跳过的条数，实际 %q", resp.Message)
	}
}
