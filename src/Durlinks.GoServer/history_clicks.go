package main

// Check history + daily click counts (B round, backend lane 1).
//
// CheckHistory records every probe verdict that actually lands on a link
// row, plus browser verdicts that lost to a stronger server verdict
// (Applied=false — see storeCheckResultTxForURLTask). The insert is
// best-effort inside the caller's transaction (SAVEPOINT-wrapped): a
// history failure must never roll back the verdict itself, nor poison a
// whole browser-report batch transaction.
// ClickDaily is the per-day click ledger behind the weekly hot list
// (?hot=week) and the admin clicks7d column. AuditLog is created by the
// same migration but written by the audit lane; only its retention
// cleanup lives here.
//
// Retention: CheckHistory 90 days, AuditLog 180 days, ClickDaily 400
// days, swept daily (and once at startup) by startRetentionCleanup in
// jobs.go. Links are only ever soft-deleted in this codebase — there is
// no hard-delete path — so a deleted link's history/daily rows simply
// age out through the same retention sweep; if a hard delete is ever
// added it must cascade-delete CheckHistory/ClickDaily for the link.

import (
	"database/sql"
	"log"
	"net/http"
	"time"
)

// CheckHistoryDto is one recorded probe verdict for the admin history
// list. CheckedAt is the isoTime text stored in the table; TaskId is
// nil for probes that did not run inside a check task (the legacy
// in-memory job, or a caller that cannot name its task). Manual
// re-checks go through the task queue, so they carry a task id.
type CheckHistoryDto struct {
	ID        int    `json:"id"`
	CheckedAt string `json:"checkedAt"`
	Status    string `json:"status"`
	Source    string `json:"source"`
	HTTPCode  int    `json:"httpCode"`
	Error     string `json:"error"`
	LatencyMs int    `json:"latencyMs"`
	TaskID    *int   `json:"taskId"`
	// Url is the first URL the probe actually fetched (extractFirstURL of
	// the dispatch-time URL), so a URL edit between probes is visible in
	// the history instead of looking like the same target flipping state.
	// Empty on rows written before this column existed.
	Url string `json:"url"`
	// StreakAfter / HiddenAfter snapshot the link's failure streak and
	// hidden flag right after this verdict was processed (for an
	// unapplied browser verdict: the preserved server-side values).
	// Nil on pre-column rows.
	StreakAfter *int  `json:"streakAfter"`
	HiddenAfter *bool `json:"hiddenAfter"`
	// Applied is false only for a browser verdict that lost to a
	// stronger server verdict already on the row: recorded for
	// visibility, but it never overwrote the server judgement. Nil on
	// pre-column rows (all of which were applied verdicts).
	Applied *bool `json:"applied"`
	// ContentChange is the content-monitoring event this probe
	// raised/updated/cleared ("" on ordinary probes and pre-column
	// rows).
	ContentChange string `json:"contentChange"`
}

// CheckHistoryPagedResult mirrors PagedResult's shape for history rows.
type CheckHistoryPagedResult struct {
	Items      []CheckHistoryDto `json:"items"`
	Total      int               `json:"total"`
	Page       int               `json:"page"`
	PageSize   int               `json:"pageSize"`
	TotalPages int               `json:"totalPages"`
}

// checkHistoryEntry is one history row to append: the probe verdict
// plus the link state right after it was processed.
type checkHistoryEntry struct {
	checkedAt     string
	res           checkResult
	source        string
	taskID        int // <= 0 stores NULL
	url           string
	streakAfter   int
	hiddenAfter   bool
	applied       bool
	contentChange string
}

