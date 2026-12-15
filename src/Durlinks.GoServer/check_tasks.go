package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Link-check task queue.
//
// The old behaviour was a single in-memory job (globalCheckJob): a second click
// while a run was in progress got 409, and a restart lost the queue entirely.
// A submitted detection is now a row in CheckTasks (db.go) and a per-App serial
// worker runs them one at a time, in submission order:
//
//   - submit: POST /api/admin/checks/run returns the task id and its queue
//     position instead of 409. Source is server (default) or browser. A
//     manual re-click with the same scope+source while a task is active
//     returns that existing task (deduplicated) instead of queueing an
//     overlapping run.
//   - worker: one goroutine per App (startCheckQueueWorker, called from main;
//     submit also starts it lazily so handlers work standalone in tests).
//     It claims the oldest queued server-source task, runs it, then takes the
//     next. A queued browser-source task never blocks the queue: the worker
//     skips it and runs the next server task behind it (the browser page
//     claims browser tasks itself — part 2). A claimed browser task whose
//     lease expired is auto-paused so it yields the head of the queue.
//   - the target set is frozen at submit into CheckTaskTargets (one row per
//     link, see check_targets.go) and rounds of checkMaxPerRun fetch its
//     undone rows. Progress is those rows' Done flags — never the links'
//     CheckedAt — so a parallel/paused-then-resumed task always probes its
//     own remaining set and Done reaches Total. Links added after submit
//     are not pulled in; targets deleted after submit settle as done.
//   - pause keeps progress + the unprobed ids of the current round
//     (PendingIds), so resume continues exactly where it stopped. Stop ends
//     a running/paused task with results kept. Cancel removes a queued task
//     from the queue (the row stays, status cancelled, so it can be audited).
//   - restart recovery lives in db.go migrate(): a task that was running when
//     the process died comes back queued (progress kept, browser claim
//     cleared); queued/paused tasks are untouched.
//
// Status machine (illegal transitions are 400, never silent success):
//
//	queued    --worker--> running --pause--> paused --resume--> queued
//	running   --stop--> stopped     paused --stop--> stopped
//	queued    --cancel--> cancelled
//	running/paused --finish--> done | failed (worker panic / DB error)
//
// Legacy compat: the worker mirrors progress into globalCheckJob, and
// GET /api/admin/checks/status still returns the running task in the old
// CheckJobStatus shape (plus taskId + queue summary), so the old polling
// page keeps working. startCheckRun/runCheckJob stay for the old tests.

const (
	checkTaskQueued    = "queued"
	checkTaskRunning   = "running"
	checkTaskPaused    = "paused"
	checkTaskDone      = "done"
	checkTaskStopped   = "stopped"
	checkTaskCancelled = "cancelled"
	checkTaskFailed    = "failed"

	checkTaskSourceServer  = "server"
	checkTaskSourceBrowser = "browser"

	checkTaskOriginManual    = "manual"
	checkTaskOriginScheduled = "scheduled"

	// checkTaskClaimLease is how long a browser claim stays valid without a
	// heartbeat (part 2 renews it). Past this, the server worker treats the
	// browser as gone and auto-pauses the task instead of letting it sit at
	// the head of the queue.
	checkTaskClaimLease = 60 * time.Second

	// checkTaskManualPauseClaim is the ClaimedBy marker a manual pause of a
	// browser task leaves behind when no tab claim exists to keep. A
	// lease-expiry auto-pause clears ClaimedBy; a manual pause must NOT,
	// because the admin page auto-claims a paused browser task whose
	// ClaimedBy is empty (that is how a dropped tab's task resumes) — a
	// manually paused task would be claimed straight back. The claim
	// endpoint likewise refuses a paused task with a non-empty ClaimedBy:
	// resume (paused → queued, claim cleared) is the only way back.
	checkTaskManualPauseClaim = "manual-pause"
)

var errCheckTaskNotFound = errors.New("任务不存在")

// errCheckTaskTerminal: the task reached a terminal state (stop/cancel)
// while a result was being recorded; the result is dropped, not counted,
// and the worker ends without failing the task.
var errCheckTaskTerminal = errors.New("检测任务已结束，结果未记录")
var errCheckTaskBadID = errors.New("任务编号无效")

// CheckTask is one row of CheckTasks.
type CheckTask struct {
	ID          int
	Scope       string
	Source      string
	Origin      string
	SingleRound bool
	Status      string
	TargetIDs   []int
	PendingIDs  []int
	// ExcludedLibraryIDs is the submit-time snapshot of site-hidden
	// libraries (scheme A): candidates/counts/tail use it for the whole
	// task, so hiding mid-run never truncates a started task and a new
	// task never touches a library hidden at its submission.
	ExcludedLibraryIDs []int
	Total              int
	Done               int
	Ok                 int
	Failed             int
	Unsupported        int
	Message            string
	CreatedAt          time.Time
	StartedAt          time.Time
	FinishedAt         time.Time
	ClaimedBy          string
	ClaimedAt          time.Time
	LeaseUntil         time.Time
	// Deduplicated is set on the submit response only: the click matched an
	// already-active task with the same scope+source, so no new task was
	// created and this is that existing task.
	Deduplicated bool
}

// CheckTaskDto is the API shape of a CheckTask (admin-only endpoints).
type CheckTaskDto struct {
	ID            int     `json:"id"`
	Scope         string  `json:"scope"`
	Source        string  `json:"source"`
	Origin        string  `json:"origin"`
	SingleRound   bool    `json:"singleRound"`
	Status        string  `json:"status"`
	TargetIDs     []int   `json:"targetIds,omitempty"`
	Total         int     `json:"total"`
	Done          int     `json:"done"`
	Ok            int     `json:"ok"`
	Failed        int     `json:"failed"`
	Unsupported   int     `json:"unsupported"`
	Message       string  `json:"message"`
	CreatedAt     string  `json:"createdAt"`
	StartedAt     *string `json:"startedAt"`
	FinishedAt    *string `json:"finishedAt"`
	QueuePosition int     `json:"queuePosition"`
	ClaimedBy     string  `json:"claimedBy,omitempty"`
	ClaimedAt     *string `json:"claimedAt,omitempty"`
	LeaseUntil    *string `json:"leaseUntil,omitempty"`
	Deduplicated  bool    `json:"deduplicated,omitempty"`
}

func checkTaskTimePtr(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := isoTime(t)
	return &s
}

// checkTaskDto builds the API shape; queuePosition is 0 for terminal tasks.
// includeTargetIDs gates the (up to 500) TargetIDs: only the detail endpoint
// needs them — the list / status / control responses are brief DTOs.
func (a *App) checkTaskDto(t *CheckTask, includeTargetIDs bool) CheckTaskDto {
	d := CheckTaskDto{
		ID: t.ID, Scope: t.Scope, Source: t.Source, Origin: t.Origin,
		SingleRound: t.SingleRound, Status: t.Status, Total: t.Total,
		Done: t.Done, Ok: t.Ok, Failed: t.Failed, Unsupported: t.Unsupported,
		Message: t.Message, CreatedAt: isoTime(t.CreatedAt),
		StartedAt: checkTaskTimePtr(t.StartedAt), FinishedAt: checkTaskTimePtr(t.FinishedAt),
		ClaimedBy: t.ClaimedBy, ClaimedAt: checkTaskTimePtr(t.ClaimedAt),
		LeaseUntil: checkTaskTimePtr(t.LeaseUntil), Deduplicated: t.Deduplicated,
	}
	if includeTargetIDs && t.Scope == "selected" {
		d.TargetIDs = t.TargetIDs
		if d.TargetIDs == nil {
			d.TargetIDs = []int{}
		}
	}
	switch t.Status {
	case checkTaskQueued, checkTaskRunning, checkTaskPaused:
		d.QueuePosition = a.checkTaskQueuePosition(t.ID)
	}
	return d
}

