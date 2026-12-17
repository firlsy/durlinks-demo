package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Browser-source link checks (part 2).
//
// A browser task never runs on the server worker (check_tasks.go skips it);
// the admin page claims it, probes the URLs itself with fetch (no-cors) and
// reports the outcomes back here. Three endpoints (handlers_check_browser.go):
//
//	POST /api/admin/checks/tasks/{id}/claim     — claim the task, get the first batch of targets
//	POST /api/admin/checks/tasks/{id}/heartbeat — renew the lease
//	POST /api/admin/checks/tasks/{id}/results   — report probe outcomes, get the next batch
//
// Claim/lease semantics (the contract from part 1):
//
//   - ClaimedBy is an opaque per-tab id chosen by the page (≤128 chars,
//     random per page load, kept in memory only). A refresh gets a new id:
//     the old claim keeps its lease until it expires, then the server worker
//     auto-pauses the task and the new tab can claim it.
//   - LeaseUntil = ClaimedAt + browserClaimLease (60s). The page heartbeats
//     every 20s; a missed heartbeat lets the lease lapse and the worker
//     auto-pauses the task (claim cleared) instead of head-blocking the queue.
//   - Claiming is conditional on the row still being claimable, so two tabs
//     racing for the same task cannot both win: the UPDATE only succeeds for
//     one of them, the other gets errBrowserClaimConflict (409).
//   - A claim returns up to browserClaimBatchSize targets. The page reports
//     them back; when a batch drains, the report response carries the next
//     batch (all/failed/autohidden scopes keep fetching rounds until the submit-time
//     total is reached), or the task is finished as done. PendingIds always
//     holds the unreported remainder of the current batch, so a re-claim
//     resumes exactly where the previous tab stopped and never re-probes a
//     reported row.
//
// Probe outcomes are coarse by design: a no-cors fetch cannot see the HTTP
// status, so reachable means "the server answered" (any status, redirects
// followed), unreachable means the network failed, timeout means no answer
// within the page's budget. They land on the link row as CheckStatus ok /
// unreachable / timeout with CheckHttp 0 and CheckSource 'browser' — the
// admin list can tell a browser probe apart, the public page still only
// shows "检测可用 / 已失效".

const (
	// browserClaimBatchSize is how many targets one claim hands out. Small
	// enough that a re-claim after a dropped tab re-fetches little, large
	// enough that a 500-link selected task does not need dozens of round trips.
	browserClaimBatchSize = 100

	// browserReportMaxItems caps one report call; the page sends small
	// batches as results come in, never the whole task at once.
	browserReportMaxItems = 100
)

// browserClaimLease is how long a browser claim stays valid without a
// heartbeat. A package-level var (not the const) so tests can shrink it
// instead of really waiting 60s.
var browserClaimLease = checkTaskClaimLease

var (
	errBrowserNotBrowserSource = errors.New("只有浏览器源任务可由浏览器认领")
	errBrowserClaimConflict    = errors.New("任务已被其他浏览器页签认领")
	errBrowserClaimForbidden   = errors.New("认领者不匹配，该任务属于另一个浏览器页签")
	errBrowserLeaseExpired     = errors.New("浏览器认领已过期，请重新认领")
	errBrowserNotRunning       = errors.New("任务未在运行")
	// errBrowserReportConflict: a concurrent report changed PendingIds first,
	// so this report's guarded UPDATE matched no row. The page retries the
	// batch against the fresh row (its ids are still pending); mapped to 409.
	errBrowserReportConflict = errors.New("浏览器上报冲突，请重试该批")
)

// browserCheckTarget is one URL the page is asked to probe.
type browserCheckTarget struct {
	ID  int    `json:"id"`
	URL string `json:"url"`
}

// browserClaimResponse is what claim returns: the task plus its first batch.
type browserClaimResponse struct {
	Task    CheckTaskDto         `json:"task"`
	Targets []browserCheckTarget `json:"targets"`
}

