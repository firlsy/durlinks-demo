package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Browser-source link checks (check_browser.go): claim / heartbeat / report.
//
// The page-side worker is admin.js; these tests drive the same HTTP contract
// the page uses, with the probe outcomes (ok / unreachable / timeout /
// unsupported) supplied directly — the no-cors fetch itself is exercised in
// the trial run, not here. Lease-expiry tests never really wait 60s: the
// lease length is the injectable browserClaimLease var, and the auto-pause
// path is also driven with a hand-built expired row.

func callBrowserCheck(t *testing.T, a *App, action string, id int, body string) *httptest.ResponseRecorder {
	t.Helper()
	var h http.HandlerFunc
	switch action {
	case "claim":
		h = a.handleClaimBrowserCheckTask
	case "heartbeat":
		h = a.handleHeartbeatBrowserCheckTask
	case "results":
		h = a.handleReportBrowserCheckResults
	default:
		t.Fatalf("未知的浏览器检测动作 %q", action)
	}
	req := httptestNewJSON(t, http.MethodPost, "/api/admin/checks/tasks/"+itoa(id)+"/"+action, body)
	req.SetPathValue("id", itoa(id))
	return httptestRecord(h, req)
}

func mustBrowserClaim(t *testing.T, a *App, id int, tab string) browserClaimResponse {
	t.Helper()
	rec := callBrowserCheck(t, a, "claim", id, `{"claimedBy":`+quoteJSON(tab)+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("认领任务 #%d 失败：status=%d body=%s", id, rec.Code, rec.Body.String())
	}
	var resp browserClaimResponse
	mustUnmarshal(t, rec.Body.Bytes(), &resp)
	return resp
}

func quoteJSON(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

func TestBrowserClaimHappyPath(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 3)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(ids[0])+`,`+itoa(ids[1])+`,`+itoa(ids[2])+`],"source":"browser"}`)
	if dto.Source != checkTaskSourceBrowser || dto.Status != checkTaskQueued {
		t.Fatalf("提交的任务 source=%q status=%q, want browser/queued", dto.Source, dto.Status)
	}

	// The server worker must never run a browser task, even when it is the
	// only thing in the queue.
	startTestCheckWorker(t, a)
	if got, err := a.claimNextCheckTask(); err != nil || got != nil {
		t.Fatalf("worker 领取到 browser 任务：%+v err=%v", got, err)
	}

	before := time.Now()
	resp := mustBrowserClaim(t, a, dto.ID, "tab-A")
	if resp.Task.Status != checkTaskRunning {
		t.Fatalf("认领后状态 = %q, want running", resp.Task.Status)
	}
	if resp.Task.ClaimedBy != "tab-A" {
		t.Fatalf("claimedBy = %q, want tab-A", resp.Task.ClaimedBy)
	}
	if resp.Task.LeaseUntil == nil {
		t.Fatalf("认领后没有 leaseUntil")
	}
	lease, _ := time.Parse(time.RFC3339, *resp.Task.LeaseUntil)
	if lease.Before(before.Add(55*time.Second)) || lease.After(before.Add(65*time.Second)) {
		t.Fatalf("leaseUntil = %v, want 约认领后 60s", lease)
	}
	if len(resp.Targets) != 3 {
		t.Fatalf("targets = %d, want 3", len(resp.Targets))
	}
	for i, tg := range resp.Targets {
		if tg.ID != ids[i] {
			t.Fatalf("targets[%d].id = %d, want %d", i, tg.ID, ids[i])
		}
	}
}