// checkTaskQueuePosition is the 1-based position among active tasks
// (queued/running/paused, submission order = Id order). The running task is
// position 1; a task queued behind two active tasks is position 3.
func (a *App) checkTaskQueuePosition(id int) int {
	var n int
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "CheckTasks"
		WHERE "Status" IN ('queued','running','paused') AND "Id" < ?`), id).Scan(&n)
	if err != nil {
		return 0
	}
	return n + 1
}

func encodeCheckTaskIDs(ids []int) string {
	if len(ids) == 0 {
		return ""
	}
	b, err := json.Marshal(ids)
	if err != nil {
		return ""
	}
	return string(b)
}

func decodeCheckTaskIDs(raw string) []int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var ids []int
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil
	}
	return ids
}

func (a *App) loadCheckTask(id int) (*CheckTask, error) {
	return a.loadCheckTaskQ(a.db.sql, id, false)
}

// loadCheckTaskQ loads a task through q (*sql.DB or *sql.Tx). forUpdate
// takes the row lock on PG (SQLite serialises on its single connection),
// so a caller can re-validate status/claim/lease inside its transaction
// and know no control op can interleave before commit.
func (a *App) loadCheckTaskQ(q dbQuerier, id int, forUpdate bool) (*CheckTask, error) {
	var (
		t                                  CheckTask
		targetRaw, pendingRaw, excludedRaw string
		createdAt, startedAt, finishedAt   any
		claimedAt, leaseUntil              any
		singleRound                        any
	)
	query := `SELECT "Id","Scope","Source","Origin","SingleRound","Status",
		"TargetIds","PendingIds","ExcludedLibraryIds","Total","Done","Ok","Failed","Unsupported","Message",
		"CreatedAt","StartedAt","FinishedAt","ClaimedBy","ClaimedAt","LeaseUntil"
		FROM "CheckTasks" WHERE "Id" = ?`
	if forUpdate && a.db.pg {
		query += ` FOR UPDATE`
	}
	err := q.QueryRow(a.db.Rebind(query), id).
		Scan(&t.ID, &t.Scope, &t.Source, &t.Origin, &singleRound, &t.Status,
			&targetRaw, &pendingRaw, &excludedRaw, &t.Total, &t.Done, &t.Ok, &t.Failed, &t.Unsupported, &t.Message,
			&createdAt, &startedAt, &finishedAt, &t.ClaimedBy, &claimedAt, &leaseUntil)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, errCheckTaskNotFound
		}
		return nil, err
	}
	t.SingleRound = scanBool(singleRound)
	t.TargetIDs = decodeCheckTaskIDs(targetRaw)
	t.PendingIDs = decodeCheckTaskIDs(pendingRaw)
	t.ExcludedLibraryIDs = decodeIDList(excludedRaw)
	t.CreatedAt = scanTime(createdAt)
	t.StartedAt = scanTime(startedAt)
	t.FinishedAt = scanTime(finishedAt)
	t.ClaimedAt = scanTime(claimedAt)
	t.LeaseUntil = scanTime(leaseUntil)
	return &t, nil
}

// loadCheckTargetsByIDs fetches the live rows for ids, in ids order. Deleted or
// missing links are dropped (they count as vanished targets, never re-probed).
func (a *App) loadCheckTargetsByIDs(ids []int) ([]checkTarget, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
	}
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id","Url" FROM "Links"
		WHERE "IsDeleted" = `+a.db.False()+` AND "Id" IN (`+strings.Join(ph, ",")+`)`), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := map[int]checkTarget{}
	for rows.Next() {
		var t checkTarget
		if err := rows.Scan(&t.ID, &t.URL); err != nil {
			return nil, err
		}
		byID[t.ID] = t
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]checkTarget, 0, len(ids))
	for _, id := range ids {
		if t, ok := byID[id]; ok {
			out = append(out, t)
		}
	}
	return out, nil
}