// browserCheckResultItem is one probe outcome reported by the page.
// Result: "ok" (reachable), "unreachable", "timeout", "unsupported"
// (non-http(s) scheme — the page never fetches those).
type browserCheckResultItem struct {
	LinkID    int    `json:"linkId"`
	Result    string `json:"result"`
	LatencyMs int    `json:"latencyMs"`
	Detail    string `json:"detail,omitempty"`
	// URL optionally echoes the URL the page probed. The server-side
	// capture at hand-out time is authoritative (see browserCheckState);
	// this is only a fallback for a report that arrives after a restart
	// lost the capture. Either way the verdict is bound to that URL at
	// write time and dropped if the row's URL has since changed.
	URL string `json:"url,omitempty"`
}

// browserReportResponse answers a report: the updated task, how many items
// were accepted vs skipped (unknown ids), and the next batch when the
// current one drained. Done is true when the report finished the task.
type browserReportResponse struct {
	Task        CheckTaskDto         `json:"task"`
	Accepted    int                  `json:"accepted"`
	Skipped     int                  `json:"skipped"`
	NextTargets []browserCheckTarget `json:"nextTargets,omitempty"`
	Done        bool                 `json:"done"`
}

// browserCheckState is the per-task in-memory tail the DB does not keep:
// the failed link ids a browser task reported (kept for the completion
// tail's bookkeeping; browser tasks send no failure notification / AI
// analysis — see finishCheckTaskTail), plus the URL handed out for each
// target, so a reported verdict can be bound to the URL the page
// actually probed (the snapshot table stores ids only). It is dropped
// when the task finishes or is stopped; a restart loses it, while a
// post-restart report falls back to the URL the page echoes (or
// unbound, like the legacy path).
type browserCheckState struct {
	mu        sync.Mutex
	failedIDs []int
	urls      map[int]string
}

// captureBrowserTargets records the URL handed to the page for each
// target, overwriting any earlier hand-out of the same link (a re-claim
// re-offers the batch with the row's current URL, and that is the URL
// the page will probe).
func (a *App) captureBrowserTargets(taskID int, targets []browserCheckTarget) {
	if len(targets) == 0 {
		return
	}
	st := a.browserStateFor(taskID)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.urls == nil {
		st.urls = map[int]string{}
	}
	for _, tg := range targets {
		st.urls[tg.ID] = tg.URL
	}
}

// expectedBrowserURL returns the URL captured when linkID was handed out
// for this task, or "" when there is no capture (restart, or a report for
// a batch this process never handed out).
func (a *App) expectedBrowserURL(taskID, linkID int) string {
	v, ok := a.browserCheckState.Load(taskID)
	if !ok {
		return ""
	}
	st := v.(*browserCheckState)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.urls[linkID]
}

func (a *App) browserStateFor(id int) *browserCheckState {
	st, _ := a.browserCheckState.LoadOrStore(id, &browserCheckState{})
	return st.(*browserCheckState)
}

func (a *App) browserStateDrop(id int) { a.browserCheckState.Delete(id) }

// validateBrowserClaimedBy checks the tab id the page sends: opaque, but it
// must be present and short, because it is stored on the task row.
func validateBrowserClaimedBy(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("缺少浏览器认领标识 claimedBy")
	}
	if len(s) > 128 {
		return "", errors.New("浏览器认领标识过长（最多 128 字符）")
	}
	if s == checkTaskManualPauseClaim {
		return "", errors.New("浏览器认领标识无效")
	}
	return s, nil
}

