package main

// Batch/single operation undo (queue round 3, 4A): destructive or
// reshuffling admin link operations (batch/single delete, hide/show,
// star/unstar, move, copy, group rename) snapshot the affected rows
// BEFORE the write and return a one-time undo token. For 30 seconds
// the same admin can POST the token back and the operation is undone.
// Copy undo soft-deletes the copies instead. Tokens live in memory
// only: a restart drops them, which is fine for a 30-second window
// and avoids a table + cleanup job.
//
// Undo is field-level, never whole-row (four-checks 2026-12-19 #5):
// every snapshot row records exactly the fields its operation changed
// (undoRow.fields) plus the post-operation value of each such field.
// The undo UPDATE restores only those fields, and its WHERE clause
// pins every one of them to the post-operation value (compare-and-
// swap): a row someone else touched meanwhile — starred after a
// hide, approved after a star, moved after a move — either keeps the
// other admin's change (fields the operation never owned are not
// written at all) or is skipped and counted when a field the
// operation did own no longer holds the value it left behind.
// SubmissionState is restored only by delete undo (the one operation
// that changes it, pending -> rejected); no other undo writes it, so
// an approved submission can never be pushed back to pending. The
// row's current library — and, for move undo, the library it would
// return to — must still exist visible: a site-hidden or deleted
// library makes the row skip instead of undo writing into it.

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const undoTTL = 30 * time.Second

// undoFieldMask names the link fields one operation changed. Undo
// restores exactly these fields and CAS-guards exactly these fields;
// everything else on the row belongs to whoever touched it since.
type undoFieldMask uint16

const (
	undoFieldIsDeleted undoFieldMask = 1 << iota
	undoFieldSubmissionState
	undoFieldLibraryID
	undoFieldSortOrder
	undoFieldGroupName
	undoFieldIsHidden
	undoFieldAutoHiddenAt
	undoFieldCheckFailStreak
	undoFieldIsStarred
	undoFieldStarredAt
	undoFieldStarredSort
)

// undoRow is the pre-operation snapshot of one link row, the mask of
// fields the operation changed, and the post-operation value of each
// masked field (the post* members) that undo CAS-guards against.
type undoRow struct {
	ID              int
	IsDeleted       bool
	SubmissionState int
	SubmissionID    *int
	LibraryID       *int
	SortOrder       int
	GroupName       string
	IsHidden        bool
	AutoHiddenAt    *time.Time
	CheckFailStreak int
	IsStarred       bool
	StarredAt       *time.Time
	StarredSort     int

	fields undoFieldMask
	// postIsDeleted is the IsDeleted value the operation left behind
	// (true for delete, false for everything else). It is pinned in
	// the undo WHERE whether or not IsDeleted itself is restored:
	// someone else deleting/restoring the row meanwhile wins.
	postIsDeleted       bool
	postSubmissionState int
	postLibraryID       *int
	postSortOrder       int
	postGroupName       string
	postIsHidden        bool
	postAutoHiddenAt    *time.Time
	postCheckFailStreak int
	postIsStarred       bool
	postStarredAt       *time.Time
	postStarredSort     int

	// DeleteCopy marks rows created by a copy operation: undo
	// soft-deletes them rather than restoring snapshot fields, but
	// only while the copy still matches its creation baseline (see
	// copyBaseline) — an edited/starred/moved/clicked copy is
	// somebody's live link now and is skipped, never deleted.
	DeleteCopy bool
	copy       *copyBaseline
}

// copyBaseline is the creation-time state of a copied row: every
// user-visible field plus a fingerprint of its children (URLs,
// sub-links, tags). Copy undo deletes the copy only while all of it
// still matches. Probe/icon/content-monitor fields are deliberately
// absent: the system filling those in is not a user edit.
type copyBaseline struct {
	sortOrder       int
	linkType        string
	groupName       string
	title           string
	url             string
	extractCode     *string
	expireAt        *string
	platform        *string
	version         *string
	remark          *string
	summary         *string
	memoryPoint     string
	importSource    int
	isHidden        bool
	submissionState int
	libraryID       *int
	isStarred       bool
	starredAt       *time.Time
	starredSort     int
	clickCount      int
	lastClickedAt   *time.Time
	manualOkAt      *time.Time
	manualOkBy      string
	children        string
	urlCount        int
	subLinkCount    int
	tagCount        int
}

