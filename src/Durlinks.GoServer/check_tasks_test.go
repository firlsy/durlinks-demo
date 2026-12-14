package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Link-check task queue tests (check_tasks.go).
//
// The mock probe client answers 200 for every URL (optionally after a delay)
// and counts probes per path, so serial/pause/resume behaviour is observable
// without real network access.

func mockCheckClient200(t *testing.T, delay time.Duration) (counts map[string]int, mu *sync.Mutex) {
	t.Helper()
	counts = map[string]int{}
	mu = &sync.Mutex{}
	old := linkCheckClient
	linkCheckClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if delay > 0 {
			time.Sleep(delay)
		}
		mu.Lock()
		counts[r.URL.Path]++
		mu.Unlock()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok")), Header: http.Header{}, Request: r}, nil
	})}
	t.Cleanup(func() { linkCheckClient = old })
	return counts, mu
}

func startTestCheckWorker(t *testing.T, a *App) {
	t.Helper()
	globalCheckJob = &checkJob{}
	t.Cleanup(func() { globalCheckJob = &checkJob{} })
	a.startCheckQueueWorker()
	t.Cleanup(func() { a.stopCheckQueueWorker() })
}

func submitCheckRun(t *testing.T, a *App, body string) (int, CheckTaskDto) {
	t.Helper()
	req := httptestNewJSON(t, http.MethodPost, "/api/admin/checks/run", body)
	rec := httptestRecord(a.handleRunChecks, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("提交检测任务失败：status=%d body=%s (body=%s)", rec.Code, rec.Body.String(), body)
	}
	var dto CheckTaskDto
	mustUnmarshal(t, rec.Body.Bytes(), &dto)
	return rec.Code, dto
}

func controlCheckTask(t *testing.T, a *App, action string, id int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/admin/checks/tasks/"+itoa(id)+"/"+action, nil)
	req.SetPathValue("id", itoa(id))
	var h http.HandlerFunc
	switch action {
	case "pause":
		h = a.handlePauseCheckTask
	case "resume":
		h = a.handleResumeCheckTask
	case "stop":
		h = a.handleStopCheckTask
	case "cancel":
		h = a.handleCancelCheckTask
	default:
		t.Fatalf("未知控制动作 %q", action)
	}
	return httptestRecord(h, req)
}

func waitCheckTask(t *testing.T, a *App, id int, want string, timeout time.Duration) *CheckTask {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last *CheckTask
	for time.Now().Before(deadline) {
		task, err := a.loadCheckTask(id)
		if err != nil {
			t.Fatalf("读取任务 #%d 失败：%v", id, err)
		}
		last = task
		if task.Status == want {
			return task
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("任务 #%d 在 %v 内未到达 %q，当前状态 %q（%+v）", id, timeout, want, last.Status, last)
	return last
}

func waitCheckTaskDone(t *testing.T, a *App, id int, timeout time.Duration) *CheckTask {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last *CheckTask
	for time.Now().Before(deadline) {
		task, err := a.loadCheckTask(id)
		if err != nil {
			t.Fatalf("读取任务 #%d 失败：%v", id, err)
		}
		last = task
		switch task.Status {
		case checkTaskDone, checkTaskStopped, checkTaskCancelled, checkTaskFailed:
			return task
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("任务 #%d 在 %v 内未结束，当前状态 %q（%+v）", id, timeout, last.Status, last)
	return last
}

func testCheckLinks(t *testing.T, a *App, n int) []int {
	t.Helper()
	ids := make([]int, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, testLink(t, a, fmt.Sprintf("link-%d", i), fmt.Sprintf("https://example.com/t-%d", i), "", nil))
	}
	return ids
}

// Second submit with the same scope+source while the first is active must
// return the existing task (deduplicated), never queue an overlapping run
// (2026-12-14 overlap bug).
func TestCheckTaskSubmitQueues(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 200*time.Millisecond)
	startTestCheckWorker(t, a)
	testCheckLinks(t, a, 10)

	_, first := submitCheckRun(t, a, `{"scope":"all"}`)
	if first.ID <= 0 || first.QueuePosition != 1 {
		t.Fatalf("首个任务 = %+v, want id>0 position=1", first)
	}
	if first.Total != 10 || first.Status != checkTaskQueued {
		t.Fatalf("首个任务 = %+v, want total=10 queued", first)
	}
	_, second := submitCheckRun(t, a, `{"scope":"all"}`)
	if second.ID != first.ID || !second.Deduplicated {
		t.Fatalf("重复提交 = %+v, want 既有任务 #%d 且 deduplicated", second, first.ID)
	}
	done := waitCheckTaskDone(t, a, first.ID, 15*time.Second)
	if done.Done != 10 || done.Total != 10 {
		t.Fatalf("任务 Done=%d Total=%d, want 10/10", done.Done, done.Total)
	}
}

// Serial execution: the second task must not start before the first finishes
// (StartedAt/FinishedAt do not overlap), and both must complete.
func TestCheckTaskSerialExecution(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 20*time.Millisecond)
	startTestCheckWorker(t, a)
	ids := testCheckLinks(t, a, 6)

	_, first := submitCheckRun(t, a, `{"scope":"all"}`)
	_, second := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(ids[0])+`]}`)
	// The first task must actually be running before probing transitions:
	// cancelling a still-queued first task would (correctly) succeed.
	waitCheckTask(t, a, first.ID, checkTaskRunning, 10*time.Second)
	waitCheckTaskDone(t, a, first.ID, 15*time.Second)
	waitCheckTaskDone(t, a, second.ID, 15*time.Second)

	f1, _ := a.loadCheckTask(first.ID)
	f2, _ := a.loadCheckTask(second.ID)
	if f1.Status != checkTaskDone || f2.Status != checkTaskDone {
		t.Fatalf("任务状态 = %q / %q, want done/done", f1.Status, f2.Status)
	}
	if f2.StartedAt.Before(f1.FinishedAt) {
		t.Errorf("任务 #%d 在 #%d 结束前就开始了：start=%v finish=%v", f2.ID, f1.ID, f2.StartedAt, f1.FinishedAt)
	}
}

