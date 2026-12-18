package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// handleAdminLinks GET /api/admin/links
func (a *App) handleAdminLinks(w http.ResponseWriter, r *http.Request) {
	q, err := parseLinkQuery(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Clamped like the SSR pages: an out-of-range page reports the last valid
	// page instead of "page 5000/3, 0 items".
	items, total, page, size, err := a.db.queryLinksClamped(q, false, adminMaxPageSize)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	totalPages := 0
	if size > 0 {
		totalPages = (total + size - 1) / size
	}
	writeOK(w, PagedResult{Items: items, Total: total, Page: page, PageSize: size, TotalPages: totalPages})
}

// handleSetHidden PATCH /api/admin/links/{id}/hidden
func (a *App) handleSetHidden(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	var dto HiddenDto
	if err := decodeJSON(r, &dto, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// M2 (global logic 2026-12-10): a pending submission shares IsHidden
	// with manual hides — flipping it to visible would publish unreviewed
	// content, bypassing review. Refuse pending rows outright.
	var subState int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "SubmissionState" FROM "Links" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()+` AND `+a.db.siteVisibleLinkCond(`"Links"`)), id).Scan(&subState); err != nil {
		if err == sql.ErrNoRows {
			writeErr(w, http.StatusNotFound, "链接不存在")
			return
		}
		writeInternalErr(w, err)
		return
	}
	if subState == SubmissionPending {
		writeErr(w, http.StatusBadRequest, "待审核的投稿不能更改隐藏状态，请先审核")
		return
	}
	// A manual hide/unhide takes the row back under manual control: clear
	// the Phase 3 auto-hide marker, so a later healthy probe does not
	// unhide a link the admin hid on purpose (and a later failure
	// re-hides it only by counting 3 fresh consecutive failures).
	// Unhiding also resets the failure streak: the admin looked at this
	// link and chose to show it again, so it gets a fresh chance instead
	// of being re-hidden by the very next failed probe (its streak was 3).
	// Snapshot and write in one transaction under the row lock, so
	// the undo snapshot is the true pre-operation state of exactly
	// the row this update hits (four-checks 2026-12-19 #5).
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	if err := a.lockLinkWriteOrder(tx); err != nil {
		writeInternalErr(w, err)
		return
	}
	if err := a.lockLinkRowsTx(tx, []int{id}); err != nil {
		writeInternalErr(w, err)
		return
	}
	undoRows := markUndoHidden(a.snapshotUndoRows(tx, []int{id}, `"IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1 AND `+a.db.siteVisibleLinkCond(`"Links"`)), dto.Hidden)
	hideSQL := `UPDATE "Links" SET ` + manualHiddenSetSQL(dto.Hidden) + ` WHERE "Id" = ? AND "IsDeleted" = ` + a.db.False() + ` AND "SubmissionState" <> 1 AND ` + a.db.siteVisibleLinkCond(`"Links"`)
	res, err := tx.Exec(a.db.Rebind(hideSQL), a.db.BoolValue(dto.Hidden), id)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditLinkHide, "link", auditID(id), auditDetailf("链接隐藏=%v", dto.Hidden))
	verb := "已隐藏"
	if !dto.Hidden {
		verb = "已显示"
	}
	writeOK(w, map[string]any{"id": id, "isHidden": dto.Hidden, "undo": a.issueUndo(r, verb+" 1 条", undoRows, false)})
}

// nextStarredSortTx picks the StarredSort for a newly starred link
// inside tx. Trade-off (F round): before any manual reorder every row
// is 0 and the featured list is newest-starred first, so a new star
// keeps 0 and lands on top as before. Once the admin has hand-ordered
// the channel (some StarredSort > 0), a new star appends after the
// manual block (max+1) instead of jumping above pinned rows; several
// new stars append in starring order. Concurrent stars may read the
// same max on PostgreSQL and tie — StarredAt/Id break the tie, and
// the next manual reorder renumbers cleanly. The max spans every
// starred undeleted row, site-hidden-library rows included (review
// L1): their manual positions survive a hide/unhide cycle, so a new
// star must append after them too, not collide with a hidden slot.
func (a *App) nextStarredSortTx(tx *sql.Tx) (int, error) {
	var maxSort sql.NullInt64
	err := tx.QueryRow(`SELECT MAX("StarredSort") FROM "Links" WHERE "IsStarred" = ` + a.db.True() + ` AND "IsDeleted" = ` + a.db.False()).Scan(&maxSort)
	if err != nil {
		return 0, err
	}
	if maxSort.Valid && maxSort.Int64 > 0 {
		return int(maxSort.Int64) + 1, nil
	}
	return 0, nil
}

// lockLinkRowsTx locks the given link rows inside tx in ascending Id
// order (PostgreSQL FOR UPDATE; SQLite serializes writers on its
// single connection, so it is a no-op there). Every featured write
// path — batch star/unstar and the manual reorder — takes its row
// locks through here or an equivalent Id-ordered lock query, so two
// concurrent featured writes can only wait on each other, never
// deadlock (review M2). ids need not be pre-sorted; duplicates are
// harmless. Chunked to stay under bind-parameter limits, chunks in
// ascending order so the global lock order is still Id order.
func (a *App) lockLinkRowsTx(tx *sql.Tx, ids []int) error {
	if !a.db.pg || len(ids) == 0 {
		return nil
	}
	sorted := append([]int(nil), ids...)
	sort.Ints(sorted)
	for start := 0; start < len(sorted); start += 400 {
		end := min(start+400, len(sorted))
		chunk := sorted[start:end]
		rows, err := tx.Query(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "Id" IN (`+placeholders(len(chunk))+`) ORDER BY "Id" FOR UPDATE`), intsToArgs(chunk)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return nil
}

// handleSetStarred POST /api/admin/links/{id}/star — featured channel: star or
// unstar a link. The body carries an explicit value (not a toggle), so a
// double-click or a retried request cannot flip the star twice. Starring
// records StarredAt (the not-manually-ordered rows sort by it, newest
// first); re-starring an already starred link refreshes StarredAt but
// keeps its manual position. Unstarring clears IsStarred, StarredAt and
// StarredSort. Visibility is not touched here: featured is derived — a
// starred link still needs IsHidden=false, SubmissionState<>1 and a
// web-visible library to appear, so hiding one drops it from featured
// while the star itself is kept. Pending submissions may be starred
// (they enter featured on approval); site-hidden-library rows 404.
func (a *App) handleSetStarred(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	var dto StarredDto
	if err := decodeJSON(r, &dto, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if dto.Starred == nil {
		writeErr(w, http.StatusBadRequest, "缺少 starred 参数")
		return
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	// Snapshot under a row lock (PG), then a conditional UPDATE pinned
	// to that snapshot (review M1): if the row was deleted, its library
	// site-hidden, or its star flipped between snapshot and write, the
	// UPDATE matches nothing instead of starring a row that just left
	// the eligible scope — the re-read below then reports the truth.
	snapshotSQL := `SELECT "IsStarred", "StarredSort" FROM "Links" WHERE "Id" = ? AND "IsDeleted" = ` + a.db.False() + ` AND ` + a.db.siteVisibleLinkCond(`"Links"`)
	if a.db.pg {
		snapshotSQL += ` FOR UPDATE`
	}
	var curStarred any
	var curSort int
	err = tx.QueryRow(a.db.Rebind(snapshotSQL), id).Scan(&curStarred, &curSort)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	wasStarred := scanBool(curStarred)
	var undoRows []undoRow
	if wasStarred != *dto.Starred {
		undoRows = a.snapshotUndoRows(tx, []int{id}, `"IsDeleted" = `+a.db.False()+` AND `+a.db.siteVisibleLinkCond(`"Links"`))
	}
	// The write only lands if the star state is still the snapshot's.
	pinned := ` WHERE "Id" = ? AND "IsStarred" = ? AND "IsDeleted" = ` + a.db.False() + ` AND ` + a.db.siteVisibleLinkCond(`"Links"`)
	newSort := curSort
	var starRes sql.Result
	if *dto.Starred {
		if !wasStarred {
			if newSort, err = a.nextStarredSortTx(tx); err != nil {
				writeInternalErr(w, err)
				return
			}
		}
		// Capture the exact StarredAt written: undo CAS-guards on it,
		// so a later re-star refreshing the stamp blocks the undo.
		nowVal := a.db.now()
		starRes, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsStarred" = ?, "StarredAt" = ?, "StarredSort" = ?`+pinned), a.db.BoolValue(true), nowVal, newSort, id, a.db.BoolValue(wasStarred))
		if err == nil && wasStarred != *dto.Starred {
			undoRows = markUndoStarred(undoRows, true, undoPostTime(nowVal), map[int]int{id: newSort})
		}
	} else {
		newSort = 0
		starRes, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsStarred" = ?, "StarredAt" = NULL, "StarredSort" = 0`+pinned), a.db.BoolValue(false), id, a.db.BoolValue(wasStarred))
		if err == nil && wasStarred != *dto.Starred {
			undoRows = markUndoStarred(undoRows, false, nil, map[int]int{id: 0})
		}
	}
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := starRes.RowsAffected(); n == 0 {
		// The pinned write missed (library hidden meanwhile): this
		// operation changed nothing, so it issues no undo token.
		undoRows = nil
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	// Re-read the stored value instead of echoing the request: if another
	// admin changed the star in between, the UI must show the truth
	// (featured-admin logic C4).
	var stored any
	var storedSort int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "IsStarred", "StarredSort" FROM "Links" WHERE "Id" = ?`), id).Scan(&stored, &storedSort); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditLinkStar, "link", auditID(id), auditDetailf("链接精选=%v", scanBool(stored)))
	verb := "已加入精选"
	if !scanBool(stored) {
		verb = "已取消精选"
	}
	writeOK(w, map[string]any{"id": id, "isStarred": scanBool(stored), "starredSort": storedSort, "undo": a.issueUndo(r, verb+" 1 条", undoRows, false)})
}

// handleBatchStarred POST /api/admin/links/batch/star — batch star /
// unstar from the publish list selection (F round). Idempotent: rows
// already in the target state are left untouched — in particular a
// repeat batch-star does NOT refresh StarredAt or StarredSort, so the
// featured order cannot be reshuffled by re-running it. Eligibility
// matches the single-star endpoint: undeleted and not in a
// site-hidden library; pending submissions may be starred (they enter
// featured on approval). Newly starred rows append after the manual
// block when one exists (nextStarredSortTx), in submitted order.
func (a *App) handleBatchStarred(w http.ResponseWriter, r *http.Request) {
	var dto BatchStarDto
	if err := decodeJSON(r, &dto, 8<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if dto.Starred == nil {
		writeErr(w, http.StatusBadRequest, "缺少 starred 参数")
		return
	}
	// Dedupe preserving submitted order (append order for new stars).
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
	opposite := a.db.True()
	if *dto.Starred {
		opposite = a.db.False()
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	// One snapshot inside the transaction classifies every submitted
	// id: eligible (undeleted, not site-hidden) with its current star
	// state, or skipped because its library is site-hidden (review
	// L2 — counted from the same snapshot the writes use, not a
	// post-commit re-query that could disagree with affected).
	// Deleted and nonexistent ids are simply absent.
	starredNow := map[int]bool{}
	skippedSiteHidden := 0
	rows, err := tx.Query(a.db.Rebind(`SELECT "Id", "IsStarred", `+a.db.siteVisibleLinkCond(`"Links"`)+` FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "Id" IN (`+placeholders(len(ids))+`)`), intsToArgs(ids)...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	for rows.Next() {
		var id int
		var starred, siteVisible any
		if err := rows.Scan(&id, &starred, &siteVisible); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		if !scanBool(siteVisible) {
			skippedSiteHidden++
			continue
		}
		starredNow[id] = scanBool(starred)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}

	// Rows already in the target state are unchanged and never
	// written. The rest get their StarredSort assigned in submitted
	// order (append order), but the UPDATEs execute in ascending Id
	// order under Id-ordered row locks (review M2), each pinned to
	// the opposite star state plus undeleted/site-visible (review
	// M1): a row starred, deleted or site-hidden by a concurrent
	// write after the snapshot matches nothing and counts as
	// unchanged, so a repeat batch can never reshuffle the order.
	type starWrite struct {
		id      int
		sortVal int
	}
	var writes []starWrite
	unchanged := 0
	nextSort := 0
	if *dto.Starred {
		if nextSort, err = a.nextStarredSortTx(tx); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	for _, id := range ids {
		starred, eligible := starredNow[id]
		if !eligible {
			continue
		}
		if starred == *dto.Starred {
			unchanged++
			continue
		}
		sortVal := 0
		if *dto.Starred && nextSort > 0 {
			sortVal = nextSort
			nextSort++
		}
		writes = append(writes, starWrite{id: id, sortVal: sortVal})
	}
	writeIDs := make([]int, len(writes))
	for i, wr := range writes {
		writeIDs[i] = wr.id
	}
	if err := a.lockLinkRowsTx(tx, writeIDs); err != nil {
		writeInternalErr(w, err)
		return
	}
	// Undo snapshot inside the transaction, after the row locks, over
	// exactly the rows about to be written (four-checks 2026-12-19
	// #5): a pre-transaction snapshot could cover rows this batch
	// never hits and miss rows it does.
	undoRows := a.snapshotUndoRows(tx, writeIDs, `"IsDeleted" = `+a.db.False()+` AND "IsStarred" = `+opposite+` AND `+a.db.siteVisibleLinkCond(`"Links"`))
	sortByID := make(map[int]int, len(writes))
	for _, wr := range writes {
		sortByID[wr.id] = wr.sortVal
	}
	sort.Slice(writes, func(i, j int) bool { return writes[i].id < writes[j].id })
	affected := 0
	hitIDs := map[int]bool{}
	now := a.db.now()
	if *dto.Starred {
		undoRows = markUndoStarred(undoRows, true, undoPostTime(now), sortByID)
	} else {
		undoRows = markUndoStarred(undoRows, false, nil, sortByID)
	}
	for _, wr := range writes {
		var res sql.Result
		var err error
		if *dto.Starred {
			res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsStarred" = ?, "StarredAt" = ?, "StarredSort" = ? WHERE "Id" = ? AND "IsStarred" = ? AND "IsDeleted" = `+a.db.False()+` AND `+a.db.siteVisibleLinkCond(`"Links"`)),
				a.db.BoolValue(true), now, wr.sortVal, wr.id, a.db.BoolValue(false))
		} else {
			res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsStarred" = ?, "StarredAt" = NULL, "StarredSort" = 0 WHERE "Id" = ? AND "IsStarred" = ? AND "IsDeleted" = `+a.db.False()+` AND `+a.db.siteVisibleLinkCond(`"Links"`)),
				a.db.BoolValue(false), wr.id, a.db.BoolValue(true))
		}
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if n, _ := res.RowsAffected(); n > 0 {
			affected++
			hitIDs[wr.id] = true
		} else {
			unchanged++
		}
	}
	// The undo snapshot covers only rows this batch actually hit.
	undoRows = filterUndoRows(undoRows, hitIDs)
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	verb := "批量加入精选"
	if !*dto.Starred {
		verb = "批量取消精选"
	}
	a.auditLog(r, auditLinkStar, "link", "", auditDetailf("%s %d 条（已是该状态 %d 条）；%s", verb, affected, unchanged, auditIDListDetail(ids)))
	var undo any
	if affected > 0 {
		verb := "已加入精选"
		if !*dto.Starred {
			verb = "已取消精选"
		}
		undo = a.issueUndo(r, verb+" "+itoa(affected)+" 条", undoRows, false)
	}
	writeOK(w, map[string]any{"affected": affected, "unchanged": unchanged, "starred": *dto.Starred, "skippedSiteHidden": skippedSiteHidden, "undo": undo})
}