// browserTargetsForTask returns the next batch from the task's frozen
// snapshot: undone CheckTaskTargets rows in snapshot order. A re-claim after
// a dropped tab re-offers the same unreported batch (its rows are still
// undone), and a parallel server task probing the same links cannot steal
// this task's remaining targets — progress is the snapshot rows, not the
// links' CheckedAt. Vanished targets settle as done inside
// nextSnapshotTargets.
func (a *App) browserTargetsForTask(t *CheckTask) ([]browserCheckTarget, error) {
	if err := a.ensureCheckTaskTargets(t); err != nil {
		return nil, err
	}
	targets, _, err := a.nextSnapshotTargets(t.ID, browserClaimBatchSize)
	if err != nil {
		return nil, err
	}
	out := make([]browserCheckTarget, 0, len(targets))
	for _, tg := range targets {
		// Hand out the first URL only, exactly what the server probe
		// fetches (cleanCheckURL → extractFirstURL): a multi-line Url
		// cell probed whole would fail in the browser for a link the
		// server calls healthy, and the verdict binding compares
		// first URLs on both sides.
		out = append(out, browserCheckTarget{ID: tg.ID, URL: extractFirstURL(tg.URL)})
	}
	return out, nil
}

func (a *App) loadBrowserCheckTargets(ids []int) ([]browserCheckTarget, error) {
	rows, err := a.loadCheckTargetsByIDs(ids)
	if err != nil {
		return nil, err
	}
	out := make([]browserCheckTarget, 0, len(rows))
	for _, tg := range rows {
		out = append(out, browserCheckTarget{ID: tg.ID, URL: extractFirstURL(tg.URL)})
	}
	return out, nil
}

func browserTargetIDs(targets []browserCheckTarget) []int {
	ids := make([]int, 0, len(targets))
	for _, tg := range targets {
		ids = append(ids, tg.ID)
	}
	return ids
}