// Pause keeps progress, freezes it while paused, and resume continues from
// the breakpoint without re-probing any link.
func TestCheckTaskPauseResume(t *testing.T) {
	a := newTestApp(t)
	counts, mu := mockCheckClient200(t, 150*time.Millisecond)
	startTestCheckWorker(t, a)
	testCheckLinks(t, a, 30)

	_, dto := submitCheckRun(t, a, `{"scope":"all"}`)
	id := dto.ID

	// Wait until some (not all) links are probed, then pause.
	deadline := time.Now().Add(10 * time.Second)
	var mid *CheckTask
	for time.Now().Before(deadline) {
		cur, _ := a.loadCheckTask(id)
		if cur.Done >= 3 {
			mid = cur
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if mid == nil {
		t.Fatal("任务迟迟没有进展，无法暂停")
	}
	rec := controlCheckTask(t, a, "pause", id)
	if rec.Code != http.StatusOK {
		t.Fatalf("暂停失败：%d %s", rec.Code, rec.Body.String())
	}
	// The pause handler returns as soon as the DB row is paused; the worker
	// finalizes the pause (persisting progress + remaining ids) a moment
	// later and marks it with the "已暂停" message. Wait for that message:
	// only then is progress actually frozen.
	stable := waitCheckTaskPaused(t, a, id)
	if stable.Done <= 0 || stable.Done >= 30 {
		t.Fatalf("暂停时进度 = %d, want 0 < done < 30", stable.Done)
	}
	pausedDone := stable.Done
	time.Sleep(200 * time.Millisecond)
	after, _ := a.loadCheckTask(id)
	if after.Status != checkTaskPaused {
		t.Fatalf("暂停后状态 = %q, want paused", after.Status)
	}
	if after.Done != pausedDone {
		t.Fatalf("暂停期间进度从 %d 变为 %d，应冻结", pausedDone, after.Done)
	}
	rec = controlCheckTask(t, a, "resume", id)
	if rec.Code != http.StatusOK {
		t.Fatalf("继续失败：%d %s", rec.Code, rec.Body.String())
	}
	done := waitCheckTaskDone(t, a, id, 15*time.Second)
	if done.Status != checkTaskDone || done.Done != 30 {
		t.Fatalf("继续后任务 = %+v, want done=30", done)
	}
	mu.Lock()
	defer mu.Unlock()
	for path, n := range counts {
		if n != 1 {
			t.Errorf("链接 %s 被检测了 %d 次，断点续跑不应重检", path, n)
		}
	}
	if len(counts) != 30 {
		t.Errorf("共检测 %d 条不同链接，want 30", len(counts))
	}
}

// 轮次边界点暂停不应静默提前完成：pauseFinish 收到过期的空切片时须以
// 库里的 PendingIds 为准（最终逻辑检查 L1）。复现：selected 任务首轮
// 取数后内存 PendingIDs 已置 nil，但库里仍剩 3 条未探；此时暂停应落盘
// 为 paused 而不是 done。修法前：pauseFinish(nil) 直接 finish(done)。
func TestCheckTaskPauseFinishStaleEmptyRemaining(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 5)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+checkIDsJSON(ids)+`]}`)
	task, err := a.loadCheckTask(dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟 worker 首轮取数后的状态：内存 PendingIDs 已消费（nil），
	// 库里仍剩后 3 条未探（Done=2），行状态已是 paused（暂停接口先行
	// 写库，worker 随后收尾——pauseFinish 的 UPDATE 正是以此为守卫）。
	remaining := ids[2:]
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = ?, "Done" = ?, "PendingIds" = ?, "UpdatedAt" = ? WHERE "Id" = ?`),
		checkTaskPaused, 2, encodeCheckTaskIDs(remaining), isoTime(time.Now()), dto.ID); err != nil {
		t.Fatal(err)
	}
	task.Status = checkTaskPaused
	task.Done = 2
	task.PendingIDs = nil
	r := &checkTaskRun{a: a, task: task, ctl: &checkTaskCtl{}, done: 2}
	r.pauseFinish(nil)
	after, err := a.loadCheckTask(dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != checkTaskPaused {
		t.Fatalf("暂停后状态 = %q, want paused（剩余 3 条未探，不应提前完成）", after.Status)
	}
	if len(after.PendingIDs) != 3 {
		t.Fatalf("暂停后 PendingIds = %v, want 3 条剩余", after.PendingIDs)
	}
	if !after.FinishedAt.IsZero() {
		t.Fatalf("暂停后 FinishedAt = %v, want 空", after.FinishedAt)
	}
}

// CheckTasks 建表语句的布尔默认值必须按方言写：PostgreSQL 里 boolean 列
// 不能 DEFAULT 0（部署时建表失败、服务起不来，2026-12-10 首部署回滚），
// 只能 DEFAULT false；SQLite 沿用 DEFAULT 0。
func TestCheckTasksSchemaBooleanDefault(t *testing.T) {
	findStmt := func(pg bool) string {
		for _, s := range (&DB{pg: pg}).schemaStatements() {
			if strings.Contains(s, `CREATE TABLE IF NOT EXISTS "CheckTasks"`) {
				return s
			}
		}
		return ""
	}
	pgStmt := findStmt(true)
	if pgStmt == "" {
		t.Fatal("PostgreSQL schema 里找不到 CheckTasks 建表语句")
	}
	if !strings.Contains(pgStmt, `"SingleRound" boolean NOT NULL DEFAULT false`) {
		t.Errorf("PostgreSQL CheckTasks 建表语句里 SingleRound 默认值不对：\n%s", pgStmt)
	}
	liteStmt := findStmt(false)
	if liteStmt == "" {
		t.Fatal("SQLite schema 里找不到 CheckTasks 建表语句")
	}
	if !strings.Contains(liteStmt, `"SingleRound" INTEGER NOT NULL DEFAULT 0`) {
		t.Errorf("SQLite CheckTasks 建表语句里 SingleRound 默认值不对：\n%s", liteStmt)
	}
}

// waitCheckTaskPaused waits until the worker finalized the pause (its
// "已暂停" message lands), which is the point progress actually freezes.
func waitCheckTaskPaused(t *testing.T, a *App, id int) *CheckTask {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var last *CheckTask
	for time.Now().Before(deadline) {
		cur, err := a.loadCheckTask(id)
		if err != nil {
			t.Fatal(err)
		}
		last = cur
		if cur.Status == checkTaskPaused && strings.HasPrefix(cur.Message, "已暂停") {
			return cur
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("任务 #%d 未完成暂停收尾，当前 %+v", id, last)
	return last
}

// Stop ends a running task with checked results kept and progress frozen.
func TestCheckTaskStopKeepsResults(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 40*time.Millisecond)
	startTestCheckWorker(t, a)
	testCheckLinks(t, a, 20)

	_, dto := submitCheckRun(t, a, `{"scope":"all"}`)
	id := dto.ID
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := a.loadCheckTask(id)
		if cur.Done >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec := controlCheckTask(t, a, "stop", id)
	if rec.Code != http.StatusOK {
		t.Fatalf("停止失败：%d %s", rec.Code, rec.Body.String())
	}
	stopped := waitCheckTaskDone(t, a, id, 15*time.Second)
	if stopped.Status != checkTaskStopped {
		t.Fatalf("停止后状态 = %q, want stopped", stopped.Status)
	}
	if stopped.Done < 2 || stopped.Done >= 20 {
		t.Fatalf("停止后进度 = %d, want 2 <= done < 20", stopped.Done)
	}
	var checked int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links" WHERE "CheckedAt" IS NOT NULL`).Scan(&checked); err != nil {
		t.Fatal(err)
	}
	if checked != stopped.Done {
		t.Errorf("已写入检测结果的链接 = %d, want %d（已检结果应保留）", checked, stopped.Done)
	}
}