// findActiveDuplicateCheckTask returns the active manual task a re-click
// would duplicate: same scope + source, queued/running/paused. Selected
// tasks only dedupe against the identical target set (a different selection
// is a different job). Scheduled tasks never dedupe and are never matched:
// a manual click must not be handed a 500-row scheduled sweep as if it were
// the full run it asked for.
func (a *App) findActiveDuplicateCheckTask(scope, source string, targetIDs []int) (*CheckTask, error) {
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id" FROM "CheckTasks"
		WHERE "Scope" = ? AND "Source" = ? AND "Origin" = ? AND "SingleRound" = `+a.db.False()+
		` AND "Status" IN ('queued','running','paused') ORDER BY "Id" ASC`), scope, source, checkTaskOriginManual)
	if err != nil {
		return nil, err
	}
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for _, id := range ids {
		t, err := a.loadCheckTask(id)
		if err != nil {
			return nil, err
		}
		if scope != "selected" || sameIDSet(t.TargetIDs, targetIDs) {
			t.Deduplicated = true
			return t, nil
		}
	}
	return nil, nil
}

// sameIDSet compares id sets ignoring order and duplicates: a selected
// re-click submits the raw ids (possibly with repeats), the stored task
// holds the resolved unique set.
func sameIDSet(a, b []int) bool {
	set := make(map[int]bool, len(a))
	for _, id := range a {
		set[id] = true
	}
	seen := make(map[int]bool, len(b))
	for _, id := range b {
		if !set[id] {
			return false
		}
		seen[id] = true
	}
	return len(seen) == len(set)
}

// checkSubmitValidationError marks a caller-fixable submit rejection
// (unknown scope/source, nothing selected, no targets): the HTTP handler
// maps it to 400, while any other submit error is a DB/internal failure
// mapped to 500 without leaking details.
type checkSubmitValidationError struct{ msg string }

func (e *checkSubmitValidationError) Error() string { return e.msg }

// errNoCheckTargets is the "nothing to probe" validation outcome; the
// scheduler compares against it to advance LastRunAt instead of retrying
// every minute against an empty library.
var errNoCheckTargets = &checkSubmitValidationError{msg: "没有需要检测的链接"}

func isCheckSubmitValidationErr(err error) bool {
	var ve *checkSubmitValidationError
	return errors.As(err, &ve)
}

// submitCheckTask validates and inserts a task with its frozen target
// snapshot (CheckTaskTargets). It never runs anything: the worker (or a
// browser page) picks the row up. singleRound is for the scheduler (one
// 500-round, not a full sweep). ids is only used for scope=selected.
//
// A manual re-click with the same scope+source while a task is active
// returns that existing task (Deduplicated) instead of queueing an
// overlapping second run — the overlap was the 2026-12-14 bug report:
// the first task parked, the second probed everything, and the first then
// finished with Done frozen below Total. Dedup is checked BEFORE the
// target snapshot is resolved (selected compares the raw submitted ids),
// so a re-click whose targets have since been deleted / all turned ok
// still returns the existing task instead of "没有需要检测的链接". The
// snapshot query itself runs outside the submit lock (an all-scope scan
// over 70k links must not serialise unrelated submits); the lock only
// covers the dedup re-check + insert.
func (a *App) submitCheckTask(scope, source, origin string, ids []int, singleRound bool) (*CheckTask, error) {
	switch scope {
	case "selected", "failed", "autohidden":
	case "all", "":
		scope = "all"
	default:
		return nil, &checkSubmitValidationError{msg: "未知的检测范围"}
	}
	switch source {
	case checkTaskSourceServer, "":
		source = checkTaskSourceServer
	case checkTaskSourceBrowser:
	default:
		return nil, &checkSubmitValidationError{msg: "未知的检测来源（仅支持 server / browser）"}
	}
	switch origin {
	case checkTaskOriginManual, checkTaskOriginScheduled:
	default:
		origin = checkTaskOriginManual
	}
	// Grey links carry a server verdict; a browser verdict never overrides
	// one (storeCheckResultSource), so a browser-source re-check could
	// count "ok" yet recover nothing. Server source only.
	if scope == "autohidden" && source == checkTaskSourceBrowser {
		return nil, &checkSubmitValidationError{msg: "灰链只能用服务端检测复核（浏览器结论不能恢复服务端判定的灰链）"}
	}
	if scope == "selected" {
		if len(ids) == 0 {
			return nil, &checkSubmitValidationError{msg: "请先勾选要检测的链接"}
		}
		if len(ids) > checkMaxPerRun {
			return nil, &checkSubmitValidationError{msg: fmt.Sprintf("选中超过 %d 条，请分批检测", checkMaxPerRun)}
		}
	}

	dedup := origin == checkTaskOriginManual && !singleRound
	if dedup {
		// Selected dedups on the raw submitted id set, before resolving
		// targets: resolution drops deleted/hidden rows, and a re-click
		// after such a drop must still find its task.
		if dup, err := a.findActiveDuplicateCheckTask(scope, source, ids); err != nil {
			return nil, err
		} else if dup != nil {
			return dup, nil
		}
	}

	now := time.Now().UTC()
	// Snapshot point for scheme A: libraries hidden right now are excluded
	// for this task's whole life; later hide/unhide does not change it.
	excluded, err := a.db.siteHiddenLibraryIDs()
	if err != nil {
		return nil, err
	}

	// Resolve the frozen target set (outside the submit lock): Total is
	// exactly its size, so Done can always reach Total (vanished targets
	// settle as done).
	var targetIDs []int
	if scope == "selected" {
		targets, err := a.checkCandidates(ids, scope, checkMaxPerRun, excluded)
		if err != nil {
			return nil, err
		}
		for _, t := range targets {
			targetIDs = append(targetIDs, t.ID)
		}
	} else {
		limit := 0
		if singleRound {
			limit = checkMaxPerRun
		}
		targetIDs, err = a.snapshotCheckTargetIDs(scope, excluded, limit)
		if err != nil {
			return nil, err
		}
	}
	if len(targetIDs) == 0 {
		return nil, errNoCheckTargets
	}

	// Serialise dedup re-check + insert: two concurrent clicks must not
	// both pass the duplicate check. The loser returns the winner's task.
	a.checkSubmitMu.Lock()
	defer a.checkSubmitMu.Unlock()
	if dedup {
		if dup, err := a.findActiveDuplicateCheckTask(scope, source, ids); err != nil {
			return nil, err
		} else if dup != nil {
			return dup, nil
		}
	}

	// Task row + snapshot rows land in one transaction: a task without its
	// targets (or targets without a task) must never be observable.
	tx, err := a.db.sql.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// The id comes back with RETURNING on Postgres (pgx never reports it via
	// LastInsertId); SQLite reports it via LastInsertId. No MAX(Id) fallback:
	// under concurrent submits it can hand back another task's id.
	insertSQL := `INSERT INTO "CheckTasks"
		("Scope","Source","Origin","SingleRound","Status","TargetIds","PendingIds","ExcludedLibraryIds",
		 "Total","Done","Ok","Failed","Unsupported","Message","CreatedAt","UpdatedAt")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
	// TargetIds/PendingIds JSON only for selected scope (<=500 ids): an
	// all-scope snapshot lives in CheckTaskTargets, never as a 70k-id JSON
	// blob rewritten on every recorded result.
	var targetSeed, pendingSeed []int
	if scope == "selected" {
		targetSeed, pendingSeed = targetIDs, targetIDs
	}
	insertArgs := []any{scope, source, origin, a.db.BoolValue(singleRound), checkTaskQueued,
		encodeCheckTaskIDs(targetSeed), encodeCheckTaskIDs(pendingSeed), encodeIDList(excluded),
		len(targetIDs), 0, 0, 0, 0, "排队中…", isoTime(now), isoTime(now)}
	var id int
	if a.db.pg {
		if err := tx.QueryRow(a.db.Rebind(insertSQL+` RETURNING "Id"`), insertArgs...).Scan(&id); err != nil {
			return nil, err
		}
	} else {
		res, err := tx.Exec(a.db.Rebind(insertSQL), insertArgs...)
		if err != nil {
			return nil, err
		}
		id64, err := res.LastInsertId()
		if err != nil || id64 <= 0 {
			return nil, errors.New("检测任务写入失败")
		}
		id = int(id64)
	}
	if err := a.insertCheckTaskTargetsTx(tx, id, targetIDs, nil); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return a.loadCheckTask(id)
}

// ---------- Control operations (shared by the HTTP handlers) ----------

// checkTaskCtlMu serialises the control operations (pause / resume / stop /
// cancel) against the worker's registration and its pause/finish landing.
// Without it, pause→resume while the worker still holds the task put the
// row back to queued, where cancel could terminalise it under the live
// worker (which kept probing and writing), and resume could land after
// the worker's pause landing, leaving a running row nobody runs. The lock
// is held only across the ctl-flag + row transition, never across probes.
// Package-level (not per-App) because App has no field for it; contention
// is a few row UPDATEs, and tests build many Apps.
var checkTaskCtlMu sync.Mutex

// pauseCheckTask pauses a running task. The worker notices the flag between
// items, persists progress + remaining ids, and yields; the DB row is already
// paused here so the list shows it at once.
func (a *App) pauseCheckTask(id int) (*CheckTask, error) {
	checkTaskCtlMu.Lock()
	defer checkTaskCtlMu.Unlock()
	t, err := a.loadCheckTask(id)
	if err != nil {
		return nil, err
	}
	if t.Status != checkTaskRunning {
		return nil, fmt.Errorf("只能暂停运行中的任务（当前状态：%s）", checkTaskStatusLabel(t.Status))
	}
	if ctl, ok := a.checkQueueCtl.Load(id); ok {
		ctl.(*checkTaskCtl).requestPause()
	}
	// Browser task: keep the claim marker (the tab id, or the manual-pause
	// sentinel) so neither the page's auto-claim nor the claim endpoint
	// revives a task the admin paused on purpose; only the lease dies.
	// Resume clears the marker and re-queues, which is what makes the task
	// claimable again. Server tasks carry no claim; clear as before.
	var res sql.Result
	if t.Source == checkTaskSourceBrowser {
		claim := t.ClaimedBy
		if claim == "" {
			claim = checkTaskManualPauseClaim
		}
		res, err = a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = ?, "ClaimedBy" = ?, "LeaseUntil" = NULL, "UpdatedAt" = ?
			WHERE "Id" = ? AND "Status" = ?`),
			checkTaskPaused, claim, isoTime(time.Now()), id, checkTaskRunning)
	} else {
		res, err = a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = ?, "ClaimedBy" = '', "ClaimedAt" = NULL, "LeaseUntil" = NULL, "UpdatedAt" = ?
			WHERE "Id" = ? AND "Status" = ?`),
			checkTaskPaused, isoTime(time.Now()), id, checkTaskRunning)
	}
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, errors.New("任务已结束，无法暂停")
	}
	return a.loadCheckTask(id)
}