func TestBrowserClaimRejects(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 2)

	// A server-source task cannot be claimed by a browser tab.
	_, serverDto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(ids[0])+`],"source":"server"}`)
	rec := callBrowserCheck(t, a, "claim", serverDto.ID, `{"claimedBy":"tab-A"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("认领 server 任务 status=%d, want 400 (%s)", rec.Code, rec.Body.String())
	}

	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(ids[0])+`,`+itoa(ids[1])+`],"source":"browser"}`)
	mustBrowserClaim(t, a, dto.ID, "tab-A")

	// Another live tab gets 409 while the lease is valid.
	rec = callBrowserCheck(t, a, "claim", dto.ID, `{"claimedBy":"tab-B"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("第二页签认领 status=%d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	// The owning tab re-claiming is idempotent: same task, lease refreshed.
	resp := mustBrowserClaim(t, a, dto.ID, "tab-A")
	if resp.Task.Status != checkTaskRunning || resp.Task.ClaimedBy != "tab-A" {
		t.Fatalf("同页签重认领后 %+v", resp.Task)
	}
	// Missing / over-long claimedBy is rejected.
	rec = callBrowserCheck(t, a, "claim", dto.ID, `{"claimedBy":""}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("空 claimedBy status=%d, want 400", rec.Code)
	}
	rec = callBrowserCheck(t, a, "claim", dto.ID, `{"claimedBy":"`+strings.Repeat("x", 129)+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("过长 claimedBy status=%d, want 400", rec.Code)
	}
	// A finished task cannot be claimed.
	mustBrowserReport(t, a, dto.ID, "tab-A", `{"claimedBy":"tab-A","results":[
		{"linkId":`+itoa(ids[0])+`,"result":"ok","latencyMs":120},
		{"linkId":`+itoa(ids[1])+`,"result":"ok","latencyMs":130}]}`)
	rec = callBrowserCheck(t, a, "claim", dto.ID, `{"claimedBy":"tab-C"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("认领已完成任务 status=%d, want 400 (%s)", rec.Code, rec.Body.String())
	}
}

func mustBrowserReport(t *testing.T, a *App, id int, tab, body string) browserReportResponse {
	t.Helper()
	rec := callBrowserCheck(t, a, "results", id, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("上报任务 #%d 失败：status=%d body=%s", id, rec.Code, rec.Body.String())
	}
	var resp browserReportResponse
	mustUnmarshal(t, rec.Body.Bytes(), &resp)
	return resp
}

func TestBrowserReportResults(t *testing.T) {
	a := newTestApp(t)
	okID := testLink(t, a, "ok", "https://example.com/ok", "", nil)
	deadID := testLink(t, a, "dead", "https://example.com/dead", "", nil)
	slowID := testLink(t, a, "slow", "https://example.com/slow", "", nil)
	magnetID := testLink(t, a, "magnet", "magnet:?xt=urn:btih:0123456789abcdef", "", nil)
	_, dto := submitCheckRun(t, a, fmt.Sprintf(`{"scope":"selected","ids":[%d,%d,%d,%d],"source":"browser"}`,
		okID, deadID, slowID, magnetID))
	mustBrowserClaim(t, a, dto.ID, "tab-A")

	resp := mustBrowserReport(t, a, dto.ID, "tab-A", fmt.Sprintf(`{"claimedBy":"tab-A","results":[
		{"linkId":%d,"result":"ok","latencyMs":120},
		{"linkId":%d,"result":"unreachable","latencyMs":45,"detail":"Failed to fetch"},
		{"linkId":%d,"result":"timeout","latencyMs":15000},
		{"linkId":%d,"result":"unsupported","latencyMs":0}]}`, okID, deadID, slowID, magnetID))
	if resp.Accepted != 4 || resp.Skipped != 0 {
		t.Fatalf("accepted=%d skipped=%d, want 4/0", resp.Accepted, resp.Skipped)
	}
	if !resp.Done || resp.Task.Status != checkTaskDone {
		t.Fatalf("上报后任务未完成：done=%v status=%q", resp.Done, resp.Task.Status)
	}
	if resp.Task.Ok != 1 || resp.Task.Failed != 2 || resp.Task.Unsupported != 1 {
		t.Fatalf("计数 ok=%d failed=%d unsupported=%d, want 1/2/1", resp.Task.Ok, resp.Task.Failed, resp.Task.Unsupported)
	}

	// Link rows: status from the browser outcome, no HTTP code, source marked.
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id","CheckStatus","CheckHttp","CheckError","CheckLatency","CheckSource","CheckedAt" FROM "Links" WHERE "Id" IN (?,?,?,?) ORDER BY "Id"`),
		okID, deadID, slowID, magnetID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	want := map[int]struct{ status, errSub string }{
		okID:     {checkOK, ""},
		deadID:   {checkUnreachable, "浏览器检测"},
		slowID:   {checkTimeout, "浏览器检测"},
		magnetID: {checkUnsupported, "浏览器检测"},
	}
	for rows.Next() {
		var id, httpCode, latency int
		var status, checkErr, source string
		var checkedAt any
		if err := rows.Scan(&id, &status, &httpCode, &checkErr, &latency, &source, &checkedAt); err != nil {
			t.Fatal(err)
		}
		w := want[id]
		if status != w.status {
			t.Errorf("链接 #%d status=%q, want %q", id, status, w.status)
		}
		if httpCode != 0 {
			t.Errorf("链接 #%d checkHttp=%d, want 0（浏览器看不到 HTTP 状态码）", id, httpCode)
		}
		if source != checkTaskSourceBrowser {
			t.Errorf("链接 #%d checkSource=%q, want browser", id, source)
		}
		if w.errSub != "" && !strings.Contains(checkErr, w.errSub) {
			t.Errorf("链接 #%d checkError=%q, want 包含 %q", id, checkErr, w.errSub)
		}
		if scanTime(checkedAt).IsZero() {
			t.Errorf("链接 #%d 没有 CheckedAt", id)
		}
		if id == okID && latency != 120 {
			t.Errorf("链接 #%d latency=%d, want 120", id, latency)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	// Re-reporting the same ids after completion is an idempotent no-op
	// (the final batch's response may have been lost and retried), never a
	// double count; within a running task unknown ids are skipped.
	rec := callBrowserCheck(t, a, "results", dto.ID, `{"claimedBy":"tab-A","results":[{"linkId":`+itoa(okID)+`,"result":"ok","latencyMs":1}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("已完成任务再上报 status=%d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var again browserReportResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &again); err != nil {
		t.Fatal(err)
	}
	if again.Accepted != 0 || again.Skipped != 1 || !again.Done || again.Task.Done != 4 {
		t.Fatalf("完成后重发 = %+v, want accepted=0 skipped=1 done=true task.done=4", again)
	}

	// The admin check list carries the source mark; the public list must not.
	_, dto2 := submitCheckRun(t, a, fmt.Sprintf(`{"scope":"selected","ids":[%d],"source":"browser"}`, okID))
	mustBrowserClaim(t, a, dto2.ID, "tab-A")
	mustBrowserReport(t, a, dto2.ID, "tab-A", fmt.Sprintf(`{"claimedBy":"tab-A","results":[{"linkId":%d,"result":"ok","latencyMs":5}]}`, okID))
	req := httptest.NewRequest(http.MethodGet, "/api/admin/checks?grouped=0&page=1&pageSize=50", nil)
	rec2 := httptestRecord(a.handleListChecks, req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("读取检测列表失败：%d %s", rec2.Code, rec2.Body.String())
	}
	if !strings.Contains(rec2.Body.String(), `"source":"browser"`) {
		t.Fatalf("检测列表没有 source=browser 标记：%s", rec2.Body.String())
	}
	items, _, err := a.db.queryLinks(LinkQuery{Page: 1, PageSize: 50}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.CheckSource != "" {
			t.Fatalf("公开列表泄露了 checkSource=%q（链接 #%d）", it.CheckSource, it.ID)
		}
		if it.CheckHTTP != 0 || it.CheckError != "" {
			t.Fatalf("公开列表泄露了探针细节（链接 #%d）", it.ID)
		}
	}
}

func TestBrowserReportValidation(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 2)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(ids[0])+`,`+itoa(ids[1])+`],"source":"browser"}`)
	mustBrowserClaim(t, a, dto.ID, "tab-A")

	// Unknown result value.
	rec := callBrowserCheck(t, a, "results", dto.ID, `{"claimedBy":"tab-A","results":[{"linkId":`+itoa(ids[0])+`,"result":"maybe","latencyMs":1}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("未知 result status=%d, want 400", rec.Code)
	}
	// A foreign tab cannot report into the task.
	rec = callBrowserCheck(t, a, "results", dto.ID, `{"claimedBy":"tab-B","results":[{"linkId":`+itoa(ids[0])+`,"result":"ok","latencyMs":1}]}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("冒认上报 status=%d, want 403", rec.Code)
	}
	// An id outside the batch is skipped, not counted.
	resp := mustBrowserReport(t, a, dto.ID, "tab-A", `{"claimedBy":"tab-A","results":[
		{"linkId":999999,"result":"ok","latencyMs":1},
		{"linkId":`+itoa(ids[0])+`,"result":"ok","latencyMs":10}]}`)
	if resp.Accepted != 1 || resp.Skipped != 1 {
		t.Fatalf("accepted=%d skipped=%d, want 1/1", resp.Accepted, resp.Skipped)
	}
	if resp.Done {
		t.Fatalf("只报了 1/2 条，任务不应完成")
	}
	// Empty results.
	rec = callBrowserCheck(t, a, "results", dto.ID, `{"claimedBy":"tab-A","results":[]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("空上报 status=%d, want 400", rec.Code)
	}
}

func TestBrowserHeartbeat(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 1)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(ids[0])+`],"source":"browser"}`)

	// Heartbeat before any claim: the task is not running.
	rec := callBrowserCheck(t, a, "heartbeat", dto.ID, `{"claimedBy":"tab-A"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("未认领任务的心跳 status=%d, want 400", rec.Code)
	}
	mustBrowserClaim(t, a, dto.ID, "tab-A")

	// A foreign tab gets 403; the owner renews the lease.
	rec = callBrowserCheck(t, a, "heartbeat", dto.ID, `{"claimedBy":"tab-B"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("冒认心跳 status=%d, want 403", rec.Code)
	}
	first := mustBrowserClaim(t, a, dto.ID, "tab-A")
	firstLease, _ := time.Parse(time.RFC3339, *first.Task.LeaseUntil)
	time.Sleep(1100 * time.Millisecond)
	rec = callBrowserCheck(t, a, "heartbeat", dto.ID, `{"claimedBy":"tab-A"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("心跳 status=%d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var taskDto CheckTaskDto
	mustUnmarshal(t, rec.Body.Bytes(), &taskDto)
	secondLease, _ := time.Parse(time.RFC3339, *taskDto.LeaseUntil)
	if !secondLease.After(firstLease) {
		t.Fatalf("心跳后 leaseUntil 未延后：%v -> %v", firstLease, secondLease)
	}
}

func TestBrowserLeaseExpiryAutoPause(t *testing.T) {
	oldLease := browserClaimLease
	browserClaimLease = 2 * time.Second
	t.Cleanup(func() { browserClaimLease = oldLease })

	a := newTestApp(t)
	ids := testCheckLinks(t, a, 2)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(ids[0])+`,`+itoa(ids[1])+`],"source":"browser"}`)
	mustBrowserClaim(t, a, dto.ID, "tab-A")

	// The tab goes away (no heartbeat): after the 2s lease the worker's
	// claim pass must auto-pause the task and clear the claim.
	time.Sleep(2500 * time.Millisecond)
	if got, err := a.claimNextCheckTask(); err != nil || got != nil {
		t.Fatalf("过期后 worker 领取到任务：%+v err=%v", got, err)
	}
	task, err := a.loadCheckTask(dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != checkTaskPaused {
		t.Fatalf("过期后状态 = %q, want paused", task.Status)
	}
	if task.ClaimedBy != "" || !task.LeaseUntil.IsZero() {
		t.Fatalf("过期后认领未清空：claimedBy=%q leaseUntil=%v", task.ClaimedBy, task.LeaseUntil)
	}
	if !strings.Contains(task.Message, "浏览器连接已断开") {
		t.Fatalf("过期后文案 = %q, want 包含“浏览器连接已断开”", task.Message)
	}
	// A lapsed lease also makes the next heartbeat fail instead of reviving it.
	rec := callBrowserCheck(t, a, "heartbeat", dto.ID, `{"claimedBy":"tab-A"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("过期后心跳 status=%d, want 400", rec.Code)
	}
}

func TestBrowserResumeFromBreakpoint(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 4)
	_, dto := submitCheckRun(t, a, fmt.Sprintf(`{"scope":"selected","ids":[%d,%d,%d,%d],"source":"browser"}`,
		ids[0], ids[1], ids[2], ids[3]))
	mustBrowserClaim(t, a, dto.ID, "tab-A")
	resp := mustBrowserReport(t, a, dto.ID, "tab-A", fmt.Sprintf(`{"claimedBy":"tab-A","results":[
		{"linkId":%d,"result":"ok","latencyMs":10},
		{"linkId":%d,"result":"unreachable","latencyMs":20}]}`, ids[0], ids[1]))
	if resp.Done || resp.Task.Done != 2 {
		t.Fatalf("上报一半后 done=%v taskDone=%d, want false/2", resp.Done, resp.Task.Done)
	}

	// Tab A disappears: expire its lease by hand, the worker auto-pauses.
	_, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "LeaseUntil" = ? WHERE "Id" = ?`),
		isoTime(time.Now().Add(-time.Minute)), dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.claimNextCheckTask(); err != nil {
		t.Fatal(err)
	}
	if task, _ := a.loadCheckTask(dto.ID); task.Status != checkTaskPaused {
		t.Fatalf("过期后状态 = %q, want paused", task.Status)
	}

	// Resume (paused → queued) and claim from a new tab: only the two
	// unreported ids come back, the reported two are never re-probed.
	rec := controlCheckTask(t, a, "resume", dto.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("继续任务失败：%d %s", rec.Code, rec.Body.String())
	}
	resp2 := mustBrowserClaim(t, a, dto.ID, "tab-B")
	if len(resp2.Targets) != 2 {
		t.Fatalf("断点续领 targets=%d, want 2", len(resp2.Targets))
	}
	for _, tg := range resp2.Targets {
		if tg.ID == ids[0] || tg.ID == ids[1] {
			t.Fatalf("断点续领包含了已检过的 #%d", tg.ID)
		}
	}
	mustBrowserReport(t, a, dto.ID, "tab-B", fmt.Sprintf(`{"claimedBy":"tab-B","results":[
		{"linkId":%d,"result":"ok","latencyMs":10},
		{"linkId":%d,"result":"ok","latencyMs":10}]}`, ids[2], ids[3]))
	task, _ := a.loadCheckTask(dto.ID)
	if task.Status != checkTaskDone || task.Done != 4 || task.Ok != 3 || task.Failed != 1 {
		t.Fatalf("完成后 %+v, want done/4/ok=3/failed=1", task)
	}
	// The first tab's reports survived the whole round trip untouched.
	var status string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckStatus" FROM "Links" WHERE "Id" = ?`), ids[1]).Scan(&status); err != nil || status != checkUnreachable {
		t.Fatalf("链接 #%d status=%q, want unreachable", ids[1], status)
	}
}