// handleFeaturedOrder POST /api/admin/links/featured/order — persist a
// manual featured order (F round). The body lists featured ids in
// their desired relative order (the admin page after an up/down move,
// or the whole channel). The server merges that relative order into
// the global featured order — unlisted rows keep their slots, so
// reordering one page cannot scramble the others — then renumbers
// StarredSort 1..N in one transaction, writing only rows whose value
// actually changes (review M4). The global order spans every starred
// undeleted row, site-hidden-library rows included (review L1), so a
// hidden row keeps its slot and reappears in place on unhide; but
// every listed id must currently be in the admin featured scope
// (starred, undeleted, not site-hidden) — a stale page (row unstarred
// meanwhile) is a 409 asking for a refresh, never a partial write.
func (a *App) handleFeaturedOrder(w http.ResponseWriter, r *http.Request) {
	var dto FeaturedOrderDto
	if err := decodeJSON(r, &dto, 8<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(dto.IDs) == 0 {
		writeErr(w, http.StatusBadRequest, "缺少 ids 参数")
		return
	}
	if len(dto.IDs) > maxBatchIDs {
		writeErr(w, http.StatusBadRequest, "一次最多排序 1000 条链接")
		return
	}
	seen := map[int]bool{}
	for _, id := range dto.IDs {
		if id <= 0 || seen[id] {
			writeErr(w, http.StatusBadRequest, "ids 含无效或重复编号")
			return
		}
		seen[id] = true
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	// On PostgreSQL first lock every starred undeleted row in
	// ascending Id order — the same lock order batch star/unstar
	// uses (review M2), so concurrent featured writes serialize
	// instead of deadlocking; SQLite's single writer already
	// serializes. The load below then reads a stable channel.
	if a.db.pg {
		lockRows, err := tx.Query(`SELECT l."Id" FROM "Links" l WHERE l."IsStarred" = ` + a.db.True() + ` AND l."IsDeleted" = ` + a.db.False() + ` ORDER BY l."Id" FOR UPDATE OF l`)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		for lockRows.Next() {
			var id int
			if err := lockRows.Scan(&id); err != nil {
				lockRows.Close()
				writeInternalErr(w, err)
				return
			}
		}
		lockRows.Close()
		if err := lockRows.Err(); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	// Load the global featured order: every starred undeleted row,
	// site-hidden-library rows included so they keep their slots
	// (review L1), each with its current StarredSort (to write only
	// changed rows, review M4) and whether it is in the admin scope
	// a submitted id must belong to.
	orderBy, _ := featuredOrderBy(LinkQuery{StarredOnly: true})
	rows, err := tx.Query(`SELECT l."Id", l."StarredSort", ` + a.db.siteVisibleLinkCond("l") + ` FROM "Links" l WHERE l."IsStarred" = ` + a.db.True() + ` AND l."IsDeleted" = ` + a.db.False() + orderBy)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	var global []int
	curSort := map[int]int{}
	eligible := map[int]bool{}
	for rows.Next() {
		var id, sortVal int
		var siteVisible any
		if err := rows.Scan(&id, &sortVal, &siteVisible); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		global = append(global, id)
		curSort[id] = sortVal
		if scanBool(siteVisible) {
			eligible[id] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}
	for _, id := range dto.IDs {
		if !eligible[id] {
			writeErr(w, http.StatusConflict, "精选列表已变化，请刷新后重试")
			return
		}
	}
	// Merge: listed ids take the slots they already occupy, in the
	// submitted relative order; unlisted rows do not move.
	merged := append([]int(nil), global...)
	next := 0
	for i, id := range merged {
		if seen[id] {
			merged[i] = dto.IDs[next]
			next++
		}
	}
	// Renumber 1..N but write only rows whose StarredSort actually
	// changes (review M4): swapping neighbours in an already
	// renumbered channel writes two rows, not the whole channel.
	// Chunked CASE updates (the channel can exceed the per-request
	// id cap; only the submitted list is capped).
	type sortWrite struct {
		id      int
		sortVal int
	}
	var changed []sortWrite
	for i, id := range merged {
		if curSort[id] != i+1 {
			changed = append(changed, sortWrite{id: id, sortVal: i + 1})
		}
	}
	for start := 0; start < len(changed); start += 400 {
		end := min(start+400, len(changed))
		var sb strings.Builder
		sb.WriteString(`UPDATE "Links" SET "StarredSort" = CASE "Id"`)
		args := make([]any, 0, (end-start)*3)
		for i := start; i < end; i++ {
			sb.WriteString(` WHEN ? THEN ?`)
			args = append(args, changed[i].id, changed[i].sortVal)
		}
		sb.WriteString(` END WHERE "Id" IN (` + placeholders(end-start) + `) AND "IsStarred" = ` + a.db.True() + ` AND "IsDeleted" = ` + a.db.False())
		for i := start; i < end; i++ {
			args = append(args, changed[i].id)
		}
		if _, err := tx.Exec(a.db.Rebind(sb.String()), args...); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	// A no-op reorder (submitted order already in place and already
	// renumbered) writes nothing and leaves no audit row.
	if len(changed) > 0 {
		a.auditLog(r, auditLinkFeaturedOrd, "link", "", auditDetailf("精选手动排序 %d 条（频道共 %d 条，更新 %d 条）；%s", len(dto.IDs), len(merged), len(changed), auditIDListDetail(dto.IDs)))
	}
	writeOK(w, map[string]any{"affected": len(merged), "ordered": len(dto.IDs), "changed": len(changed)})
}

// handleSoftDelete DELETE /api/admin/links/{id}
func (a *App) handleSoftDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	var delTitle string
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title" FROM "Links" WHERE "Id" = ?`), id).Scan(&delTitle)
	undoRows := markUndoDeleted(a.snapshotUndoRows(a.db.sql, []int{id}, `"IsDeleted" = `+a.db.False()+` AND `+a.db.siteVisibleLinkCond(`"Links"`)))
	n, err := a.softDeleteLinks([]int{id})
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n == 0 {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	a.auditLog(r, auditLinkDelete, "link", auditID(id), "删除链接 "+delTitle)
	writeOK(w, map[string]any{"id": id, "isDeleted": true, "undo": a.issueUndo(r, "已删除 1 条", undoRows, true)})
}

func (a *App) handleBatchHidden(w http.ResponseWriter, r *http.Request) {
	var dto BatchIdsDto
	if err := decodeJSON(r, &dto, 8<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Cap BEFORE any snapshot/query work (four-checks 2026-12-19 #4):
	// the undo snapshot used to run first, so a multi-million-id
	// request amplified into chunked snapshot queries before the
	// 1000-id limit ever rejected it.
	if len(dto.IDs) > maxBatchIDs {
		writeErr(w, http.StatusBadRequest, "一次最多操作 1000 条链接")
		return
	}
	// Like the single toggle above: a manual batch hide/unhide clears the
	// Phase 3 auto-hide marker, so the rows are under manual control again.
	// Unhiding also resets the failure streak (fresh chance per row).
	// M2 (global logic 2026-12-10): pending submissions are skipped, not
	// flipped — unhiding one would publish unreviewed content. The skipped
	// count is reported so the admin knows why affected < selected.
	// Snapshot and write share one transaction under Id-ordered row
	// locks, so the undo snapshot is the true pre-operation state of
	// the eligible set (four-checks 2026-12-19 #5).
	affected := 0
	var undoRows []undoRow
	if len(dto.IDs) > 0 {
		tx, err := a.db.sql.Begin()
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		defer tx.Rollback()
		if err := a.lockLinkWriteOrder(tx); err != nil {
			writeInternalErr(w, err)
			return
		}
		if err := a.lockLinkRowsTx(tx, dto.IDs); err != nil {
			writeInternalErr(w, err)
			return
		}
		undoRows = markUndoHidden(a.snapshotUndoRows(tx, dto.IDs, `"IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1 AND `+a.db.siteVisibleLinkCond(`"Links"`)), dto.Hidden)
		batchHideSQL := `UPDATE "Links" SET ` + manualHiddenSetSQL(dto.Hidden) + ` WHERE "IsDeleted" = ` + a.db.False() + ` AND "SubmissionState" <> 1 AND ` + a.db.siteVisibleLinkCond(`"Links"`) + ` AND "Id" IN (` + placeholders(len(dto.IDs)) + `)`
		res, err := tx.Exec(a.db.Rebind(batchHideSQL), append([]any{a.db.BoolValue(dto.Hidden)}, intsToArgs(dto.IDs)...)...)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		n, _ := res.RowsAffected()
		affected = int(n)
		// Narrow the snapshot to rows that actually reached the
		// post-operation state inside this transaction.
		undoRows = a.filterUndoRowsHit(tx, undoRows)
		if err := tx.Commit(); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	var skippedPending int
	if len(dto.IDs) > 0 {
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "SubmissionState" = 1 AND "Id" IN (`+placeholders(len(dto.IDs))+`)`), intsToArgs(dto.IDs)...).Scan(&skippedPending); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	var skippedSiteHidden int
	if len(dto.IDs) > 0 {
		_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1 AND NOT `+a.db.siteVisibleLinkCond(`"Links"`)+` AND "Id" IN (`+placeholders(len(dto.IDs))+`)`), intsToArgs(dto.IDs)...).Scan(&skippedSiteHidden)
	}
	a.auditLog(r, auditLinkBatchEdit, "link", "", auditDetailf("批量设置隐藏=%v，影响 %d 条；%s", dto.Hidden, affected, auditIDListDetail(dto.IDs)))
	var undo any
	if affected > 0 {
		verb := "已隐藏"
		if !dto.Hidden {
			verb = "已显示"
		}
		undo = a.issueUndo(r, verb+" "+itoa(affected)+" 条", undoRows, false)
	}
	writeOK(w, map[string]any{"affected": affected, "hidden": dto.Hidden, "skippedPending": skippedPending, "skippedSiteHidden": skippedSiteHidden, "undo": undo})
}

func (a *App) handleBatchDelete(w http.ResponseWriter, r *http.Request) {
	var dto BatchIdsDto
	if err := decodeJSON(r, &dto, 8<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Cap BEFORE the undo snapshot (four-checks 2026-12-19 #4), same
	// as batch hide: softDeleteLinks enforced the limit only after
	// the snapshot had already amplified an oversized request.
	if len(dto.IDs) > maxBatchIDs {
		writeErr(w, http.StatusBadRequest, "一次最多删除 1000 项")
		return
	}
	undoRows := markUndoDeleted(a.snapshotUndoRows(a.db.sql, dto.IDs, `"IsDeleted" = `+a.db.False()+` AND `+a.db.siteVisibleLinkCond(`"Links"`)))
	affected, err := a.softDeleteLinks(dto.IDs)
	if err != nil {
		if errors.Is(err, errBatchTooLarge) {
			writeErr(w, http.StatusBadRequest, "一次最多删除 1000 项")
			return
		}
		writeInternalErr(w, err)
		return
	}
	if affected > 0 {
		// Narrow the snapshot to rows that actually reached the
		// deleted post-state; the undo-time CAS is the final guard.
		undoRows = a.filterUndoRowsHit(a.db.sql, undoRows)
	}
	var skippedSiteHidden int
	if len(dto.IDs) > 0 {
		_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND NOT `+a.db.siteVisibleLinkCond(`"Links"`)+` AND "Id" IN (`+placeholders(len(dto.IDs))+`)`), intsToArgs(dto.IDs)...).Scan(&skippedSiteHidden)
	}
	a.auditLog(r, auditLinkBatchDelete, "link", "", auditDetailf("批量删除链接 %d 条；%s", affected, auditIDListDetail(dto.IDs)))
	var undo any
	if affected > 0 {
		undo = a.issueUndo(r, "已删除 "+itoa(affected)+" 条", undoRows, true)
	}
	writeOK(w, map[string]any{"affected": affected, "deleted": true, "skippedSiteHidden": skippedSiteHidden, "undo": undo})
}

// linkTextCaps is the single "field × cap" table for free-text link fields
// (runes, except the URL cap which is bytes, matching the admin URL check).
// The admin save path (overlongText below), the submission path
// (handlers_submit.go) and the import path (validateParsedLink in
// handlers_import.go) all read these numbers, so a cap changed here changes
// everywhere — do not re-declare the same numbers in those files.
//
// Granularity (L5, 2026-12-09 cleanup): group/platform are counted
// per atom everywhere — the admin path splits the stored comma-separated
// field first (overlongMultiText), exactly like submission/import do, so a
// value the submission path accepted can never be rejected by the admin
// save path for the same field. The alternative (a whole-field cap on top
// of the per-atom caps) was rejected: it would reintroduce the same
// two-definitions problem at a different threshold. Every other field is
// a single value and keeps its whole-field cap.
const (
	linkCapTitle       = 200  // whole title
	linkCapSummary     = 2000 // whole summary
	linkCapRemark      = 2000 // whole remark
	linkCapMemoryPoint = 500  // whole memory point / internal note (admin-only)
	linkCapGroup       = 200  // admin: whole field; submit/import: each atom
	linkCapPlatform    = 200  // admin: whole field; submit/import: each atom
	linkCapLinkType    = 200  // whole link type (single value)
	linkCapVersion     = 100
	linkCapExtractCode = 100
	linkCapExpireAt    = 100
	linkCapURLBytes    = 2000 // bytes, not runes
)

// textLimit caps one free-text field at save time (runes, like
// normalizeCategoryName's 200-rune cap). A nil value means "not supplied".
type textLimit struct {
	label string
	val   *string
	max   int
}

// overlongText returns an error message when any supplied field exceeds its
// cap, or "" when all are within limits.
func overlongText(fields []textLimit) string {
	for _, f := range fields {
		if f.val != nil && len([]rune(*f.val)) > f.max {
			return f.label + "不能超过 " + itoa(f.max) + " 个字符"
		}
	}
	return ""
}

// overlongMultiText is overlongText for comma-separated multi-value fields
// (group/platform): each atom is capped, not the joined field (L5). A
// submission may store "atom,atom" up to 3 atoms of 200 runes each; the
// admin save path must accept the same values it could not have rejected
// at submission time.
func overlongMultiText(label string, val *string, max int) string {
	if val == nil {
		return ""
	}
	for _, atom := range splitMultiValue(*val) {
		if len([]rune(atom)) > max {
			return label + "单个值不能超过 " + itoa(max) + " 个字符"
		}
	}
	return ""
}

// autoHiddenMatchSQL is the Phase 3 predicate for "this row is an
// auto-hidden failed link matching the given first URL" (D1). The 409
// prompt in handleCreateLink and replaceLinkRow's re-validation share
// this text: if the match rule ever changes, both must move together.
const autoHiddenMatchSQL = `"AutoHiddenAt" IS NOT NULL AND ("Url" = ? OR "Id" IN (SELECT "LinkId" FROM "LinkUrls" WHERE "Url" = ?))`

// manualHiddenSetSQL is the SET fragment for a manual visibility change
// (D2): the single toggle, the batch toggle and the edit path share the
// rule — clear the Phase 3 auto-hide marker, so a later healthy probe
// does not undo the admin's own choice; unhiding also resets the
// failure streak (fresh chance: 3 new failures to re-hide).
func manualHiddenSetSQL(hidden bool) string {
	if hidden {
		return `"IsHidden" = ?, "AutoHiddenAt" = NULL`
	}
	return `"IsHidden" = ?, "AutoHiddenAt" = NULL, "CheckFailStreak" = 0`
}

// handleCreateLink POST /api/admin/links
func (a *App) handleCreateLink(w http.ResponseWriter, r *http.Request) {
	var dto LinkCreateRequest
	if err := decodeJSON(r, &dto, 2<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	dto.MemoryPoint = trimMemoryPointPtr(dto.MemoryPoint)
	if strings.TrimSpace(dto.Title) == "" && strings.TrimSpace(dto.URL) == "" {
		writeErr(w, http.StatusBadRequest, "标题和链接至少填一项")
		return
	}
	if len(dto.URL) > linkCapURLBytes {
		writeErr(w, http.StatusBadRequest, "链接过长")
		return
	}
	// Free-text length caps: without these only the 2MB body cap stands
	// between a pasted essay and the Title column.
	if msg := overlongText([]textLimit{
		{"标题", &dto.Title, linkCapTitle},
		{"摘要", dto.Summary, linkCapSummary},
		{"备注", dto.Remark, linkCapRemark},
		{"记忆点/内部备注", dto.MemoryPoint, linkCapMemoryPoint},
		{"链接形式", dto.LinkType, linkCapLinkType},
		{"版本", dto.Version, linkCapVersion},
		{"提取码", dto.ExtractCode, linkCapExtractCode},
		{"有效期", dto.ExpireAt, linkCapExpireAt},
	}); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	// L5: group/platform are multi-value fields — cap each atom, not the
	// joined field (see overlongMultiText).
	if msg := overlongMultiText("分组", dto.GroupName, linkCapGroup); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	if msg := overlongMultiText("平台", dto.Platform, linkCapPlatform); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	// LinkType is a single-value field: a comma inside it would be read as a
	// separator by the multi-value matching, so it is rejected like
	// normalizeCategoryName rejects commas in dictionary names. (GroupName /
	// Platform are multi-value fields where commas are the separator.)
	if dto.LinkType != nil && strings.Contains(*dto.LinkType, ",") {
		writeErr(w, http.StatusBadRequest, "链接形式不能包含英文逗号")
		return
	}
	libID, err := a.db.resolveLibraryID(dto.LibraryID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if libID == nil {
		writeErr(w, http.StatusBadRequest, "发布库不存在")
		return
	}
	maxSort, err := a.db.maxSortOrder(*libID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}

	urlText, err := sanitizeMultilineURL(dto.URL)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	firstURL := urlText
	if lines := splitLines(urlText); len(lines) > 0 {
		firstURL = lines[0]
	}
	title := dto.Title
	if strings.TrimSpace(title) == "" {
		title = fallbackTitle(firstURL)
	}
	linkType := nz(ptrStr(dto.LinkType), "普通网址")
	groupName := nz(ptrStr(dto.GroupName), "未分类")
	// Shared collection caps (tags/sub-links/URL lines/group/platform
	// atoms, deduped counts) — the same set edit, review-edit, the
	// 409 replace below and import enforce. Explicit 400, never
	// silent truncation (replaceSubLinks would otherwise drop the
	// overflow quietly).
	if msg := collectionCapViolation(dto.Tags, dto.SubLinks, urlText, groupName, ptrStr(dto.Platform)); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}

	// Phase 3 replace prompt: adding a URL that already exists as an
	// auto-hidden failed link must not silently create a duplicate row.
	// The first call comes back 409 auto_hidden_exists and the frontend
	// asks whether to replace the old row with the new content; a
	// confirmed resend carries ReplaceID naming that row. The match is
	// scoped to this library (same scope as the import dedup, P2-5): the
	// same URL may legitimately live in two libraries, and a replace
	// here must only ever touch a row in the library being added to.
	// Rows with no library (NULL, pre-library legacy rows) match any
	// library: they are unassigned, and replacing one moves it into the
	// library chosen here.
	var autoHiddenID int
	var autoHiddenTitle string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id", "Title" FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND ("LibraryId" = ? OR "LibraryId" IS NULL) AND `+autoHiddenMatchSQL+` ORDER BY "Id" LIMIT 1`), *libID, firstURL, firstURL).Scan(&autoHiddenID, &autoHiddenTitle); err != nil && err != sql.ErrNoRows {
		writeInternalErr(w, err)
		return
	}
	if dto.ReplaceID == nil {
		if autoHiddenID != 0 {
			// existingId is what the frontend resends as replaceId on
			// confirm; the message already names the old title.
			writeJSON(w, http.StatusConflict, map[string]any{"message": "该链接因多次检测失效已被自动隐藏（「" + autoHiddenTitle + "」），是否用新内容替换它？", "code": "auto_hidden_exists", "existingId": autoHiddenID})
			return
		}
	} else if *dto.ReplaceID != autoHiddenID {
		// The prompt named a different row (stale form, or the row
		// recovered, was deleted or was edited since): refuse rather
		// than replace a row the admin never saw.
		writeErr(w, http.StatusBadRequest, "该链接不是可替换的自动隐藏链接，请刷新后重试")
		return
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	// Global lock order (Links, LinkTags, then dictionary/library rows):
	// taken before the library row lock and ensureLinkCategories so a
	// concurrent category write can only wait, never deadlock.
	if err := a.lockLinkWriteOrder(tx); err != nil {
		writeInternalErr(w, err)
		return
	}

	// Re-check the target inside the transaction (locking its row on PG):
	// a library hidden between resolve and write must not receive the row.
	if ok, err := a.db.lockVisibleLibraryQ(tx, *libID); err != nil {
		writeInternalErr(w, err)
		return
	} else if !ok {
		writeErr(w, http.StatusBadRequest, "发布库不存在或已全站隐藏")
		return
	}

	// Normalize the category spellings to the dictionary before writing the
	// row: the row must carry "Web" when the dictionary already has it, not
	// the "web" the user typed.
	canon, err := a.ensureLinkCategories(tx, linkType, groupName, ptrStr(dto.Platform))
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	linkType, groupName = canon.linkType, canon.groupName
	platform := dto.Platform
	if platform != nil {
		p := canon.platform
		platform = &p
	}

	var storedIcon string
	newID := 0
	if dto.ReplaceID != nil {
		icon, err := a.replaceLinkRow(tx, *dto.ReplaceID, replaceLinkInput{
			LinkType: linkType, GroupName: groupName, Title: title, URL: urlText,
			ExtractCode: dto.ExtractCode, ExpireAt: dto.ExpireAt, Platform: platform,
			Version: dto.Version, Remark: dto.Remark, Summary: dto.Summary, MemoryPoint: dto.MemoryPoint,
			LibraryID: libID, Tags: dto.Tags, SubLinks: dto.SubLinks,
		})
		if err != nil {
			if err == sql.ErrNoRows {
				writeErr(w, http.StatusBadRequest, "该链接不是可替换的自动隐藏链接，请刷新后重试")
			} else {
				writeInternalErr(w, err)
			}
			return
		}
		storedIcon = icon
		newID = *dto.ReplaceID
	} else {
		var err error
		newID, err = a.insertLink(tx, &Link{
			SortOrder: maxSort + 1, LinkType: linkType, GroupName: groupName, Title: title, URL: urlText,
			ExtractCode: dto.ExtractCode, ExpireAt: dto.ExpireAt, Platform: platform, Version: dto.Version,
			Remark: dto.Remark, Summary: dto.Summary, MemoryPoint: ptrStr(dto.MemoryPoint), ImportSource: ImportManual, LibraryID: libID,
		})
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		// Fresh rows have no LinkUrls yet, so the DELETE inside
		// writeLinkDetails is a no-op here; the helper keeps the create
		// and replace paths writing the same detail set (D3).
		if err := a.writeLinkDetails(tx, newID, urlText, dto.Tags, dto.SubLinks); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	// Icon resolution needs the public internet and must not slow the save down; the
	// row exists now, so the goroutine can fill IconUrl whenever the site answers.
	// A replaced row keeps its icon (the main address is unchanged); only
	// resolve again when it never had one.
	if dto.ReplaceID == nil || strings.TrimSpace(storedIcon) == "" {
		a.refreshLinkIcon(newID, urlText)
	}
	createDetail := "新建链接 " + title
	if dto.ReplaceID != nil {
		createDetail = "替换自动隐藏链接 " + title
	}
	a.auditLog(r, auditLinkCreate, "link", auditID(newID), createDetail)
	// G2: variant hint only — the row was created as usual. Same
	// scope as the 409 check (this library + NULL-library legacy).
	resp := map[string]any{"id": newID}
	if hints, total := a.findSuspectedDuplicates(firstURL, suspectedScope{
		LibraryID: libID, IncludeNull: true, ExcludeID: newID,
	}); total > 0 {
		for i := range hints {
			hints[i].Title = title
			hints[i].URL = stripUserinfo(firstURL)
		}
		resp["suspectedDuplicates"] = hints
		resp["suspectedDuplicateCount"] = total
		// The exact match is not necessarily first (hints sort by
		// Id); scan for any exact hit before wording the message.
		exact := -1
		for i := range hints {
			if hints[i].Exact {
				exact = i
				break
			}
		}
		if exact >= 0 {
			resp["message"] = "已保存；提示：仓库里已有相同链接「" + hints[exact].ExistingTitle + "」" + hints[exact].ExistingURL + "（未拦截，可自行去重）"
		} else {
			resp["message"] = "已保存" + suspectedNote(total) + "：与「" + hints[0].ExistingTitle + "」" + hints[0].ExistingURL + " 疑似同一链接"
		}
	}
	writeOK(w, resp)
}

// handleUpdateLink PUT /api/admin/links/{id}
//
// Lock order is the global one: library rows (Id order) -> link row ->
// dictionary (ensureLinkCategories/replaceTags), after
// lockLinkWriteOrder's table locks. The current/target library ids are
// read without locks first, both library rows are locked in Id order,
// then the link row is locked and LibraryId/SubmissionState re-checked
// against the unlocked read; a change rolls back and retries a bounded
// number of times, so a concurrent move/review/delete serializes
// instead of deadlocking against a library-first writer or surfacing
// as a 500.
func (a *App) handleUpdateLink(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	var dto LinkUpdateRequest
	if err := decodeJSON(r, &dto, 2<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Trim before the cap check, the audit change comparison and the
	// UPDATE, so all three see the value that will actually be stored.
	dto.MemoryPoint = trimMemoryPointPtr(dto.MemoryPoint)
	if dto.URL != nil && len(strings.TrimSpace(*dto.URL)) > linkCapURLBytes {
		writeErr(w, http.StatusBadRequest, "链接过长")
		return
	}
	if msg := overlongText([]textLimit{
		{"标题", dto.Title, linkCapTitle},
		{"摘要", dto.Summary, linkCapSummary},
		{"备注", dto.Remark, linkCapRemark},
		{"记忆点/内部备注", dto.MemoryPoint, linkCapMemoryPoint},
		{"链接形式", dto.LinkType, linkCapLinkType},
		{"版本", dto.Version, linkCapVersion},
		{"提取码", dto.ExtractCode, linkCapExtractCode},
		{"有效期", dto.ExpireAt, linkCapExpireAt},
	}); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	// L5: group/platform are multi-value fields — cap each atom, not the
	// joined field (see overlongMultiText).
	if msg := overlongMultiText("分组", dto.GroupName, linkCapGroup); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	if msg := overlongMultiText("平台", dto.Platform, linkCapPlatform); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	// LinkType is a single-value field: a comma inside it would be read as a
	// separator by the multi-value matching, so it is rejected like
	// normalizeCategoryName rejects commas in dictionary names.
	if dto.LinkType != nil && strings.Contains(*dto.LinkType, ",") {
		writeErr(w, http.StatusBadRequest, "链接形式不能包含英文逗号")
		return
	}
	// Shared collection caps for the supplied fields only (an edit that
	// does not touch tags must not fail on legacy over-cap tags): the
	// same deduped-count set create/import/replace enforce, explicit
	// 400. This is also the review-edit path for pending submissions.
	if dto.Tags != nil {
		if msg := tagCapViolation(dto.Tags); msg != "" {
			writeErr(w, http.StatusBadRequest, msg)
			return
		}
	}
	if dto.SubLinks != nil {
		if msg := subLinkCapViolation(*dto.SubLinks); msg != "" {
			writeErr(w, http.StatusBadRequest, msg)
			return
		}
	}
	if dto.URL != nil {
		if msg := urlLineCapViolation(*dto.URL); msg != "" {
			writeErr(w, http.StatusBadRequest, msg)
			return
		}
	}
	if dto.GroupName != nil {
		if msg := atomCapViolation("分组", *dto.GroupName, maxImportGroupAtoms, linkCapGroup); msg != "" {
			writeErr(w, http.StatusBadRequest, msg)
			return
		}
	}
	if dto.Platform != nil {
		if msg := atomCapViolation("平台", *dto.Platform, maxImportPlatformAtoms, linkCapPlatform); msg != "" {
			writeErr(w, http.StatusBadRequest, msg)
			return
		}
	}

	for attempt := 0; attempt < 5; attempt++ {
		if a.updateLinkOnce(w, r, id, dto) {
			return
		}
	}
	writeErr(w, http.StatusConflict, "链接正在被其他操作修改，请刷新后重试")
}

// updateLinkOnce is one attempt of handleUpdateLink. It returns true
// when the response has been written (success or a definitive error)
// and false when the row changed under the locks and the caller should
// retry with a fresh unlocked read.
func (a *App) updateLinkOnce(w http.ResponseWriter, r *http.Request, id int, dto LinkUpdateRequest) bool {
	// Unlocked pre-read: which library rows to lock, and the state the
	// locked re-check must still see.
	var preLibID sql.NullInt64
	var preSubState int
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "LibraryId", "SubmissionState" FROM "Links" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()+` AND ("SubmissionState" = 1 OR `+a.db.siteVisibleLinkCond(`"Links"`)+`)`), id).
		Scan(&preLibID, &preSubState)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return true
	}
	if err != nil {
		writeInternalErr(w, err)
		return true
	}
	// Resolve the move target (if any) before locking. Naming the
	// pending submission's current library is a no-op keep, not a move.
	var targetLibID *int
	if dto.LibraryID != nil && !(preSubState == SubmissionPending && preLibID.Valid && int64(*dto.LibraryID) == preLibID.Int64) {
		resolved, err := a.db.resolveLibraryID(dto.LibraryID)
		if err != nil {
			writeInternalErr(w, err)
			return true
		}
		if resolved == nil {
			writeErr(w, http.StatusBadRequest, "发布库不存在")
			return true
		}
		targetLibID = resolved
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return true
	}
	defer tx.Rollback()
	if err := a.lockLinkWriteOrder(tx); err != nil {
		writeInternalErr(w, err)
		return true
	}
	// Lock current + target library rows in Id order.
	libIDs := map[int]bool{}
	if preLibID.Valid {
		libIDs[int(preLibID.Int64)] = true
	}
	if targetLibID != nil {
		libIDs[*targetLibID] = true
	}
	sortedLibIDs := make([]int, 0, len(libIDs))
	for libID := range libIDs {
		sortedLibIDs = append(sortedLibIDs, libID)
	}
	sort.Ints(sortedLibIDs)
	type libState struct{ exists, deleted, hidden bool }
	libStates := map[int]libState{}
	for _, libID := range sortedLibIDs {
		libQuery := `SELECT "IsDeleted", "IsSiteHidden" FROM "PublishLibraries" WHERE "Id" = ?`
		if a.db.pg {
			libQuery += ` FOR UPDATE`
		}
		var deleted, hidden any
		err := tx.QueryRow(a.db.Rebind(libQuery), libID).Scan(&deleted, &hidden)
		if err == sql.ErrNoRows {
			libStates[libID] = libState{}
			continue
		}
		if err != nil {
			writeInternalErr(w, err)
			return true
		}
		libStates[libID] = libState{exists: true, deleted: scanBool(deleted), hidden: scanBool(hidden)}
	}
	// Then the link row itself. The editable columns ride along so the
	// audit detail can name the fields that actually changed (field names
	// only — values are compared here and never written to the audit log).
	var storedURL, storedIcon sql.NullString
	var storedTitle, storedLinkType, storedGroup, storedPlatform sql.NullString
	var storedVersion, storedExtract, storedExpire, storedRemark, storedSummary, storedMemoryPoint sql.NullString
	var storedHiddenRaw any
	var storedAutoHiddenRaw any
	var storedManualOkAtRaw, storedCheckFailedAtRaw any
	var storedCheckStatus, storedCheckSource string
	var storedCheckStreak int
	var storedSubState int
	var storedLibID sql.NullInt64
	storedQuery := `SELECT "Url", COALESCE("IconUrl", ''), "AutoHiddenAt", "SubmissionState", "LibraryId",
		"Title", "LinkType", "GroupName", "Platform", "Version", "ExtractCode", "ExpireAt", "Remark", "Summary", "MemoryPoint", "IsHidden",
		"ManualOkAt", "CheckStatus", "CheckSource", "CheckFailStreak", "CheckFailedAt"
		FROM "Links" WHERE "Id" = ? AND "IsDeleted" = ` + a.db.False()
	if a.db.pg {
		storedQuery += ` FOR UPDATE`
	}
	if err := tx.QueryRow(a.db.Rebind(storedQuery), id).
		Scan(&storedURL, &storedIcon, &storedAutoHiddenRaw, &storedSubState, &storedLibID,
			&storedTitle, &storedLinkType, &storedGroup, &storedPlatform, &storedVersion,
			&storedExtract, &storedExpire, &storedRemark, &storedSummary, &storedMemoryPoint, &storedHiddenRaw,
			&storedManualOkAtRaw, &storedCheckStatus, &storedCheckSource, &storedCheckStreak, &storedCheckFailedAtRaw); err != nil {
		if err == sql.ErrNoRows {
			// Deleted concurrently (or never existed): 404, not 500.
			writeErr(w, http.StatusNotFound, "链接不存在")
			return true
		}
		writeInternalErr(w, err)
		return true
	}
	// Re-check against the unlocked read: a concurrent move or review
	// means the locked library set may be wrong — roll back, retry.
	if storedSubState != preSubState || storedLibID.Valid != preLibID.Valid ||
		(storedLibID.Valid && storedLibID.Int64 != preLibID.Int64) {
		return false
	}
	storedAutoHidden := scanTime(storedAutoHiddenRaw)
	curLibHidden := false
	if storedLibID.Valid {
		curLibHidden = libStates[int(storedLibID.Int64)].hidden
	}
	if storedSubState != SubmissionPending && curLibHidden {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return true
	}
	if storedSubState == SubmissionPending && dto.IsHidden != nil {
		// Pending rows share IsHidden with the review state; flipping it
		// here would corrupt the review queue.
		writeErr(w, http.StatusBadRequest, "待审核链接不能修改隐藏状态，请先完成审核")
		return true
	}
	if dto.LibraryID != nil && storedSubState == SubmissionPending &&
		!(storedLibID.Valid && int64(*dto.LibraryID) == storedLibID.Int64) {
		// A pending submission keeps the library it was submitted to until
		// review decides it; moving it via the edit form would bypass the
		// review queue's library accounting. Naming the current library
		// (the review edit form does) stays a no-op.
		writeErr(w, http.StatusBadRequest, "待审核链接不能更改发布库，请先完成审核")
		return true
	}
	if targetLibID != nil {
		// Target visibility was read under its row lock above: a hide
		// committing concurrently either landed before that read or
		// waits for this edit.
		if st := libStates[*targetLibID]; !st.exists || st.deleted || st.hidden {
			writeErr(w, http.StatusBadRequest, "发布库不存在或已全站隐藏")
			return true
		}
		if storedLibID.Valid && int64(*targetLibID) == storedLibID.Int64 && storedSubState == SubmissionPending {
			targetLibID = nil // naming the current library: keep, even if hidden
		}
	}

	// Same normalization as create: the row stores the dictionary spelling,
	// so saving "web" over a "Web" dictionary does not leave a case variant
	// behind on the row. Dictionary writes come last in the lock order.
	canon, err := a.ensureLinkCategories(tx, ptrStr(dto.LinkType), ptrStr(dto.GroupName), ptrStr(dto.Platform))
	if err != nil {
		writeInternalErr(w, err)
		return true
	}

	// Audit changed-field names: supplied fields whose normalized new
	// value differs from the stored one. Best-effort for tags/sub-links
	// (a failed read marks the field changed rather than failing the edit).
	changedSet := map[string]bool{}
	markChanged := func(name string, changed bool) {
		if changed {
			changedSet[name] = true
		}
	}
	if targetLibID != nil {
		markChanged("发布库", !storedLibID.Valid || int64(*targetLibID) != storedLibID.Int64)
	}
	if dto.Title != nil {
		markChanged("标题", strings.TrimSpace(*dto.Title) != storedTitle.String)
	}
	if dto.LinkType != nil {
		markChanged("链接形式", canon.linkType != storedLinkType.String)
	}
	if dto.GroupName != nil {
		markChanged("分组", canon.groupName != storedGroup.String)
	}
	if dto.Platform != nil {
		markChanged("平台", canon.platform != storedPlatform.String)
	}
	if dto.Version != nil {
		markChanged("版本", *dto.Version != storedVersion.String)
	}
	if dto.ExtractCode != nil {
		markChanged("提取码", *dto.ExtractCode != storedExtract.String)
	}
	if dto.ExpireAt != nil {
		markChanged("有效期", *dto.ExpireAt != storedExpire.String)
	}
	if dto.Remark != nil {
		markChanged("备注", *dto.Remark != storedRemark.String)
	}
	if dto.Summary != nil {
		markChanged("摘要", *dto.Summary != storedSummary.String)
	}
	if dto.MemoryPoint != nil {
		// Field name only, like every other entry: the note itself
		// never lands in the audit log.
		markChanged("记忆点", *dto.MemoryPoint != storedMemoryPoint.String)
	}
	if dto.IsHidden != nil {
		markChanged("隐藏状态", *dto.IsHidden != scanBool(storedHiddenRaw))
	}
	if dto.Tags != nil {
		markChanged("标签", a.auditTagsChanged(tx, id, dto.Tags))
	}
	if dto.SubLinks != nil {
		markChanged("附属链接", a.auditSubLinksChanged(tx, id, *dto.SubLinks))
	}

	sets := []string{}
	args := []any{}
	setIndex := map[string]int{}
	// add records one column assignment; adding the same column again
	// replaces the earlier value instead of emitting a duplicate SET
	// assignment (PostgreSQL rejects those outright). The URL-change
	// clear, the visibility change and the manual-ok switch below all
	// touch overlapping columns, and the last writer — in the order
	// the blocks run — is the intended winner.
	add := func(col string, v any) {
		if i, ok := setIndex[col]; ok {
			args[i] = v
			return
		}
		setIndex[col] = len(sets)
		sets = append(sets, `"`+col+`" = ?`)
		args = append(args, v)
	}
	// finalURL tracks what the row will point at after this update, so the icon can
	// be resolved against exactly that address.
	finalURL := storedURL.String
	iconStale := false
	urlChanged := false
	if targetLibID != nil {
		add("LibraryId", *targetLibID)
	}
	if dto.Title != nil {
		add("Title", strings.TrimSpace(*dto.Title))
	}
	if dto.LinkType != nil {
		add("LinkType", canon.linkType)
	}
	if dto.GroupName != nil {
		add("GroupName", canon.groupName)
	}
	if dto.Platform != nil {
		add("Platform", canon.platform)
	}
	if dto.Version != nil {
		add("Version", *dto.Version)
	}
	if dto.ExtractCode != nil {
		add("ExtractCode", *dto.ExtractCode)
	}
	if dto.ExpireAt != nil {
		add("ExpireAt", *dto.ExpireAt)
	}
	if dto.Remark != nil {
		add("Remark", *dto.Remark)
	}
	if dto.Summary != nil {
		add("Summary", *dto.Summary)
	}
	if dto.MemoryPoint != nil {
		add("MemoryPoint", *dto.MemoryPoint)
	}
	if dto.IsHidden != nil {
		add("IsHidden", a.db.BoolValue(*dto.IsHidden))
		// Manual visibility change (same rule as the hide toggles): the
		// Phase 3 auto-hide marker is cleared, so a later healthy probe
		// does not undo the admin's own choice. Unhiding also resets
		// the failure streak (fresh chance: 3 new failures to re-hide).
		add("AutoHiddenAt", nil)
		if !*dto.IsHidden {
			add("CheckFailStreak", 0)
		}
	}
	if dto.URL != nil {
		u, err := sanitizeMultilineURL(*dto.URL)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return true
		}
		add("Url", u)
		finalURL = u
		markChanged("URL", u != storedURL.String)
		// A different host means the stored favicon belongs to the previous site:
		// clear it so the row shows the placeholder until the new icon arrives,
		// instead of displaying another site's logo next to this link.
		if !sameSite(storedURL.String, u) {
			add("IconUrl", "")
			iconStale = true
		}
		// M3: the probe state belongs to the old address. A new first URL
		// has never been probed, so the verdict, the streak and the digest
		// streak start are cleared — otherwise one more failure on a
		// never-probed address could auto-hide it. If the old address was
		// auto-hidden, the hide goes with it; a manual hide (marker NULL)
		// is the admin's own choice and stays, unless this same edit
		// explicitly changes visibility.
		if extractFirstURL(u) != extractFirstURL(storedURL.String) {
			urlChanged = true
			add("CheckStatus", "")
			// The manual-ok mark vouched for the OLD address, so it
			// goes with the probe state — unless this same edit
			// explicitly re-marks via ManualOk=true, handled after
			// this block (URL clear first, explicit switch second).
			add("ManualOkAt", nil)
			add("ManualOkBy", "")
			add("CheckSource", "")
			add("CheckHttp", 0)
			add("CheckError", "")
			add("CheckLatency", 0)
			add("CheckedAt", nil)
			add("CheckFailedAt", nil)
			add("CheckFailStreak", 0)
			add("CheckAi", "")
			add("CheckAiAt", nil)
			// Content baseline describes the old address too: drop
			// it so the next probe re-baselines without alerting.
			add("ContentBaseTitle", "")
			add("ContentBaseFinalUrl", "")
			add("ContentLastTitle", "")
			add("ContentLastFinalUrl", "")
			add("ContentChangedAt", nil)
			add("ContentChangeReason", "")
			if !storedAutoHidden.IsZero() {
				add("AutoHiddenAt", nil)
				if dto.IsHidden == nil {
					add("IsHidden", a.db.BoolValue(false))
				}
			}
		}
		if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "LinkUrls" WHERE "LinkId" = ?`), id); err != nil {
			writeInternalErr(w, err)
			return true
		}
		for i, one := range splitLines(u) {
			if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkUrls" ("LinkId","Url","SortOrder") VALUES (?,?,?)`), id, one, i); err != nil {
				writeInternalErr(w, err)
				return true
			}
		}
	}
	// Submission AI recognition archive: a manual edit of a submission
	// row supersedes the archived draft (手工为准）, so saving clears it
	// and a later approval cannot adopt over the edit — the same rule
	// the dialog applied to its in-memory stash. The exception is a
	// URL change: the archive stays and the detail endpoint marks it
	// stale （失效，提示重新识别） instead of silently vanishing.
	if storedSubState != 0 && !urlChanged {
		add("AiRecogJson", "")
		add("AiRecogAt", nil)
	}
	// Edit-form 人工可用 switch, applied after the URL-change clear
	// above so the explicit value wins over it: URL changed +
	// ManualOk=true re-marks the new address (fresh time/operator),
	// URL changed + ManualOk nil/false leaves the mark cleared.
	// Idempotent like the endpoints: switching on an already-marked
	// (and consistent) row keeps the original ManualOkAt/By, and
	// switching off a never-marked row is a no-op — it must not wipe
	// a real probe verdict back to unchecked just because the form
	// submitted the switch's off state.
	storedManual := scanManualOkState(storedManualOkAtRaw, storedCheckStatus, storedCheckSource,
		storedCheckStreak, storedCheckFailedAtRaw, storedAutoHiddenRaw, storedHiddenRaw)
	switch {
	case dto.ManualOk != nil && *dto.ManualOk:
		if urlChanged || storedManual.needsMark() {
			add("ManualOkAt", a.db.now())
			add("ManualOkBy", manualOkOperator(r))
			add("CheckStatus", checkOK)
			add("CheckSource", checkSourceManual)
			add("CheckFailStreak", 0)
			add("CheckFailedAt", nil)
			add("AutoHiddenAt", nil)
			add("CheckHttp", 0)
			add("CheckError", "")
			add("CheckLatency", 0)
			add("CheckAi", "")
			add("CheckAiAt", nil)
			// Unhide an auto-hidden row (the mark overrides the
			// probe's hide), even when the form echoes the row's
			// current IsHidden=true back: that echo is the auto-hide
			// itself, not a fresh manual-hide choice, and honouring
			// it would convert the grey link into a manual hide the
			// admin never asked for. A manual hide (AutoHiddenAt
			// NULL) is untouched, and hiding an already-marked row
			// still works — that edit takes the needsMark()=false
			// path above and never reaches this override.
			if !storedAutoHidden.IsZero() {
				add("IsHidden", a.db.BoolValue(false))
			}
			markChanged("人工可用", true)
		}
	case dto.ManualOk != nil && !*dto.ManualOk:
		if storedManual.needsClear() {
			add("ManualOkAt", nil)
			add("ManualOkBy", "")
			add("CheckStatus", "")
			add("CheckSource", "")
			add("CheckFailStreak", 0)
			add("CheckFailedAt", nil)
			add("CheckedAt", nil)
			add("CheckHttp", 0)
			add("CheckError", "")
			add("CheckLatency", 0)
			add("CheckAi", "")
			add("CheckAiAt", nil)
			markChanged("人工可用", true)
		}
	default:
		// No switch in this edit: a URL change already cleared the
		// mark above; name it in the audit detail when it did.
		if urlChanged && storedManual.needsClear() {
			markChanged("人工可用", true)
		}
	}
	if len(sets) > 0 {
		args = append(args, id, storedSubState)
		// Pin the state the edit was based on: not soft-deleted, and the
		// same SubmissionState (a review landing first must not be
		// overwritten by a stale edit form). The visibility predicate
		// stays as a second guard for the original library.
		res, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET `+strings.Join(sets, ", ")+` WHERE "Id" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()+` AND ("SubmissionState" = 1 OR `+a.db.siteVisibleLinkCond(`"Links"`)+`)`), args...)
		if err != nil {
			writeInternalErr(w, err)
			return true
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeErr(w, http.StatusNotFound, "链接不存在")
			return true
		}
	} else if storedSubState != SubmissionPending && curLibHidden {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return true
	}
	if dto.Tags != nil {
		if err := a.replaceTags(tx, id, dto.Tags); err != nil {
			writeInternalErr(w, err)
			return true
		}
		// L3 (global logic 2026-12-10): a pending row's tags live in
		// PendingTags until approval — applyPendingMetaQ overwrites LinkTags
		// with that snapshot. Keep the snapshot in sync with the admin's
		// edit here, or the edit is silently lost at approval time.
		if storedSubState == SubmissionPending {
			tagsJSON, _ := json.Marshal(dto.Tags)
			res, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "PendingTags" = ? WHERE "Id" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()), string(tagsJSON), id, SubmissionPending)
			if err != nil {
				writeInternalErr(w, err)
				return true
			}
			if n, _ := res.RowsAffected(); n == 0 {
				writeErr(w, http.StatusConflict, "这条投稿已被处理过了，请刷新后重试")
				return true
			}
		}
	}
	if dto.SubLinks != nil {
		if err := a.replaceSubLinks(tx, id, *dto.SubLinks); err != nil {
			writeInternalErr(w, err)
			return true
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return true
	}
	// Only resolve again when the address changed to a site we have no icon for; a
	// title/remark-only edit keeps the icon it already had (and stays offline).
	if dto.URL != nil && !curLibHidden && (iconStale || strings.TrimSpace(storedIcon.String) == "") {
		a.refreshLinkIcon(id, finalURL)
	}
	changedNames := []string{}
	for _, name := range []string{"发布库", "标题", "URL", "链接形式", "分组", "平台", "版本", "提取码", "有效期", "备注", "摘要", "记忆点", "标签", "附属链接", "隐藏状态", "人工可用"} {
		if changedSet[name] {
			changedNames = append(changedNames, name)
		}
	}
	a.auditLog(r, auditLinkUpdate, "link", auditID(id), "编辑链接；"+auditChangedDetail(changedNames))
	writeOK(w, map[string]string{"message": "已保存"})
	return true
}