// appendCheckHistoryBestEffort appends one verdict row inside the
// caller's transaction, best-effort: the verdict UPDATE has already
// landed in tx, and a history failure (table dropped, column missing
// after a botched migration, …) must only lose the history row — never
// roll back the verdict, and never poison the caller's whole batch
// (the browser report lands a batch in one transaction). On
// PostgreSQL any statement error aborts the transaction, so the INSERT
// is wrapped in a SAVEPOINT: on failure ROLLBACK TO SAVEPOINT restores
// a usable transaction and the caller continues. SQLite accepts the
// same syntax. Failures are logged loudly, never returned. The error
// text is truncated to 500 runes: probe errors can carry long
// transport messages, and the history is a trend view, not a log
// archive.
func (a *App) appendCheckHistoryBestEffort(tx *sql.Tx, linkID int, e checkHistoryEntry) {
	const savepoint = "durlinks_check_history"
	if _, err := tx.Exec(`SAVEPOINT ` + savepoint); err != nil {
		// Without a savepoint a failed INSERT could poison tx (PG), so
		// skip the history row entirely rather than risk the verdict.
		a.logf("写入检查历史失败（跳过历史，结论不受影响）#%d：SAVEPOINT 失败：%v", linkID, err)
		return
	}
	var taskArg any
	if e.taskID > 0 {
		taskArg = e.taskID
	}
	_, err := tx.Exec(a.db.Rebind(`INSERT INTO "CheckHistory"
		("LinkId","CheckedAt","Status","Source","HttpCode","Error","LatencyMs","TaskId","Url","StreakAfter","HiddenAfter","Applied","ContentChange")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`),
		linkID, e.checkedAt, e.res.Status, e.source, e.res.HTTP,
		// validUTF8Text again at the write site: callers sanitise,
		// but a NUL/invalid sequence here would still abort the
		// caller's transaction on PostgreSQL before the savepoint
		// rollback could save it.
		truncateRunesPlain(validUTF8Text(e.res.Err), 500), e.res.LatencyMs, taskArg,
		validUTF8Text(e.url), e.streakAfter, a.db.BoolValue(e.hiddenAfter), a.db.BoolValue(e.applied),
		truncateRunesPlain(validUTF8Text(e.contentChange), 500))
	if err != nil {
		a.logf("写入检查历史失败（跳过历史，结论不受影响）#%d：%v", linkID, err)
		if _, rerr := tx.Exec(`ROLLBACK TO SAVEPOINT ` + savepoint); rerr != nil {
			a.logf("检查历史 SAVEPOINT 回滚失败 #%d：%v", linkID, rerr)
			return
		}
	}
	if _, err := tx.Exec(`RELEASE SAVEPOINT ` + savepoint); err != nil {
		// Harmless if it fails: the savepoint dies with the transaction.
		a.logf("检查历史 SAVEPOINT 释放失败 #%d：%v", linkID, err)
	}
}

// verifyBRoundTables checks at startup (after migrate) that the tables
// migrate() creates best-effort (execIgnore logs and continues) actually
// exist and are readable: the three B-round tables plus ApiTokens. A
// failed CREATE would otherwise surface only as silently missing
// history/audit/click data, or API-token endpoints failing at runtime.
// A missing table is a loud log warning, never a refused start: the
// verdict/click paths degrade gracefully without them, and token
// callers simply get errors while session login keeps working.
func (d *DB) verifyBRoundTables(logf func(string, ...any)) {
	if logf == nil {
		logf = log.Printf
	}
	for _, table := range []string{"CheckHistory", "AuditLog", "ClickDaily", "ApiTokens"} {
		rows, err := d.sql.Query(`SELECT 1 FROM "` + table + `" LIMIT 1`)
		if err != nil {
			logf("⚠️ 警告：表 %s 缺失或不可用（%v）：相关功能将降级（检查历史/审计日志/每日点击不记录、API Token 不可用），服务继续启动，请检查数据库迁移", table, err)
			continue
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			logf("⚠️ 警告：表 %s 读取失败（%v）：相关功能将降级，服务继续启动，请检查数据库迁移", table, err)
		}
	}
}