// Cancel removes a queued task from the queue; the row stays as cancelled and
// the running task is unaffected.
func TestCheckTaskCancelQueued(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 40*time.Millisecond)
	startTestCheckWorker(t, a)
	ids := testCheckLinks(t, a, 20)

	_, first := submitCheckRun(t, a, `{"scope":"all"}`)
	_, second := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(ids[0])+`]}`)
	rec := controlCheckTask(t, a, "cancel", second.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("取消排队任务失败：%d %s", rec.Code, rec.Body.String())
	}
	cancelled, _ := a.loadCheckTask(second.ID)
	if cancelled.Status != checkTaskCancelled {
		t.Fatalf("取消后状态 = %q, want cancelled", cancelled.Status)
	}
	waitCheckTaskDone(t, a, first.ID, 15*time.Second)
	if f1, _ := a.loadCheckTask(first.ID); f1.Status != checkTaskDone || f1.Done != 20 {
		t.Fatalf("运行中的任务 = %+v, want done=20", f1)
	}
	// The cancelled row is retained (auditable), not physically deleted.
	var n int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "CheckTasks" WHERE "Id" = ?`), second.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("已取消的任务行应保留，count=%d err=%v", n, err)
	}
}

// Illegal transitions are 400, never silent success.
func TestCheckTaskIllegalTransitions(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 100*time.Millisecond)
	startTestCheckWorker(t, a)
	ids := testCheckLinks(t, a, 10)

	_, first := submitCheckRun(t, a, `{"scope":"all"}`)
	_, second := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(ids[0])+`]}`)

	// The first task must actually be running before probing transitions:
	// cancelling a still-queued first task would (correctly) succeed.
	waitCheckTask(t, a, first.ID, checkTaskRunning, 10*time.Second)

	// Queued task: cannot pause / resume / stop (stop needs running|paused).
	for _, action := range []string{"pause", "resume", "stop"} {
		if rec := controlCheckTask(t, a, action, second.ID); rec.Code != http.StatusBadRequest {
			t.Errorf("%s 排队任务应 400，实际 %d：%s", action, rec.Code, rec.Body.String())
		}
	}
	// Running task: cannot cancel (cancel is queue-only) or resume.
	if rec := controlCheckTask(t, a, "cancel", first.ID); rec.Code != http.StatusBadRequest {
		t.Errorf("取消运行中任务应 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if rec := controlCheckTask(t, a, "resume", first.ID); rec.Code != http.StatusBadRequest {
		t.Errorf("继续运行中任务应 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	waitCheckTaskDone(t, a, first.ID, 15*time.Second)
	waitCheckTaskDone(t, a, second.ID, 15*time.Second)
	// Done tasks: no transition at all.
	for _, action := range []string{"pause", "resume", "stop", "cancel"} {
		if rec := controlCheckTask(t, a, action, first.ID); rec.Code != http.StatusBadRequest {
			t.Errorf("%s 已完成任务应 400，实际 %d：%s", action, rec.Code, rec.Body.String())
		}
	}
	// Missing task → 404.
	req := httptest.NewRequest(http.MethodGet, "/api/admin/checks/tasks/999999", nil)
	req.SetPathValue("id", "999999")
	if rec := httptestRecord(a.handleGetCheckTask, req); rec.Code != http.StatusNotFound {
		t.Errorf("不存在的任务应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
	// Bad source → 400; empty selected → 400; selected over the 500 cap → 400.
	for _, body := range []string{
		`{"scope":"all","source":"carrier-pigeon"}`,
		`{"scope":"selected","ids":[]}`,
		`{"scope":"selected","ids":[` + idsJSON(501) + `]}`,
	} {
		req := httptestNewJSON(t, http.MethodPost, "/api/admin/checks/run", body)
		if rec := httptestRecord(a.handleRunChecks, req); rec.Code != http.StatusBadRequest {
			t.Errorf("提交 %s 应 400，实际 %d：%s", body, rec.Code, rec.Body.String())
		}
	}
	_ = ids
}

func idsJSON(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = strconv.Itoa(i + 1)
	}
	return strings.Join(parts, ",")
}

// 1A full sweep: 1200 links need at least three 500-rounds; the task only ends
// when a round comes back empty, and every link is probed exactly once.
func TestCheckTaskFullSweepMultiRound(t *testing.T) {
	a := newTestApp(t)
	counts, mu := mockCheckClient200(t, 0)
	startTestCheckWorker(t, a)
	testCheckLinks(t, a, 1200)

	_, dto := submitCheckRun(t, a, `{"scope":"all"}`)
	if dto.Total != 1200 {
		t.Fatalf("提交时总数 = %d, want 1200", dto.Total)
	}
	done := waitCheckTaskDone(t, a, dto.ID, 60*time.Second)
	if done.Status != checkTaskDone || done.Done != 1200 || done.Ok != 1200 {
		t.Fatalf("全扫任务 = %+v, want done/ok=1200", done)
	}
	var checked int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links" WHERE "CheckStatus" = 'ok'`).Scan(&checked); err != nil {
		t.Fatal(err)
	}
	if checked != 1200 {
		t.Errorf("检测为有效的链接 = %d, want 1200", checked)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(counts) != 1200 {
		t.Errorf("共检测 %d 条不同链接，want 1200", len(counts))
	}
	for path, n := range counts {
		if n != 1 {
			t.Errorf("链接 %s 被检测了 %d 次，全扫不应重检", path, n)
		}
	}
}