// handleMoveLinks POST /api/admin/links/move
// parseMoveCopy validates the request prologue shared by move and copy: JSON body, a
// non-empty selection, a per-operation size cap, and an explicit target library (never
// silently falling back to the default library). When it returns false the response has
// already been written.
func (a *App) parseMoveCopy(w http.ResponseWriter, r *http.Request, limit int, limitMsg string) (MoveCopyLinksRequest, int, bool) {
	var req MoveCopyLinksRequest
	if err := decodeJSON(r, &req, 8<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return req, 0, false
	}
	if len(req.IDs) == 0 {
		writeErr(w, http.StatusBadRequest, "请先选择链接")
		return req, 0, false
	}
	if len(req.IDs) > limit {
		writeErr(w, http.StatusBadRequest, limitMsg)
		return req, 0, false
	}
	if req.TargetLibraryID <= 0 {
		writeErr(w, http.StatusBadRequest, "请选择目标发布库")
		return req, 0, false
	}
	target, err := a.db.resolveLibraryID(&req.TargetLibraryID)
	if err != nil {
		writeInternalErr(w, err)
		return req, 0, false
	}
	if target == nil {
		writeErr(w, http.StatusBadRequest, "目标发布库不存在")
		return req, 0, false
	}
	return req, *target, true
}