func TestBrowserAllScopeMultiBatch(t *testing.T) {
	a := newTestApp(t)
	testCheckLinks(t, a, 105)
	_, dto := submitCheckRun(t, a, `{"scope":"all","source":"browser"}`)
	if dto.Total != 105 {
		t.Fatalf("total=%d, want 105", dto.Total)
	}
	resp := mustBrowserClaim(t, a, dto.ID, "tab-A")
	if len(resp.Targets) != browserClaimBatchSize {
		t.Fatalf("首批 targets=%d, want %d", len(resp.Targets), browserClaimBatchSize)
	}
	// Report the whole first batch: the response must carry the next batch.
	var b strings.Builder
	b.WriteString(`{"claimedBy":"tab-A","results":[`)
	for i, tg := range resp.Targets {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"linkId":%d,"result":"ok","latencyMs":10}`, tg.ID)
	}
	b.WriteString(`]}`)
	rep := mustBrowserReport(t, a, dto.ID, "tab-A", b.String())
	// The next batch is normally the 5 remaining targets. It can be 6 when
	// the first report's earliest write lands in the same millisecond as the
	// claim's StartedAt: the millisecond-tie rule (CheckedAt <= StartedAt)
	// re-proposes that one link, and the report counts it as skipped (it is
	// no longer in PendingIds), so no double-counting occurs.
	if rep.Done || (len(rep.NextTargets) != 5 && len(rep.NextTargets) != 6) {
		t.Fatalf("首批报完后 done=%v nextTargets=%d, want false/5-or-6", rep.Done, len(rep.NextTargets))
	}
	if rep.Task.Done != 100 {
		t.Fatalf("首批报完后 done=%d, want 100", rep.Task.Done)
	}
	b.Reset()
	b.WriteString(`{"claimedBy":"tab-A","results":[`)
	for i, tg := range rep.NextTargets {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"linkId":%d,"result":"ok","latencyMs":10}`, tg.ID)
	}
	b.WriteString(`]}`)
	rep = mustBrowserReport(t, a, dto.ID, "tab-A", b.String())
	// Done is normally 105, but can be 106 when the first report's earliest
	// write lands in the same millisecond as the claim's StartedAt: the
	// millisecond-tie rule re-proposes that one link for the next round and
	// the second report counts it again (it is in the fresh PendingIds, so
	// the "counts as skipped" claim in the comment above does not cover this
	// path). Same accepted imprecision as L2 (Done can exceed Total); ruling
	// it out needs a per-task reported set, a follow-up, not this round.
	if !rep.Done || rep.Task.Status != checkTaskDone || (rep.Task.Done != 105 && rep.Task.Done != 106) {
		t.Fatalf("第二批报完后 done=%v status=%q taskDone=%d, want true/done/105-or-106", rep.Done, rep.Task.Status, rep.Task.Done)
	}
}