type undoEntry struct {
	actorID int
	label   string
	rows    []undoRow
	// expectDeleted is the IsDeleted value the operation left behind.
	// Kept for the callers' sake; the per-row postIsDeleted (set by
	// the markUndo* helpers) is what handleUndo actually pins.
	expectDeleted bool
	// groupRename, when set, also restores the group dictionary:
	// re-add oldName, drop newName when nothing references it.
	groupRenameOld string
	groupRenameNew string
	expires        time.Time
}

// undoStore is the in-memory token registry, lazily created on App.
type undoStore struct {
	mu     sync.Mutex
	tokens map[string]*undoEntry
}

func (a *App) undos() *undoStore {
	a.undoMu.Lock()
	defer a.undoMu.Unlock()
	if a.undoStore == nil {
		a.undoStore = &undoStore{tokens: map[string]*undoEntry{}}
	}
	return a.undoStore
}

// issueUndo registers a snapshot and returns the response fragment
// handlers embed as "undo". Empty rows (nothing actually changed)
// issue no token and return nil. Callers must have annotated the
// rows with a markUndo* helper so undo knows which fields the
// operation owned; unannotated rows are skipped at undo time rather
// than restored whole.
func (a *App) issueUndo(r *http.Request, label string, rows []undoRow, expectDeleted bool) map[string]any {
	return a.issueUndoEntry(r, &undoEntry{label: label, rows: rows, expectDeleted: expectDeleted})
}

func (a *App) issueUndoEntry(r *http.Request, e *undoEntry) map[string]any {
	if len(e.rows) == 0 {
		return nil
	}
	// Group rename is issued from handlers_category.go, which only
	// knows the old/new names: annotate the rows here. The rename
	// owned GroupName alone, and its post value is the deterministic
	// atom replacement renameMultiValue performed.
	if e.groupRenameOld != "" {
		for i := range e.rows {
			e.rows[i].fields = undoFieldGroupName
			e.rows[i].postIsDeleted = false
			e.rows[i].postGroupName = renameGroupValue(e.rows[i].GroupName, e.groupRenameOld, e.groupRenameNew)
		}
	}
	claims := claimsFrom(r)
	if claims == nil {
		return nil
	}
	e.actorID, _ = strconv.Atoi(claims.NameID)
	e.expires = time.Now().Add(undoTTL)
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return nil
	}
	token := hex.EncodeToString(buf)
	s := a.undos()
	s.mu.Lock()
	now := time.Now()
	for k, v := range s.tokens {
		if now.After(v.expires) {
			delete(s.tokens, k)
		}
	}
	s.tokens[token] = e
	s.mu.Unlock()
	return map[string]any{"token": token, "label": e.label, "expiresIn": int(undoTTL.Seconds())}
}

// renameGroupValue replicates renameMultiValue's per-row transform:
// atoms matching old (trim + fold) become new, duplicate atoms the
// rename creates collapse to one.
func renameGroupValue(groupName, oldName, newName string) string {
	var out []string
	for _, atom := range splitMultiValue(groupName) {
		if sameCategoryName(atom, oldName) {
			atom = newName
		}
		dup := false
		for _, kept := range out {
			if sameCategoryName(kept, atom) {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, atom)
		}
	}
	return joinMultiValue(out)
}

// markUndoHidden annotates a hide/show snapshot: the operation set
// IsHidden, cleared AutoHiddenAt, and (unhide only) reset the
// failure streak — manualHiddenSetSQL is the write side of exactly
// this field set.
func markUndoHidden(rows []undoRow, hidden bool) []undoRow {
	for i := range rows {
		rows[i].fields = undoFieldIsHidden | undoFieldAutoHiddenAt
		rows[i].postIsDeleted = false
		rows[i].postIsHidden = hidden
		rows[i].postAutoHiddenAt = nil
		if !hidden {
			rows[i].fields |= undoFieldCheckFailStreak
			rows[i].postCheckFailStreak = 0
		}
	}
	return rows
}

// markUndoStarred annotates a star/unstar snapshot. at is the
// StarredAt the operation wrote (nil on unstar); sortByID carries
// the StarredSort written per row (0 on unstar / no manual order).
func markUndoStarred(rows []undoRow, starred bool, at *time.Time, sortByID map[int]int) []undoRow {
	for i := range rows {
		rows[i].fields = undoFieldIsStarred | undoFieldStarredAt | undoFieldStarredSort
		rows[i].postIsDeleted = false
		rows[i].postIsStarred = starred
		rows[i].postStarredAt = at
		rows[i].postStarredSort = sortByID[rows[i].ID]
	}
	return rows
}