// resumeCheckTask resumes a paused task. If the worker still holds the task
// (it is draining the round it was paused in), the row goes back to running
// and the worker simply continues — putting it back to queued would let
// cancel terminalise it under the live worker. Only when no worker holds
// it does the task re-queue (same submission order: Id order).
func (a *App) resumeCheckTask(id int) (*CheckTask, error) {
	checkTaskCtlMu.Lock()
	t, err := a.loadCheckTask(id)
	if err != nil {
		checkTaskCtlMu.Unlock()
		return nil, err
	}
	if t.Status != checkTaskPaused {
		checkTaskCtlMu.Unlock()
		return nil, fmt.Errorf("只能继续已暂停的任务（当前状态：%s）", checkTaskStatusLabel(t.Status))
	}
	// Clear the in-memory pause flag too: the worker may still be draining
	// the round it was in when paused, and would otherwise re-park the task
	// at the end of the round, swallowing this resume.
	held := false
	if ctl, ok := a.checkQueueCtl.Load(id); ok {
		c := ctl.(*checkTaskCtl)
		if !c.isExiting() {
			held = true
			c.requestResume()
		}
	}
	next := checkTaskQueued
	if held {
		next = checkTaskRunning
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = ?, "FinishedAt" = NULL, "ClaimedBy" = '', "ClaimedAt" = NULL, "LeaseUntil" = NULL, "UpdatedAt" = ?
		WHERE "Id" = ? AND "Status" = ?`),
		next, isoTime(time.Now()), id, checkTaskPaused)
	checkTaskCtlMu.Unlock()
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, errors.New("任务状态已变化，无法继续")
	}
	if !held {
		a.wakeCheckQueue()
	}
	return a.loadCheckTask(id)
}

// stopCheckTask terminates a running or paused task. Checked results stay on
// the links and in the counters; the task ends as stopped, never done.
func (a *App) stopCheckTask(id int) (*CheckTask, error) {
	checkTaskCtlMu.Lock()
	t, err := a.loadCheckTask(id)
	if err != nil {
		checkTaskCtlMu.Unlock()
		return nil, err
	}
	if t.Status != checkTaskRunning && t.Status != checkTaskPaused {
		checkTaskCtlMu.Unlock()
		return nil, fmt.Errorf("只能停止运行中或已暂停的任务（当前状态：%s）", checkTaskStatusLabel(t.Status))
	}
	// Signal the worker either way: a paused task's worker may still be
	// draining its round, and without the stop flag its pauseFinish would
	// write the row back to paused, swallowing this stop. Clearing the pause
	// flag lets the stopped() check at the end of the round win.
	if ctl, ok := a.checkQueueCtl.Load(id); ok {
		c := ctl.(*checkTaskCtl)
		c.requestStop()
		c.clearPause()
	}
	msg := checkTaskProgressMessage("已停止", t.Total, t.Done, t.Ok, t.Failed)
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = ?, "Message" = ?, "FinishedAt" = ?, "UpdatedAt" = ?
		WHERE "Id" = ? AND "Status" IN ('running','paused')`),
		checkTaskStopped, msg, isoTime(time.Now()), isoTime(time.Now()), id)
	checkTaskCtlMu.Unlock()
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, errors.New("任务状态已变化，无法停止")
	}
	if t.Origin == checkTaskOriginScheduled {
		// The worker's finish(stopped) will hit the guarded UPDATE as a
		// no-op (the row is already stopped), so the LastRunAt advance for
		// a stopped scheduled task belongs here, at the terminalizing op.
		a.advanceScheduledRun(t.StartedAt, msg)
	}
	a.browserStateDrop(id)
	a.deleteCheckTaskTargets(id)
	a.wakeCheckQueue()
	return a.loadCheckTask(id)
}