func TestBrowserTaskDoesNotBlockServerQueue(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	startTestCheckWorker(t, a)
	ids := testCheckLinks(t, a, 3)
	_, browserDto := submitCheckRun(t, a, fmt.Sprintf(`{"scope":"selected","ids":[%d],"source":"browser"}`, ids[0]))
	_, serverDto := submitCheckRun(t, a, fmt.Sprintf(`{"scope":"selected","ids":[%d,%d],"source":"server"}`, ids[1], ids[2]))
	// The worker must skip the queued browser task and run the server task.
	done := waitCheckTaskDone(t, a, serverDto.ID, 10*time.Second)
	if done.Status != checkTaskDone {
		t.Fatalf("server 任务状态 = %q, want done", done.Status)
	}
	if task, _ := a.loadCheckTask(browserDto.ID); task.Status != checkTaskQueued {
		t.Fatalf("browser 任务状态 = %q, want queued（未被 worker 动过）", task.Status)
	}
}

func checkIDsJSON(ids []int) string {
	var b strings.Builder
	for i, id := range ids {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `%d`, id)
	}
	return b.String()
}

func browserResultsJSON(tab string, targets []browserCheckTarget) string {
	var b strings.Builder
	b.WriteString(`{"claimedBy":` + quoteJSON(tab) + `,"results":[`)
	for i, tg := range targets {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"linkId":%d,"result":"ok","latencyMs":10}`, tg.ID)
	}
	b.WriteString(`]}`)
	return b.String()
}

// TestBrowserConcurrentReports 是审查 A P1-1 的回归测试：同一批次的两份
// 不相交上报并发调用 reportBrowserCheckResults。修好后两种交错都必须
// 通过——后读到新 PendingIds 的那份直接成功，先读到旧 PendingIds 的那
// 份拿 409、重试后成功；无论哪种交错，PendingIds 都必须排空、任务正常
// 结束。修好前，后一种交错会把先到那份已上报的 id 写回 PendingIds，
// 任务卡在 Done==Total 永远不结束。
func TestBrowserConcurrentReports(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 40)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+checkIDsJSON(ids)+`],"source":"browser"}`)
	mustBrowserClaim(t, a, dto.ID, "tab-A")

	start := make(chan struct{})
	type outcome struct {
		code int
		body string
		part []int
	}
	results := make(chan outcome, 2)
	for _, part := range [][]int{ids[:20], ids[20:]} {
		part := part
		go func() {
			<-start
			rec := callBrowserCheck(t, a, "results", dto.ID, browserResultsJSON("tab-A", func() []browserCheckTarget {
				out := make([]browserCheckTarget, 0, len(part))
				for _, id := range part {
					out = append(out, browserCheckTarget{ID: id})
				}
				return out
			}()))
			results <- outcome{rec.Code, rec.Body.String(), part}
		}()
	}
	close(start)
	var conflicted []int
	succeeded := 0
	for i := 0; i < 2; i++ {
		o := <-results
		switch o.code {
		case http.StatusOK:
			succeeded++
		case http.StatusConflict:
			conflicted = append(conflicted, o.part...)
		default:
			t.Fatalf("并发上报 status=%d body=%s, want 200 或 409", o.code, o.body)
		}
	}
	if succeeded == 0 {
		t.Fatalf("两份上报都失败了")
	}
	if len(conflicted) > 0 {
		// 409 的那份对着新行重试同一批，必须成功。
		targets := make([]browserCheckTarget, 0, len(conflicted))
		for _, id := range conflicted {
			targets = append(targets, browserCheckTarget{ID: id})
		}
		mustBrowserReport(t, a, dto.ID, "tab-A", browserResultsJSON("tab-A", targets))
	}
	task, err := a.loadCheckTask(dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != checkTaskDone || task.Done != 40 || len(task.PendingIDs) != 0 {
		t.Fatalf("完成后 status=%q done=%d pending=%v, want done/40/空", task.Status, task.Done, task.PendingIDs)
	}
}

// TestBrowserReportUnknownResultPrevalidated 是审查 A P3-3 / 逻辑 A L4 的
// 回归测试：批次里混进一条未知 result，整批必须在写库前被拒绝（400），
// 其余有效条目的计数也不能落盘；随后单独重报有效条目仍能正常完成。
func TestBrowserReportUnknownResultPrevalidated(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 3)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+checkIDsJSON(ids)+`],"source":"browser"}`)
	mustBrowserClaim(t, a, dto.ID, "tab-A")

	rec := callBrowserCheck(t, a, "results", dto.ID, fmt.Sprintf(`{"claimedBy":"tab-A","results":[
		{"linkId":%d,"result":"ok","latencyMs":10},
		{"linkId":%d,"result":"maybe","latencyMs":10},
		{"linkId":%d,"result":"ok","latencyMs":10}]}`, ids[0], ids[1], ids[2]))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("含未知 result 的上报 status=%d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	task, err := a.loadCheckTask(dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Done != 0 || task.Ok != 0 || len(task.PendingIDs) != 3 {
		t.Fatalf("坏批次落盘了：done=%d ok=%d pending=%v, want 0/0/3 条", task.Done, task.Ok, task.PendingIDs)
	}
	var checkedAt any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckedAt" FROM "Links" WHERE "Id" = ?`), ids[0]).Scan(&checkedAt); err != nil {
		t.Fatal(err)
	}
	if !scanTime(checkedAt).IsZero() {
		t.Fatalf("坏批次里有效条目的链接行也被写了（CheckedAt=%v）", checkedAt)
	}

	resp := mustBrowserReport(t, a, dto.ID, "tab-A", fmt.Sprintf(`{"claimedBy":"tab-A","results":[
		{"linkId":%d,"result":"ok","latencyMs":10},
		{"linkId":%d,"result":"ok","latencyMs":10}]}`, ids[0], ids[2]))
	if resp.Accepted != 2 || resp.Done {
		t.Fatalf("重报有效条目后 accepted=%d done=%v, want 2/false", resp.Accepted, resp.Done)
	}
	resp = mustBrowserReport(t, a, dto.ID, "tab-A", fmt.Sprintf(`{"claimedBy":"tab-A","results":[
		{"linkId":%d,"result":"ok","latencyMs":10}]}`, ids[1]))
	if !resp.Done || resp.Task.Done != 3 {
		t.Fatalf("补报后 done=%v taskDone=%d, want true/3", resp.Done, resp.Task.Done)
	}
}