// handleMoveLinks POST /api/admin/links/move (reassigns LibraryId, appends at the end)
func (a *App) handleMoveLinks(w http.ResponseWriter, r *http.Request) {
	req, target, ok := a.parseMoveCopy(w, r, 500, "单次最多 500 条")
	if !ok {
		return
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	if err := a.lockLinkWriteOrder(tx); err != nil {
		writeInternalErr(w, err)
		return
	}
	if ok, err := a.db.lockVisibleLibraryQ(tx, target); err != nil {
		writeInternalErr(w, err)
		return
	} else if !ok {
		writeErr(w, http.StatusBadRequest, "目标发布库不存在或已全站隐藏")
		return
	}

	// Pending submissions are never moved: their library is decided at
	// review time. They are counted and reported, not silently dropped.
	var skippedPending, skippedSiteHidden int
	_ = tx.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "SubmissionState" = 1 AND "Id" IN (`+placeholders(len(req.IDs))+`)`), intsToArgs(req.IDs)...).Scan(&skippedPending)
	_ = tx.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1 AND NOT `+a.db.siteVisibleLinkCond(`"Links"`)+` AND "Id" IN (`+placeholders(len(req.IDs))+`)`), intsToArgs(req.IDs)...).Scan(&skippedSiteHidden)
	rows, err := tx.Query(a.db.Rebind(`SELECT "Id","LibraryId" FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1 AND `+a.db.siteVisibleLinkCond(`"Links"`)+` AND "Id" IN (`+placeholders(len(req.IDs))+`)`), intsToArgs(req.IDs)...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	var ids []int
	var moveIDs []int
	allInTarget := true
	for rows.Next() {
		var (
			id  int
			lib sql.NullInt64
		)
		if err := rows.Scan(&id, &lib); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		ids = append(ids, id)
		if !lib.Valid || int(lib.Int64) != target {
			allInTarget = false
			moveIDs = append(moveIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeInternalErr(w, err)
		return
	}
	rows.Close()
	if len(ids) == 0 {
		if skippedPending > 0 {
			writeOK(w, map[string]any{"moved": 0, "skippedPending": skippedPending, "skippedSiteHidden": skippedSiteHidden, "message": "待审核链接不能移动，请先完成审核"})
			return
		}
		writeErr(w, http.StatusBadRequest, "没有可移动的链接")
		return
	}
	if allInTarget {
		writeOK(w, map[string]any{"moved": 0, "skippedPending": skippedPending, "skippedSiteHidden": skippedSiteHidden, "message": "已全部在目标库中"})
		return
	}

	// P3-3 (global review 2026-12-10): only rows NOT already in the target
	// library are re-sorted — moving a mixed selection used to shuffle the
	// order of rows that were already there.
	undoRows := a.snapshotUndoRows(tx, moveIDs, `"IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1 AND `+a.db.siteVisibleLinkCond(`"Links"`))
	next := a.maxSortOrder(tx, target)
	sortByID := make(map[int]int, len(moveIDs))
	hitIDs := map[int]bool{}
	for _, id := range moveIDs {
		next++
		sortByID[id] = next
		res, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ?, "SortOrder" = ? WHERE "Id" = ?`), target, next, id)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if n, _ := res.RowsAffected(); n > 0 {
			hitIDs[id] = true
		}
	}
	// Field-level undo annotation + exact hit set (four-checks
	// 2026-12-19 #5): undo restores LibraryId/SortOrder only, and
	// only while the row still sits where this move put it.
	undoRows = filterUndoRows(markUndoMoved(undoRows, target, sortByID), hitIDs)
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditLinkMove, "library", auditID(target), auditDetailf("移动 %d 条链接到发布库 %d；%s", len(moveIDs), target, auditIDListDetail(moveIDs)))
	writeOK(w, map[string]any{"moved": len(moveIDs), "skippedPending": skippedPending, "skippedSiteHidden": skippedSiteHidden, "undo": a.issueUndo(r, "已移动 "+itoa(len(moveIDs))+" 条", undoRows, false)})
}

// handleCopyLinks POST /api/admin/links/copy (deep-copies URL / sub-links / tags)
func (a *App) handleCopyLinks(w http.ResponseWriter, r *http.Request) {
	req, target, ok := a.parseMoveCopy(w, r, 200, "单次最多复制 200 条")
	if !ok {
		return
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	if err := a.lockLinkWriteOrder(tx); err != nil {
		writeInternalErr(w, err)
		return
	}
	if ok, err := a.db.lockVisibleLibraryQ(tx, target); err != nil {
		writeInternalErr(w, err)
		return
	} else if !ok {
		writeErr(w, http.StatusBadRequest, "目标发布库不存在或已全站隐藏")
		return
	}

	// Pending submissions are never copied: the copy would be a normal
	// visible link, bypassing review entirely. Counted and reported.
	var skippedPending, skippedSiteHidden int
	_ = tx.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "SubmissionState" = 1 AND "Id" IN (`+placeholders(len(req.IDs))+`)`), intsToArgs(req.IDs)...).Scan(&skippedPending)
	_ = tx.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1 AND NOT `+a.db.siteVisibleLinkCond(`"Links"`)+` AND "Id" IN (`+placeholders(len(req.IDs))+`)`), intsToArgs(req.IDs)...).Scan(&skippedSiteHidden)
	// The manual-ok mark rides along with the copy: it vouches for the
	// URL, and the copy points at the same URL, so the endorsement
	// (ManualOkAt/By, pinned ok/manual via insertLink) carries over
	// instead of the copy starting life as a fresh probe failure.
	rows, err := tx.Query(a.db.Rebind(`SELECT "Id","SortOrder","LinkType","GroupName","Title","Url","ExtractCode","ExpireAt","Platform","Version","Remark","Summary","MemoryPoint","ImportSource","IsHidden","IsDeleted","ManualOkAt",COALESCE("ManualOkBy",'')
		FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1 AND `+a.db.siteVisibleLinkCond(`"Links"`)+` AND "Id" IN (`+placeholders(len(req.IDs))+`)`), intsToArgs(req.IDs)...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	var srcs []*Link
	for rows.Next() {
		var (
			l                                  Link
			importSource                       int
			extract, expire, platform, version sql.NullString
			remark, summary                    sql.NullString
			isHidden, isDeleted                any
			manualOkAtRaw                      any
		)
		if err := rows.Scan(&l.ID, &l.SortOrder, &l.LinkType, &l.GroupName, &l.Title, &l.URL,
			&extract, &expire, &platform, &version, &remark, &summary, &l.MemoryPoint, &importSource, &isHidden, &isDeleted, &manualOkAtRaw, &l.ManualOkBy); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		l.ExtractCode = nullableString(extract)
		l.ExpireAt = nullableString(expire)
		l.Platform = nullableString(platform)
		l.Version = nullableString(version)
		l.Remark = nullableString(remark)
		l.Summary = nullableString(summary)
		l.ImportSource = ImportSource(importSource)
		l.IsHidden = scanBool(isHidden)
		if tm := scanTime(manualOkAtRaw); !tm.IsZero() {
			l.ManualOkAt = &tm
		} else {
			l.ManualOkBy = ""
		}
		srcs = append(srcs, &l)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeInternalErr(w, err)
		return
	}
	rows.Close()
	if len(srcs) == 0 {
		if skippedPending > 0 {
			writeOK(w, map[string]any{"copied": 0, "skippedPending": skippedPending, "skippedSiteHidden": skippedSiteHidden, "message": "待审核链接不能复制，请先完成审核"})
			return
		}
		writeErr(w, http.StatusBadRequest, "没有可复制的链接")
		return
	}

	next := a.maxSortOrder(tx, target)
	var undoRows []undoRow
	for _, src := range srcs {
		next++
		cp := *src
		cp.SortOrder = next
		cp.LibraryID = &target
		newID, err := a.insertLink(tx, &cp)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		// Deep-copy URL / sub-links / tags
		if err := copyChildren(tx, src.ID, newID, a); err != nil {
			writeInternalErr(w, err)
			return
		}
		// Creation baseline for copy undo (four-checks 2026-12-19
		// #5): undo deletes the copy only while it still matches
		// this state — edited/starred/moved/clicked copies skip.
		targetID := target
		undoRows = append(undoRows, undoRow{ID: newID, DeleteCopy: true, copy: a.snapshotCopyBaseline(tx, newID), postLibraryID: &targetID})
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	srcIDs := make([]int, 0, len(srcs))
	for _, src := range srcs {
		srcIDs = append(srcIDs, src.ID)
	}
	a.auditLog(r, auditLinkCopy, "library", auditID(target), auditDetailf("复制 %d 条链接到发布库 %d；%s", len(srcs), target, auditIDListDetail(srcIDs)))
	writeOK(w, map[string]any{"copied": len(srcs), "skippedPending": skippedPending, "skippedSiteHidden": skippedSiteHidden, "undo": a.issueUndo(r, "已复制 "+itoa(len(srcs))+" 条", undoRows, false)})
}

// handleImportLinks POST /api/admin/import/links?libraryId=
func (a *App) handleImportLinks(w http.ResponseWriter, r *http.Request) {
	var items []LinkInfoDto
	if err := decodeJSON(r, &items, 16<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(items) == 0 {
		writeErr(w, http.StatusBadRequest, "没有可导入的链接")
		return
	}
	if len(items) > 500 {
		writeErr(w, http.StatusBadRequest, "单次最多导入 500 条")
		return
	}
	libID, err := a.db.resolveLibraryID(queryIntPtr(r, "libraryId"))
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if libID == nil {
		writeErr(w, http.StatusBadRequest, "发布库不存在")
		return
	}

	// P2-4: this endpoint used to insert straight past the dedup and the
	// Phase 3 replace rules, so an already auto-hidden URL could come back
	// as a visible duplicate. It now goes through importParsedLinks like
	// every other import: duplicates are skipped, auto-hidden matches are
	// returned as replaceable, and icons are resolved after commit.
	parsed := make([]*parsedLink, 0, len(items))
	for i, item := range items {
		urlText := ""
		if strings.TrimSpace(item.RawText) != "" {
			// RawText may also carry one link per line; extract line by line — can't take only the first line and drop the rest.
			var found []string
			for _, line := range splitLines(item.RawText) {
				if u := extractURL(line); u != "" {
					found = append(found, u)
				}
			}
			if len(found) > 0 {
				urlText = strings.Join(found, "\n")
			} else {
				urlText = strings.TrimSpace(item.RawText)
			}
		}
		if urlText == "" {
			urlText = strings.TrimSpace(item.URL)
		}
		firstURL := extractFirstURL(urlText)
		title := item.Title
		if strings.TrimSpace(title) == "" {
			title = fallbackTitle(firstURL)
		}
		parsed = append(parsed, &parsedLink{
			SortOrder: i + 1, LinkType: nz(item.LinkType, "普通网址"), GroupName: nz(item.GroupName, "未分类"),
			Title: title, URL: urlText, URLs: splitLines(urlText),
			Platform: strPtrOrNil(item.Platform), Summary: strPtrOrNil(item.Summary), Tags: item.Tags,
			MemoryPoint: strPtrOrNil(item.MemoryPoint),
		})
	}
	dryRun := dryRunRequested(r)
	var report ImportReport
	if dryRun {
		report = a.planParsedLinksReport(parsed, *libID, ImportAI)
	} else {
		report = a.importParsedLinksReport(parsed, *libID, ImportAI, nil, nil)
		a.auditLog(r, auditImportLinks, "library", auditID(*libID), auditDetailf("AI 接入导入 %d 条，跳过 %d 条，失败 %d 条", report.Imported, report.Skipped, report.Failed))
	}
	msg := fmt.Sprintf("已导入 %d 条，跳过重复 %d 条，失败 %d 条", report.Imported, report.Skipped, report.Failed) + suspectedNote(report.SuspectedDuplicateCount)
	if dryRun {
		msg = fmt.Sprintf("预演：将新增 %d 条，重复跳过 %d 条，失败 %d 条（尚未写入）；其中可替换自动隐藏 %d 条（导入后另行确认），疑似变体 %d 条（包含在将新增中）",
			report.Imported, report.Skipped, report.Failed, report.ReplaceableCount, report.SuspectedDuplicateCount)
	}
	writeOK(w, map[string]any{"dryRun": dryRun, "total": len(parsed), "imported": report.Imported, "skipped": report.Skipped, "failed": report.Failed, "replaceable": report.Replaceable, "replaceableCount": report.ReplaceableCount, "failures": report.Failures, "source": "AI接入",
		"suspectedDuplicates": report.SuspectedDuplicates, "suspectedDuplicateCount": report.SuspectedDuplicateCount,
		"message": msg})
}

// handleDedupe POST /api/admin/links/dedupe
func (a *App) handleDedupe(w http.ResponseWriter, r *http.Request) {
	var req DedupeRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	all := req.Scope == "all"
	cond := `"IsDeleted" = ` + a.db.False() + ` AND ` + a.db.siteVisibleLinkCond(`"Links"`)
	args := []any{}
	if !all {
		// Per-library dedupe must specify the library; otherwise no library filter would merge
		// same-URL links across libraries and wrongly delete links in other libraries.
		if req.LibraryID == nil || *req.LibraryID <= 0 {
			writeErr(w, http.StatusBadRequest, "请指定要去的发布库")
			return
		}
		if hidden, err := a.db.isSiteHiddenLibrary(*req.LibraryID); err != nil {
			writeInternalErr(w, err)
			return
		} else if hidden {
			writeErr(w, http.StatusBadRequest, "发布库不存在")
			return
		}
		cond += ` AND "LibraryId" = ?`
		args = append(args, *req.LibraryID)
	}
	// Pending submissions never take part in dedupe: they are not published
	// links yet, and deleting one here would silently discard a submission
	// the review queue still owns (its duplicate, if any, is for the
	// reviewer to reject). Count them for the report, then exclude them
	// from the candidate scan entirely.
	var pendingSkipped int
	if err := a.db.sql.QueryRow(a.db.Rebind(
		`SELECT COUNT(*) FROM "Links" WHERE `+cond+` AND "SubmissionState" = 1`), args...).Scan(&pendingSkipped); err != nil {
		writeInternalErr(w, err)
		return
	}
	pendingNote := ""
	if pendingSkipped > 0 {
		pendingNote = fmt.Sprintf("（另有 %d 条待审核投稿未参与去重）", pendingSkipped)
	}
	cond += ` AND "SubmissionState" <> 1`
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id","Url","Title","LibraryId" FROM "Links" WHERE `+cond), args...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	type row struct {
		id    int
		url   string
		title string
		lib   sql.NullInt64
	}
	var all_rows []row
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.id, &x.url, &x.title, &x.lib); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		all_rows = append(all_rows, x)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeInternalErr(w, err)
		return
	}
	rows.Close()

	groups := map[string][]row{}
	for _, x := range all_rows {
		// P3-1 (global review 2026-12-10): group by the FIRST URL — the
		// Links.Url column can hold several lines, and grouping on the whole
		// multi-line string never matches anything else. Same identity as
		// the import snapshot and the 409 check.
		key := normalizeURLKey(extractFirstURL(x.url))
		if key == "" {
			continue
		}
		if all {
			libKey := "0"
			if x.lib.Valid {
				libKey = itoa(int(x.lib.Int64))
			}
			key = libKey + "|" + key
		}
		groups[key] = append(groups[key], x)
	}

	// Field semantics:
	//   Groups     = number of groups with duplicates (not total group count)
	//   Duplicates = cleanable count (sum of count-1 per group)
	//   Kept       = number of groups retained (one entry kept per group)
	result := DedupeResult{Scanned: len(all_rows), PendingSkipped: pendingSkipped}
	var dupGroups [][]row
	for _, g := range groups {
		if len(g) > 1 {
			dupGroups = append(dupGroups, g)
		}
	}
	sort.Slice(dupGroups, func(i, j int) bool { return len(dupGroups[i]) > len(dupGroups[j]) })
	result.Groups = len(dupGroups)
	cleanable := 0
	for _, g := range dupGroups {
		cleanable += len(g) - 1
	}
	result.Duplicates = cleanable

	samples := make([]DedupeSampleDto, 0, min(8, len(dupGroups)))
	for i, g := range dupGroups {
		if i >= 8 {
			break
		}
		s := DedupeSampleDto{URL: g[0].url, Count: len(g)}
		for j, x := range g {
			if j >= 4 {
				break
			}
			s.Titles = append(s.Titles, x.title)
		}
		samples = append(samples, s)
	}
	result.Samples = samples

	toRemove := []int{}
	for _, g := range dupGroups {
		sort.Slice(g, func(i, j int) bool { return g[i].id < g[j].id })
		result.Kept++
		for _, x := range g[1:] {
			toRemove = append(toRemove, x.id)
		}
	}
	if req.DryRun {
		// Kept semantics stay consistent with actual execution: both mean "number of groups retained"
		result.Message = fmt.Sprintf("预览：扫描 %d 条，发现 %d 组重复，可清理 %d 条（保留 %d 条）%s", result.Scanned, result.Groups, result.Duplicates, result.Kept, pendingNote)
		writeOK(w, result)
		return
	}
	if len(toRemove) > 0 {
		// The delete UPDATE re-pins SubmissionState <> 1 (instead of the
		// shared softDeleteInChunks) so a row that entered pending review
		// between the scan and the delete still cannot be removed here.
		removed := 0
		for start := 0; start < len(toRemove); start += maxBatchIDs {
			end := min(start+maxBatchIDs, len(toRemove))
			n, err := a.execOnIDs(toRemove[start:end],
				`UPDATE "Links" SET "IsDeleted" = ? WHERE "IsDeleted" = `+a.db.False()+
					` AND "SubmissionState" <> 1 AND `+a.db.siteVisibleLinkCond(`"Links"`)+` AND "Id" IN (%s)`,
				a.db.BoolValue(true))
			if err != nil {
				writeInternalErr(w, err)
				return
			}
			removed += n
		}
		result.Removed = removed
	}
	if result.Removed > 0 {
		result.Message = fmt.Sprintf("去重完成：保留 %d 条，删除重复 %d 条%s", result.Kept, result.Removed, pendingNote)
		a.auditLog(r, auditLinkDedupe, "link", "", auditDetailf("去重删除重复链接 %d 条（保留 %d 组）", result.Removed, result.Kept))
	} else {
		result.Message = "没有发现重复链接" + pendingNote
	}
	writeOK(w, result)
}

