package main

import (
	"testing"
	"time"
)

// Regression tests for the overlapping check-task bug (2026-12-14): clicking
// 检测 again while a run was in progress stopped/parked the first task, the
// second task probed everything, and when the first resumed its Done stayed
// frozen below Total and it finished without writing any statuses — the
// multi-round candidate query treated "checked after my StartedAt" (by ANY
// task) as "already probed by me".

// A paused all-scope task must still probe its full target set itself after
// another task checked every link in the meantime: Done reaches Total and
// every link is probed once by the resumed task.
func TestCheckTaskPausedNotStarvedByParallelTask(t *testing.T) {
	a := newTestApp(t)
	counts, mu := mockCheckClient200(t, 0)
	ids := testCheckLinks(t, a, 6)

	old, err := a.submitCheckTask("all", "server", "manual", nil, false)
	if err != nil {
		t.Fatalf("提交旧任务失败：%v", err)
	}
	// Simulate: old task started, then paused before probing anything.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = 'paused', "StartedAt" = ? WHERE "Id" = ?`),
		isoTime(time.Now().Add(-time.Minute)), old.ID); err != nil {
		t.Fatal(err)
	}
	// A second task (different scope, so not a duplicate submit) probes all.
	other, err := a.submitCheckTask("selected", "server", "manual", ids, false)
	if err != nil {
		t.Fatalf("提交并行任务失败：%v", err)
	}
	startTestCheckWorker(t, a)
	if done := waitCheckTaskDone(t, a, other.ID, 15*time.Second); done.Done != done.Total {
		t.Fatalf("并行任务 Done=%d Total=%d", done.Done, done.Total)
	}
	// Resume the old task: it must probe all 6 itself, not finish at 0/6.
	if _, err := a.resumeCheckTask(old.ID); err != nil {
		t.Fatalf("继续旧任务失败：%v", err)
	}
	fin := waitCheckTaskDone(t, a, old.ID, 15*time.Second)
	if fin.Status != checkTaskDone || fin.Done != fin.Total || fin.Total != 6 {
		t.Fatalf("旧任务 = status=%q Done=%d Total=%d, want done 6/6", fin.Status, fin.Done, fin.Total)
	}
	mu.Lock()
	defer mu.Unlock()
	for path, n := range counts {
		if n != 2 {
			t.Errorf("%s 被检测 %d 次, want 2（两个任务各一次）", path, n)
		}
	}
	if len(counts) != 6 {
		t.Errorf("被检测链接 %d 条, want 6", len(counts))
	}
}