// cancelCheckTask removes a queued task from the queue. The row is kept with
// status cancelled (auditable, and the list can still show it); only queued
// tasks can be cancelled — a running task must be stopped instead. If a
// worker somehow still holds the queued row (claim/registration gap), its
// generation is invalidated first so it can neither probe nor write back.
func (a *App) cancelCheckTask(id int) (*CheckTask, error) {
	checkTaskCtlMu.Lock()
	t, err := a.loadCheckTask(id)
	if err != nil {
		checkTaskCtlMu.Unlock()
		return nil, err
	}
	if t.Status != checkTaskQueued {
		checkTaskCtlMu.Unlock()
		return nil, fmt.Errorf("只能取消排队中的任务（当前状态：%s），运行中的任务请用停止", checkTaskStatusLabel(t.Status))
	}
	if ctl, ok := a.checkQueueCtl.Load(id); ok {
		ctl.(*checkTaskCtl).invalidate()
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = ?, "Message" = ?, "FinishedAt" = ?, "UpdatedAt" = ?
		WHERE "Id" = ? AND "Status" = ?`),
		checkTaskCancelled, "已取消", isoTime(time.Now()), isoTime(time.Now()), id, checkTaskQueued)
	checkTaskCtlMu.Unlock()
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, errors.New("任务状态已变化，无法取消")
	}
	if t.Origin == checkTaskOriginScheduled {
		// A cancelled scheduled task must also count as an attempt, or the
		// next tick re-submits it within a minute.
		a.advanceScheduledRun(t.StartedAt, "已取消")
	}
	a.deleteCheckTaskTargets(id)
	return a.loadCheckTask(id)
}

func checkTaskStatusLabel(s string) string {
	switch s {
	case checkTaskQueued:
		return "排队中"
	case checkTaskRunning:
		return "运行中"
	case checkTaskPaused:
		return "已暂停"
	case checkTaskDone:
		return "已完成"
	case checkTaskStopped:
		return "已停止"
	case checkTaskCancelled:
		return "已取消"
	case checkTaskFailed:
		return "失败"
	default:
		return s
	}
}

// ---------- Worker ----------

// checkTaskCtl is the in-memory control flag for the one running task. The DB
// row is the source of truth across restarts; the flag is just the fast path
// that stops runBounded handing out new items.
//
// Ownership handshake (all under checkTaskCtlMu): the worker registers its
// ctl before probing and marks exiting in its pause/finish landing, still
// under the lock, before the row transition. Resume therefore either finds
// a live ctl (row back to running, worker continues) or an exiting/absent
// one (row re-queued) — never a running row with no worker, and never a
// queued row under a live worker that cancel could terminalise. gen is
// bumped by invalidate() (cancel under a dispatched worker): probes capture
// it before dispatch and re-check before writing, so a cancelled task's
// in-flight results are dropped instead of landing on the links.
type checkTaskCtl struct {
	pause  atomic.Bool
	stop   atomic.Bool
	gen    atomic.Int64
	resume atomic.Bool // resume landed while the worker still holds the task
	exit   atomic.Bool // worker is landing (pause/finish) or gone
}

func (c *checkTaskCtl) requestPause() {
	// A fresh pause supersedes any earlier resume that the worker has not
	// consumed yet, or pauseFinish would mistake it for a new resume.
	c.resume.Store(false)
	c.pause.Store(true)
}
func (c *checkTaskCtl) requestStop() { c.stop.Store(true) }

// requestResume clears a pending pause and records that the admin resumed
// while this worker still holds the task: pauseFinish must then continue
// the run instead of parking it.
func (c *checkTaskCtl) requestResume() {
	c.resume.Store(true)
	c.pause.Store(false)
}

// invalidate revokes this worker's right to probe/write (cancel landed
// while it held the task): every captured generation is now stale.
func (c *checkTaskCtl) invalidate() {
	c.gen.Add(1)
	c.stop.Store(true)
	c.pause.Store(false)
}

func (c *checkTaskCtl) generation() int64 { return c.gen.Load() }

// valid reports whether gen is still the live generation. Stop does not
// revoke it (in-flight results are kept); only invalidate() does.
func (c *checkTaskCtl) valid(gen int64) bool { return c.gen.Load() == gen }
func (c *checkTaskCtl) isExiting() bool      { return c.exit.Load() }

// clearPause drops a pending pause request (resume / stop): without it the
// worker would still see paused() at the end of the round and park the task
// again, swallowing the resume / stop the admin just clicked.
func (c *checkTaskCtl) clearPause()   { c.pause.Store(false) }
func (c *checkTaskCtl) paused() bool  { return c.pause.Load() }
func (c *checkTaskCtl) stopped() bool { return c.stop.Load() }

// checkTaskProgressMessage is the one format string for the "已停止 / 已暂停"
// summaries (stopCheckTask's click-time snapshot, stopMessage, pauseFinish),
// so the three can never drift apart in wording or counting order.
func checkTaskProgressMessage(prefix string, total, done, ok, failed int) string {
	return fmt.Sprintf("%s：已检测 %d/%d 条，有效 %d，异常 %d", prefix, done, total, ok, failed)
}

// advanceScheduledRun records a terminal scheduled-task attempt (done /
// stopped / failed / cancelled) as the scheduler's LastRunAt, so the next
// tick waits a full interval instead of re-submitting within a minute.
// startedAt is the task's own start; zero (never started, e.g. cancelled
// while queued) falls back to now.
func (a *App) advanceScheduledRun(startedAt time.Time, message string) {
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	a.markCheckRun(startedAt, message)
}

// startCheckQueueWorker starts the serial worker (once per App). Called from
// main(); submit also calls ensureCheckQueueWorker so the queue works when the
// App was built without going through main (tests, trial runs).
func (a *App) startCheckQueueWorker() {
	a.checkQueueMu.Lock()
	defer a.checkQueueMu.Unlock()
	if a.checkQueueStarted {
		return
	}
	a.checkQueueStarted = true
	a.checkQueueWake = make(chan struct{}, 1)
	a.checkQueueStop = make(chan struct{})
	a.checkQueueDone = make(chan struct{})
	go a.checkQueueLoop()
}

func (a *App) ensureCheckQueueWorker() { a.startCheckQueueWorker() }

func (a *App) wakeCheckQueue() {
	a.checkQueueMu.Lock()
	wake := a.checkQueueWake
	started := a.checkQueueStarted
	a.checkQueueMu.Unlock()
	if !started || wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// stopCheckQueueWorker stops the loop (tests / shutdown). It waits for a
// running task to finish its current round first; call only when no task is
// running, or accept waiting for the round to drain.
func (a *App) stopCheckQueueWorker() {
	a.checkQueueMu.Lock()
	if !a.checkQueueStarted {
		a.checkQueueMu.Unlock()
		return
	}
	stop, done := a.checkQueueStop, a.checkQueueDone
	a.checkQueueMu.Unlock()
	close(stop)
	<-done
	a.checkQueueMu.Lock()
	a.checkQueueStarted = false
	a.checkQueueMu.Unlock()
}

func (a *App) checkQueueLoop() {
	defer close(a.checkQueueDone)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		// Drain the queue first (claims immediately on start, and right
		// after a wake), then sleep until the next submit / control / tick.
		for {
			select {
			case <-a.checkQueueStop:
				return
			default:
			}
			task, err := a.claimNextCheckTask()
			if err != nil {
				a.logf("领取检测任务失败：%v", err)
				break
			}
			if task == nil {
				break
			}
			a.runCheckTask(task)
		}
		select {
		case <-a.checkQueueStop:
			return
		case <-a.checkQueueWake:
		case <-ticker.C:
		}
	}
}

// claimNextCheckTask takes the oldest queued server-source task, or nil.
// Browser-source tasks never block it: unclaimed ones wait for a browser
// page, claimed ones are owned by that page, and a claimed browser task
// whose lease expired is auto-paused (claim cleared) by a separate sweep.
// The server claim queries its own runnable set directly — scanning a
// fixed window of active tasks would let 50+ queued browser tasks starve
// a server task behind them.
func (a *App) claimNextCheckTask() (*CheckTask, error) {
	now := time.Now()
	a.sweepExpiredBrowserClaims(now)
	// Claim under the control lock: without it, a cancel that already read
	// the row as queued (holding checkTaskCtlMu) loses its conditional
	// UPDATE to this claim and reports "状态已变化" after invalidating a
	// ctl — the task runs on under a stop flag nobody asked for. Serialised,
	// cancel either lands first (claim re-picks / finds nothing) or sees
	// the row running and refuses cleanly.
	checkTaskCtlMu.Lock()
	defer checkTaskCtlMu.Unlock()
	for {
		var id int
		err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id" FROM "CheckTasks"
			WHERE "Status" = ? AND "Source" = ? ORDER BY "Id" ASC LIMIT 1`),
			checkTaskQueued, checkTaskSourceServer).Scan(&id)
		if err == sql.ErrNoRows {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks"
			SET "Status" = ?, "StartedAt" = COALESCE("StartedAt", ?), "Message" = ?, "UpdatedAt" = ?
			WHERE "Id" = ? AND "Status" = ?`),
			checkTaskRunning, isoTime(now), "检测中…", isoTime(now), id, checkTaskQueued)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue // raced with another claimant / control op; re-pick
		}
		return a.loadCheckTask(id)
	}
}

// sweepExpiredBrowserClaims auto-pauses running browser tasks whose claim
// lease lapsed (or never completed), so a dead tab cannot head-block the
// queue. The UPDATE re-checks the lease condition, so a heartbeat landing
// between the scan and the write wins and the task stays running.
func (a *App) sweepExpiredBrowserClaims(now time.Time) {
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id" FROM "CheckTasks"
		WHERE "Status" = ? AND "Source" = ?
		  AND ("ClaimedBy" = '' OR ("LeaseUntil" IS NOT NULL AND "LeaseUntil" < ?))
		ORDER BY "Id" ASC LIMIT 50`),
		checkTaskRunning, checkTaskSourceBrowser, isoTime(now))
	if err != nil {
		a.logf("扫描过期浏览器认领失败：%v", err)
		return
	}
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			a.logf("扫描过期浏览器认领失败：%v", err)
			return
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		a.logf("扫描过期浏览器认领失败：%v", err)
		return
	}
	rows.Close()
	for _, id := range ids {
		res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks"
			SET "Status" = ?, "ClaimedBy" = '', "ClaimedAt" = NULL, "LeaseUntil" = NULL,
			    "Message" = ?, "UpdatedAt" = ?
			WHERE "Id" = ? AND "Status" = ?
			  AND ("ClaimedBy" = '' OR ("LeaseUntil" IS NOT NULL AND "LeaseUntil" < ?))`),
			checkTaskPaused, "浏览器连接已断开，任务已暂停，可继续后等待浏览器重新认领",
			isoTime(now), id, checkTaskRunning, isoTime(now))
		if err != nil {
			a.logf("自动暂停过期浏览器任务 #%d 失败：%v", id, err)
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 {
			a.logf("检测任务 #%d 的浏览器认领已过期，自动暂停", id)
		}
	}
}

// ---------- Task execution ----------

type checkTaskRun struct {
	a           *App
	task        *CheckTask
	ctl         *checkTaskCtl
	mu          sync.Mutex
	done        int
	ok          int
	failed      int
	unsupported int
	failedIDs   []int
	// pendingOrder / pendingDone track the current round's ids in memory:
	// recordResult marks each probed id done and the remainder is written
	// back to PendingIds with the same UPDATE, so a process killed mid-round
	// resumes from the breakpoint instead of re-probing the whole round.
	pendingOrder []int
	pendingDone  map[int]bool
}

// setPending starts tracking a round's ids (called right after nextTargets
// returns them, before any probe runs).
func (r *checkTaskRun) setPending(targets []checkTarget) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pendingOrder = r.pendingOrder[:0]
	r.pendingDone = map[int]bool{}
	for _, t := range targets {
		r.pendingOrder = append(r.pendingOrder, t.ID)
	}
}

// remainingPendingLocked returns the round ids not yet recorded. Caller must
// hold r.mu.
func (r *checkTaskRun) remainingPendingLocked() []int {
	out := make([]int, 0, len(r.pendingOrder))
	for _, id := range r.pendingOrder {
		if !r.pendingDone[id] {
			out = append(out, id)
		}
	}
	return out
}

func (a *App) runCheckTask(task *CheckTask) {
	ctl := &checkTaskCtl{}
	// Register under the control lock and adopt the row's current state:
	// a pause/stop/cancel that landed in the claim→register gap (ctl not
	// yet visible to the control op) must still take effect, and a queued
	// row (resumed in the gap) becomes running now that a worker owns it —
	// a queued row under a live worker is exactly what cancel must never
	// be able to terminalise.
	checkTaskCtlMu.Lock()
	a.checkQueueCtl.Store(task.ID, ctl)
	if cur, err := a.loadCheckTask(task.ID); err == nil {
		task = cur
		switch cur.Status {
		case checkTaskPaused:
			ctl.requestPause()
		case checkTaskStopped, checkTaskCancelled, checkTaskDone, checkTaskFailed:
			ctl.invalidate()
		case checkTaskQueued:
			_, _ = a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = ?, "UpdatedAt" = ?
				WHERE "Id" = ? AND "Status" = ?`),
				checkTaskRunning, isoTime(time.Now()), task.ID, checkTaskQueued)
			task.Status = checkTaskRunning
		}
	}
	checkTaskCtlMu.Unlock()
	defer func() {
		checkTaskCtlMu.Lock()
		ctl.exit.Store(true)
		if cur, ok := a.checkQueueCtl.Load(task.ID); ok && cur.(*checkTaskCtl) == ctl {
			a.checkQueueCtl.Delete(task.ID)
		}
		checkTaskCtlMu.Unlock()
	}()
	r := &checkTaskRun{
		a: a, task: task, ctl: ctl,
		done: task.Done, ok: task.Ok, failed: task.Failed, unsupported: task.Unsupported,
	}
	defer func() {
		if rec := recover(); rec != nil {
			r.finish(checkTaskFailed, fmt.Sprintf("检测异常：%v", rec))
		}
	}()
	// Mirror into the legacy in-memory job so GET /checks/status (old shape)
	// keeps reporting the running task while the queue exists.
	if err := a.ensureCheckTaskTargets(task); err != nil {
		r.finish(checkTaskFailed, "检测失败："+err.Error())
		return
	}
	r.done, r.ok, r.failed, r.unsupported = task.Done, task.Ok, task.Failed, task.Unsupported
	globalCheckJob.start(task.Scope, task.Total)
	r.syncGlobalJob()

	for {
		// Pause/stop asked for between rounds: honour it before fetching more.
		if ctl.stopped() {
			r.finish(checkTaskStopped, r.stopMessage())
			return
		}
		if ctl.paused() {
			if r.pauseFinish(task.PendingIDs) {
				continue // resumed while landing: keep running
			}
			return
		}
		targets, err := r.nextTargets()
		if err != nil {
			r.finish(checkTaskFailed, "检测失败："+err.Error())
			return
		}
		if len(targets) == 0 {
			// Done only when the snapshot is fully settled AND the
			// counters reached Total; anything else is drift, fail
			// honestly instead of deleting the snapshot as "done".
			if r.snapshotComplete() {
				r.finish(checkTaskDone, r.doneMessage())
			} else {
				r.finish(checkTaskFailed, "检测失败：目标快照与计数不一致")
			}
			return
		}
		r.setPending(targets)
		doneBefore := r.counters().done
		gen := ctl.generation()
		processed := map[int]bool{}
		var pmu sync.Mutex
		var recordErr error
		runBounded(targets, checkWorkers, func() bool { return ctl.paused() || ctl.stopped() }, func(t checkTarget) {
			// runBounded only checks cancellation while dispatching, and the
			// dispatch loop spawns the whole round in microseconds — so the
			// pause/stop flag must also be checked here, right before the
			// probe. Items skipped here are never marked processed, so they
			// land in `remaining` and resume from PendingIds instead of
			// being lost. At most the in-flight probes (≤ checkWorkers)
			// finish after a pause/stop.
			if ctl.paused() || ctl.stopped() || !ctl.valid(gen) {
				return
			}
			pmu.Lock()
			processed[t.ID] = true
			pmu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), checkTimeoutPerLink+2*time.Second)
			defer cancel()
			res := a.checkOneLink(ctx, t.URL)
			if !ctl.valid(gen) {
				// Cancelled (generation revoked) while probing: the
				// result must not land on the link or the counters.
				// A plain stop does not revoke the generation, so its
				// in-flight results are still kept.
				return
			}
			a.storeCheckResultForURLTask(t.ID, res, t.URL, r.task.ID)
			if err := r.recordResult(t.ID, res); err != nil {
				pmu.Lock()
				if recordErr == nil {
					recordErr = err
				}
				pmu.Unlock()
			}
		})
		remaining := make([]int, 0)
		for _, t := range targets {
			pmu.Lock()
			_, seen := processed[t.ID]
			pmu.Unlock()
			if !seen {
				remaining = append(remaining, t.ID)
			}
		}
		// Checkpoint the round's remainder: together with the per-item
		// shrink in recordResult, a kill at any point leaves PendingIds at
		// the true breakpoint (never the round's full id list).
		r.persistPending(remaining)
		if errors.Is(recordErr, errCheckTaskTerminal) {
			// Stop/cancel terminalised the task mid-round; its row and
			// counters belong to that op now. End without rewriting.
			r.finish(checkTaskStopped, r.stopMessage())
			return
		}
		if recordErr != nil {
			// A result could not be recorded: the snapshot row is still
			// undone, so the task is NOT complete. Fail it rather than
			// letting the no-progress branch misjudge it as done and
			// delete the snapshot.
			r.finish(checkTaskFailed, "检测失败：记录检测结果失败："+recordErr.Error())
			return
		}
		if ctl.stopped() {
			r.persistPending(remaining)
			r.finish(checkTaskStopped, r.stopMessage())
			return
		}
		if r.snapshotComplete() {
			r.finish(checkTaskDone, r.doneMessage())
			return
		}
		if ctl.paused() {
			if r.pauseFinish(remaining) {
				continue
			}
			return
		}
		if st := r.dbStatus(); st == checkTaskPaused {
			if r.pauseFinish(remaining) {
				continue
			}
			return
		} else if st == checkTaskStopped || st == checkTaskCancelled {
			r.finish(checkTaskStopped, r.stopMessage())
			return
		}
		if r.counters().done == doneBefore {
			// A round that probed nothing must end the task: without this,
			// a shrinking target set would spin forever. It only counts
			// as done when the snapshot really is complete.
			if r.snapshotComplete() {
				r.finish(checkTaskDone, r.doneMessage())
			} else {
				r.finish(checkTaskFailed, "检测失败：本轮无进展且目标未全部检测")
			}
			return
		}
	}
}

