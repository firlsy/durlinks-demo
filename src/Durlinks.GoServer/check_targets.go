package main

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Per-task target snapshot (CheckTaskTargets).
//
// A check task's target set is frozen at submit time: one row per link it
// must probe, Done=false until THIS task records a result for it. Rounds
// fetch undone rows; recording a result flips the row and increments the
// task counters in the same transaction. Progress therefore depends only on
// the task's own probes — another task (server or browser, parallel or
// interleaved via pause/resume) moving a link's CheckedAt can no longer
// make this task skip targets, freeze Done below Total, or finish without
// writing statuses (the 2026-12-14 overlap bug, where the candidate query
// excluded everything checked after the task's StartedAt by anyone).
//
// Crash semantics: probe -> write link row -> tx{mark target done, bump
// counters}. A kill before the tx leaves the target undone, so it is simply
// re-probed on resume (idempotent) and counted once; a kill after the tx
// leaves it done and counted. No window double-counts or drops a target,
// and no per-item PendingIds rewrite of the whole set is needed — PendingIds
// only ever holds the current round/batch remainder (<=500 / <=100 ids).
//
// Storage: an all-scope task over 70k links inserts 70k small rows in
// chunked multi-value INSERTs inside the submit transaction. Rows are
// deleted when the task reaches a terminal state, so the table only holds
// active tasks' targets.

// insertCheckTaskTargetsTx writes the snapshot rows for a task inside tx.
// ON CONFLICT DO NOTHING makes the legacy materialisation idempotent when
// two claimants race to build it.
func (a *App) insertCheckTaskTargetsTx(tx *sql.Tx, taskID int, ids []int, doneIDs map[int]bool) error {
	const chunk = 400
	for start := 0; start < len(ids); start += chunk {
		end := start + chunk
		if end > len(ids) {
			end = len(ids)
		}
		var sb strings.Builder
		sb.WriteString(`INSERT INTO "CheckTaskTargets" ("TaskId","LinkId","Seq","Done") VALUES `)
		args := make([]any, 0, (end-start)*4)
		for i := start; i < end; i++ {
			if i > start {
				sb.WriteString(",")
			}
			sb.WriteString("(?,?,?,?)")
			args = append(args, taskID, ids[i], i, a.db.BoolValue(doneIDs[ids[i]]))
		}
		sb.WriteString(` ON CONFLICT ("TaskId","LinkId") DO NOTHING`)
		if _, err := tx.Exec(a.db.Rebind(sb.String()), args...); err != nil {
			return err
		}
	}
	return nil
}

// flipCheckTargetsTx marks snapshot rows done inside tx and returns how
// many actually flipped. Shared by the server record path, the vanished
// settler and the browser report so the flip predicate cannot drift.
func (a *App) flipCheckTargetsTx(tx *sql.Tx, taskID int, ids []int) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	args := make([]any, 0, len(ids)+1)
	args = append(args, taskID)
	for _, id := range ids {
		args = append(args, id)
	}
	res, err := tx.Exec(a.db.Rebind(`UPDATE "CheckTaskTargets" SET "Done" = `+a.db.True()+
		` WHERE "TaskId" = ? AND "Done" = `+a.db.False()+` AND "LinkId" IN (`+placeholders(len(ids))+`)`), args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// lockCheckTaskRowTx locks the task row inside tx (PG: FOR UPDATE; SQLite
// serialises on its single connection). Every tx that touches both
// CheckTasks and CheckTaskTargets takes the task row first, so concurrent
// settlers / reporters / materialisers cannot deadlock on PG.
func (a *App) lockCheckTaskRowTx(tx *sql.Tx, taskID int) error {
	q := `SELECT "Id" FROM "CheckTasks" WHERE "Id" = ?`
	if a.db.pg {
		q += ` FOR UPDATE`
	}
	var id int
	err := tx.QueryRow(a.db.Rebind(q), taskID).Scan(&id)
	if err == sql.ErrNoRows {
		return errCheckTaskNotFound
	}
	return err
}

func (a *App) checkTaskUndoneCount(taskID int) (int, error) {
	var n int
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "CheckTaskTargets" WHERE "TaskId" = ? AND "Done" = `+a.db.False()), taskID).Scan(&n)
	return n, err
}

// snapshotFailedCheckTargetIDs returns this task's own probed targets whose
// link row currently carries a failure status, in snapshot order. The
// completion tail uses it instead of a CheckedAt window, so a parallel
// task's failures never leak into this task's notification / AI pass.
// Must be called before the snapshot rows are deleted.
func (a *App) snapshotFailedCheckTargetIDs(taskID int) ([]int, error) {
	rows, err := a.db.sql.Query(a.db.Rebind(fmt.Sprintf(`SELECT t."LinkId" FROM "CheckTaskTargets" t
		JOIN "Links" l ON l."Id" = t."LinkId"
		WHERE t."TaskId" = ? AND t."Done" = %s AND %s AND l."ManualOkAt" IS NULL
		ORDER BY t."Seq" ASC LIMIT %d`, a.db.True(), checkFailedSQL(`l."CheckStatus"`), checkMaxPerRun)), taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (a *App) checkTaskTargetCount(taskID int) (int, error) {
	var n int
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "CheckTaskTargets" WHERE "TaskId" = ?`), taskID).Scan(&n)
	return n, err
}

