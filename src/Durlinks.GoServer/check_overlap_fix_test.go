package main

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// Regression tests for the review fixes on the check-overlap round:
// dedup-before-snapshot, recordResult failure handling, browser lease
// guard, queue starvation, snapshot chunking, streak atomicity, legacy
// materialisation caps and orphan snapshot cleanup.

func TestCheckSubmitConcurrentDuplicateSingleTask(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	testCheckLinks(t, a, 4)

	const n = 8
	ids := make([]int, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			task, err := a.submitCheckTask("all", "server", "manual", nil, false)
			if err == nil {
				ids[i] = task.ID
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("并发提交 %d 失败：%v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("并发重复提交建了多个任务：%v", ids)
		}
	}
	var rows int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "CheckTasks"`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("CheckTasks 行数 = %d, want 1", rows)
	}
}

// A selected re-click after its targets were deleted returns the existing
// task (dedup on raw ids), not "没有需要检测的链接".
func TestCheckSelectedDedupAfterTargetsDeleted(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	ids := testCheckLinks(t, a, 3)
	first, err := a.submitCheckTask("selected", "server", "manual", ids, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(`UPDATE "Links" SET "IsDeleted" = ` + a.db.True()); err != nil {
		t.Fatal(err)
	}
	again, err := a.submitCheckTask("selected", "server", "manual", ids, false)
	if err != nil {
		t.Fatalf("目标已删后重复提交报错：%v, want 返回既有任务", err)
	}
	if again.ID != first.ID || !again.Deduplicated {
		t.Fatalf("重复提交 = #%d dedup=%v, want #%d true", again.ID, again.Deduplicated, first.ID)
	}
}

// Snapshot insert chunking (>400 rows) and a full multi-round run.
func TestCheckTaskSnapshotChunkBoundary(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	testCheckLinks(t, a, 850)
	task, err := a.submitCheckTask("all", "server", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if task.Total != 850 {
		t.Fatalf("Total = %d, want 850", task.Total)
	}
	if n, err := a.checkTaskTargetCount(task.ID); err != nil || n != 850 {
		t.Fatalf("快照行数 = %d err=%v, want 850", n, err)
	}
	startTestCheckWorker(t, a)
	done := waitCheckTaskDone(t, a, task.ID, 30*time.Second)
	if done.Status != checkTaskDone || done.Done != 850 || done.Ok != 850 {
		t.Fatalf("任务 = %q Done=%d Ok=%d, want done 850/850", done.Status, done.Done, done.Ok)
	}
}

// A recordResult tx failure leaves memory untouched and the task not
// complete, so the round fails it instead of misjudging done.
func TestRecordResultFailureNotComplete(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	ids := testCheckLinks(t, a, 2)
	task, err := a.submitCheckTask("all", "server", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	r := &checkTaskRun{a: a, task: task, ctl: &checkTaskCtl{}}
	r.setPending([]checkTarget{{ID: ids[0]}, {ID: ids[1]}})
	// Break the flip: rename the snapshot table away.
	if _, err := a.db.sql.Exec(`ALTER TABLE "CheckTaskTargets" RENAME TO "CheckTaskTargetsGone"`); err != nil {
		t.Fatal(err)
	}
	if err := r.recordResult(ids[0], checkResult{Status: checkBroken}); err == nil {
		t.Fatal("recordResult 在快照表缺失时应返回 error")
	}
	if c := r.counters(); c.done != 0 || c.failed != 0 {
		t.Fatalf("失败后内存计数 = %+v, want 全 0", c)
	}
	if len(r.failedIDs) != 0 || len(r.pendingDone) != 0 {
		t.Fatalf("失败后内存变更残留：failedIDs=%v pendingDone=%v", r.failedIDs, r.pendingDone)
	}
	if r.snapshotComplete() {
		t.Fatal("记录失败后 snapshotComplete 不应为 true")
	}
}

// Lease sweep: a live lease is never auto-paused, an expired one is.
func TestBrowserLeaseSweepGuard(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	testCheckLinks(t, a, 2)
	task, err := a.submitCheckTask("all", "browser", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = 'running', "ClaimedBy" = 'tab-1', "LeaseUntil" = ? WHERE "Id" = ?`),
		isoTime(now.Add(time.Minute)), task.ID); err != nil {
		t.Fatal(err)
	}
	a.sweepExpiredBrowserClaims(now)
	if got, _ := a.loadCheckTask(task.ID); got.Status != checkTaskRunning {
		t.Fatalf("租约未过期被暂停：%q", got.Status)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "LeaseUntil" = ? WHERE "Id" = ?`),
		isoTime(now.Add(-time.Minute)), task.ID); err != nil {
		t.Fatal(err)
	}
	a.sweepExpiredBrowserClaims(now)
	got, _ := a.loadCheckTask(task.ID)
	if got.Status != checkTaskPaused || got.ClaimedBy != "" {
		t.Fatalf("租约过期未自动暂停：status=%q claimedBy=%q", got.Status, got.ClaimedBy)
	}
}

// 50+ queued browser tasks must not starve a server task behind them.
func TestClaimNextServerNotStarvedByBrowserQueue(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	testCheckLinks(t, a, 2)
	now := isoTime(time.Now())
	for i := 0; i < 55; i++ {
		if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "CheckTasks"
			("Scope","Source","Origin","Status","Total","CreatedAt","UpdatedAt")
			VALUES ('all','browser','manual','queued',2,?,?)`), now, now); err != nil {
			t.Fatal(err)
		}
	}
	server, err := a.submitCheckTask("all", "server", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := a.claimNextCheckTask()
	if err != nil {
		t.Fatal(err)
	}
	if claimed == nil || claimed.ID != server.ID {
		t.Fatalf("claimNext = %+v, want 服务器任务 #%d", claimed, server.ID)
	}
}