// claimBrowserCheckTask claims a browser task for one tab. It accepts queued
// or paused tasks (a paused task re-claims from its PendingIds breakpoint),
// and a running task only when the same tab already owns it (idempotent
// re-claim: refresh the lease and return the current batch) or when its
// lease has lapsed. Anything else is a 400/409 via the sentinel errors.
func (a *App) claimBrowserCheckTask(id int, claimedBy string) (*CheckTask, []browserCheckTarget, error) {
	claimedBy, err := validateBrowserClaimedBy(claimedBy)
	if err != nil {
		return nil, nil, err
	}
	t, err := a.loadCheckTask(id)
	if err != nil {
		return nil, nil, err
	}
	if t.Source != checkTaskSourceBrowser {
		return nil, nil, errBrowserNotBrowserSource
	}
	now := time.Now()
	switch t.Status {
	case checkTaskQueued:
		// Claimable (a stale claim from an earlier run is overwritten).
	case checkTaskPaused:
		if t.ClaimedBy != "" {
			// Manual pause keeps its claim marker; only resume
			// (paused → queued, marker cleared) makes it claimable.
			// An auto-paused task (lease expiry) has an empty claim
			// and re-claims directly, which is how a dropped tab's
			// task resumes without admin action.
			return nil, nil, fmt.Errorf("%w：任务已手动暂停，请先继续", errBrowserClaimConflict)
		}
	case checkTaskRunning:
		if t.ClaimedBy != claimedBy {
			if t.ClaimedBy != "" && (t.LeaseUntil.IsZero() || now.Before(t.LeaseUntil)) {
				return nil, nil, errBrowserClaimConflict
			}
			// Lease lapsed: the worker would auto-pause it on its next pass;
			// claiming directly is the same outcome, one step sooner.
		}
	default:
		return nil, nil, fmt.Errorf("只能认领排队中或已暂停的任务（当前状态：%s）", checkTaskStatusLabel(t.Status))
	}

	// Claim FIRST with a conditional UPDATE, before touching targets:
	// a conflicting tab must not settle vanished targets, materialise a
	// legacy snapshot, or finish the task on its way to a 409. Queued /
	// paused tasks are claimable outright (stale claim overwritten); a
	// running task only by its owner, an empty claim, or after its lease
	// lapses. Two tabs racing a queued task: the loser's UPDATE sees the
	// row already running under the winner's claim and matches nothing.
	leaseUntil := now.Add(browserClaimLease)
	// Conditional UPDATE under the control lock, same reason as the server
	// claim: a cancel holding checkTaskCtlMu after reading the row queued
	// must not lose its UPDATE to this claim and fail spuriously.
	checkTaskCtlMu.Lock()
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks"
		SET "Status" = ?, "ClaimedBy" = ?, "ClaimedAt" = ?, "LeaseUntil" = ?,
		    "StartedAt" = COALESCE("StartedAt", ?), "Message" = ?, "UpdatedAt" = ?
		WHERE "Id" = ? AND ("Status" = 'queued'
		  OR ("Status" = 'paused' AND "ClaimedBy" = '')
		  OR ("Status" = 'running' AND ("ClaimedBy" = ? OR "ClaimedBy" = '' OR "LeaseUntil" IS NULL OR "LeaseUntil" < ?)))`),
		checkTaskRunning, claimedBy, isoTime(now), isoTime(leaseUntil), isoTime(now),
		"浏览器检测中…", isoTime(now), id, claimedBy, isoTime(now))
	checkTaskCtlMu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil, errBrowserClaimConflict
	}
	claimed, err := a.loadCheckTask(id)
	if err != nil {
		return nil, nil, err
	}
	targets, err := a.browserTargetsForTask(claimed)
	if err != nil {
		return nil, nil, err
	}
	fresh, err := a.loadCheckTask(id)
	if err != nil {
		return nil, nil, err
	}
	if len(targets) == 0 || fresh.Done >= fresh.Total {
		// Nothing left to probe (targets vanished, or the snapshot total was
		// already reached): finish the task instead of handing out an empty
		// batch the page could never complete.
		done, ferr := a.finishBrowserCheckTask(fresh)
		if ferr != nil {
			return nil, nil, ferr
		}
		return done, nil, nil
	}
	// Hand out the batch: PendingIds write is guarded by ownership, so a
	// claim lost in the meantime (lease swept, task stopped) conflicts
	// instead of writing over the new state.
	res, err = a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks"
		SET "PendingIds" = ?, "UpdatedAt" = ?
		WHERE "Id" = ? AND "Status" = ? AND "ClaimedBy" = ?`),
		encodeCheckTaskIDs(browserTargetIDs(targets)), isoTime(time.Now()),
		id, checkTaskRunning, claimedBy)
	if err != nil {
		return nil, nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil, errBrowserClaimConflict
	}
	claimed, err = a.loadCheckTask(id)
	if err != nil {
		return nil, nil, err
	}
	a.captureBrowserTargets(id, targets)
	return claimed, targets, nil
}

