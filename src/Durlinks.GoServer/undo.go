package main

// Batch/single operation undo (queue round 3, 4A): destructive or
// reshuffling admin link operations (batch/single delete, hide/show,
// star/unstar, move, copy, group rename) snapshot the affected rows
// BEFORE the write and return a one-time undo token. For 30 seconds
// the same admin can POST the token back and the snapshot is restored
// (soft-delete flag, submission state, library, sort order, group,
// hidden/auto-hidden/streak, star state incl. StarredAt/StarredSort).
// Copy undo soft-deletes the copies instead. Tokens live in memory
// only: a restart drops them, which is fine for a 30-second window
// and avoids a table + cleanup job. Rows changed by someone else in
// the meantime are restored best-effort; rows whose deleted-state no
// longer matches what the operation left behind are skipped and
// counted, never silently clobbered.

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const undoTTL = 30 * time.Second

// undoRow is the pre-operation snapshot of one link row (only the
// fields the covered operations can change).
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
	// DeleteCopy marks rows created by a copy operation: undo
	// soft-deletes them rather than restoring snapshot fields.
	DeleteCopy bool
}

type undoEntry struct {
	actorID int
	label   string
	rows    []undoRow
	// expectDeleted is the IsDeleted value the operation left behind
	// (true for delete, false for everything else). A row whose
	// current state differs was touched by someone else meanwhile
	// and is skipped on undo.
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
// issue no token and return nil.
func (a *App) issueUndo(r *http.Request, label string, rows []undoRow, expectDeleted bool) map[string]any {
	return a.issueUndoEntry(r, &undoEntry{label: label, rows: rows, expectDeleted: expectDeleted})
}

func (a *App) issueUndoEntry(r *http.Request, e *undoEntry) map[string]any {
	if len(e.rows) == 0 {
		return nil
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

type undoQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// snapshotUndoRows reads the undo-relevant fields for ids matching
// extraCond (the same eligibility predicate the operation itself
// uses, so the snapshot covers exactly the rows about to change).
// Chunked under the bind-parameter limit. Best-effort: a snapshot
// failure returns nil and the operation simply gets no undo token.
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
	restored, skipped := 0, 0
	submissionIDs := map[int]bool{}
	for _, row := range e.rows {
		if row.DeleteCopy {
			res, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ? WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()),
				a.db.BoolValue(true), row.ID)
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
		// Conflict guard: the row must still be in the deleted-state
		// the operation left it in. Someone else deleting/restoring
		// it meanwhile wins; we skip and report.
		var curDeleted any
		err := tx.QueryRow(a.db.Rebind(`SELECT "IsDeleted" FROM "Links" WHERE "Id" = ?`), row.ID).Scan(&curDeleted)
		if err == sql.ErrNoRows {
			skipped++
			continue
		}
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if scanBool(curDeleted) != e.expectDeleted {
			skipped++
			continue
		}
		var libArg any
		if row.LibraryID != nil {
			libArg = *row.LibraryID
		}
		res, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ?, "SubmissionState" = ?, "LibraryId" = ?, "SortOrder" = ?, "GroupName" = ?, "IsHidden" = ?, "AutoHiddenAt" = ?, "CheckFailStreak" = ?, "IsStarred" = ?, "StarredAt" = ?, "StarredSort" = ? WHERE "Id" = ?`),
			a.db.BoolValue(row.IsDeleted), row.SubmissionState, libArg, row.SortOrder, row.GroupName,
			a.db.BoolValue(row.IsHidden), a.undoTimeArg(row.AutoHiddenAt), row.CheckFailStreak,
			a.db.BoolValue(row.IsStarred), a.undoTimeArg(row.StarredAt), row.StarredSort, row.ID)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if n, _ := res.RowsAffected(); n > 0 {
			restored++
			if row.SubmissionID != nil {
				submissionIDs[*row.SubmissionID] = true
			}
			// Restored group atoms re-enter the dictionary (a rename
			// undo may have removed the old entry meanwhile).
			for _, atom := range splitMultiValue(row.GroupName) {
				if err := a.ensureCategoryNameQ(tx, "Groups", atom); err != nil {
					writeInternalErr(w, err)
					return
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