// nextTargets returns the next round from the task's frozen snapshot:
// undone CheckTaskTargets rows in snapshot order. Other tasks probing the
// same links do not move these rows, so a resumed task always re-probes its
// own remaining set and Done reaches Total. Vanished targets (deleted
// after submit) settle as done inside nextSnapshotTargets; mirror that
// count in memory (the DB counters were already incremented there).
func (r *checkTaskRun) nextTargets() ([]checkTarget, error) {
	targets, settled, err := r.a.nextSnapshotTargets(r.task.ID, checkMaxPerRun)
	if settled > 0 {
		r.mu.Lock()
		r.done += settled
		r.mu.Unlock()
		r.syncGlobalJob()
	}
	return targets, err
}

type checkTaskCounters struct{ done, ok, failed, unsupported int }

func (r *checkTaskRun) counters() checkTaskCounters {
	r.mu.Lock()
	defer r.mu.Unlock()
	return checkTaskCounters{r.done, r.ok, r.failed, r.unsupported}
}

// snapshotComplete reports whether the task truly finished its set: no
// undone snapshot rows remain AND the counters reached Total. Either one
// alone can lie (counter drift, vanished-settle miscounts).
func (r *checkTaskRun) snapshotComplete() bool {
	if r.counters().done != r.task.Total {
		return false
	}
	undone, err := r.a.checkTaskUndoneCount(r.task.ID)
	return err == nil && undone == 0
}