func normalizeURLKey(u string) string {
	s := strings.ToLower(strings.TrimSpace(u))
	for len(s) > 1 && strings.HasSuffix(s, "/") {
		s = s[:len(s)-1]
	}
	return s
}

func intsToArgs(ids []int) []any {
	out := make([]any, len(ids))
	for i, v := range ids {
		out[i] = v
	}
	return out
}

// placeholders returns n comma-separated "?" markers for an IN (...) clause. Keeping it
// in one place means the seven batch queries cannot drift into different spellings.
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// trimMemoryPointPtr returns a trimmed copy of a memory-point pointer
// (nil stays nil): every write entry point (create, update, replace,
// import) stores the note trimmed, so a whitespace-only value can
// never land as a zombie that blocks the fill-only AI draft.
func trimMemoryPointPtr(p *string) *string {
	if p == nil {
		return nil
	}
	s := strings.TrimSpace(*p)
	return &s
}

func ptrStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func strPtrOrNil(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// itoa keeps the call sites that build strings by concatenation readable; the formatting
// itself is strconv's job (the previous hand-rolled loop mishandled math.MinInt).
func itoa(n int) string { return strconv.Itoa(n) }

// extractDomain extracts the host and strips www.
func extractDomain(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		if !strings.Contains(raw, "://") {
			if u2, err2 := url.Parse("http://" + raw); err2 == nil {
				u = u2
			}
		}
	}
	if u == nil || u.Host == "" {
		return ""
	}
	return strings.TrimPrefix(u.Host, "www.")
}

