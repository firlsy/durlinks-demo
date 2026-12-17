package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// SubmissionRow is one row of the "投稿管理" list.
type SubmissionRow struct {
	ID          int
	Title       string
	URL         string
	GroupName   string
	Platform    string
	Tags        []string
	Summary     string
	ExtractCode string
	CreatedAt   string
	LibraryName string
	// User-written tags from submission time, not yet persisted (JSON). Formal tags are created only after approval.
	pendingTags string
}

// querySubmissions fetches the submission list and total count by state.
// Rejected entries are soft-deleted but remain queryable in the "Rejected" tab.
func (a *App) querySubmissions(state, page, size int) ([]SubmissionRow, int, error) {
	cond := `l."SubmissionState" = ? AND (l."IsDeleted" = ` + a.db.False() + ` OR l."SubmissionState" = 3)`

	var total int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" l WHERE `+cond), state).Scan(&total); err != nil {
		return nil, 0, err
	}
	out := []SubmissionRow{}
	if total == 0 {
		return out, 0, nil
	}
	if page < 1 {
		page = 1
	}
	offset := (page - 1) * size
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT l."Id",l."Title",l."Url",l."GroupName",
		COALESCE(l."Platform",''),COALESCE(l."Summary",''),COALESCE(l."ExtractCode",''),l."CreatedAt",COALESCE(lib."Name",''),
		COALESCE(l."PendingTags",'')
		FROM "Links" l LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"
		WHERE `+cond+`
		ORDER BY l."CreatedAt" DESC, l."Id" DESC LIMIT ? OFFSET ?`), state, size, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	index := map[int]int{}
	for rows.Next() {
		var (
			r         SubmissionRow
			createdAt any
		)
		if err := rows.Scan(&r.ID, &r.Title, &r.URL, &r.GroupName, &r.Platform, &r.Summary,
			&r.ExtractCode, &createdAt, &r.LibraryName, &r.pendingTags); err != nil {
			return nil, 0, err
		}
		r.CreatedAt = shortTime(createdAt)
		index[r.ID] = len(out)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(out) == 0 {
		return out, total, nil
	}

	// Fetch all tags in one query instead of one query per row
	ids := make([]string, 0, len(out))
	args := make([]any, 0, len(out))
	for _, r := range out {
		ids = append(ids, "?")
		args = append(args, r.ID)
	}
	tagRows, err := a.db.sql.Query(a.db.Rebind(`SELECT lt."LinkId", t."Name" FROM "LinkTags" lt
		JOIN "Tags" t ON t."Id" = lt."TagId"
		WHERE lt."LinkId" IN (`+strings.Join(ids, ",")+`) ORDER BY t."Name"`), args...)
	if err == nil {
		for tagRows.Next() {
			var id int
			var name string
			if tagRows.Scan(&id, &name) == nil {
				if i, ok := index[id]; ok {
					out[i].Tags = append(out[i].Tags, name)
				}
			}
		}
		tagRows.Close()
	}
	// Tags of pending/rejected submissions are still in PendingTags (formal tags are
	// created only on approval); the list displays based on it, otherwise the review
	// page wouldn't show the user's tags.
	for i := range out {
		if strings.TrimSpace(out[i].pendingTags) == "" {
			continue
		}
		var tags []string
		if json.Unmarshal([]byte(out[i].pendingTags), &tags) == nil {
			out[i].Tags = tags
		}
	}
	return out, total, nil
}

// countSubmissions returns pending counts per state, for tabs and the sidebar menu red dots.
func (a *App) countSubmissions() (map[int]int, error) {
	counts := map[int]int{}
	rows, err := a.db.sql.Query(`SELECT "SubmissionState", COUNT(*) FROM "Links"
		WHERE "SubmissionState" <> 0 AND ("IsDeleted" = ` + a.db.False() + ` OR "SubmissionState" = 3)
		GROUP BY "SubmissionState"`)
	if err != nil {
		return counts, err
	}
	defer rows.Close()
	for rows.Next() {
		var state, n int
		if rows.Scan(&state, &n) == nil {
			counts[state] = n
		}
	}
	return counts, rows.Err()
}

// reviewSubmission single-entry review: state update and batch recalculation must share one transaction.
// Previously UPDATE and syncBatchStatus() were two steps; a crash left "entries reviewed, batch still pending".
// Optional body {useAi, items} (same shape as the batch endpoint): with useAi
// the approval adopts the given AI title/tags for this link (1C, extended to
// single entries 2026-12-10). No body (old callers, reject) means plain
// approval with the submitted text.
func (a *App) reviewSubmission(w http.ResponseWriter, r *http.Request, approve bool) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "投稿不存在")
		return
	}
	var req aiAdoptRequest
	if err := decodeJSON(r, &req, 512<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "参数不正确")
		return
	}
	var adopt *aiAdopt
	if approve && req.UseAI {
		adopt = &aiAdopt{items: req.Items}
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

	var batchID sql.NullInt64
	// P3-6/L3: remember whether the row exists at all, so a 0-row update
	// below can tell "missing" (404) from "already decided" (409).
	exists := true
	if err := tx.QueryRow(a.db.Rebind(`SELECT "SubmissionId" FROM "Links" WHERE "Id" = ?`), id).Scan(&batchID); err != nil {
		if err == sql.ErrNoRows {
			exists = false
		} else {
			writeInternalErr(w, err)
			return
		}
	}
	// Lock the row before snapshotting its metadata (PG): a concurrent
	// admin edit serializes against the review, so approval applies the
	// latest manual tags/group, never a stale PendingTags snapshot.
	if a.db.pg {
		var lockedID int
		err := tx.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "Id" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()+` FOR UPDATE`), id, SubmissionPending).Scan(&lockedID)
		if err != nil && err != sql.ErrNoRows {
			writeInternalErr(w, err)
			return
		}
	}
	var groupName, platform, pendingTags, url string
	if approve {
		// These original values are needed only on approval: groups/platforms get added
		// to the category tables, tags get formally persisted. The URL feeds
		// weakTitle (1C adoption skips bare-domain fallback titles).
		if err := tx.QueryRow(a.db.Rebind(`SELECT "GroupName",COALESCE("Platform",''),COALESCE("PendingTags",''),"Url"
			FROM "Links" WHERE "Id" = ?`), id).Scan(&groupName, &platform, &pendingTags, &url); err != nil && err != sql.ErrNoRows {
			writeInternalErr(w, err)
			return
		}
	}
	// Build the shared pendingMeta once: applyAdoptedAIQ may override its
	// tags (1C), and applyPendingMetaQ below writes them through the usual
	// replaceTags path. (An earlier version passed a throwaway slice to
	// applyAdoptedAIQ, so the tag override was discarded and the submitted
	// PendingTags won — caught by the new test.)
	meta := []pendingMeta{{id: id, group: groupName, platform: platform, tags: pendingTags, url: url}}
	// 1C adoption runs BEFORE the approve UPDATE below: its title write is
	// guarded by SubmissionState=pending, which only holds while the row is
	// still pending (same ordering as decideSubmissionBatch; if the UPDATE
	// below then affects 0 rows, the deferred Rollback undoes the adoption).
	adopted := 0
	if approve && adopt != nil && len(adopt.items) > 0 {
		adopted, err = a.applyAdoptedAIQ(tx, meta, adopt.items)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	var res sql.Result
	state := SubmissionRejected
	if approve {
		state = SubmissionApproved
		// M1 (global logic 2026-12-10): approval clears any probe state the
		// row accumulated — a fresh link starts clean, so one later failure
		// cannot re-hide it (same set the edit-URL path clears). A
		// manual-ok mark set during review is the exception: pending
		// rows may be marked (like starring), and the mark survives
		// approval with its ok/manual verdict — clearing the status
		// while keeping ManualOkAt would leave a marked-but-unchecked
		// row whose probes never land again. The CASEs read the
		// pre-update ManualOkAt, so marked rows keep ok/manual and
		// unmarked rows clear exactly as before.
		res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = `+a.db.False()+`, "SubmissionState" = ?,
			"CheckStatus" = CASE WHEN "ManualOkAt" IS NOT NULL THEN 'ok' ELSE '' END,
			"CheckSource" = CASE WHEN "ManualOkAt" IS NOT NULL THEN 'manual' ELSE '' END,
			"CheckHttp" = 0, "CheckError" = '', "CheckLatency" = 0, "CheckedAt" = NULL,
			"CheckFailedAt" = NULL, "CheckFailStreak" = 0, "AutoHiddenAt" = NULL, "CheckAi" = '', "CheckAiAt" = NULL,
			"AiRecogJson" = '', "AiRecogAt" = NULL
			WHERE "Id" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()),
			state, id, SubmissionPending)
	} else {
		res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = `+a.db.True()+`, "IsHidden" = `+a.db.True()+`, "SubmissionState" = ?,
			"AiRecogJson" = '', "AiRecogAt" = NULL
			WHERE "Id" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()),
			state, id, SubmissionPending)
	}
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// P3-6/L3: the row exists but is no longer pending → 409; the row
		// never existed → 404 (the old code always said 409).
		if !exists {
			writeErr(w, http.StatusNotFound, "投稿不存在")
			return
		}
		writeErr(w, http.StatusConflict, "这条投稿已被处理过了")
		return
	}
	// Approval = user-entered categories take formal effect: create groups/platforms,
	// create tags and link them, then clear PendingTags. Rejected submissions stay
	// untouched and don't pollute the category tables.
	if approve {
		if err := a.applyPendingMetaQ(tx, meta); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if batchID.Valid {
		if err := a.syncBatchStatusQ(tx, int(batchID.Int64)); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	if approve {
		// The row just became a published link; pending rows never got
		// icon resolution, so queue it now (async, like the import
		// tail). Rows that already carry an icon are skipped by
		// iconCandidates.
		a.startIconsForIDs([]int{id})
	}
	subAction := auditSubmissionReject
	if approve {
		subAction = auditSubmissionApprove
	}
	a.auditLog(r, subAction, "submission", auditID(id), auditDetailf("投稿审核%s（采用 AI 建议 %d 项）", map[bool]string{true: "通过", false: "拒绝"}[approve], adopted))
	writeOK(w, map[string]any{"id": id, "state": state, "adopted": adopted})
}

// handleApproveSubmission POST /api/admin/submissions/{id}/approve
// Approve = unhide; the link immediately appears on the client side (sorted first at submission time).
func (a *App) handleApproveSubmission(w http.ResponseWriter, r *http.Request) {
	a.reviewSubmission(w, r, true)
}

// handleRejectSubmission POST /api/admin/submissions/{id}/reject
// Reject = soft-delete and mark the state; never appears on the client side; the record stays in the "Rejected" tab.
func (a *App) handleRejectSubmission(w http.ResponseWriter, r *http.Request) {
	a.reviewSubmission(w, r, false)
}

// submissionStateParam parses ?state=, accepting only 1/2/3, defaulting to pending.
func submissionStateParam(raw string) int {
	if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
		if n == SubmissionApproved || n == SubmissionRejected {
			return n
		}
	}
	return SubmissionPending
}

// shortTime converts stored time to "01-02 15:04" for list display.
func shortTime(v any) string {
	t := scanTime(v)
	if t.IsZero() {
		return ""
	}
	return t.Local().Format("01-02 15:04")
}

// pendingMeta holds the original fields to be written into category tables on approval.
type pendingMeta struct {
	id       int
	group    string
	platform string
	tags     string
	// url is the first URL of the link (1C): the AI title is skipped when it
	// is only a weak (bare-domain) fallback for this URL — see weakTitle.
	url string
}

// applyPendingMetaQ makes user-entered categories take formal effect on approval:
// groups/platforms are added to category tables, tags are created and linked, and PendingTags is cleared at last.
// PendingTags is the snapshot of the submitted tags; the admin edit path
// (handleUpdateLink) keeps it in sync when a pending row's tags are edited,
// so approval applies the admin's latest tags, not the submitted ones (L3).
func (a *App) applyPendingMetaQ(tx *sql.Tx, items []pendingMeta) error {
	for _, it := range items {
		for _, name := range splitCategoryNames(it.group) {
			if err := a.ensureCategoryNameQ(tx, "Groups", name); err != nil {
				return err
			}
		}
		for _, name := range splitCategoryNames(it.platform) {
			if err := a.ensureCategoryNameQ(tx, "Platforms", name); err != nil {
				return err
			}
		}
		if strings.TrimSpace(it.tags) == "" {
			continue
		}
		var tags []string
		if json.Unmarshal([]byte(it.tags), &tags) == nil && len(tags) > 0 {
			if err := a.replaceTags(tx, it.id, tags); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "PendingTags" = '' WHERE "Id" = ?`), it.id); err != nil {
			return err
		}
	}
	return nil
}

// splitCategoryNames splits multi-value categories (groups/platforms), matching the in-app comma storage format.
func splitCategoryNames(raw string) []string {
	raw = strings.ReplaceAll(raw, "，", ",")
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\n", ",")
	out := make([]string, 0, 4)
	for _, p := range strings.Split(raw, ",") {
		v := strings.TrimSpace(p)
		if v == "" || containsFold(out, v) {
			continue
		}
		out = append(out, v)
	}
	return out
}

// ensureCategoryNameQ adds user-entered groups/platforms to category tables on approval (idempotent).
func (a *App) ensureCategoryNameQ(tx *sql.Tx, table, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	if table != "Groups" && table != "Platforms" {
		return nil
	}
	// Skip insert when a same name (case-insensitive) exists, avoiding duplicate categories like Linux / linux.
	// EqualFold in Go: SQLite LOWER only folds ASCII, so a SQL LOWER comparison would miss non-ASCII variants.
	if _, existing, err := findFoldEntry(tx, table, name, 0); err != nil {
		return err
	} else if existing != "" {
		return nil
	}
	_, err := tx.Exec(a.db.Rebind(`INSERT INTO "`+table+`" ("Name") VALUES (?) ON CONFLICT ("Name") DO NOTHING`), name)
	return err
}