// undoneCheckTargetIDs returns up to limit not-yet-probed target ids in
// snapshot order.
func (a *App) undoneCheckTargetIDs(taskID, limit int) ([]int, error) {
	rows, err := a.db.sql.Query(a.db.Rebind(fmt.Sprintf(`SELECT "LinkId" FROM "CheckTaskTargets"
		WHERE "TaskId" = ? AND "Done" = %s ORDER BY "Seq" LIMIT %d`, a.db.False(), limit)), taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// nextSnapshotTargets fetches the next batch of live targets for a task,
// settling vanished ones (link deleted after submit) as done along the way:
// they count toward Done — the task's Total was frozen at submit, and a
// deleted link can never be probed — but toward no ok/failed bucket. The
// returned count is how many vanished targets were settled, so callers with
// in-memory counters can mirror it. Loops until a live batch or no undone
// rows remain, so a batch of pure deletions cannot stall the task.
func (a *App) nextSnapshotTargets(taskID, limit int) ([]checkTarget, int, error) {
	settled := 0
	prevBatch := ""
	for {
		ids, err := a.undoneCheckTargetIDs(taskID, limit)
		if err != nil {
			return nil, settled, err
		}
		if len(ids) == 0 {
			return nil, settled, nil
		}
		live, err := a.loadCheckTargetsByIDs(ids)
		if err != nil {
			return nil, settled, err
		}
		if len(live) == len(ids) {
			return live, settled, nil
		}
		liveSet := make(map[int]bool, len(live))
		for _, t := range live {
			liveSet[t.ID] = true
		}
		var vanished []int
		for _, id := range ids {
			if !liveSet[id] {
				vanished = append(vanished, id)
			}
		}
		n, err := a.settleVanishedCheckTargets(taskID, vanished)
		if err != nil {
			return nil, settled, err
		}
		settled += n
		// No-progress guard: if the exact same undone batch comes back
		// after a settle attempt (flip matched nothing and the rows are
		// still undone), looping would spin forever — surface it as an
		// error so the task fails honestly instead.
		batchKey := fmt.Sprint(ids)
		if n == 0 && batchKey == prevBatch {
			return nil, settled, fmt.Errorf("检测任务 #%d 目标快照结算无进展", taskID)
		}
		prevBatch = batchKey
		if len(live) > 0 {
			return live, settled, nil
		}
		// Whole batch vanished: fetch the next one.
	}
}

// settleVanishedCheckTargets marks vanished targets done and counts them in
// Done, atomically. Returns how many rows actually flipped (a concurrent
// settler may have beaten us to some). Lock order is task row first, then
// target rows — the same order as the browser report and recordResult.
func (a *App) settleVanishedCheckTargets(taskID int, ids []int) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	cur, err := a.loadCheckTaskQ(tx, taskID, true)
	if err != nil {
		return 0, err
	}
	switch cur.Status {
	case checkTaskQueued, checkTaskRunning, checkTaskPaused:
	default:
		return 0, nil // terminal: never settle/count under a finished task
	}
	n, err := a.flipCheckTargetsTx(tx, taskID, ids)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		if _, err := tx.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Done" = "Done" + ?, "UpdatedAt" = ? WHERE "Id" = ?`),
			n, isoTime(time.Now()), taskID); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(n), nil
}

// deleteCheckTaskTargets drops a terminal task's snapshot rows. Best-effort:
// a failure only leaves orphan rows for a task that will never run again.
func (a *App) deleteCheckTaskTargets(taskID int) {
	if _, err := a.db.sql.Exec(a.db.Rebind(`DELETE FROM "CheckTaskTargets" WHERE "TaskId" = ?`), taskID); err != nil {
		a.logf("清理检测任务 #%d 目标快照失败：%v", taskID, err)
	}
}