// verifyMemoryPointColumn checks at startup (after migrate) that the
// E-round Links.MemoryPoint column really exists. migrate() adds it
// best-effort (execIgnore logs and continues), but unlike the B-round
// tables the column is hard-referenced by the link list query, insert
// and edit pre-read — a failed ALTER would otherwise surface only as
// every link surface erroring. A missing column is a loud log warning,
// never a refused start (same stance as verifyBRoundTables).
func (d *DB) verifyMemoryPointColumn(logf func(string, ...any)) {
	if logf == nil {
		logf = log.Printf
	}
	if !d.columnExists("Links", "MemoryPoint") {
		logf("⚠️ 警告：Links.MemoryPoint 列缺失（记忆点迁移未成功）：链接列表/新建/编辑/导入将报错，服务继续启动，请检查数据库迁移与权限")
	}
}

// verifyStarredSortColumn is the same guard for the F-round manual
// featured order column: the featured ORDER BY hard-references it, so
// a failed ALTER would error every featured surface (SSR/API/RSS).
func (d *DB) verifyStarredSortColumn(logf func(string, ...any)) {
	if logf == nil {
		logf = log.Printf
	}
	if !d.columnExists("Links", "StarredSort") {
		logf("⚠️ 警告：Links.StarredSort 列缺失（精选手动排序迁移未成功）：精选频道列表将报错，服务继续启动，请检查数据库迁移与权限")
	}
}

// verifyManualOkColumns is the same guard for the manual-ok columns:
// the link list query, the check write-back and the manual-ok endpoints
// hard-reference them, so a failed ALTER would error those surfaces.
func (d *DB) verifyManualOkColumns(logf func(string, ...any)) {
	if logf == nil {
		logf = log.Printf
	}
	if !d.columnExists("Links", "ManualOkAt") || !d.columnExists("Links", "ManualOkBy") {
		logf("⚠️ 警告：Links.ManualOkAt/ManualOkBy 列缺失（人工可用标记迁移未成功）：链接列表/检测写回/人工标记将报错，服务继续启动，请检查数据库迁移与权限")
	}
}