// Browser verdict never overwrites a server verdict; parallel failed
// probes each count toward the streak exactly once.
func TestStoreCheckResultBrowserGuardAndStreakAtomic(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "x", "https://example.com/x", "", nil)
	a.storeCheckResult(id, checkResult{Status: checkBroken, HTTP: 404})
	a.storeCheckResultSource(id, checkResult{Status: checkOK}, checkTaskSourceBrowser)
	var status, source string
	var streak int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckStatus","CheckSource","CheckFailStreak" FROM "Links" WHERE "Id" = ?`), id).
		Scan(&status, &source, &streak); err != nil {
		t.Fatal(err)
	}
	if status != checkBroken || source != "server" || streak != 1 {
		t.Fatalf("浏览器结论覆盖了服务端：status=%q source=%q streak=%d", status, source, streak)
	}
	const n = 10
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.storeCheckResult(id, checkResult{Status: checkBroken, HTTP: 404})
		}()
	}
	wg.Wait()
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckFailStreak" FROM "Links" WHERE "Id" = ?`), id).Scan(&streak); err != nil {
		t.Fatal(err)
	}
	if streak != 1+n {
		t.Fatalf("并发失败 streak = %d, want %d（不丢计数）", streak, 1+n)
	}
}

// Legacy materialisation: single-round remaining stays within the 500 cap
// (PendingIds append included); a terminal legacy task gets no rows.
func TestLegacyMaterialiseCapAndTerminal(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	ids := testCheckLinks(t, a, 10)
	now := isoTime(time.Now().Add(-time.Hour))
	insert := func(status string, done int, pending []int) int {
		res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "CheckTasks"
			("Scope","Source","Origin","SingleRound","Status","PendingIds","Total","Done","CreatedAt","UpdatedAt")
			VALUES ('all','server','scheduled',`+a.db.True()+`,?,?,999,?,?,?)`),
			status, encodeCheckTaskIDs(pending), done, now, now)
		if err != nil {
			t.Fatal(err)
		}
		id64, _ := res.LastInsertId()
		return int(id64)
	}
	// Done=498 of a 500 single round: only 2 remaining may materialise,
	// even though PendingIds carries 10.
	cappedID := insert("queued", 498, ids)
	capped, err := a.loadCheckTask(cappedID)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ensureCheckTaskTargets(capped); err != nil {
		t.Fatal(err)
	}
	if n, _ := a.checkTaskTargetCount(cappedID); n > 2 {
		t.Fatalf("singleRound 物化 %d 行, want <=2", n)
	}
	if capped.Total > 500 {
		t.Fatalf("singleRound Total = %d, want <=500", capped.Total)
	}
	// Terminal legacy task: no materialisation, no orphan rows.
	termID := insert("done", 0, ids)
	term, err := a.loadCheckTask(termID)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ensureCheckTaskTargets(term); err != nil {
		t.Fatal(err)
	}
	if n, _ := a.checkTaskTargetCount(termID); n != 0 {
		t.Fatalf("终态 legacy 任务物化了 %d 行, want 0", n)
	}
	// Idempotent: a second ensure on the capped task changes nothing.
	before, _ := a.checkTaskTargetCount(cappedID)
	if err := a.ensureCheckTaskTargets(capped); err != nil {
		t.Fatal(err)
	}
	if after, _ := a.checkTaskTargetCount(cappedID); after != before {
		t.Fatalf("重复物化行数 %d -> %d", before, after)
	}
}

// migrate() cleans snapshot rows of terminal/missing tasks, keeps active.
func TestMigrateCleansOrphanCheckTargets(t *testing.T) {
	a := newTestApp(t)
	mockCheckClient200(t, 0)
	ids := testCheckLinks(t, a, 2)
	active, err := a.submitCheckTask("all", "server", "manual", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	now := isoTime(time.Now())
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "CheckTasks"
		("Scope","Source","Origin","Status","Total","CreatedAt","UpdatedAt")
		VALUES ('all','server','manual','done',1,?,?)`), now, now)
	if err != nil {
		t.Fatal(err)
	}
	termID64, _ := res.LastInsertId()
	for _, tid := range []int{int(termID64), 999999} {
		if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "CheckTaskTargets" ("TaskId","LinkId","Seq","Done") VALUES (?,?,0,`+a.db.False()+`)`),
			tid, ids[0]); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.db.migrate(); err != nil {
		t.Fatal(err)
	}
	if n, _ := a.checkTaskTargetCount(int(termID64)); n != 0 {
		t.Fatalf("终态任务孤儿快照残留 %d 行", n)
	}
	if n, _ := a.checkTaskTargetCount(999999); n != 0 {
		t.Fatalf("不存在任务孤儿快照残留 %d 行", n)
	}
	if n, _ := a.checkTaskTargetCount(active.ID); n != 2 {
		t.Fatalf("活跃任务快照被误删：%d 行, want 2", n)
	}
}

// Submit validation errors are classified (400) vs internal (500), and the
// empty-library outcome is the errNoCheckTargets sentinel.
func TestCheckSubmitValidationClassification(t *testing.T) {
	a := newTestApp(t)
	if _, err := a.submitCheckTask("all", "server", "manual", nil, false); !errors.Is(err, errNoCheckTargets) {
		t.Fatalf("空库提交 err = %v, want errNoCheckTargets", err)
	}
	if _, err := a.submitCheckTask("bogus", "server", "manual", nil, false); !isCheckSubmitValidationErr(err) {
		t.Fatalf("未知范围 err = %v, want validation", err)
	}
	if isCheckSubmitValidationErr(fmt.Errorf("db down")) {
		t.Fatal("内部错误不应分类为 validation")
	}
}