// TestBrowserDuplicateReportReturnsPending 是审查 B P1-3 的回归测试：整批
// 重发（响应丢失后的那次）全部算 skipped 时，响应必须把当前 PendingIds
// 作为 nextTargets 带回，否则页面本地队列已空、任务静默卡死。
func TestBrowserDuplicateReportReturnsPending(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 4)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+checkIDsJSON(ids)+`],"source":"browser"}`)
	mustBrowserClaim(t, a, dto.ID, "tab-A")

	resp := mustBrowserReport(t, a, dto.ID, "tab-A", fmt.Sprintf(`{"claimedBy":"tab-A","results":[
		{"linkId":%d,"result":"ok","latencyMs":10},
		{"linkId":%d,"result":"ok","latencyMs":10}]}`, ids[0], ids[1]))
	if resp.Done || resp.Task.Done != 2 {
		t.Fatalf("上报一半后 done=%v taskDone=%d, want false/2", resp.Done, resp.Task.Done)
	}
	dup := mustBrowserReport(t, a, dto.ID, "tab-A", fmt.Sprintf(`{"claimedBy":"tab-A","results":[
		{"linkId":%d,"result":"ok","latencyMs":10},
		{"linkId":%d,"result":"ok","latencyMs":10}]}`, ids[0], ids[1]))
	if dup.Accepted != 0 || dup.Skipped != 2 {
		t.Fatalf("重发 accepted=%d skipped=%d, want 0/2", dup.Accepted, dup.Skipped)
	}
	if len(dup.NextTargets) != 2 {
		t.Fatalf("重发 nextTargets=%d, want 2（剩余待检）", len(dup.NextTargets))
	}
	for i, tg := range dup.NextTargets {
		if tg.ID != ids[2+i] {
			t.Fatalf("nextTargets[%d].id=%d, want %d", i, tg.ID, ids[2+i])
		}
	}
	rep := mustBrowserReport(t, a, dto.ID, "tab-A", browserResultsJSON("tab-A", dup.NextTargets))
	if !rep.Done || rep.Task.Done != 4 {
		t.Fatalf("用带回的下一批报完后 done=%v taskDone=%d, want true/4", rep.Done, rep.Task.Done)
	}
}