// truncateRunesPlain cuts s to at most max runes without trimming or an
// ellipsis (unlike truncateRunes, which is display-oriented).
func truncateRunesPlain(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// nullableBool converts a scanned boolean column (bool on PG, 0/1 on
// SQLite, nil for NULL) to *bool, preserving NULL as nil — pre-column
// history rows must not read as false.
func nullableBool(v any) *bool {
	if v == nil {
		return nil
	}
	b := scanBool(v)
	return &b
}

// handleAdminLinkCheckHistory GET /api/admin/links/{id}/check-history
// Admin-only (registered on the admin mux behind JWT auth). A link in a
// site-hidden library is still queryable here — hiding is a display
// rule, not a data rule — and a soft-deleted link keeps its history
// until retention expiry, so neither is filtered out; only a link id
// that does not exist at all is a 404.
func (a *App) handleAdminLinkCheckHistory(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusBadRequest, "链接 id 不合法")
		return
	}
	var exists int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "Id" = ?`), id).Scan(&exists); err != nil {
		writeInternalErr(w, err)
		return
	}
	if exists == 0 {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	page := max(1, queryInt(r, "page", 1))
	pageSize := clamp(queryInt(r, "pageSize", 20), 1, adminMaxPageSize)
	var total int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "CheckHistory" WHERE "LinkId" = ?`), id).Scan(&total); err != nil {
		writeInternalErr(w, err)
		return
	}
	totalPages := 0
	if total > 0 {
		totalPages = (total + pageSize - 1) / pageSize
		if page > totalPages {
			page = totalPages
		}
	}
	items := []CheckHistoryDto{}
	if total > 0 {
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id","CheckedAt","Status","Source","HttpCode","Error","LatencyMs","TaskId","Url","StreakAfter","HiddenAfter","Applied",COALESCE("ContentChange",'')
			FROM "CheckHistory" WHERE "LinkId" = ?
			ORDER BY "CheckedAt" DESC, "Id" DESC LIMIT ? OFFSET ?`),
			id, pageSize, (page-1)*pageSize)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var (
				it      CheckHistoryDto
				status  sql.NullString
				source  sql.NullString
				httpC   sql.NullInt64
				errText sql.NullString
				latency sql.NullInt64
				taskID  sql.NullInt64
				url     sql.NullString
				streak  sql.NullInt64
				hidden  any
				applied any
			)
			if err := rows.Scan(&it.ID, &it.CheckedAt, &status, &source, &httpC, &errText, &latency, &taskID, &url, &streak, &hidden, &applied, &it.ContentChange); err != nil {
				writeInternalErr(w, err)
				return
			}
			it.Status = status.String
			it.Source = source.String
			it.HTTPCode = int(httpC.Int64)
			it.Error = errText.String
			it.LatencyMs = int(latency.Int64)
			it.TaskID = nullableInt(taskID)
			it.Url = url.String
			it.StreakAfter = nullableInt(streak)
			it.HiddenAfter = nullableBool(hidden)
			it.Applied = nullableBool(applied)
			items = append(items, it)
		}
		if err := rows.Err(); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	writeOK(w, CheckHistoryPagedResult{Items: items, Total: total, Page: page, PageSize: pageSize, TotalPages: totalPages})
}

// clickLocation is the fixed timezone for ClickDaily day buckets:
// Asia/Shanghai (China Standard Time, UTC+8), regardless of the host
// timezone — a UTC container must not roll "today" over at 08:00 CST.
// LoadLocation needs tzdata, which slim containers often lack, so fall
// back to a fixed +08:00 zone; China has had no DST since 1991, making
// the two equivalent for every date this ledger will ever hold.
var clickLocation = loadClickLocation()

func loadClickLocation() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}

// clickDay is the ClickDaily bucket key: the Asia/Shanghai calendar
// date (see clickLocation). The stored YYYY-MM-DD text sorts
// chronologically.
func clickDay(now time.Time) string {
	return now.In(clickLocation).Format("2006-01-02")
}

// clickWeekRange returns the inclusive [start, end] Asia/Shanghai
// dates of the last 7 days including today — the ?hot=week /
// clicks7d window.
func clickWeekRange(now time.Time) (string, string) {
	local := now.In(clickLocation)
	return local.AddDate(0, 0, -6).Format("2006-01-02"), local.Format("2006-01-02")
}

// recordClickDaily upserts today's ClickDaily row for one counted
// click. The ON CONFLICT form works on both SQLite and PostgreSQL
// (the composite PK is the conflict target).
func (a *App) recordClickDaily(linkID int, now time.Time) error {
	return a.recordClickDailyQ(a.db.sql, linkID, now)
}

// recordClickDailyQ is recordClickDaily on a caller-supplied querier,
// so the click beacon can land the cumulative ClickCount and the daily
// row in one transaction (either both count or neither does).
func (a *App) recordClickDailyQ(q dbQuerier, linkID int, now time.Time) error {
	_, err := q.Exec(a.db.Rebind(`INSERT INTO "ClickDaily" ("LinkId","Day","Count") VALUES (?,?,1)
		ON CONFLICT ("LinkId","Day") DO UPDATE SET "Count" = "ClickDaily"."Count" + 1`),
		linkID, clickDay(now))
	return err
}

// attachClicks7d fills Clicks7d (last-7-days ClickDaily sum) for one
// admin page of links in a single grouped query. Admin-only: the
// public query never calls this, so the public DTO keeps clicks7d=0
// exactly like clickCount.
func (d *DB) attachClicks7d(items []LinkDto) error {
	if len(items) == 0 {
		return nil
	}
	start, end := clickWeekRange(time.Now())
	index := make(map[int]*LinkDto, len(items))
	ids := make([]int, len(items))
	for i := range items {
		ids[i] = items[i].ID
		index[items[i].ID] = &items[i]
	}
	for _, chunk := range chunkInts(ids, maxINChunk) {
		args := make([]any, 0, len(chunk)+2)
		args = append(args, start, end)
		args = append(args, intsToArgs(chunk)...)
		rows, err := d.sql.Query(d.Rebind(`SELECT "LinkId", COALESCE(SUM("Count"),0) FROM "ClickDaily"
			WHERE "Day" >= ? AND "Day" <= ? AND "LinkId" IN (`+placeholders(len(chunk))+`)
			GROUP BY "LinkId"`), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var linkID, sum int
			if err := rows.Scan(&linkID, &sum); err != nil {
				rows.Close()
				return err
			}
			if it, ok := index[linkID]; ok {
				it.Clicks7d = sum
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	return nil
}

// Retention windows for the three B-round tables.
const (
	checkHistoryRetentionDays = 90
	auditLogRetentionDays     = 180
	clickDailyRetentionDays   = 400
	retentionDeleteBatch      = 1000
)

// cleanupRetentionTables deletes expired rows from CheckHistory,
// AuditLog and ClickDaily in bounded batches, so a long-neglected
// table never turns one DELETE into a long writer lock. Cutoffs use
// the stored text forms (isoTime UTC for the timestamp columns,
// Asia/Shanghai YYYY-MM-DD for ClickDaily.Day), which compare
// chronologically as
// plain text on both engines. One table failing does not skip the
// others; failures are logged, never fatal.
func (a *App) cleanupRetentionTables(now time.Time) {
	type sweep struct {
		table  string
		delete func() (int64, error)
	}
	sweeps := []sweep{
		{"CheckHistory", func() (int64, error) {
			return a.db.deleteExpiredByID("CheckHistory", "CheckedAt", isoTime(now.AddDate(0, 0, -checkHistoryRetentionDays)))
		}},
		{"AuditLog", func() (int64, error) {
			return a.db.deleteExpiredByID("AuditLog", "CreatedAt", isoTime(now.AddDate(0, 0, -auditLogRetentionDays)))
		}},
		{"ClickDaily", func() (int64, error) {
			return a.db.deleteExpiredClickDaily(now.In(clickLocation).AddDate(0, 0, -clickDailyRetentionDays).Format("2006-01-02"))
		}},
	}
	for _, s := range sweeps {
		n, err := s.delete()
		if err != nil {
			a.logf("清理过期 %s 失败（已删 %d 行）：%v", s.table, n, err)
		} else if n > 0 {
			a.logf("清理过期 %s：删除 %d 行", s.table, n)
		}
	}
}

// retentionBatchPause is slept between delete batches so a huge
// backlog sweep yields the writer (SQLite's single connection, PG row
// locks) to foreground traffic instead of monopolizing it batch after
// batch; the sweep is daily background work, 20ms per 1000 rows is
// free.
const retentionBatchPause = 20 * time.Millisecond

// deleteExpiredByID batch-deletes rows whose text timestamp column is
// older than cutoff. The Id IN (SELECT ... LIMIT) shape is the
// portable batched delete: PostgreSQL has no DELETE ... LIMIT, and
// SQLite only with a compile-time option.
func (d *DB) deleteExpiredByID(table, column, cutoff string) (int64, error) {
	var total int64
	for {
		res, err := d.sql.Exec(d.Rebind(`DELETE FROM "`+table+`" WHERE "Id" IN
			(SELECT "Id" FROM "`+table+`" WHERE "`+column+`" < ? ORDER BY "Id" LIMIT ?)`),
			cutoff, retentionDeleteBatch)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < retentionDeleteBatch {
			return total, nil
		}
		time.Sleep(retentionBatchPause)
	}
}

// deleteExpiredClickDaily is deleteExpiredByID for ClickDaily, which
// has a composite (LinkId, Day) primary key instead of an Id: the
// row-value IN form works on both PostgreSQL and SQLite.
func (d *DB) deleteExpiredClickDaily(cutoffDay string) (int64, error) {
	var total int64
	for {
		res, err := d.sql.Exec(d.Rebind(`DELETE FROM "ClickDaily" WHERE ("LinkId","Day") IN
			(SELECT "LinkId","Day" FROM "ClickDaily" WHERE "Day" < ? ORDER BY "Day","LinkId" LIMIT ?)`),
			cutoffDay, retentionDeleteBatch)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < retentionDeleteBatch {
			return total, nil
		}
		time.Sleep(retentionBatchPause)
	}
}