// heartbeatBrowserCheckTask renews the lease for the owning tab. A foreign
// tab gets 403, a lapsed lease or a task that is no longer running gets 409,
// so the page stops probing instead of reporting into a dead task.
func (a *App) heartbeatBrowserCheckTask(id int, claimedBy string) (*CheckTask, error) {
	claimedBy, err := validateBrowserClaimedBy(claimedBy)
	if err != nil {
		return nil, err
	}
	t, err := a.loadCheckTask(id)
	if err != nil {
		return nil, err
	}
	if t.Source != checkTaskSourceBrowser {
		return nil, errBrowserNotBrowserSource
	}
	if t.Status != checkTaskRunning {
		return nil, errBrowserNotRunning
	}
	if t.ClaimedBy != claimedBy {
		return nil, errBrowserClaimForbidden
	}
	now := time.Now()
	if !t.LeaseUntil.IsZero() && now.After(t.LeaseUntil) {
		return nil, errBrowserLeaseExpired
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks"
		SET "LeaseUntil" = ?, "UpdatedAt" = ? WHERE "Id" = ? AND "Status" = ? AND "ClaimedBy" = ?
		  AND ("LeaseUntil" IS NULL OR "LeaseUntil" >= ?)`),
		isoTime(now.Add(browserClaimLease)), isoTime(now), id, checkTaskRunning, claimedBy, isoTime(now))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, errBrowserNotRunning
	}
	return a.loadCheckTask(id)
}

// browserResultToCheck maps one reported outcome onto a link-row result.
// Reachable is "ok" with no HTTP code (a no-cors fetch cannot see one);
// unreachable / timeout keep their statuses; unsupported is a scheme the
// page never fetched.
func browserResultToCheck(item browserCheckResultItem) (checkResult, error) {
	latency := item.LatencyMs
	if latency < 0 {
		latency = 0
	}
	if latency > 3600000 {
		latency = 3600000
	}
	detail := strings.TrimSpace(item.Detail)
	if detail != "" {
		detail = truncateRunes(detail, 120)
	}
	suffix := ""
	if detail != "" {
		suffix = "：" + detail
	}
	switch item.Result {
	case "ok":
		return checkResult{Status: checkOK, LatencyMs: latency}, nil
	case "unreachable":
		return checkResult{Status: checkUnreachable, Err: "浏览器检测：无法访问" + suffix, LatencyMs: latency}, nil
	case "timeout":
		return checkResult{Status: checkTimeout, Err: "浏览器检测：响应超时" + suffix, LatencyMs: latency}, nil
	case "unsupported":
		return checkResult{Status: checkUnsupported, Err: "浏览器检测：仅支持 http/https 链接" + suffix, LatencyMs: latency}, nil
	default:
		return checkResult{}, fmt.Errorf("未知的检测结果：%s", item.Result)
	}
}

// reportBrowserCheckResults applies one batch of probe outcomes. Items for
// ids outside the current batch are skipped (the page re-sending a batch,
// or a stale tab reporting after a re-claim), never counted twice. When the
// batch drains, the response carries the next batch, or the task finishes.
//
// Atomicity / idempotency: the whole report is ONE transaction. The task
// row is locked first (PG FOR UPDATE; SQLite serialises on its single
// connection) and status / claim / lease / PendingIds are re-validated
// under that lock, so a pause, stop or lease expiry that lands first makes
// the report write nothing at all — link verdicts and CheckFailStreak
// included. Inside the tx, only snapshot rows that actually flip
// (Done=false → true) get their link verdict written and counted, so a
// duplicate or concurrent report of the same (task, link) can never
// double-increment the streak or the counters. The failed-ids tail is
// appended only after commit, for the same reason.
//
// Validation runs before any write: browserResultToCheck is pure, so one
// unknown result rejects the whole batch up front instead of leaving a
// half-applied batch behind.
func (a *App) reportBrowserCheckResults(id int, claimedBy string, items []browserCheckResultItem) (*browserReportResponse, error) {
	claimedBy, err := validateBrowserClaimedBy(claimedBy)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, errors.New("没有上报结果")
	}
	if len(items) > browserReportMaxItems {
		return nil, fmt.Errorf("单次上报最多 %d 条", browserReportMaxItems)
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t, err := a.loadCheckTaskQ(tx, id, true)
	if err != nil {
		return nil, err
	}
	if t.Source != checkTaskSourceBrowser {
		return nil, errBrowserNotBrowserSource
	}
	if t.Status == checkTaskDone {
		// Duplicate resend of the final batch (its response was lost, or a
		// concurrent duplicate landed after the first copy finished the
		// task): the verdicts are already recorded exactly once, so answer
		// idempotently instead of erroring. ClaimedBy was cleared on
		// finish, so there is no claim left to match; nothing is written.
		// Other terminal states (stopped/cancelled/failed) and paused
		// still reject below.
		return &browserReportResponse{
			Task: a.checkTaskDto(t, false), Accepted: 0, Skipped: len(items), Done: true,
		}, nil
	}
	if t.Status != checkTaskRunning {
		return nil, errBrowserNotRunning
	}
	if t.ClaimedBy != claimedBy {
		return nil, errBrowserClaimForbidden
	}
	now := time.Now()
	if !t.LeaseUntil.IsZero() && now.After(t.LeaseUntil) {
		return nil, errBrowserLeaseExpired
	}

	pending := map[int]bool{}
	for _, pid := range t.PendingIDs {
		pending[pid] = true
	}
	// Pre-validate every in-batch item before writing anything: a duplicate
	// id inside one batch is validated once, an id outside the batch is
	// skipped without validation (as before).
	seen := map[int]bool{}
	for _, item := range items {
		if item.LinkID <= 0 || !pending[item.LinkID] || seen[item.LinkID] {
			continue
		}
		seen[item.LinkID] = true
		if _, err := browserResultToCheck(item); err != nil {
			return nil, err
		}
	}

	// Which in-batch targets are still undone in the snapshot? Only those
	// flip, get their verdict written and count. An already-done target
	// (duplicate/concurrent report, crash-retry) is skipped entirely.
	undone := map[int]bool{}
	if len(t.PendingIDs) > 0 {
		args := make([]any, 0, len(t.PendingIDs)+1)
		args = append(args, id)
		for _, pid := range t.PendingIDs {
			args = append(args, pid)
		}
		rows, err := tx.Query(a.db.Rebind(`SELECT "LinkId" FROM "CheckTaskTargets"
			WHERE "TaskId" = ? AND "Done" = `+a.db.False()+` AND "LinkId" IN (`+placeholders(len(t.PendingIDs))+`)`), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var lid int
			if err := rows.Scan(&lid); err != nil {
				rows.Close()
				return nil, err
			}
			undone[lid] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	var (
		accepted, skipped, okD, failD, unsupD int
		failedIDs                             []int
		flipIDs                               []int
	)
	st := a.browserStateFor(id)
	applied := map[int]bool{}
	for _, item := range items {
		if item.LinkID <= 0 || !pending[item.LinkID] || applied[item.LinkID] {
			skipped++
			continue
		}
		applied[item.LinkID] = true
		delete(pending, item.LinkID)
		if !undone[item.LinkID] {
			skipped++ // already recorded for this task: no verdict, no streak, no count
			continue
		}
		res, err := browserResultToCheck(item) // cannot fail: pre-validated above
		if err != nil {
			return nil, err
		}
		expectedURL := a.expectedBrowserURL(id, item.LinkID)
		if expectedURL == "" {
			expectedURL = item.URL
		}
		if err := a.storeCheckResultTxForURLTask(tx, item.LinkID, res, checkTaskSourceBrowser, expectedURL, id); err != nil {
			return nil, err
		}
		accepted++
		flipIDs = append(flipIDs, item.LinkID)
		// Same counter rule as the server worker: a manual-ok row's
		// failed browser probe counts as ok, never failed, and never
		// joins the failure-id tail (see effectiveCheckStatusForCount).
		// Read inside this tx, after the verdict store locked the row,
		// so counter and store agree on the mark.
		marked, err := a.manualOkMarkedQ(tx, item.LinkID)
		if err != nil {
			return nil, err
		}
		switch effectiveCheckStatusForCount(res.Status, marked) {
		case checkOK:
			okD++
		case checkUnsupported:
			unsupD++
		default:
			failD++
			failedIDs = append(failedIDs, item.LinkID)
		}
	}
	// Remaining batch ids, in claim order (a map would scramble resume order).
	remaining := make([]int, 0, len(pending))
	for _, pid := range t.PendingIDs {
		if pending[pid] {
			remaining = append(remaining, pid)
		}
	}
	// A target deleted after the claim never gets reported; drop it from the
	// remainder (counted as done, like the server worker's vanished targets)
	// so the batch can still drain. Only undone vanished rows count/flip.
	if len(remaining) > 0 {
		surviving, err := a.filterExistingLinkIDsTx(tx, remaining)
		if err != nil {
			return nil, err
		}
		if len(surviving) < len(remaining) {
			survivingSet := make(map[int]bool, len(surviving))
			for _, sid := range surviving {
				survivingSet[sid] = true
			}
			for _, rid := range remaining {
				if !survivingSet[rid] && undone[rid] {
					accepted++
					flipIDs = append(flipIDs, rid)
				}
			}
		}
		remaining = surviving
	}

	// Flip first, then counters: the flip count must equal the accepted
	// count we are about to add, or the whole report rolls back.
	flipped, err := a.flipCheckTargetsTx(tx, id, flipIDs)
	if err != nil {
		return nil, err
	}
	if int(flipped) != accepted {
		return nil, errBrowserReportConflict
	}
	res, err := tx.Exec(a.db.Rebind(`UPDATE "CheckTasks"
		SET "Done" = "Done" + ?, "Ok" = "Ok" + ?, "Failed" = "Failed" + ?, "Unsupported" = "Unsupported" + ?,
		    "PendingIds" = ?, "UpdatedAt" = ? WHERE "Id" = ? AND "Status" = ? AND "ClaimedBy" = ? AND "PendingIds" = ?`),
		accepted, okD, failD, unsupD, encodeCheckTaskIDs(remaining), isoTime(now), id, checkTaskRunning, claimedBy, encodeCheckTaskIDs(t.PendingIDs))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, errBrowserReportConflict
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	// Only now is this batch really accepted: record its failures for the
	// completion tail. (A conflicted attempt that the page retries must not
	// append the same failures twice.)
	if len(failedIDs) > 0 {
		st.mu.Lock()
		st.failedIDs = append(st.failedIDs, failedIDs...)
		if len(st.failedIDs) > checkMaxPerRun {
			st.failedIDs = st.failedIDs[:checkMaxPerRun]
		}
		st.mu.Unlock()
	}

	fresh, err := a.loadCheckTask(id)
	if err != nil {
		return nil, err
	}
	resp := &browserReportResponse{Task: a.checkTaskDto(fresh, false), Accepted: accepted, Skipped: skipped}
	if len(remaining) > 0 {
		if accepted == 0 {
			// The whole batch was a duplicate resend (its response was lost
			// earlier): the page's local queue is empty, so hand the still
			// pending ids back as the next batch instead of leaving the task
			// silently stuck with a remainder the page can no longer fetch.
			next, err := a.loadBrowserCheckTargets(remaining)
			if err != nil {
				return nil, err
			}
			a.captureBrowserTargets(id, next)
			resp.NextTargets = next
		}
		resp.Task = a.checkTaskDto(fresh, false)
		return resp, nil
	}
	// Batch drained: one more round for all/failed/autohidden scopes, unless the
	// submit-time snapshot total was already reached (links added after
	// submit are outside the snapshot, same rule as the server worker).
	if fresh.Done < fresh.Total {
		next, err := a.browserTargetsForTask(fresh)
		if err != nil {
			return nil, err
		}
		if len(next) > 0 {
			res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks"
				SET "PendingIds" = ?, "UpdatedAt" = ?
				WHERE "Id" = ? AND "Status" = ? AND "ClaimedBy" = ?`),
				encodeCheckTaskIDs(browserTargetIDs(next)), isoTime(time.Now()), id, checkTaskRunning, claimedBy)
			if err != nil {
				return nil, err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return nil, errBrowserNotRunning
			}
			a.captureBrowserTargets(id, next)
			resp.NextTargets = next
			if fresh2, err := a.loadCheckTask(id); err == nil {
				resp.Task = a.checkTaskDto(fresh2, false)
			}
			return resp, nil
		}
	}
	done, err := a.finishBrowserCheckTask(fresh)
	if err != nil {
		return nil, err
	}
	resp.Task = a.checkTaskDto(done, false)
	resp.Done = true
	return resp, nil
}