// markUndoDeleted annotates a delete snapshot. Deleting also moves
// a pending submission to rejected (softDeleteLinks), so for those
// rows — and only those — SubmissionState is part of the operation
// and delete undo may restore it.
func markUndoDeleted(rows []undoRow) []undoRow {
	for i := range rows {
		rows[i].fields = undoFieldIsDeleted
		rows[i].postIsDeleted = true
		rows[i].postSubmissionState = rows[i].SubmissionState
		if rows[i].SubmissionState == SubmissionPending {
			rows[i].fields |= undoFieldSubmissionState
			rows[i].postSubmissionState = SubmissionRejected
		}
	}
	return rows
}

// markUndoMoved annotates a move snapshot: LibraryId became target,
// SortOrder the per-row append position in sortByID.
func markUndoMoved(rows []undoRow, target int, sortByID map[int]int) []undoRow {
	for i := range rows {
		rows[i].fields = undoFieldLibraryID | undoFieldSortOrder
		rows[i].postIsDeleted = false
		t := target
		rows[i].postLibraryID = &t
		rows[i].postSortOrder = sortByID[rows[i].ID]
	}
	return rows
}

// filterUndoRows keeps only the rows whose id is in keep — the
// operation's actual hit set when the handler knows it exactly
// (per-row RowsAffected).
func filterUndoRows(rows []undoRow, keep map[int]bool) []undoRow {
	out := rows[:0]
	for _, row := range rows {
		if keep[row.ID] {
			out = append(out, row)
		}
	}
	return out
}