// fallbackTitle is the single empty-title fallback for every entry path
// (P3-5, global review 2026-12-10): the full first URL, then "(未命名)".
// A bare domain is NOT a title (1C M1) — it looks like a real title in the
// list but carries no information, so it must never stand in for one. This
// matches the submission path (full URL) and the Excel path (URL, then
// "(未命名)"). Note: the global logic review's appendix C kept the domain
// fallback for the recognition PREVIEW; it is changed here anyway, because
// the same value flows into storage on import — the preview and the stored
// title cannot be split at this function.
func fallbackTitle(url string) string {
	if u := strings.TrimSpace(extractFirstURL(url)); u != "" {
		return u
	}
	return "(未命名)"
}

var urlPattern = regexp.MustCompile(`(?i)(?:https?|ftp)://[^\s"'<>）】\]]+`)

func extractURL(text string) string {
	m := urlPattern.FindString(text)
	return m
}

// dangerousSchemes lists protocols browsers execute as script/data; once stored and
// rendered as an href, they become stored XSS. Blacklist rather than whitelist:
// the library legitimately stores custom protocols like magnet:, ed2k:, thunder:.
var dangerousSchemes = map[string]bool{
	"javascript": true, "vbscript": true, "data": true,
	"file": true, "about": true, "blob": true, "jar": true,
}