// Re-clicking 检测 with the same scope+source while a task is active must
// return the existing task instead of creating an overlapping second one.
// A scheduled submit is unaffected.
func TestCheckTaskDuplicateSubmitReturnsExisting(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	testCheckLinks(t, a, 4)

	first, err := a.submitCheckTask("all", "server", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.submitCheckTask("all", "server", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID {
		t.Fatalf("重复提交建了新任务 #%d, want 返回既有 #%d", second.ID, first.ID)
	}
	// Paused still counts as active.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = 'paused' WHERE "Id" = ?`), first.ID); err != nil {
		t.Fatal(err)
	}
	third, err := a.submitCheckTask("all", "server", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if third.ID != first.ID {
		t.Fatalf("暂停期间重复提交建了新任务 #%d, want #%d", third.ID, first.ID)
	}
	// Different source is a different task; scheduled origin is unaffected.
	browser, err := a.submitCheckTask("all", "browser", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if browser.ID == first.ID {
		t.Fatalf("browser 源不应与 server 源去重")
	}
	sched, err := a.submitCheckTask("all", "server", "scheduled", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if sched.ID == first.ID {
		t.Fatalf("定时任务不应被手动任务去重挡下")
	}
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "CheckTasks"`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("CheckTasks 行数 = %d, want 3", n)
	}
}

// Server and browser tasks over the same scope may run in parallel: each
// owns its snapshot, so both finish Done == Total and neither steals the
// other's remaining targets.
func TestCheckTaskServerBrowserParallelBothComplete(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	testCheckLinks(t, a, 5)

	browser, err := a.submitCheckTask("all", "browser", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	claim := mustBrowserClaim(t, a, browser.ID, "tab-1")
	if len(claim.Targets) != 5 {
		t.Fatalf("浏览器认领 %d 条, want 5", len(claim.Targets))
	}
	// Server task runs to completion while the browser batch is in flight.
	server, err := a.submitCheckTask("all", "server", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	startTestCheckWorker(t, a)
	if done := waitCheckTaskDone(t, a, server.ID, 15*time.Second); done.Done != 5 || done.Total != 5 {
		t.Fatalf("服务器任务 Done=%d Total=%d, want 5/5", done.Done, done.Total)
	}
	// Browser reports its batch afterwards: still counts its own 5.
	ids := make([]int, 0, len(claim.Targets))
	for _, tg := range claim.Targets {
		ids = append(ids, tg.ID)
	}
	rep := reportBrowserIDs(t, a, browser.ID, "tab-1", ids)
	if !rep.Done || rep.Task.Done != 5 || rep.Task.Total != 5 {
		t.Fatalf("浏览器任务 done=%v Done=%d Total=%d, want true 5/5", rep.Done, rep.Task.Done, rep.Task.Total)
	}
}

// A target deleted after submit settles as done (counted in Done, in no
// ok/failed bucket) so the task still reaches Done == Total.
func TestCheckTaskDeletedTargetSettlesAsDone(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	ids := testCheckLinks(t, a, 4)
	task, err := a.submitCheckTask("all", "server", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = `+a.db.True()+` WHERE "Id" = ?`), ids[1]); err != nil {
		t.Fatal(err)
	}
	startTestCheckWorker(t, a)
	done := waitCheckTaskDone(t, a, task.ID, 15*time.Second)
	if done.Done != 4 || done.Total != 4 || done.Ok != 3 || done.Failed != 0 {
		t.Fatalf("任务 Done=%d Total=%d Ok=%d Failed=%d, want 4/4/3/0", done.Done, done.Total, done.Ok, done.Failed)
	}
	// Terminal tasks leave no snapshot rows behind.
	if n, err := a.checkTaskTargetCount(task.ID); err != nil || n != 0 {
		t.Fatalf("终态后目标快照残留 %d 行 err=%v", n, err)
	}
}

// A legacy task (created before CheckTaskTargets existed, no snapshot rows)
// materialises its remaining set on first run and completes Done == Total.
func TestCheckTaskLegacyTaskMaterialisesTargets(t *testing.T) {
	a := newTestApp(t)
	counts, mu := mockCheckClient200(t, 0)
	testCheckLinks(t, a, 3)
	now := isoTime(time.Now())
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "CheckTasks"
		("Scope","Source","Origin","SingleRound","Status","TargetIds","PendingIds","ExcludedLibraryIds",
		 "Total","Done","Ok","Failed","Unsupported","Message","CreatedAt","UpdatedAt")
		VALUES ('all','server','manual',`+a.db.False()+`,'queued','','','',3,0,0,0,0,'排队中…',?,?)`), now, now)
	if err != nil {
		t.Fatal(err)
	}
	id64, _ := res.LastInsertId()
	startTestCheckWorker(t, a)
	done := waitCheckTaskDone(t, a, int(id64), 15*time.Second)
	if done.Done != 3 || done.Total != 3 {
		t.Fatalf("legacy 任务 Done=%d Total=%d, want 3/3", done.Done, done.Total)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(counts) != 3 {
		t.Fatalf("legacy 任务检测了 %d 条, want 3", len(counts))
	}
}

// Selected dedup only matches the identical target set.
func TestCheckTaskSelectedDedupSameSetOnly(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	ids := testCheckLinks(t, a, 3)
	first, err := a.submitCheckTask("selected", "server", "manual", ids[:2], false)
	if err != nil {
		t.Fatal(err)
	}
	again, err := a.submitCheckTask("selected", "server", "manual", []int{ids[1], ids[0]}, false)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != first.ID || !again.Deduplicated {
		t.Fatalf("相同选中集重复提交 = #%d dedup=%v, want #%d true", again.ID, again.Deduplicated, first.ID)
	}
	other, err := a.submitCheckTask("selected", "server", "manual", ids[1:], false)
	if err != nil {
		t.Fatal(err)
	}
	if other.ID == first.ID {
		t.Fatalf("不同选中集不应去重")
	}
}