func undoTimeEqual(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func undoIntPtrEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// undoRowMatchesPost reports whether cur (a fresh read of the row)
// still holds the post-operation value of every field row's
// operation owned — the same predicate the undo UPDATE pins in its
// WHERE clause, evaluated in Go for hit-set filtering right after
// the operation itself.
func undoRowMatchesPost(cur, row undoRow) bool {
	if cur.IsDeleted != row.postIsDeleted {
		return false
	}
	f := row.fields
	if f&undoFieldSubmissionState != 0 && cur.SubmissionState != row.postSubmissionState {
		return false
	}
	if f&undoFieldLibraryID != 0 && !undoIntPtrEqual(cur.LibraryID, row.postLibraryID) {
		return false
	}
	if f&undoFieldSortOrder != 0 && cur.SortOrder != row.postSortOrder {
		return false
	}
	if f&undoFieldGroupName != 0 && cur.GroupName != row.postGroupName {
		return false
	}
	if f&undoFieldIsHidden != 0 && cur.IsHidden != row.postIsHidden {
		return false
	}
	if f&undoFieldAutoHiddenAt != 0 && !undoTimeEqual(cur.AutoHiddenAt, row.postAutoHiddenAt) {
		return false
	}
	if f&undoFieldCheckFailStreak != 0 && cur.CheckFailStreak != row.postCheckFailStreak {
		return false
	}
	if f&undoFieldIsStarred != 0 && cur.IsStarred != row.postIsStarred {
		return false
	}
	if f&undoFieldStarredAt != 0 && !undoTimeEqual(cur.StarredAt, row.postStarredAt) {
		return false
	}
	if f&undoFieldStarredSort != 0 && cur.StarredSort != row.postStarredSort {
		return false
	}
	return true
}

// filterUndoRowsHit narrows a snapshot to the rows that actually
// reached the post-operation state, re-read through q. Used where
// the write itself is a bulk helper whose per-row hit set the
// handler cannot see (batch delete via softDeleteLinks): a row the
// operation missed because it was already gone, or that changed
// again before this re-read, drops out of the undo snapshot. The
// undo-time CAS remains the final guard either way.
func (a *App) filterUndoRowsHit(q undoQuerier, rows []undoRow) []undoRow {
	if len(rows) == 0 {
		return rows
	}
	ids := make([]int, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	cur := a.snapshotUndoRows(q, ids, "")
	if cur == nil {
		return rows // re-read failed: keep the snapshot, CAS still guards
	}
	byID := make(map[int]undoRow, len(cur))
	for _, c := range cur {
		byID[c.ID] = c
	}
	out := rows[:0]
	for _, row := range rows {
		if c, ok := byID[row.ID]; ok && undoRowMatchesPost(c, row) {
			out = append(out, row)
		}
	}
	return out
}

// undoPostTime converts a db.now() value (time.Time on PostgreSQL,
// RFC3339Nano text on SQLite) into the *time.Time a markUndo*
// helper records as a post value, preserving the exact instant the
// operation wrote so the CAS comparison can match it.
func undoPostTime(v any) *time.Time {
	switch t := v.(type) {
	case time.Time:
		u := t.UTC()
		return &u
	case string:
		if parsed, err := time.Parse(time.RFC3339Nano, t); err == nil {
			u := parsed.UTC()
			return &u
		}
	}
	return nil
}

type undoQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// snapshotUndoRows reads the undo-relevant fields for ids matching
// extraCond (the same eligibility predicate the operation itself
// uses, so the snapshot covers exactly the rows about to change).
// Chunked under the bind-parameter limit. Best-effort: a snapshot
// failure returns nil and the operation simply gets no undo token.
// Callers with user-supplied ids must cap them (maxBatchIDs) BEFORE
// calling: the chunking bounds each query, not the total work a
// multi-million-id request would amplify into.
func (a *App) snapshotUndoRows(q undoQuerier, ids []int, extraCond string) []undoRow {
	seen := map[int]bool{}
	uniq := make([]int, 0, len(ids))
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	if len(uniq) == 0 {
		return nil
	}
	var out []undoRow
	for start := 0; start < len(uniq); start += 400 {
		end := min(start+400, len(uniq))
		chunk := uniq[start:end]
		query := `SELECT "Id","IsDeleted","SubmissionState","SubmissionId","LibraryId","SortOrder","GroupName","IsHidden","AutoHiddenAt","CheckFailStreak","IsStarred","StarredAt","StarredSort" FROM "Links" WHERE "Id" IN (` + placeholders(len(chunk)) + `)`
		if extraCond != "" {
			query += ` AND (` + extraCond + `)`
		}
		rows, err := q.Query(a.db.Rebind(query), intsToArgs(chunk)...)
		if err != nil {
			return nil
		}
		for rows.Next() {
			var (
				row                       undoRow
				isDeleted, isHidden, star any
				subID, libID              sql.NullInt64
				autoHiddenAt, starredAt   any
			)
			if err := rows.Scan(&row.ID, &isDeleted, &row.SubmissionState, &subID, &libID, &row.SortOrder, &row.GroupName, &isHidden, &autoHiddenAt, &row.CheckFailStreak, &star, &starredAt, &row.StarredSort); err != nil {
				rows.Close()
				return nil
			}
			row.IsDeleted = scanBool(isDeleted)
			row.IsHidden = scanBool(isHidden)
			row.IsStarred = scanBool(star)
			if subID.Valid {
				v := int(subID.Int64)
				row.SubmissionID = &v
			}
			if libID.Valid {
				v := int(libID.Int64)
				row.LibraryID = &v
			}
			if tm := scanTime(autoHiddenAt); !tm.IsZero() {
				row.AutoHiddenAt = &tm
			}
			if tm := scanTime(starredAt); !tm.IsZero() {
				row.StarredAt = &tm
			}
			out = append(out, row)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil
		}
	}
	return out
}

func (a *App) undoTimeArg(t *time.Time) any {
	if t == nil {
		return nil
	}
	if a.db.pg {
		return t.UTC()
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// snapshotCopyBaseline reads a freshly copied row and its children
// inside the copy transaction. Nil on any read failure: the copy
// still gets an undo token, guarded by the weaker fallback
// predicate in handleUndo.
func (a *App) snapshotCopyBaseline(tx *sql.Tx, id int) *copyBaseline {
	var (
		b                              copyBaseline
		extract, expire, platform      sql.NullString
		version, remark, summary       sql.NullString
		libID                          sql.NullInt64
		isHidden, isStarred            any
		starredAt, lastClicked, manual any
	)
	err := tx.QueryRow(a.db.Rebind(`SELECT "SortOrder","LinkType","GroupName","Title","Url","ExtractCode","ExpireAt","Platform","Version","Remark","Summary","MemoryPoint","ImportSource","IsHidden","SubmissionState","LibraryId","IsStarred","StarredAt","StarredSort","ClickCount","LastClickedAt","ManualOkAt",COALESCE("ManualOkBy",'')
		FROM "Links" WHERE "Id" = ?`), id).Scan(
		&b.sortOrder, &b.linkType, &b.groupName, &b.title, &b.url, &extract, &expire, &platform,
		&version, &remark, &summary, &b.memoryPoint, &b.importSource, &isHidden, &b.submissionState,
		&libID, &isStarred, &starredAt, &b.starredSort, &b.clickCount, &lastClicked, &manual, &b.manualOkBy)
	if err != nil {
		return nil
	}
	b.extractCode = nullableString(extract)
	b.expireAt = nullableString(expire)
	b.platform = nullableString(platform)
	b.version = nullableString(version)
	b.remark = nullableString(remark)
	b.summary = nullableString(summary)
	b.isHidden = scanBool(isHidden)
	b.isStarred = scanBool(isStarred)
	if libID.Valid {
		v := int(libID.Int64)
		b.libraryID = &v
	}
	if tm := scanTime(starredAt); !tm.IsZero() {
		b.starredAt = &tm
	}
	if tm := scanTime(lastClicked); !tm.IsZero() {
		b.lastClickedAt = &tm
	}
	if tm := scanTime(manual); !tm.IsZero() {
		b.manualOkAt = &tm
	}
	children, urlCount, subCount, tagCount, ok := a.copyChildrenFingerprint(tx, id)
	if !ok {
		return nil
	}
	b.children, b.urlCount, b.subLinkCount, b.tagCount = children, urlCount, subCount, tagCount
	return &b
}

// copyChildrenFingerprint renders a row's URLs, sub-links and tags
// into one comparable string, with per-table counts the undo UPDATE
// can also pin as subqueries.
func (a *App) copyChildrenFingerprint(q undoQuerier, id int) (string, int, int, int, bool) {
	var sb strings.Builder
	counts := make([]int, 3)
	queries := []string{
		`SELECT "Url","SortOrder" FROM "LinkUrls" WHERE "LinkId" = ? ORDER BY "SortOrder","Url"`,
		`SELECT "Url",COALESCE("Title",''),"SortOrder" FROM "LinkSubLinks" WHERE "LinkId" = ? ORDER BY "SortOrder","Url"`,
		`SELECT "TagId" FROM "LinkTags" WHERE "LinkId" = ? ORDER BY "TagId"`,
	}
	for qi, query := range queries {
		rows, err := q.Query(a.db.Rebind(query), id)
		if err != nil {
			return "", 0, 0, 0, false
		}
		for rows.Next() {
			switch qi {
			case 0:
				var u string
				var ord int
				if err := rows.Scan(&u, &ord); err != nil {
					rows.Close()
					return "", 0, 0, 0, false
				}
				sb.WriteString("U\x00" + u + "\x00" + strconv.Itoa(ord) + "\x01")
			case 1:
				var u, title string
				var ord int
				if err := rows.Scan(&u, &title, &ord); err != nil {
					rows.Close()
					return "", 0, 0, 0, false
				}
				sb.WriteString("S\x00" + u + "\x00" + title + "\x00" + strconv.Itoa(ord) + "\x01")
			case 2:
				var tagID int
				if err := rows.Scan(&tagID); err != nil {
					rows.Close()
					return "", 0, 0, 0, false
				}
				sb.WriteString("T\x00" + strconv.Itoa(tagID) + "\x01")
			}
			counts[qi]++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return "", 0, 0, 0, false
		}
	}
	return sb.String(), counts[0], counts[1], counts[2], true
}

// undoCurrentLibraryGuard is the WHERE fragment requiring the row's
// current library to be neither site-hidden nor deleted. A NULL
// library (legacy row) and a library id with no row left stay
// visible, matching siteVisibleLinkCond's philosophy; a library
// that exists but was hidden/deleted meanwhile blocks the undo.
func (a *App) undoCurrentLibraryGuard() string {
	return `("Links"."LibraryId" IS NULL OR NOT EXISTS (SELECT 1 FROM "PublishLibraries" ul WHERE ul."Id" = "Links"."LibraryId" AND (ul."IsSiteHidden" = ` + a.db.True() + ` OR ul."IsDeleted" = ` + a.db.True() + `)))`
}

// undoCASCond appends one NULL-safe equality guard for a column.
func (a *App) undoCASCond(conds []string, args []any, col string, val any) ([]string, []any) {
	if val == nil {
		return append(conds, `"`+col+`" IS NULL`), args
	}
	return append(conds, `"`+col+`" = ?`), append(args, val)
}

func undoIntPtrArg(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// buildUndoUpdate renders the field-level CAS restore for one row:
// SET only the fields the operation changed, back to their snapshot
// values; WHERE pins the id, the post-operation IsDeleted, every
// changed field's post-operation value, and the library guards.
// RowsAffected == 0 means a guard failed — the row changed since
// the operation — and the caller counts it skipped. There is no
// check-then-update window: the guards are the update.
func (a *App) buildUndoUpdate(row undoRow) (string, []any) {
	var sets []string
	var setArgs []any
	set := func(col string, val any) {
		sets = append(sets, `"`+col+`" = ?`)
		setArgs = append(setArgs, val)
	}
	f := row.fields
	if f&undoFieldIsDeleted != 0 {
		set("IsDeleted", a.db.BoolValue(row.IsDeleted))
	}
	if f&undoFieldSubmissionState != 0 {
		set("SubmissionState", row.SubmissionState)
	}
	if f&undoFieldLibraryID != 0 {
		set("LibraryId", undoIntPtrArg(row.LibraryID))
	}
	if f&undoFieldSortOrder != 0 {
		set("SortOrder", row.SortOrder)
	}
	if f&undoFieldGroupName != 0 {
		set("GroupName", row.GroupName)
	}
	if f&undoFieldIsHidden != 0 {
		set("IsHidden", a.db.BoolValue(row.IsHidden))
	}
	if f&undoFieldAutoHiddenAt != 0 {
		set("AutoHiddenAt", a.undoTimeArg(row.AutoHiddenAt))
	}
	if f&undoFieldCheckFailStreak != 0 {
		set("CheckFailStreak", row.CheckFailStreak)
	}
	if f&undoFieldIsStarred != 0 {
		set("IsStarred", a.db.BoolValue(row.IsStarred))
	}
	if f&undoFieldStarredAt != 0 {
		set("StarredAt", a.undoTimeArg(row.StarredAt))
	}
	if f&undoFieldStarredSort != 0 {
		set("StarredSort", row.StarredSort)
	}

	conds := []string{`"Id" = ?`, `"IsDeleted" = ?`}
	args := []any{row.ID, a.db.BoolValue(row.postIsDeleted)}
	cas := func(col string, val any) {
		conds, args = a.undoCASCond(conds, args, col, val)
	}
	if f&undoFieldSubmissionState != 0 {
		cas("SubmissionState", row.postSubmissionState)
	}
	if f&undoFieldLibraryID != 0 {
		cas("LibraryId", undoIntPtrArg(row.postLibraryID))
	}
	if f&undoFieldSortOrder != 0 {
		cas("SortOrder", row.postSortOrder)
	}
	if f&undoFieldGroupName != 0 {
		cas("GroupName", row.postGroupName)
	}
	if f&undoFieldIsHidden != 0 {
		cas("IsHidden", a.db.BoolValue(row.postIsHidden))
	}
	if f&undoFieldAutoHiddenAt != 0 {
		cas("AutoHiddenAt", a.undoTimeArg(row.postAutoHiddenAt))
	}
	if f&undoFieldCheckFailStreak != 0 {
		cas("CheckFailStreak", row.postCheckFailStreak)
	}
	if f&undoFieldIsStarred != 0 {
		cas("IsStarred", a.db.BoolValue(row.postIsStarred))
	}
	if f&undoFieldStarredAt != 0 {
		cas("StarredAt", a.undoTimeArg(row.postStarredAt))
	}
	if f&undoFieldStarredSort != 0 {
		cas("StarredSort", row.postStarredSort)
	}
	// A hide/show or move undo must never land on a row that has
	// become a pending submission meanwhile: unhiding one would
	// publish unreviewed content, moving one would bypass the
	// review queue's library accounting. (Star and group-rename
	// undo are legitimate on pending rows; delete undo is the one
	// path that may restore the pending state itself.)
	if f&(undoFieldIsHidden|undoFieldLibraryID) != 0 {
		conds = append(conds, `"SubmissionState" <> ?`)
		args = append(args, SubmissionPending)
	}
	conds = append(conds, a.undoCurrentLibraryGuard())
	// Move undo additionally requires the library it returns the row
	// to still exist visible: restoring into a since-hidden/deleted
	// library would write behind the isolation the move respected.
	if f&undoFieldLibraryID != 0 && row.LibraryID != nil {
		conds = append(conds, `EXISTS (SELECT 1 FROM "PublishLibraries" tl WHERE tl."Id" = ? AND tl."IsDeleted" = `+a.db.False()+` AND tl."IsSiteHidden" = `+a.db.False()+`)`)
		args = append(args, *row.LibraryID)
	}
	query := `UPDATE "Links" SET ` + strings.Join(sets, ", ") + ` WHERE ` + strings.Join(conds, " AND ")
	return a.db.Rebind(query), append(setArgs, args...)
}

// buildCopyUndoUpdate renders the guarded soft-delete of a copy:
// the row must still be undeleted, in a visible library, unclicked,
// and — with a baseline — field-for-field the row the copy created,
// children counts included. Without a baseline (snapshot read
// failed inside the copy transaction) the guard degrades to
// undeleted + unclicked + unstarred + still in the target library.
func (a *App) buildCopyUndoUpdate(row undoRow) (string, []any) {
	conds := []string{`"Id" = ?`, `"IsDeleted" = ` + a.db.False(), a.undoCurrentLibraryGuard()}
	args := []any{row.ID}
	cas := func(col string, val any) {
		conds, args = a.undoCASCond(conds, args, col, val)
	}
	b := row.copy
	if b == nil {
		conds = append(conds, `"ClickCount" = 0`, `"IsStarred" = `+a.db.False())
		if row.postLibraryID != nil {
			cas("LibraryId", *row.postLibraryID)
		}
	} else {
		cas("SortOrder", b.sortOrder)
		cas("LinkType", b.linkType)
		cas("GroupName", b.groupName)
		cas("Title", b.title)
		cas("Url", b.url)
		cas("ExtractCode", undoStrPtrArg(b.extractCode))
		cas("ExpireAt", undoStrPtrArg(b.expireAt))
		cas("Platform", undoStrPtrArg(b.platform))
		cas("Version", undoStrPtrArg(b.version))
		cas("Remark", undoStrPtrArg(b.remark))
		cas("Summary", undoStrPtrArg(b.summary))
		cas("MemoryPoint", b.memoryPoint)
		cas("ImportSource", b.importSource)
		cas("IsHidden", a.db.BoolValue(b.isHidden))
		cas("SubmissionState", b.submissionState)
		cas("LibraryId", undoIntPtrArg(b.libraryID))
		cas("IsStarred", a.db.BoolValue(b.isStarred))
		cas("StarredAt", a.undoTimeArg(b.starredAt))
		cas("StarredSort", b.starredSort)
		// Clicked copies are live links: ClickCount > 0 (baseline 0)
		// or a LastClickedAt stamp both fail the CAS and skip.
		cas("ClickCount", b.clickCount)
		cas("LastClickedAt", a.undoTimeArg(b.lastClickedAt))
		cas("ManualOkAt", a.undoTimeArg(b.manualOkAt))
		cas("ManualOkBy", b.manualOkBy)
		conds = append(conds,
			`(SELECT COUNT(*) FROM "LinkUrls" WHERE "LinkId" = "Links"."Id") = ?`,
			`(SELECT COUNT(*) FROM "LinkSubLinks" WHERE "LinkId" = "Links"."Id") = ?`,
			`(SELECT COUNT(*) FROM "LinkTags" WHERE "LinkId" = "Links"."Id") = ?`)
		args = append(args, b.urlCount, b.subLinkCount, b.tagCount)
	}
	query := `UPDATE "Links" SET "IsDeleted" = ? WHERE ` + strings.Join(conds, " AND ")
	return a.db.Rebind(query), append([]any{a.db.BoolValue(true)}, args...)
}

func undoStrPtrArg(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// handleUndo POST /api/admin/links/undo — redeem a one-time undo
// token within its 30-second window. Only the admin who performed
// the operation may undo it.
func (a *App) handleUndo(w http.ResponseWriter, r *http.Request) {
	var dto struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(r, &dto, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	claims := claimsFrom(r)
	actorID := 0
	if claims != nil {
		actorID, _ = strconv.Atoi(claims.NameID)
	}
	s := a.undos()
	s.mu.Lock()
	e, ok := s.tokens[dto.Token]
	if ok && e.actorID == actorID {
		delete(s.tokens, dto.Token) // single use for the owner
	}
	s.mu.Unlock()
	if !ok || time.Now().After(e.expires) {
		writeErr(w, http.StatusGone, "撤销已过期或已使用")
		return
	}
	if e.actorID != actorID {
		writeErr(w, http.StatusForbidden, "只能撤销自己刚做的操作")
		return
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	// Global lock order first (Links, LinkTags table locks), then
	// rows in ascending Id order: the same order the other link
	// write paths take, so concurrent writes serialize instead of
	// deadlocking (category writes hold SHARE ROW EXCLUSIVE and are
	// waited out here before any row lock is taken).
	if err := a.lockLinkWriteOrder(tx); err != nil {
		writeInternalErr(w, err)
		return
	}
	rows := append([]undoRow(nil), e.rows...)
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	restored, skipped := 0, 0
	submissionIDs := map[int]bool{}
	for _, row := range rows {
		if row.DeleteCopy {
			if row.copy != nil {
				// Children content cannot ride in the UPDATE's
				// WHERE portably, so re-check the fingerprint
				// under the row lock (PostgreSQL; SQLite's single
				// writer already serializes) and let the UPDATE's
				// own CAS guards decide the rest atomically. Edit
				// paths lock the link row the same way, so a
				// concurrent edit either lands before this check
				// (fingerprint differs, skip) or waits for it.
				if a.db.pg {
					var lockedID int
					err := tx.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "Id" = ? FOR UPDATE`), row.ID).Scan(&lockedID)
					if err == sql.ErrNoRows {
						skipped++
						continue
					}
					if err != nil {
						writeInternalErr(w, err)
						return
					}
				}
				children, _, _, _, ok := a.copyChildrenFingerprint(tx, row.ID)
				if !ok || children != row.copy.children {
					skipped++
					continue
				}
			}
			query, args := a.buildCopyUndoUpdate(row)
			res, err := tx.Exec(query, args...)
			if err != nil {
				writeInternalErr(w, err)
				return
			}
			if n, _ := res.RowsAffected(); n > 0 {
				restored++
			} else {
				skipped++
			}
			continue
		}
		if row.fields == 0 {
			// Unannotated snapshot: which fields the operation owned
			// is unknown, and whole-row restore is exactly what
			// field-level undo exists to prevent. Skip, never guess.
			skipped++
			continue
		}
		query, args := a.buildUndoUpdate(row)
		res, err := tx.Exec(query, args...)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if n, _ := res.RowsAffected(); n > 0 {
			restored++
			if row.SubmissionID != nil {
				submissionIDs[*row.SubmissionID] = true
			}
			// Restored group atoms re-enter the dictionary when the
			// group itself was restored (rename undo) or the row
			// comes back from deletion (its group entry may have
			// been cleaned up as empty meanwhile). Other undos do
			// not touch GroupName and must not resurrect a group
			// name a concurrent rename retired.
			if row.fields&(undoFieldGroupName|undoFieldIsDeleted) != 0 {
				for _, atom := range splitMultiValue(row.GroupName) {
					if err := a.ensureCategoryNameQ(tx, "Groups", atom); err != nil {
						writeInternalErr(w, err)
						return
					}
				}
			}
		} else {
			skipped++
		}
	}
	if e.groupRenameOld != "" {
		// Drop the renamed-to dictionary entry when no row references
		// it any more; keep it if other rows adopted it meanwhile.
		var refs int
		rows, err := tx.Query(a.db.Rebind(`SELECT "GroupName" FROM "Links" WHERE "IsDeleted" = ` + a.db.False()))
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		for rows.Next() {
			var g string
			if err := rows.Scan(&g); err != nil {
				rows.Close()
				writeInternalErr(w, err)
				return
			}
			for _, atom := range splitMultiValue(g) {
				if sameCategoryName(atom, e.groupRenameNew) {
					refs++
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			writeInternalErr(w, err)
			return
		}
		if refs == 0 {
			if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "Groups" WHERE "Name" = ?`), e.groupRenameNew); err != nil {
				writeInternalErr(w, err)
				return
			}
		}
	}
	for sid := range submissionIDs {
		if err := a.syncBatchStatusQ(tx, sid); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditLinkUndo, "link", "", auditDetailf("撤销操作「%s」：恢复 %d 条，跳过 %d 条", e.label, restored, skipped))
	writeOK(w, map[string]any{"restored": restored, "skipped": skipped, "label": e.label})
}

// snapshotGroupRenameRows snapshots every undeleted row whose
// GroupName carries oldName as an atom, for group-rename undo.
// Returns ok=false when more than 5000 rows match: renaming a huge
// group simply gets no undo token rather than an unbounded snapshot.
func (a *App) snapshotGroupRenameRows(tx *sql.Tx, oldName string) ([]undoRow, bool) {
	rows, err := tx.Query(a.db.Rebind(`SELECT "Id","GroupName" FROM "Links" WHERE "IsDeleted" = ` + a.db.False()))
	if err != nil {
		return nil, false
	}
	var ids []int
	for rows.Next() {
		var id int
		var g string
		if err := rows.Scan(&id, &g); err != nil {
			rows.Close()
			return nil, false
		}
		for _, atom := range splitMultiValue(g) {
			if sameCategoryName(atom, oldName) {
				ids = append(ids, id)
				break
			}
		}
		if len(ids) > 5000 {
			rows.Close()
			return nil, false
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false
	}
	return a.snapshotUndoRows(tx, ids, ""), true
}
