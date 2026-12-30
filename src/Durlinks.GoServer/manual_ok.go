package main

import (
	"database/sql"
	"net/http"
	"sort"
	"strings"
	"time"
)

// 人工可用标记 (manual-ok mark): an admin vouches that a link actually
// works even though probes keep failing — anti-bot challenge pages
// (Cloudflare "Verify you are human"), login walls, region blocks and
// the like make the server probe see 403/blocked while a human opens
// the page fine. Marking pins the row to CheckStatus='ok' with
// CheckSource='manual'; from then on probe verdicts no longer land on
// the row (storeCheckResultTxForURLTask only stamps CheckedAt and
// records the verdict in history as Applied=false), so the public page
// keeps showing 检测可用 and the row can never be auto-hidden. Clearing
// the mark returns the row to unchecked (''), and the next probe
// decides again.
//
// The mark itself (ManualOkAt/ManualOkBy) is admin-only: the public DTO
// and the SSR view never carry it — visitors see only the resulting ok
// status. Pending submissions may be marked, like starring: the mark
// survives approval (the approve UPDATEs preserve a marked row's
// ok/manual verdict instead of clearing probe state), and while
// pending the row stays hidden by the review state — marking never
// unhides a pending row, because its AutoHiddenAt is NULL (see the
// IsHidden rule below). Site-hidden-library rows are out of scope,
// exactly like the star endpoints: single 404, batch skipped+counted.
//
// IsHidden rule: marking unhides ONLY an auto-hidden row
// (AutoHiddenAt non-NULL — the probe hid it, the admin's vouch
// overrides the probe). A manual hide (IsHidden with AutoHiddenAt
// NULL) is the admin's own visibility choice and is never touched.

const checkSourceManual = "manual"

// manualOkMarkSetSQL is the SET fragment that lands the mark. The
// IsHidden CASE reads the row's OLD AutoHiddenAt (both engines
// evaluate UPDATE right-hand sides against the pre-update row), so an
// auto-hidden row comes back while a manually hidden one stays hidden.
// Stale probe details (HTTP code, error, latency, AI note) are cleared
// with the verdict they belonged to: an ok/manual row still showing
// "HTTP 403" would contradict itself in the checks table. CheckedAt
// is left alone — it stays "when a probe last ran", and probes keep
// stamping it while the mark holds.
const manualOkMarkSetSQL = `"ManualOkAt" = ?, "ManualOkBy" = ?, "CheckStatus" = 'ok', "CheckSource" = 'manual', ` +
	`"CheckFailStreak" = 0, "CheckFailedAt" = NULL, "AutoHiddenAt" = NULL, ` +
	`"CheckHttp" = 0, "CheckError" = '', "CheckLatency" = 0, "CheckAi" = '', "CheckAiAt" = NULL`

// manualOkClearSetSQL is the SET fragment that removes the mark and
// returns the row to unchecked, the same clean slate a URL change
// leaves (CheckedAt NULL included, so the scheduler treats the row as
// never-checked and re-probes it soon). IsHidden/AutoHiddenAt are not
// touched: a marked row's AutoHiddenAt is already NULL, and visibility
// is not the mark's to change on the way out.
const manualOkClearSetSQL = `"ManualOkAt" = NULL, "ManualOkBy" = '', "CheckStatus" = '', "CheckSource" = '', ` +
	`"CheckFailStreak" = 0, "CheckFailedAt" = NULL, "CheckedAt" = NULL, ` +
	`"CheckHttp" = 0, "CheckError" = '', "CheckLatency" = 0, "CheckAi" = '', "CheckAiAt" = NULL`

// manualOkOperator is the username stamped into ManualOkBy: the JWT
// claims authMiddleware put in the request context (the same source
// auditLog uses for the actor).
func manualOkOperator(r *http.Request) string {
	if claims := claimsFrom(r); claims != nil && strings.TrimSpace(claims.UniqueName) != "" {
		return strings.TrimSpace(claims.UniqueName)
	}
	return "anonymous"
}

// manualOkState is one row's mark-relevant snapshot, used to decide
// whether a mark/clear request actually changes anything (idempotency:
// repeating the same request must not refresh ManualOkAt/By or wipe a
// real probe verdict).
type manualOkState struct {
	marked     bool // ManualOkAt non-NULL
	status     string
	source     string
	streak     int
	failedAt   bool // CheckFailedAt non-NULL
	autoHidden bool // AutoHiddenAt non-NULL
	hidden     bool
}

// needsMark reports whether landing the mark would change the row: not
// marked yet, or marked but the verdict drifted out of the pinned
// ok/manual shape (a legacy/inconsistent row the mark repairs).
func (s manualOkState) needsMark() bool {
	return !s.marked || s.status != checkOK || s.source != checkSourceManual ||
		s.streak != 0 || s.failedAt || s.autoHidden
}