// ensureCheckTaskTargets materialises the snapshot for a legacy task created
// before CheckTaskTargets existed (still queued/paused at upgrade). The
// remaining set is reconstructed with the old candidate semantics
// (CheckedAt <= StartedAt) once, then the task runs on its snapshot like
// any other. Total is rebased to Done + remaining: targets another task
// already stole under the old semantics cannot be reconstructed, and an
// honest Total the task can actually reach beats a frozen Done < Total.
//
// Materialisation rules:
//   - links created after the task's CreatedAt are never pulled in;
//   - libraries site-hidden NOW are merged into the exclusion set (the
//     task predates the submit-time snapshot, so current hiding wins);
//   - a single-round task's remaining set (query + PendingIds remainder)
//     stays within the 500 cap;
//   - the insert runs in a tx that first locks the task row and re-checks
//     status + existing rows: a concurrent materialiser's rows win, and a
//     task that reached a terminal state in the meantime is never
//     materialised (no orphan snapshot rows).
func (a *App) ensureCheckTaskTargets(t *CheckTask) error {
	n, err := a.checkTaskTargetCount(t.ID)
	if err != nil || n > 0 {
		return err
	}
	// Merge the currently-hidden libraries into the task's exclusion set.
	excluded := append([]int(nil), t.ExcludedLibraryIDs...)
	if current, err := a.db.siteHiddenLibraryIDs(); err != nil {
		return err
	} else {
		seen := make(map[int]bool, len(excluded))
		for _, id := range excluded {
			seen[id] = true
		}
		for _, id := range current {
			if !seen[id] {
				excluded = append(excluded, id)
			}
		}
	}
	var ids []int
	doneIDs := map[int]bool{}
	if t.Scope == "selected" {
		// Keep only targets still eligible under the merged exclusion
		// set (live, non-pending, not in a now-hidden library, created
		// no later than the task).
		if len(t.TargetIDs) > 0 {
			args := make([]any, 0, len(t.TargetIDs)+1)
			for _, id := range t.TargetIDs {
				args = append(args, id)
			}
			cond := a.checkBaseCond(excluded) + ` AND l."Id" IN (` + placeholders(len(t.TargetIDs)) + `)`
			if !t.CreatedAt.IsZero() {
				cond += ` AND l."CreatedAt" <= ?`
				args = append(args, isoTime(t.CreatedAt))
			}
			rows, err := a.db.sql.Query(a.db.Rebind(`SELECT l."Id" FROM "Links" l WHERE `+cond), args...)
			if err != nil {
				return err
			}
			eligible := map[int]bool{}
			for rows.Next() {
				var id int
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				eligible[id] = true
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
			for _, id := range t.TargetIDs {
				if eligible[id] {
					ids = append(ids, id)
				}
			}
		}
		// Old selected semantics: reported == CheckedAt >= StartedAt.
		if !t.StartedAt.IsZero() && len(ids) > 0 {
			args := make([]any, 0, len(ids)+1)
			for _, id := range ids {
				args = append(args, id)
			}
			args = append(args, isoTime(t.StartedAt))
			rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "Id" IN (`+
				placeholders(len(ids))+`) AND "CheckedAt" >= ?`), args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id int
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				doneIDs[id] = true
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}
	} else {
		limit := 0
		if t.SingleRound {
			limit = checkMaxPerRun - t.Done
			if limit < 0 {
				limit = 0
			}
		}
		checkedSince := t.StartedAt
		if checkedSince.IsZero() {
			checkedSince = t.CreatedAt
		}
		condition, args, order := a.checkScopeWhereBounds(t.Scope, checkedSince, t.CreatedAt, excluded)
		q := `SELECT l."Id" FROM "Links" l WHERE ` + condition + order
		if t.SingleRound {
			q += fmt.Sprintf(` LIMIT %d`, limit)
		}
		rows, err := a.db.sql.Query(a.db.Rebind(q), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		// The interrupted round's remainder is part of the remaining set
		// even if a parallel task has since probed those rows — but a
		// single-round task's total remaining stays within the cap.
		seen := make(map[int]bool, len(ids))
		for _, id := range ids {
			seen[id] = true
		}
		for _, id := range t.PendingIDs {
			if seen[id] {
				continue
			}
			if t.SingleRound && len(ids) >= limit {
				break
			}
			ids = append(ids, id)
			seen[id] = true
		}
	}
	remaining := 0
	for _, id := range ids {
		if !doneIDs[id] {
			remaining++
		}
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock the task row first (task -> targets lock order), then re-check
	// under the lock: another claimant may have materialised already, or
	// the task may have been stopped/cancelled while we reconstructed.
	lockQ := `SELECT "Status","Total","Done" FROM "CheckTasks" WHERE "Id" = ?`
	if a.db.pg {
		lockQ += ` FOR UPDATE`
	}
	var status string
	var curTotal, curDone int
	if err := tx.QueryRow(a.db.Rebind(lockQ), t.ID).Scan(&status, &curTotal, &curDone); err != nil {
		if err == sql.ErrNoRows {
			return errCheckTaskNotFound
		}
		return err
	}
	switch status {
	case checkTaskQueued, checkTaskRunning, checkTaskPaused:
	default:
		// Terminal: never materialise, leave no orphan rows.
		return nil
	}
	var existing int
	if err := tx.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "CheckTaskTargets" WHERE "TaskId" = ?`), t.ID).Scan(&existing); err != nil {
		return err
	}
	if existing > 0 {
		return nil // a concurrent materialiser won
	}
	if err := a.insertCheckTaskTargetsTx(tx, t.ID, ids, doneIDs); err != nil {
		return err
	}
	newTotal := curDone + remaining
	if newTotal != curTotal {
		res, err := tx.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Total" = ?, "UpdatedAt" = ?
			WHERE "Id" = ? AND "Status" IN ('queued','running','paused')`),
			newTotal, isoTime(time.Now()), t.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil // terminalised under us; rollback drops the rows
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	t.Total = newTotal
	t.Done = curDone
	return nil
}