// Restart recovery: rebuild the App on the same DB file (Init runs the
// migrate recovery). Queued/paused tasks survive; a task that was running
// comes back queued with progress kept; all of them can still run to done.
func TestCheckTaskRestartRecovery(t *testing.T) {
	mockCheckClient200(t, 0)
	dir := t.TempDir()
	cfg := &Config{}
	cfg.Database.Provider = "sqlite"
	cfg.Database.Path = "test.db"
	db, err := OpenDB(cfg, dir)
	if err != nil {
		t.Fatalf("打开测试库失败：%v", err)
	}
	if err := db.Init(func(string, ...any) {}); err != nil {
		t.Fatalf("初始化测试库失败：%v", err)
	}
	a1 := &App{db: db, cfg: cfg, llmProbeGuard: newQueryLimiter(time.Minute, 10)}
	restartIDs := testCheckLinks(t, a1, 3)

	queued, err := a1.submitCheckTask("selected", "server", "manual", restartIDs[:1], false)
	if err != nil {
		t.Fatal(err)
	}
	selID := testLink(t, a1, "sel", "https://example.com/sel", "", nil)
	paused, err := a1.submitCheckTask("selected", "server", "manual", []int{selID}, false)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash mid-run: running task with (fake but plausible) progress.
	crashed, err := a1.submitCheckTask("all", "server", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.Exec(db.Rebind(`UPDATE "CheckTasks" SET "Status" = 'paused' WHERE "Id" = ?`), paused.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.Exec(db.Rebind(`UPDATE "CheckTasks" SET "Status" = 'running', "StartedAt" = ?, "Done" = 2, "Ok" = 2 WHERE "Id" = ?`),
		isoTime(time.Now().Add(-time.Hour)), crashed.ID); err != nil {
		t.Fatal(err)
	}
	// The fake progress must match the snapshot: Done=2 means two target
	// rows were already flipped before the crash.
	if _, err := db.sql.Exec(db.Rebind(`UPDATE "CheckTaskTargets" SET "Done" = `+db.True()+`
		WHERE "TaskId" = ? AND "Seq" < 2`), crashed.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen: db.Init runs the recovery (running → queued).
	db2, err := OpenDB(cfg, dir)
	if err != nil {
		t.Fatalf("重开测试库失败：%v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	if err := db2.Init(func(string, ...any) {}); err != nil {
		t.Fatalf("重开后初始化失败：%v", err)
	}
	a2 := &App{db: db2, cfg: cfg, llmProbeGuard: newQueryLimiter(time.Minute, 10)}

	if got, _ := a2.loadCheckTask(queued.ID); got.Status != checkTaskQueued {
		t.Errorf("重启后排队任务状态 = %q, want queued", got.Status)
	}
	if got, _ := a2.loadCheckTask(paused.ID); got.Status != checkTaskPaused {
		t.Errorf("重启后暂停任务状态 = %q, want paused", got.Status)
	}
	if got, _ := a2.loadCheckTask(crashed.ID); got.Status != checkTaskQueued || got.Done != 2 {
		t.Errorf("重启后崩溃任务 = %+v, want queued with done=2 kept", got)
	}
	startTestCheckWorker(t, a2)
	if rec := controlCheckTask(t, a2, "resume", paused.ID); rec.Code != http.StatusOK {
		t.Fatalf("重启后继续暂停任务失败：%d %s", rec.Code, rec.Body.String())
	}
	waitCheckTaskDone(t, a2, queued.ID, 15*time.Second)
	waitCheckTaskDone(t, a2, paused.ID, 15*time.Second)
	waitCheckTaskDone(t, a2, crashed.ID, 15*time.Second)
	for _, id := range []int{queued.ID, paused.ID, crashed.ID} {
		if got, _ := a2.loadCheckTask(id); got.Status != checkTaskDone {
			t.Errorf("重启后任务 #%d 状态 = %q, want done", id, got.Status)
		}
	}
}

// A queued browser task at the head must not block the server tasks behind it.
func TestCheckTaskBrowserHeadDoesNotBlock(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	startTestCheckWorker(t, a)
	testCheckLinks(t, a, 5)

	_, browser := submitCheckRun(t, a, `{"scope":"all","source":"browser"}`)
	_, server := submitCheckRun(t, a, `{"scope":"all","source":"server"}`)
	done := waitCheckTaskDone(t, a, server.ID, 15*time.Second)
	if done.Status != checkTaskDone || done.Done != 5 {
		t.Fatalf("后面的服务器任务 = %+v, want done=5", done)
	}
	// The browser task is still waiting for a page to claim it.
	time.Sleep(300 * time.Millisecond)
	if got, _ := a.loadCheckTask(browser.ID); got.Status != checkTaskQueued {
		t.Fatalf("浏览器任务状态 = %q, want queued（未被认领，不应被服务器跑掉）", got.Status)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = 'cancelled' WHERE "Id" = ?`), browser.ID); err != nil {
		t.Fatal(err)
	}
}

// A claimed browser task whose lease expired is auto-paused by the worker so
// it yields the head of the queue; the server task behind it still runs.
func TestCheckTaskExpiredBrowserLeaseAutoPauses(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	testCheckLinks(t, a, 3)

	browser, err := a.submitCheckTask("all", "browser", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks"
		SET "Status" = 'running', "ClaimedBy" = 'tab-1', "ClaimedAt" = ?, "LeaseUntil" = ?
		WHERE "Id" = ?`),
		isoTime(time.Now().Add(-2*time.Minute)), isoTime(time.Now().Add(-time.Minute)), browser.ID); err != nil {
		t.Fatal(err)
	}
	server, err := a.submitCheckTask("all", "server", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	startTestCheckWorker(t, a)
	done := waitCheckTaskDone(t, a, server.ID, 15*time.Second)
	if done.Status != checkTaskDone {
		t.Fatalf("后面的服务器任务 = %+v, want done", done)
	}
	parked := waitCheckTask(t, a, browser.ID, checkTaskPaused, 10*time.Second)
	if parked.ClaimedBy != "" {
		t.Errorf("过期认领被自动暂停后 ClaimedBy = %q, want 空", parked.ClaimedBy)
	}
	if !strings.Contains(parked.Message, "浏览器") {
		t.Errorf("自动暂停原因应说明浏览器断开，实际 %q", parked.Message)
	}
}

// The scheduler submits through the queue (single-round, server source), does
// not duplicate while one is pending, and markCheckRun lands on finish.
func TestCheckSchedulerSubmitsQueueTask(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	testCheckLinks(t, a, 3)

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
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "CheckTasks" WHERE "Origin" = 'scheduled'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("定时 tick 后定时任务数 = %d (err %v), want 1", n, err)
	}
	a.checkScheduleTick()
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "CheckTasks" WHERE "Origin" = 'scheduled'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("第二次 tick 后定时任务数 = %d, want 仍为 1（不应重复提交）", n)
	}
	var schedID int
	var singleRound any
	if err := a.db.sql.QueryRow(`SELECT "Id","SingleRound" FROM "CheckTasks" WHERE "Origin" = 'scheduled'`).Scan(&schedID, &singleRound); err != nil {
		t.Fatal(err)
	}
	if !scanBool(singleRound) {
		t.Errorf("定时任务 SingleRound = %v, want true（单轮，不按 1A 全扫）", singleRound)
	}
	startTestCheckWorker(t, a)
	done := waitCheckTaskDone(t, a, schedID, 15*time.Second)
	if done.Status != checkTaskDone || done.Done != 3 {
		t.Fatalf("定时任务 = %+v, want done=3", done)
	}
	got, _ := a.loadCheckSettings()
	if got.LastRunAt == nil || time.Since(*got.LastRunAt) > time.Minute {
		t.Errorf("定时任务完成后 LastRunAt = %v, want 最近一分钟内", got.LastRunAt)
	}
}

// GET /checks/status keeps the old shape for the polling page: running/total/
// done/message, plus taskId and the queue summary.
func TestCheckStatusCompat(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 100*time.Millisecond)
	startTestCheckWorker(t, a)
	testCheckLinks(t, a, 10)

	_, dto := submitCheckRun(t, a, `{"scope":"all"}`)
	var status struct {
		Running bool           `json:"running"`
		Total   int            `json:"total"`
		Done    int            `json:"done"`
		TaskID  int            `json:"taskId"`
		Queue   []CheckTaskDto `json:"queue"`
		Message string         `json:"message"`
	}
	deadline := time.Now().Add(10 * time.Second)
	sawRunning := false
	for time.Now().Before(deadline) {
		rec := httptestRecord(a.handleCheckStatus, httptest.NewRequest(http.MethodGet, "/api/admin/checks/status", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status 接口 = %d: %s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		if status.Running {
			sawRunning = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !sawRunning {
		t.Fatal("运行期间 status 接口始终没有 running=true")
	}
	if status.Total != 10 || status.TaskID != dto.ID || len(status.Queue) == 0 {
		t.Fatalf("运行中 status = %+v, want total=10 taskId=%d queue 非空", status, dto.ID)
	}
	waitCheckTaskDone(t, a, dto.ID, 15*time.Second)
	rec := httptestRecord(a.handleCheckStatus, httptest.NewRequest(http.MethodGet, "/api/admin/checks/status", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Running || status.Done != 10 || status.TaskID != dto.ID {
		t.Fatalf("完成后 status = %+v, want running=false done=10", status)
	}
	if !strings.Contains(status.Message, "检测完成") {
		t.Errorf("完成后 message = %q, want 含“检测完成”", status.Message)
	}
}

// The task list endpoint serves queue order with per-status counts.
func TestCheckTaskListEndpoint(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	startTestCheckWorker(t, a)
	testCheckLinks(t, a, 2)

	_, first := submitCheckRun(t, a, `{"scope":"all"}`)
	_, second := submitCheckRun(t, a, `{"scope":"all","source":"browser"}`)
	waitCheckTaskDone(t, a, first.ID, 15*time.Second)

	rec := httptestRecord(a.handleListCheckTasks, httptest.NewRequest(http.MethodGet, "/api/admin/checks/tasks", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("任务列表 = %d: %s", rec.Code, rec.Body.String())
	}
	var page CheckTaskPage
	mustUnmarshal(t, rec.Body.Bytes(), &page)
	if page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("任务列表 = %+v, want total=2", page)
	}
	if page.Items[0].ID != second.ID || page.Items[1].ID != first.ID {
		t.Errorf("列表应活动任务优先、组内 Id 倒序，实际 %+v", page.Items)
	}
	if page.Counts["done"] != 1 || page.Counts["queued"] != 1 {
		t.Errorf("counts = %+v, want done=1 queued=1", page.Counts)
	}
	rec = httptestRecord(a.handleListCheckTasks, httptest.NewRequest(http.MethodGet, "/api/admin/checks/tasks?status=queued", nil))
	mustUnmarshal(t, rec.Body.Bytes(), &page)
	if page.Total != 1 || page.Items[0].ID != second.ID {
		t.Errorf("status=queued 列表 = %+v", page)
	}
	rec = httptestRecord(a.handleListCheckTasks, httptest.NewRequest(http.MethodGet, "/api/admin/checks/tasks?status=bogus", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("未知筛选状态应 400，实际 %d", rec.Code)
	}
}

// Selected-scope crash recovery (logic B L2): a task killed mid-round must
// resume from its PendingIds breakpoint — each link probed exactly once,
// Done == Total. The crash state is crafted the way a real kill leaves it
// under the per-item PendingIds shrink: Done counts the recorded probes,
// PendingIds holds the unrecorded remainder, and one in-flight link already
// has a fresh CheckedAt on its row but was never counted.
func TestCheckTaskSelectedCrashRecoveryNoDoubleCount(t *testing.T) {
	a := newTestApp(t)
	counts, mu := mockCheckClient200(t, 0)
	ids := testCheckLinks(t, a, 10)
	task, err := a.submitCheckTask("selected", "server", "manual", ids, false)
	if err != nil {
		t.Fatal(err)
	}
	if task.Total != 10 {
		t.Fatalf("Total = %d, want 10", task.Total)
	}
	started := time.Now().Add(-time.Second)
	// 3 recorded probes (links 0-2: snapshot rows flipped + counted) + 1
	// in-flight probe (link 3: link row written, snapshot flip never landed).
	for i := 0; i < 3; i++ {
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTaskTargets" SET "Done" = `+a.db.True()+` WHERE "TaskId" = ? AND "LinkId" = ?`), task.ID, ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	remaining := append([]int{}, ids[3:]...)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = 'running', "StartedAt" = ?, "Done" = 3, "Ok" = 3, "PendingIds" = ? WHERE "Id" = ?`),
		isoTime(started), encodeCheckTaskIDs(remaining), task.ID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckStatus" = 'ok', "CheckedAt" = ? WHERE "Id" = ?`),
			isoTime(started.Add(500*time.Millisecond)), ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate the migrate recovery: running -> queued, then run the worker.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = 'queued' WHERE "Id" = ?`), task.ID); err != nil {
		t.Fatal(err)
	}
	startTestCheckWorker(t, a)
	done := waitCheckTaskDone(t, a, task.ID, 15*time.Second)
	if done.Status != checkTaskDone || done.Done != 10 || done.Ok != 10 {
		t.Fatalf("恢复后任务 = %+v, want done/ok=10", done)
	}
	mu.Lock()
	defer mu.Unlock()
	total := 0
	for path, n := range counts {
		total += n
		if n != 1 {
			t.Errorf("链接 %s 被检测了 %d 次，恢复后不应重检", path, n)
		}
	}
	if total != 7 {
		t.Errorf("恢复后共检测 %d 条，want 7（3 条已计不重检，1 条已探未计重检一次，其余 6 条首检）", total)
	}
}

// A stopped scheduled task must not be re-submitted by the next tick
// (review B P1-2 / A P2-1): any terminal state counts as an attempt and
// advances LastRunAt for a full interval.
func TestCheckSchedulerStoppedTaskNotResubmitted(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 200*time.Millisecond)
	testCheckLinks(t, a, 3)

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
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "CheckTasks" WHERE "Origin" = 'scheduled'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("定时 tick 后定时任务数 = %d (err %v), want 1", n, err)
	}
	var schedID int
	if err := a.db.sql.QueryRow(`SELECT "Id" FROM "CheckTasks" WHERE "Origin" = 'scheduled'`).Scan(&schedID); err != nil {
		t.Fatal(err)
	}
	startTestCheckWorker(t, a)
	deadline := time.Now().Add(10 * time.Second)
	for {
		task, _ := a.loadCheckTask(schedID)
		if task.Status == checkTaskRunning {
			break
		}
		if task.Status == checkTaskDone || time.Now().After(deadline) {
			t.Fatalf("定时任务未进入运行态就结束了：%+v", task)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := a.stopCheckTask(schedID); err != nil {
		t.Fatal(err)
	}
	a.checkScheduleTick()
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "CheckTasks" WHERE "Origin" = 'scheduled'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("停止定时任务后 tick 定时任务数 = %d, want 仍为 1（停止后一分钟内不应重提交）", n)
	}
}

// A cancelled scheduled task must not be re-submitted by the next tick
// either (same LastRunAt rule, cancel path). The scheduled task is queued
// behind a long manual task so it stays queued long enough to cancel: the
// tick itself ensures the worker is running, so a lone scheduled task is
// claimed almost immediately and cannot be cancelled.
func TestCheckSchedulerCancelledTaskNotResubmitted(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 2*time.Second)
	testCheckLinks(t, a, 6)

	manual, err := a.submitCheckTask("all", "server", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	startTestCheckWorker(t, a)
	deadline := time.Now().Add(10 * time.Second)
	for {
		task, _ := a.loadCheckTask(manual.ID)
		if task.Status == checkTaskRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("手动任务未进入运行态：%+v", task)
		}
		time.Sleep(20 * time.Millisecond)
	}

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
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "CheckTasks" WHERE "Origin" = 'scheduled'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("定时 tick 后定时任务数 = %d (err %v), want 1", n, err)
	}
	var schedID int
	var schedStatus string
	if err := a.db.sql.QueryRow(`SELECT "Id", "Status" FROM "CheckTasks" WHERE "Origin" = 'scheduled'`).Scan(&schedID, &schedStatus); err != nil {
		t.Fatal(err)
	}
	if schedStatus != checkTaskQueued {
		t.Fatalf("定时任务状态 = %s, want queued（应排在手动任务后面）", schedStatus)
	}
	if _, err := a.cancelCheckTask(schedID); err != nil {
		t.Fatal(err)
	}
	a.checkScheduleTick()
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "CheckTasks" WHERE "Origin" = 'scheduled'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("取消定时任务后 tick 定时任务数 = %d, want 仍为 1（取消后一分钟内不应重提交）", n)
	}
}

// pause→resume while the worker still holds the task: the row must go back
// to running (not queued), cancel must refuse, and the run completes with
// every link probed exactly once. The probe transport blocks until
// released, so the worker is provably still holding the task at resume.
func TestCheckTaskPauseResumeWhileWorkerHolds(t *testing.T) {
	a := newTestApp(t)
	entered := make(chan struct{}, 64)
	release := make(chan struct{})
	var mu sync.Mutex
	counts := map[string]int{}
	old := linkCheckClient
	linkCheckClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		counts[r.URL.Path]++
		mu.Unlock()
		entered <- struct{}{}
		<-release
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok")), Header: http.Header{}, Request: r}, nil
	})}
	t.Cleanup(func() { linkCheckClient = old })
	startTestCheckWorker(t, a)
	testCheckLinks(t, a, 12)
	_, dto := submitCheckRun(t, a, `{"scope":"all"}`)
	<-entered // a probe is in flight: the worker holds the task
	if _, err := a.pauseCheckTask(dto.ID); err != nil {
		t.Fatal(err)
	}
	resumed, err := a.resumeCheckTask(dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Status != checkTaskRunning {
		t.Fatalf("worker 持有时继续后 status=%q, want running（不能回 queued 被取消）", resumed.Status)
	}
	if _, err := a.cancelCheckTask(dto.ID); err == nil {
		t.Fatal("worker 持有时取消应被拒绝")
	}
	close(release)
	done := waitCheckTaskDone(t, a, dto.ID, 15*time.Second)
	if done.Status != checkTaskDone || done.Done != 12 {
		t.Fatalf("任务 = %+v, want done=12", done)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(counts) != 12 {
		t.Fatalf("探了 %d 条不同链接, want 12", len(counts))
	}
	for path, n := range counts {
		if n != 1 {
			t.Errorf("链接 %s 被探 %d 次, want 1", path, n)
		}
	}
}

// Cancel of a queued row a worker still holds invalidates its generation,
// and recording a result for a terminal task is refused without moving
// counters.
func TestCheckTaskCancelInvalidatesWorker(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 2)
	// Browser source: submit lazily starts the real server worker, which
	// would claim a server task out from under the cancel below (the flake
	// this guards). A browser task stays queued until a page claims it, so
	// the queued+held state under test is deterministic.
	_, dto := submitCheckRun(t, a, `{"scope":"selected","source":"browser","ids":[`+itoa(ids[0])+`,`+itoa(ids[1])+`]}`)
	defer a.stopCheckQueueWorker()
	ctl := &checkTaskCtl{}
	gen := ctl.generation()
	a.checkQueueCtl.Store(dto.ID, ctl)
	defer a.checkQueueCtl.Delete(dto.ID)
	if _, err := a.cancelCheckTask(dto.ID); err != nil {
		t.Fatal(err)
	}
	if ctl.valid(gen) || !ctl.stopped() {
		t.Fatal("取消未使已派发 worker 失效")
	}
	task, _ := a.loadCheckTask(dto.ID)
	r := &checkTaskRun{a: a, task: task, ctl: ctl}
	if err := r.recordResult(ids[0], checkResult{Status: checkOK}); err != errCheckTaskTerminal {
		t.Fatalf("终态任务 recordResult err=%v, want errCheckTaskTerminal", err)
	}
	task, _ = a.loadCheckTask(dto.ID)
	if task.Done != 0 || task.Ok != 0 {
		t.Fatalf("终态任务计数被移动：%+v", task)
	}
}

// finish() landing on a queued row (resume raced the landing) must
// terminalise it and drop the snapshot, not leave it queued for a
// duplicate claim/run.
func TestCheckTaskFinishQueuedRowTerminalises(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 1)
	// Browser source keeps the row queued deterministically (see
	// TestCheckTaskCancelInvalidatesWorker): the lazily started server
	// worker must not claim it before finish() lands.
	_, dto := submitCheckRun(t, a, `{"scope":"selected","source":"browser","ids":[`+itoa(ids[0])+`]}`)
	defer a.stopCheckQueueWorker()
	task, _ := a.loadCheckTask(dto.ID)
	if task.Status != checkTaskQueued {
		t.Fatalf("status=%q, want queued", task.Status)
	}
	r := &checkTaskRun{a: a, task: task, ctl: &checkTaskCtl{}, done: 1, ok: 1}
	r.finish(checkTaskDone, "检测完成")
	after, _ := a.loadCheckTask(dto.ID)
	if after.Status != checkTaskDone {
		t.Fatalf("finish 后 status=%q, want done（不能滞留 queued）", after.Status)
	}
	if n, err := a.checkTaskTargetCount(dto.ID); err != nil || n != 0 {
		t.Fatalf("快照残留 %d 行 err=%v, want 0", n, err)
	}
	if got, err := a.claimNextCheckTask(); err != nil || got != nil {
		t.Fatalf("已完成任务被重复领取：%+v err=%v", got, err)
	}
}