// sanitizeLinkURL rejects dangerous protocols; empty strings and relative paths pass through.
func sanitizeLinkURL(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return "", nil
	}
	// Strip all whitespace/control characters (C0/C1) that may precede the scheme,
	// preventing deformed bypasses like "\x01javascript:" or "java\tscript:" from evading scheme detection
	probe := strings.Map(func(r rune) rune {
		if r == ' ' || r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return -1
		}
		return r
	}, u)
	if i := strings.Index(probe, ":"); i > 0 {
		scheme := strings.ToLower(probe[:i])
		valid := true
		for _, c := range scheme {
			if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '+' && c != '-' && c != '.' {
				valid = false
				break
			}
		}
		if valid && dangerousSchemes[scheme] {
			return "", fmt.Errorf("不允许的链接协议：%s:", scheme)
		}
	}
	return u, nil
}

// sanitizeMultilineURL sanitizes a multi-line "链接" cell line by line.
// Checking only the first colon of the whole string would miss javascript:/data: on
// the second line, so every line must be checked.
func sanitizeMultilineURL(raw string) (string, error) {
	lines := splitLines(raw)
	if len(lines) == 0 {
		return "", nil
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		safe, err := sanitizeLinkURL(line)
		if err != nil {
			return "", err
		}
		if safe != "" {
			out = append(out, safe)
		}
	}
	return strings.Join(out, "\n"), nil
}