// filterExistingLinkIDs keeps only the ids that still exist as live links.
func (a *App) filterExistingLinkIDs(ids []int) ([]int, error) {
	return a.filterExistingLinkIDsTx(a.db.sql, ids)
}

func (a *App) filterExistingLinkIDsTx(q dbQuerier, ids []int) ([]int, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := q.Query(a.db.Rebind(`SELECT "Id" FROM "Links"
		WHERE "IsDeleted" = `+a.db.False()+` AND "Id" IN (`+placeholders(len(ids))+`)`), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	alive := map[int]bool{}
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		alive[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		if alive[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// finishBrowserCheckTask ends a browser task as done: counters final,
// PendingIds cleared, claim released. The shared completion tail is
// called with the browser source, which suppresses the failure
// notification / AI analysis (browser verdicts are display-only).
func (a *App) finishBrowserCheckTask(t *CheckTask) (*CheckTask, error) {
	fresh, err := a.loadCheckTask(t.ID)
	if err != nil {
		return nil, err
	}
	msg := checkTaskDoneMessage(fresh.Total, fresh.Done, fresh.Ok, fresh.Failed, fresh.Unsupported)
	now := isoTime(time.Now())
	// Guarded finish: only a task that is still open (queued/running/paused)
	// may be finished here, so a concurrent stop/cancel/finish cannot be
	// overwritten back to done. 'queued' is included on purpose: the claim
	// path calls this for a never-claimed task whose targets all vanished,
	// and that task still has to reach done; queued is non-terminal, so the
	// guard still blocks every terminal state. 0 rows affected means the
	// task already reached a terminal state — leave it alone and return it.
	// Counter columns are deliberately NOT written: they only ever move
	// by guarded increments, and rewriting them from this load could
	// clobber a concurrent report's increment.
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks"
		SET "Status" = ?,
		    "PendingIds" = '', "ClaimedBy" = '', "ClaimedAt" = NULL, "LeaseUntil" = NULL,
		    "Message" = ?, "FinishedAt" = ?, "UpdatedAt" = ? WHERE "Id" = ? AND "Status" IN ('queued','running','paused')`),
		checkTaskDone, msg, now, now, fresh.ID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return a.loadCheckTask(t.ID)
	}
	snapshotFailed, ferr := a.snapshotFailedCheckTargetIDs(fresh.ID)
	if ferr != nil {
		a.logf("重算检测任务 #%d 的失败链接失败：%v", fresh.ID, ferr)
	}
	a.deleteCheckTaskTargets(fresh.ID)
	globalCheckJob.update(func(s *CheckJobStatus) {
		s.Running = false
		s.Done, s.Ok, s.Failed, s.Unsupported = fresh.Done, fresh.Ok, fresh.Failed, fresh.Unsupported
		s.Message = msg
		s.FinishedAt = &now
	})
	done, err := a.loadCheckTask(t.ID)
	if err != nil {
		return nil, err
	}
	// Keep the in-memory list only as a fallback (see below); the state is
	// dropped either way so a finished task leaves no residue.
	var memFailedIDs []int
	if st, ok := a.browserCheckState.Load(t.ID); ok {
		bs := st.(*browserCheckState)
		bs.mu.Lock()
		memFailedIDs = append([]int(nil), bs.failedIDs...)
		bs.mu.Unlock()
	}
	a.browserStateDrop(t.ID)
	a.finishCheckTaskTail(done.ID, done.Scope, done.Source, msg, done.Done, done.Failed, snapshotFailed, memFailedIDs)
	return done, nil
}

// checkTaskDoneMessage is the shared "检测完成：…" line for server and
// browser runs (checkTaskRun.doneMessage delegates to it).
func checkTaskDoneMessage(total, done, ok, failed, unsupported int) string {
	msg := fmt.Sprintf("检测完成：%d 条，有效 %d，异常 %d", done, ok, failed)
	if unsupported > 0 {
		msg += fmt.Sprintf("，不支持 %d", unsupported)
	}
	if done < total {
		msg += fmt.Sprintf("，另有 %d 条未在本任务中检测", total-done)
	}
	return msg
}