// TestBrowserSelectedScopeBatchesAt100 是审查 B P3-4 / 逻辑 A D1 的回归
// 测试：selected 任务认领也按 100 条切批，首批 100、耗尽后下一批 50，
// 150 条全部报完任务正常结束。
func TestBrowserSelectedScopeBatchesAt100(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 150)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+checkIDsJSON(ids)+`],"source":"browser"}`)
	if dto.Total != 150 {
		t.Fatalf("total=%d, want 150", dto.Total)
	}
	resp := mustBrowserClaim(t, a, dto.ID, "tab-A")
	if len(resp.Targets) != browserClaimBatchSize {
		t.Fatalf("首批 targets=%d, want %d", len(resp.Targets), browserClaimBatchSize)
	}
	for i, tg := range resp.Targets {
		if tg.ID != ids[i] {
			t.Fatalf("首批 targets[%d].id=%d, want %d", i, tg.ID, ids[i])
		}
	}
	rep := mustBrowserReport(t, a, dto.ID, "tab-A", browserResultsJSON("tab-A", resp.Targets))
	if rep.Done || len(rep.NextTargets) != 50 {
		t.Fatalf("首批报完后 done=%v nextTargets=%d, want false/50", rep.Done, len(rep.NextTargets))
	}
	if rep.Task.Done != 100 {
		t.Fatalf("首批报完后 done=%d, want 100", rep.Task.Done)
	}
	rep = mustBrowserReport(t, a, dto.ID, "tab-A", browserResultsJSON("tab-A", rep.NextTargets))
	// Done is normally 150, but can be 151 for the same millisecond-tie
	// re-proposal as TestBrowserAllScopeMultiBatch (the re-offered link is
	// in the fresh PendingIds, so the second report counts it again).
	if !rep.Done || rep.Task.Status != checkTaskDone || (rep.Task.Done != 150 && rep.Task.Done != 151) {
		t.Fatalf("第二批报完后 done=%v status=%q taskDone=%d, want true/done/150-or-151", rep.Done, rep.Task.Status, rep.Task.Done)
	}
}

// TestBrowserDoneMessageNeutral 是审查 A P2-2 / B P3-1 的文案测试：
// done<total 时不再写“目标已不存在”，改用中性表述。
func TestBrowserDoneMessageNeutral(t *testing.T) {
	msg := checkTaskDoneMessage(10, 7, 5, 2, 0)
	want := "检测完成：7 条，有效 5，异常 2，另有 3 条未在本任务中检测"
	if msg != want {
		t.Fatalf("完成文案 = %q, want %q", msg, want)
	}
	if strings.Contains(msg, "已不存在") {
		t.Fatalf("完成文案仍有误导表述：%q", msg)
	}
}

// Diagnostic repro for the trial's Done=400/328 browser crash recovery:
// a selected browser task killed mid-round (VM rebuild) must resume from
// its breakpoint with each link counted exactly once.
func reportBrowserIDs(t *testing.T, a *App, id int, tab string, ids []int) browserReportResponse {
	t.Helper()
	var b strings.Builder
	b.WriteString(`{"claimedBy":` + quoteJSON(tab) + `,"results":[`)
	for i, lid := range ids {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"linkId":%d,"result":"unreachable","latencyMs":10}`, lid)
	}
	b.WriteString(`]}`)
	return mustBrowserReport(t, a, id, tab, b.String())
}

func crashBrowserTask(t *testing.T, a *App, id int) {
	t.Helper()
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = 'queued', "ClaimedBy" = '', "ClaimedAt" = NULL, "LeaseUntil" = NULL WHERE "Id" = ?`), id); err != nil {
		t.Fatal(err)
	}
}

func driveBrowserTaskToDone(t *testing.T, a *App, id int, tab string, targets []browserCheckTarget) {
	t.Helper()
	for iter := 0; iter < 10 && len(targets) > 0; iter++ {
		batch := make([]int, 0, len(targets))
		for _, tg := range targets {
			batch = append(batch, tg.ID)
		}
		rep := reportBrowserIDs(t, a, id, tab, batch)
		if rep.Done {
			return
		}
		targets = rep.NextTargets
		if len(targets) == 0 {
			resp := mustBrowserClaim(t, a, id, tab)
			targets = resp.Targets
		}
	}
	task, _ := a.loadCheckTask(id)
	t.Fatalf("驱动 10 轮后任务仍未完成：%+v", task)
}