// needsClear reports whether clearing would change the row. A row that
// was never marked keeps its probe verdict: "clear" on an unmarked row
// is a no-op, never a wipe back to unchecked. A stray CheckSource of
// 'manual' without the timestamp is still cleared (inconsistent row).
func (s manualOkState) needsClear() bool {
	return s.marked || s.source == checkSourceManual
}

func scanManualOkState(manualOkAtRaw any, status, source string, streak int, failedAtRaw, autoHiddenRaw, hiddenRaw any) manualOkState {
	return manualOkState{
		marked:     !scanTime(manualOkAtRaw).IsZero(),
		status:     status,
		source:     source,
		streak:     streak,
		failedAt:   !scanTime(failedAtRaw).IsZero(),
		autoHidden: !scanTime(autoHiddenRaw).IsZero(),
		hidden:     scanBool(hiddenRaw),
	}
}

// handleSetManualOk POST /api/admin/links/{id}/manual-ok — mark or
// clear one link. Explicit value, not a toggle (StarredDto rule);
// repeating the same value is a no-op that keeps the original
// ManualOkAt/By. Pending submissions may be marked (like starring);
// site-hidden-library and deleted rows 404.
func (a *App) handleSetManualOk(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	var dto ManualOkDto
	if err := decodeJSON(r, &dto, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if dto.ManualOk == nil {
		writeErr(w, http.StatusBadRequest, "缺少 manualOk 参数")
		return
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	// Snapshot under a row lock (PG), like handleSetStarred: a
	// concurrent mark/clear/delete/library-hide serializes against
	// this write instead of racing it.
	snapshotSQL := `SELECT "ManualOkAt", "CheckStatus", "CheckSource", "CheckFailStreak", "CheckFailedAt", "AutoHiddenAt", "IsHidden" FROM "Links" WHERE "Id" = ? AND "IsDeleted" = ` + a.db.False() + ` AND ` + a.db.siteVisibleLinkCond(`"Links"`)
	if a.db.pg {
		snapshotSQL += ` FOR UPDATE`
	}
	var manualOkAtRaw, failedAtRaw, autoHiddenRaw, hiddenRaw any
	var status, source string
	var streak int
	err = tx.QueryRow(a.db.Rebind(snapshotSQL), id).
		Scan(&manualOkAtRaw, &status, &source, &streak, &failedAtRaw, &autoHiddenRaw, &hiddenRaw)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	state := scanManualOkState(manualOkAtRaw, status, source, streak, failedAtRaw, autoHiddenRaw, hiddenRaw)
	unchanged := (*dto.ManualOk && !state.needsMark()) || (!*dto.ManualOk && !state.needsClear())
	if !unchanged {
		guard := ` WHERE "Id" = ? AND "IsDeleted" = ` + a.db.False() + ` AND ` + a.db.siteVisibleLinkCond(`"Links"`)
		var res sql.Result
		if *dto.ManualOk {
			res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET `+manualOkMarkSetSQL+
				`, "IsHidden" = CASE WHEN "AutoHiddenAt" IS NOT NULL THEN `+a.db.False()+` ELSE "IsHidden" END`+guard),
				a.db.now(), manualOkOperator(r), id)
		} else {
			res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET `+manualOkClearSetSQL+guard), id)
		}
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeErr(w, http.StatusNotFound, "链接不存在")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	// Re-read the stored values instead of echoing the request (the
	// star endpoint's rule): if another admin changed the mark in
	// between, the UI must show the truth.
	var storedAtRaw, storedHiddenRaw any
	var storedBy, storedStatus, storedSource string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "ManualOkAt", COALESCE("ManualOkBy",''), "CheckStatus", "CheckSource", "IsHidden" FROM "Links" WHERE "Id" = ?`), id).
		Scan(&storedAtRaw, &storedBy, &storedStatus, &storedSource, &storedHiddenRaw); err != nil {
		writeInternalErr(w, err)
		return
	}
	var storedAt *string
	if t := scanTime(storedAtRaw); !t.IsZero() {
		s := isoTime(t)
		storedAt = &s
	}
	action := auditLinkManualOkClr
	verb := "取消人工可用标记"
	if *dto.ManualOk {
		action = auditLinkManualOk
		verb = "标记人工可用"
	}
	detail := verb
	if unchanged {
		detail += "（已是该状态，未变更）"
	}
	a.auditLog(r, action, "link", auditID(id), detail)
	writeOK(w, map[string]any{
		"id": id, "manualOk": storedAt != nil, "manualOkAt": storedAt, "manualOkBy": storedBy,
		"checkStatus": storedStatus, "checkSource": storedSource,
		"isHidden": scanBool(storedHiddenRaw), "unchanged": unchanged,
	})
}

// handleBatchManualOk POST /api/admin/links/batch/manual-ok — mark or
// clear every id in one go. Idempotent like batch star: rows already
// in the target state are unchanged and never written (a repeat batch
// does not refresh ManualOkAt/By). Eligibility matches the single
// endpoint: undeleted and not in a site-hidden library (skipped and
// counted); pending submissions may be marked. Deleted and
// nonexistent ids are simply absent from every count. The response
// also carries rows: the post-state of every eligible id (affected
// and unchanged alike), so list pages flip exactly those rows in
// place — skipped/missing rows keep their real state instead of
// flipping until the next refresh, and an unchanged clear keeps its
// probe verdict instead of reading 未检测.
func (a *App) handleBatchManualOk(w http.ResponseWriter, r *http.Request) {
	var dto BatchManualOkDto
	if err := decodeJSON(r, &dto, 8<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if dto.ManualOk == nil {
		writeErr(w, http.StatusBadRequest, "缺少 manualOk 参数")
		return
	}
	seen := map[int]bool{}
	ids := make([]int, 0, len(dto.IDs))
	for _, id := range dto.IDs {
		if id > 0 && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		writeErr(w, http.StatusBadRequest, "缺少 ids 参数")
		return
	}
	if len(ids) > maxBatchIDs {
		writeErr(w, http.StatusBadRequest, "一次最多操作 1000 条链接")
		return
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	// Lock every submitted row in Id order first (PG), then snapshot:
	// the classification below and the writes that follow then agree,
	// and two concurrent batches can only wait, never deadlock or
	// double-count a row the other one just marked.
	if err := a.lockLinkRowsTx(tx, ids); err != nil {
		writeInternalErr(w, err)
		return
	}
	states := map[int]manualOkState{}
	skippedSiteHidden := 0
	for _, chunk := range chunkInts(ids, 400) {
		rows, err := tx.Query(a.db.Rebind(`SELECT "Id", "ManualOkAt", "CheckStatus", "CheckSource", "CheckFailStreak", "CheckFailedAt", "AutoHiddenAt", "IsHidden", `+a.db.siteVisibleLinkCond(`"Links"`)+` FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "Id" IN (`+placeholders(len(chunk))+`)`), intsToArgs(chunk)...)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		for rows.Next() {
			var id, streak int
			var manualOkAtRaw, failedAtRaw, autoHiddenRaw, hiddenRaw, siteVisible any
			var status, source string
			if err := rows.Scan(&id, &manualOkAtRaw, &status, &source, &streak, &failedAtRaw, &autoHiddenRaw, &hiddenRaw, &siteVisible); err != nil {
				rows.Close()
				writeInternalErr(w, err)
				return
			}
			if !scanBool(siteVisible) {
				skippedSiteHidden++
				continue
			}
			states[id] = scanManualOkState(manualOkAtRaw, status, source, streak, failedAtRaw, autoHiddenRaw, hiddenRaw)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	var writes []int
	unchanged := 0
	// Post-state per eligible id, emitted in request order below.
	rowState := map[int]map[string]any{}
	for _, id := range ids {
		state, eligible := states[id]
		if !eligible {
			continue
		}
		if (*dto.ManualOk && !state.needsMark()) || (!*dto.ManualOk && !state.needsClear()) {
			unchanged++
			rowState[id] = map[string]any{
				"id": id, "manualOk": state.marked,
				"checkStatus": state.status, "isHidden": state.hidden,
			}
			continue
		}
		writes = append(writes, id)
	}
	sort.Ints(writes)
	affected := 0
	now := a.db.now()
	operator := manualOkOperator(r)
	for _, id := range writes {
		guard := ` WHERE "Id" = ? AND "IsDeleted" = ` + a.db.False() + ` AND ` + a.db.siteVisibleLinkCond(`"Links"`)
		var res sql.Result
		var err error
		if *dto.ManualOk {
			res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET `+manualOkMarkSetSQL+
				`, "IsHidden" = CASE WHEN "AutoHiddenAt" IS NOT NULL THEN `+a.db.False()+` ELSE "IsHidden" END`+guard),
				now, operator, id)
		} else {
			res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET `+manualOkClearSetSQL+guard), id)
		}
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if n, _ := res.RowsAffected(); n > 0 {
			affected++
			state := states[id]
			if *dto.ManualOk {
				rowState[id] = map[string]any{
					"id": id, "manualOk": true, "manualOkBy": operator,
					"checkStatus": checkOK, "isHidden": state.hidden && !state.autoHidden,
				}
			} else {
				rowState[id] = map[string]any{
					"id": id, "manualOk": false,
					"checkStatus": "", "isHidden": state.hidden,
				}
			}
		} else {
			// Left the eligible scope between snapshot and write
			// (deleted / library site-hidden concurrently).
			unchanged++
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	action := auditLinkManualOkClr
	verb := "批量取消人工可用标记"
	if *dto.ManualOk {
		action = auditLinkManualOk
		verb = "批量标记人工可用"
	}
	a.auditLog(r, action, "link", "", auditDetailf("%s %d 条（已是该状态 %d 条，全站隐藏库跳过 %d 条）；%s",
		verb, affected, unchanged, skippedSiteHidden, auditIDListDetail(ids)))
	rows := make([]map[string]any, 0, len(rowState))
	for _, id := range ids {
		if row, ok := rowState[id]; ok {
			rows = append(rows, row)
		}
	}
	writeOK(w, map[string]any{
		"affected": affected, "unchanged": unchanged,
		"skippedSiteHidden": skippedSiteHidden, "manualOk": *dto.ManualOk,
		"rows": rows,
	})
}

// manualOkTimeArg renders a restored mark time for a bound parameter
// on either engine (PG timestamptz takes time.Time, SQLite TEXT takes
// the RFC3339Nano string db.now produces).
func (a *App) manualOkTimeArg(t time.Time) any {
	if a.db.pg {
		return t.UTC()
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// effectiveCheckStatusForCount is the task-counter view of one probe
// verdict. A manual-ok row's status is pinned to ok, so its probe
// counts as 有效 in the task counters, the completion message and
// the notification's 异常 count — never as Failed/Unsupported —
// exactly like the check-list chips (checkCounts), where the marked
// row is ok and excluded from failed. The raw verdict still lands in
// CheckHistory as Applied=false; only the counting follows the mark.
// Done stays one per probed target either way, so
// Done = Ok + Failed + Unsupported keeps holding.
func effectiveCheckStatusForCount(status string, marked bool) string {
	if marked {
		return checkOK
	}
	return status
}

// manualOkMarkedQ reports whether the row currently carries the mark,
// read through q (a tx when the caller counts inside one, so the
// verdict store and the counter agree on the same mark state). A
// vanished row is unmarked: its probe counts as it ran.
func (a *App) manualOkMarkedQ(q dbQuerier, id int) (bool, error) {
	var manualOkAtRaw any
	err := q.QueryRow(a.db.Rebind(`SELECT "ManualOkAt" FROM "Links" WHERE "Id" = ?`), id).Scan(&manualOkAtRaw)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !scanTime(manualOkAtRaw).IsZero(), nil
}

// manualOkMarked is manualOkMarkedQ outside a transaction (the legacy
// in-memory job). A read failure counts the probe as it ran rather
// than silently reclassifying a real failure as ok.
func (a *App) manualOkMarked(id int) bool {
	marked, err := a.manualOkMarkedQ(a.db.sql, id)
	if err != nil {
		a.logf("读取链接 #%d 人工可用标记失败（任务计数按探针结果处理）：%v", id, err)
		return false
	}
	return marked
}

// excludeManualOkIDs drops manual-ok rows from a failure-id list,
// preserving order. It is the choke-point filter for the completion
// notification samples and the AI failure analysis: task counters
// already count a marked row's failed probe as ok (see
// effectiveCheckStatusForCount), and this keeps the sample list on
// the same footing even for ids recorded before the mark landed —
// the admin who vouched for the link must not be woken about it, and
// the AI must not write a failure note next to the ok/manual
// verdict. A query failure keeps the list as-is (the pre-mark
// behaviour) rather than silently swallowing a real failure
// notification.
func (a *App) excludeManualOkIDs(ids []int) []int {
	if len(ids) == 0 {
		return ids
	}
	marked := map[int]bool{}
	for _, chunk := range chunkInts(ids, 400) {
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "ManualOkAt" IS NOT NULL AND "Id" IN (`+placeholders(len(chunk))+`)`), intsToArgs(chunk)...)
		if err != nil {
			a.logf("过滤人工可用链接失败（通知/AI 样本按原样处理）：%v", err)
			return ids
		}
		for rows.Next() {
			var id int
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				a.logf("过滤人工可用链接失败（通知/AI 样本按原样处理）：%v", err)
				return ids
			}
			marked[id] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			a.logf("过滤人工可用链接失败（通知/AI 样本按原样处理）：%v", err)
			return ids
		}
	}
	if len(marked) == 0 {
		return ids
	}
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		if !marked[id] {
			out = append(out, id)
		}
	}
	return out
}