// recordResult stores one probe outcome: the target's Done flag flips and
// the counters increment in ONE transaction, so a crash either counts the
// probe exactly once (tx landed) or leaves the target undone to be
// re-probed and counted then — never both, never neither. The same UPDATE
// also shrinks PendingIds by this id (current-round remainder only, <=500
// ids), keeping the pause breakpoint accurate.
//
// In-memory state (counters, failedIDs, pendingDone) moves only AFTER the
// tx commits; on failure the error is returned and memory still matches
// the DB, so the round can fail the task instead of misjudging it done.
func (r *checkTaskRun) recordResult(id int, res checkResult) error {
	// Counter deltas are decided inside the tx below, once the row's
	// manual-ok mark is read on the same footing as the verdict store:
	// a marked row's failed probe counts as ok, not failed (see
	// effectiveCheckStatusForCount), so the task's Failed, its
	// completion message and the notification 异常 count agree with
	// the check-list chips and the (mark-filtered) failure samples.
	var okD, failD, unsupD int
	r.mu.Lock()
	remaining := make([]int, 0, len(r.pendingOrder))
	for _, pid := range r.pendingOrder {
		if pid != id && !r.pendingDone[pid] {
			remaining = append(remaining, pid)
		}
	}
	r.mu.Unlock()

	tx, err := r.a.db.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Task row first, then target rows (shared lock order). Re-validate
	// the status under the lock: a stop/cancel that landed while probing
	// owns the terminal row, and this result must not move its counters
	// (or flip targets the terminal op already deleted).
	cur, err := r.a.loadCheckTaskQ(tx, r.task.ID, true)
	if err != nil {
		return err
	}
	switch cur.Status {
	case checkTaskRunning, checkTaskPaused, checkTaskQueued:
	default:
		return errCheckTaskTerminal
	}
	flip, err := r.a.flipCheckTargetsTx(tx, r.task.ID, []int{id})
	if err != nil {
		return err
	}
	if flip == 0 {
		// Already counted (a duplicate record for the same target): the
		// counters must not move twice for one snapshot row. The id is
		// done in the DB, so mirror that in the pending set only.
		r.mu.Lock()
		if r.pendingDone == nil {
			r.pendingDone = map[int]bool{}
		}
		r.pendingDone[id] = true
		r.mu.Unlock()
		return nil
	}
	marked, err := r.a.manualOkMarkedQ(tx, id)
	if err != nil {
		return err
	}
	switch effectiveCheckStatusForCount(res.Status, marked) {
	case checkUnsupported:
		unsupD = 1
	case checkOK:
		okD = 1
	default:
		failD = 1
	}
	if _, err := tx.Exec(r.a.db.Rebind(`UPDATE "CheckTasks"
		SET "Done" = "Done" + 1, "Ok" = "Ok" + ?, "Failed" = "Failed" + ?, "Unsupported" = "Unsupported" + ?, "PendingIds" = ?, "UpdatedAt" = ? WHERE "Id" = ?`),
		okD, failD, unsupD, encodeCheckTaskIDs(remaining), isoTime(time.Now()), r.task.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.mu.Lock()
	if r.pendingDone == nil {
		r.pendingDone = map[int]bool{}
	}
	r.pendingDone[id] = true
	if failD == 1 && len(r.failedIDs) < checkMaxPerRun {
		r.failedIDs = append(r.failedIDs, id)
	}
	r.done++
	r.ok += okD
	r.failed += failD
	r.unsupported += unsupD
	r.mu.Unlock()
	r.syncGlobalJob()
	return nil
}

func (r *checkTaskRun) syncGlobalJob() {
	c := r.counters()
	globalCheckJob.update(func(s *CheckJobStatus) {
		s.Total = r.task.Total
		s.Done, s.Ok, s.Failed, s.Unsupported = c.done, c.ok, c.failed, c.unsupported
	})
}

// persistPending saves the unprobed remainder of the current round (and the
// counters) without touching Status: the caller decides the landing state.
func (r *checkTaskRun) persistPending(remaining []int) {
	c := r.counters()
	// Status guard: never write counters/PendingIds back over a terminal
	// row (a stop landing mid-round owns the final state).
	_, err := r.a.db.sql.Exec(r.a.db.Rebind(`UPDATE "CheckTasks"
		SET "Done" = ?, "Ok" = ?, "Failed" = ?, "Unsupported" = ?, "PendingIds" = ?, "UpdatedAt" = ?
		WHERE "Id" = ? AND "Status" IN ('running','paused')`),
		c.done, c.ok, c.failed, c.unsupported, encodeCheckTaskIDs(remaining), isoTime(time.Now()), r.task.ID)
	if err != nil {
		r.a.logf("保存检测任务 #%d 剩余目标失败：%v", r.task.ID, err)
	}
}

// pauseFinish parks the task: progress + remaining ids kept, no FinishedAt
// (it will run again). A selected / single-round task with nothing remaining
// is actually complete — finish it as done instead of pausing a finished job.
//
// Returns true when a resume landed while this worker still held the task:
// the row is back to running and the caller must continue the run instead
// of exiting. The landing runs under checkTaskCtlMu, so resume either
// beats it (resume flag set, row running, continue) or follows it (ctl
// exiting, row re-queued for the next claim) — never in between.
func (r *checkTaskRun) pauseFinish(remaining []int) bool {
	if len(remaining) == 0 && (r.task.Scope == "selected" || r.task.SingleRound) {
		// The caller may hand us a stale empty slice: the loop-top pause
		// check passes task.PendingIDs, which nextTargets already consumed
		// (nil) after the first round, while the true remainder was
		// persisted to the DB at the round checkpoint. Re-read it before
		// deciding the task is complete — otherwise a pause landing
		// between rounds silently finishes a task that still has targets.
		if fresh, err := r.a.loadCheckTask(r.task.ID); err == nil {
			remaining = fresh.PendingIDs
		}
	}
	if len(remaining) == 0 && (r.task.Scope == "selected" || r.task.SingleRound) && r.snapshotComplete() {
		r.finish(checkTaskDone, r.doneMessage())
		return false
	}
	checkTaskCtlMu.Lock()
	defer checkTaskCtlMu.Unlock()
	if r.ctl.resume.Load() && !r.ctl.stopped() {
		// Resumed while draining: stay running and keep probing. The
		// resume op already set the row running; re-assert it in case it
		// raced the pause row write.
		r.ctl.resume.Store(false)
		r.ctl.clearPause()
		_, _ = r.a.db.sql.Exec(r.a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = ?, "FinishedAt" = NULL, "UpdatedAt" = ?
			WHERE "Id" = ? AND "Status" IN ('paused','queued')`),
			checkTaskRunning, isoTime(time.Now()), r.task.ID)
		r.persistPending(remaining)
		return true
	}
	r.ctl.exit.Store(true)
	r.persistPending(remaining)
	c := r.counters()
	msg := checkTaskProgressMessage("已暂停", r.task.Total, c.done, c.ok, c.failed)
	res, err := r.a.db.sql.Exec(r.a.db.Rebind(`UPDATE "CheckTasks"
		SET "Status" = ?, "Message" = ?, "FinishedAt" = NULL, "UpdatedAt" = ? WHERE "Id" = ? AND "Status" IN ('paused','running')`),
		checkTaskPaused, msg, isoTime(time.Now()), r.task.ID)
	if err != nil {
		r.a.logf("暂停检测任务 #%d 失败：%v", r.task.ID, err)
		// The worker is exiting either way; the mirror must not keep
		// reporting a running task.
		globalCheckJob.update(func(s *CheckJobStatus) {
			s.Running = false
			s.Message = msg
		})
		return false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// The row was already terminalised (stop/cancel) while this
		// round drained: do not write the pause back over it.
		return false
	}
	globalCheckJob.update(func(s *CheckJobStatus) {
		s.Running = false
		s.Message = msg
	})
	return false
}

func (r *checkTaskRun) doneMessage() string {
	c := r.counters()
	return checkTaskDoneMessage(r.task.Total, c.done, c.ok, c.failed, c.unsupported)
}

func (r *checkTaskRun) stopMessage() string {
	c := r.counters()
	return checkTaskProgressMessage("已停止", r.task.Total, c.done, c.ok, c.failed)
}

func (r *checkTaskRun) dbStatus() string {
	var status string
	if err := r.a.db.sql.QueryRow(r.a.db.Rebind(`SELECT "Status" FROM "CheckTasks" WHERE "Id" = ?`), r.task.ID).Scan(&status); err != nil {
		return ""
	}
	return status
}

// finish writes a terminal state (done / stopped / failed). Counters and the
// message are final; PendingIds is cleared (done/stopped/failed never resume
// from a remainder — resume re-queues the task, which recomputes its rounds).
func (r *checkTaskRun) finish(status, message string) {
	// Mark exiting under the control lock before the row transition, so a
	// concurrent resume queues behind this landing instead of flipping a
	// row this worker is about to terminalise. The guard includes
	// 'queued': this worker owns the task (ctl registered), so a queued
	// row here is a resume that landed in a gap, not another claimant —
	// terminalising it beats leaving it queued to be claimed and re-run.
	checkTaskCtlMu.Lock()
	r.ctl.exit.Store(true)
	checkTaskCtlMu.Unlock()
	c := r.counters()
	now := isoTime(time.Now())
	update := func() (sql.Result, error) {
		return r.a.db.sql.Exec(r.a.db.Rebind(`UPDATE "CheckTasks"
			SET "Status" = ?, "Done" = ?, "Ok" = ?, "Failed" = ?, "Unsupported" = ?,
			    "PendingIds" = '', "Message" = ?, "FinishedAt" = ?, "UpdatedAt" = ? WHERE "Id" = ? AND "Status" IN ('queued','running','paused')`),
			status, c.done, c.ok, c.failed, c.unsupported, message, now, now, r.task.ID)
	}
	res, err := update()
	if err != nil {
		// One retry with backoff: a transient DB blip must not leave a
		// zombie "running" task behind.
		time.Sleep(time.Second)
		res, err = update()
	}
	if err != nil {
		// Still failing: best-effort fallback to failed, so the state
		// machine never sticks on running; the mirror is cleared below
		// regardless.
		_, _ = r.a.db.sql.Exec(r.a.db.Rebind(`UPDATE "CheckTasks"
			SET "Status" = ?, "Message" = ?, "FinishedAt" = ?, "UpdatedAt" = ? WHERE "Id" = ? AND "Status" IN ('queued','running','paused')`),
			checkTaskFailed, message, now, now, r.task.ID)
		r.a.deleteCheckTaskTargets(r.task.ID)
		r.a.logf("结束检测任务 #%d 失败：%v", r.task.ID, err)
		globalCheckJob.update(func(s *CheckJobStatus) {
			s.Running = false
			s.Message = message
		})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// The row was already terminalized by another op (e.g. the stop the
		// admin clicked landed first): do not rewrite its FinishedAt, and
		// do not re-run the terminal bookkeeping — the op that won owns the
		// LastRunAt advance (stopCheckTask / cancelCheckTask). The mirror
		// still leaves the running state: the task is terminal either way.
		globalCheckJob.update(func(s *CheckJobStatus) {
			s.Running = false
			s.Message = message
		})
		return
	}
	// Failure set from the snapshot rows, taken before they are deleted:
	// exactly this task's probed targets, never a parallel task's.
	var snapshotFailed []int
	if status == checkTaskDone {
		if ids, ferr := r.a.snapshotFailedCheckTargetIDs(r.task.ID); ferr != nil {
			r.a.logf("重算检测任务 #%d 的失败链接失败：%v", r.task.ID, ferr)
		} else {
			snapshotFailed = ids
		}
	}
	r.a.deleteCheckTaskTargets(r.task.ID)
	globalCheckJob.update(func(s *CheckJobStatus) {
		s.Running = false
		s.Done, s.Ok, s.Failed, s.Unsupported = c.done, c.ok, c.failed, c.unsupported
		s.Message = message
		s.FinishedAt = &now
	})
	// A scheduled task counts as an attempt in ANY terminal state, not just
	// done — otherwise a stopped / failed run is re-submitted by the next
	// tick, within a minute.
	if r.task.Origin == checkTaskOriginScheduled {
		r.a.advanceScheduledRun(r.task.StartedAt, message)
	}
	if status != checkTaskDone {
		return
	}
	// Notify / AI-auto keep the old runCheckJob behaviour: only for finished
	// tasks, only when something actually failed, never for selected scope
	// (shared tail with finishBrowserCheckTask).
	r.a.finishCheckTaskTail(r.task.ID, r.task.Scope, r.task.Source, message, c.done, c.failed, snapshotFailed, r.failedIDs)
}

// checkTaskTailSuppressed decides whether a finished task sends no
// failure notification and runs no AI analysis:
//   - browser source: browser verdicts are display-only weak evidence
//     (no-cors opaque responses, the admin's own network) — they never
//     drive the streak, auto-hide or the digest, and must not raise a
//     failure alarm or spend an AI analysis either; the admin who ran
//     the browser check already has the result on screen. Only server
//     failures notify/analyze, matching the digest's browser exclusion.
//   - selected / autohidden scope: a hand-picked set, or a re-check of
//     a known-failed grey set — still failing is the expected outcome,
//     not news.
//   - nothing failed.
func checkTaskTailSuppressed(scope, source string, failed int) bool {
	return source == checkTaskSourceBrowser || scope == "selected" || scope == "autohidden" || failed == 0
}

// finishCheckTaskTail runs the shared "notify + AI analysis" tail for a
// finished check task (server worker finish() and browser
// finishBrowserCheckTask()). snapshotFailedIDs are this task's own probed
// targets that currently carry a failure status, read from
// CheckTaskTargets before deletion — a restart mid-round therefore cannot
// drop pre-restart failures, and a parallel task's failures never leak in
// (the old CheckedAt-window recompute did both). memFailedIDs is only a
// fallback when the snapshot read failed or came back empty.
func (a *App) finishCheckTaskTail(taskID int, scope, source, message string, done, failed int, snapshotFailedIDs, memFailedIDs []int) {
	if checkTaskTailSuppressed(scope, source, failed) {
		return
	}
	settings, err := a.loadCheckSettings()
	if err != nil {
		a.logf("读取检测设置失败：%v", err)
		return
	}
	if !settings.Notify && !settings.AiAuto {
		return
	}
	failedIDs := snapshotFailedIDs
	if len(failedIDs) == 0 {
		failedIDs = memFailedIDs
	}
	if settings.Notify {
		a.notifyCheckFailures(scope, message, done, failedIDs)
	}
	if settings.AiAuto {
		if cfg, err := a.defaultLLMConfig(); err == nil && cfg != nil {
			a.analyzeCheckFailures(failedIDs, checkAIItemsPerRun)
		}
	}
}

// hasPendingScheduledCheckTask reports whether a scheduled task is still
// unfinished, so the scheduler tick does not enqueue a duplicate.
func (a *App) hasPendingScheduledCheckTask() bool {
	var n int
	// Paused does NOT count: a paused scheduled task neither runs nor
	// advances LastRunAt, so counting it would starve the scheduler forever
	// (the tick would keep deferring to a task nobody resumes).
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "CheckTasks"
		WHERE "Origin" = ? AND "Status" IN ('queued','running')`), checkTaskOriginScheduled).Scan(&n)
	return err == nil && n > 0
}