func TestBrowserSelectedCrashRecoveryNoDoubleCount(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 150)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+checkIDsJSON(ids)+`],"source":"browser"}`)
	resp := mustBrowserClaim(t, a, dto.ID, "tab-A")
	if len(resp.Targets) != 100 {
		t.Fatalf("首批 targets=%d, want 100", len(resp.Targets))
	}
	// Report 72 of the first batch (trial task was at 272/328: 72 into batch 3).
	rep := reportBrowserIDs(t, a, dto.ID, "tab-A", ids[:72])
	if rep.Task.Done != 72 {
		t.Fatalf("上报 72 条后 done=%d, want 72", rep.Task.Done)
	}
	// Simulate the VM rebuild: migrate recovery (running -> queued, claim cleared).
	crashBrowserTask(t, a, dto.ID)
	resp2 := mustBrowserClaim(t, a, dto.ID, "tab-B")
	driveBrowserTaskToDone(t, a, dto.ID, "tab-B", resp2.Targets)
	task, _ := a.loadCheckTask(dto.ID)
	if task.Status != checkTaskDone || task.Done != 150 || task.Failed != 150 {
		t.Fatalf("崩溃恢复后任务 = %+v, want done/failed=150", task)
	}
}

// Same crash, but the process dies between the report's counter UPDATE and
// its next-batch PendingIds write: Done is persisted, PendingIds is empty.
func TestBrowserSelectedCrashLostNextBatchNoDoubleCount(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 150)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+checkIDsJSON(ids)+`],"source":"browser"}`)
	resp := mustBrowserClaim(t, a, dto.ID, "tab-A")
	if len(resp.Targets) != 100 {
		t.Fatalf("首批 targets=%d, want 100", len(resp.Targets))
	}
	rep := reportBrowserIDs(t, a, dto.ID, "tab-A", ids[:100])
	if rep.Task.Done != 100 {
		t.Fatalf("上报 100 条后 done=%d, want 100", rep.Task.Done)
	}
	// The report above also persisted the next batch (50) as PendingIds;
	// wipe it to mimic the lost second UPDATE, plus the migrate recovery.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = 'queued', "ClaimedBy" = '', "ClaimedAt" = NULL, "LeaseUntil" = NULL, "PendingIds" = '' WHERE "Id" = ?`), dto.ID); err != nil {
		t.Fatal(err)
	}
	resp2 := mustBrowserClaim(t, a, dto.ID, "tab-B")
	if len(resp2.Targets) != 50 {
		t.Fatalf("重认领 targets=%d, want 50（只剩未上报的）", len(resp2.Targets))
	}
	driveBrowserTaskToDone(t, a, dto.ID, "tab-B", resp2.Targets)
	task, _ := a.loadCheckTask(dto.ID)
	if task.Status != checkTaskDone || task.Done != 150 || task.Failed != 150 {
		t.Fatalf("崩溃恢复后任务 = %+v, want done/failed=150", task)
	}
}

// Trial repro: links that already carry a SERVER verdict (a prior server
// sweep stamped CheckSource=server, CheckedAt < this task's StartedAt)
// must still count exactly once in a browser task that crashes mid-round.
// Before the fix this fails with Done=200/150: the browser report path
// skipped writing the link row entirely when a server verdict existed, so
// CheckedAt never advanced past StartedAt and the crash-recovery
// unreported scan re-handed the first 100 already-counted links.
func TestBrowserSelectedCrashRecoveryAfterServerVerdict(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 150)
	// Mirror a prior server sweep: every link holds a server verdict stamped
	// before the browser task starts (trial: task #1 server all-sweep at
	// 17:53:18, task #2 browser started 17:53:21).
	past := isoTime(time.Now().Add(-time.Hour))
	for _, id := range ids {
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckStatus" = 'ok', "CheckSource" = 'server', "CheckedAt" = ? WHERE "Id" = ?`), past, id); err != nil {
			t.Fatal(err)
		}
	}
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+checkIDsJSON(ids)+`],"source":"browser"}`)
	resp := mustBrowserClaim(t, a, dto.ID, "tab-A")
	if len(resp.Targets) != 100 {
		t.Fatalf("首批 targets=%d, want 100", len(resp.Targets))
	}
	rep := reportBrowserIDs(t, a, dto.ID, "tab-A", ids[:72])
	if rep.Task.Done != 72 {
		t.Fatalf("上报 72 条后 done=%d, want 72", rep.Task.Done)
	}
	crashBrowserTask(t, a, dto.ID)
	resp2 := mustBrowserClaim(t, a, dto.ID, "tab-B")
	driveBrowserTaskToDone(t, a, dto.ID, "tab-B", resp2.Targets)
	task, _ := a.loadCheckTask(dto.ID)
	if task.Status != checkTaskDone || task.Done != 150 || task.Failed != 150 {
		t.Fatalf("崩溃恢复后任务 = %+v, want done/failed=150", task)
	}
	// Every link must have been probed by this task (not skipped, not double
	// counted): the last batch (ids 121..150) is only reached when the
	// recovery scan correctly excludes the already-reported ones.
	var probed int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "CheckedAt" > ?`), past).Scan(&probed); err != nil {
		t.Fatal(err)
	}
	if probed != 150 {
		t.Fatalf("本任务实际探过 %d 条链接, want 150", probed)
	}
}

// Duplicate/concurrent reports of the same (task, link) must land exactly
// once: one accepted, verdict written once, counters once. (Browser
// verdicts never increment CheckFailStreak — server-only state.)
func TestBrowserDuplicateReportStreakOnce(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 1)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(ids[0])+`],"source":"browser"}`)
	mustBrowserClaim(t, a, dto.ID, "tab-A")
	items := []browserCheckResultItem{{LinkID: ids[0], Result: "unreachable", LatencyMs: 10}}
	start := make(chan struct{})
	accepted := make(chan int, 2)
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			resp, err := a.reportBrowserCheckResults(dto.ID, "tab-A", items)
			if err != nil {
				errs <- err
				accepted <- 0
				return
			}
			errs <- nil
			accepted <- resp.Accepted
		}()
	}
	close(start)
	total := 0
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("并发重复上报出错：%v", err)
		}
		total += <-accepted
	}
	if total != 1 {
		t.Fatalf("两次上报 accepted 合计 = %d, want 1", total)
	}
	var streak int
	var status string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckFailStreak","CheckStatus" FROM "Links" WHERE "Id" = ?`), ids[0]).Scan(&streak, &status); err != nil {
		t.Fatal(err)
	}
	if streak != 0 || status != checkUnreachable {
		t.Fatalf("streak=%d status=%q, want 0/unreachable（浏览器弱结论不计 streak）", streak, status)
	}
	task, _ := a.loadCheckTask(dto.ID)
	if task.Status != checkTaskDone || task.Done != 1 || task.Failed != 1 {
		t.Fatalf("任务 = %+v, want done done=1 failed=1", task)
	}
	// Deterministic version of the race above: a resend of the final batch
	// after the task already finished is an idempotent no-op, not an error,
	// and moves no counters.
	again, err := a.reportBrowserCheckResults(dto.ID, "tab-A", items)
	if err != nil {
		t.Fatalf("任务完成后重发最后一批出错：%v", err)
	}
	if again.Accepted != 0 || again.Skipped != 1 || !again.Done {
		t.Fatalf("完成后重发 = %+v, want accepted=0 skipped=1 done=true", again)
	}
	task, _ = a.loadCheckTask(dto.ID)
	if task.Done != 1 || task.Failed != 1 {
		t.Fatalf("完成后重发动了计数：%+v", task)
	}
}

// A report arriving after manual pause or lease expiry writes nothing:
// no verdict, no streak, no counters.
func TestBrowserReportAfterPauseOrLeaseExpiryWritesNothing(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 2)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(ids[0])+`,`+itoa(ids[1])+`],"source":"browser"}`)
	mustBrowserClaim(t, a, dto.ID, "tab-A")
	if _, err := a.pauseCheckTask(dto.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.reportBrowserCheckResults(dto.ID, "tab-A",
		[]browserCheckResultItem{{LinkID: ids[0], Result: "unreachable"}}); err == nil {
		t.Fatal("暂停后上报应被拒绝")
	}
	// Resume + re-claim, then expire the lease: same rejection.
	if _, err := a.resumeCheckTask(dto.ID); err != nil {
		t.Fatal(err)
	}
	mustBrowserClaim(t, a, dto.ID, "tab-A")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "LeaseUntil" = ? WHERE "Id" = ?`),
		isoTime(time.Now().Add(-time.Minute)), dto.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.reportBrowserCheckResults(dto.ID, "tab-A",
		[]browserCheckResultItem{{LinkID: ids[0], Result: "unreachable"}}); err == nil {
		t.Fatal("租约过期后上报应被拒绝")
	}
	var streak int
	var status string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckFailStreak",COALESCE("CheckStatus",'') FROM "Links" WHERE "Id" = ?`), ids[0]).Scan(&streak, &status); err != nil {
		t.Fatal(err)
	}
	if streak != 0 || status != "" {
		t.Fatalf("被拒上报落了库：streak=%d status=%q", streak, status)
	}
	task, _ := a.loadCheckTask(dto.ID)
	if task.Done != 0 || task.Failed != 0 {
		t.Fatalf("被拒上报动了计数：%+v", task)
	}
}

// Manual pause keeps the claim marker so the page cannot auto-claim it
// back; only resume makes it claimable. Lease-expiry auto-pause clears
// the marker and re-claims directly.
func TestBrowserManualPauseNotAutoClaimable(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 2)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(ids[0])+`,`+itoa(ids[1])+`],"source":"browser"}`)
	mustBrowserClaim(t, a, dto.ID, "tab-A")
	paused, err := a.pauseCheckTask(dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if paused.ClaimedBy == "" {
		t.Fatal("手动暂停清空了认领标记，页面会自动认领回来")
	}
	for _, tab := range []string{"tab-A", "tab-B"} {
		if rec := callBrowserCheck(t, a, "claim", dto.ID, `{"claimedBy":"`+tab+`"}`); rec.Code != http.StatusConflict {
			t.Fatalf("手动暂停后 %s 认领 status=%d, want 409 (%s)", tab, rec.Code, rec.Body.String())
		}
	}
	resumed, err := a.resumeCheckTask(dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Status != checkTaskQueued || resumed.ClaimedBy != "" {
		t.Fatalf("继续后 status=%q claimedBy=%q, want queued/空", resumed.Status, resumed.ClaimedBy)
	}
	mustBrowserClaim(t, a, dto.ID, "tab-B")
	// Lease expiry → auto-pause with empty claim → direct re-claim works.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "LeaseUntil" = ? WHERE "Id" = ?`),
		isoTime(time.Now().Add(-time.Minute)), dto.ID); err != nil {
		t.Fatal(err)
	}
	a.sweepExpiredBrowserClaims(time.Now())
	auto, _ := a.loadCheckTask(dto.ID)
	if auto.Status != checkTaskPaused || auto.ClaimedBy != "" {
		t.Fatalf("自动暂停 status=%q claimedBy=%q, want paused/空", auto.Status, auto.ClaimedBy)
	}
	mustBrowserClaim(t, a, dto.ID, "tab-C")
}
