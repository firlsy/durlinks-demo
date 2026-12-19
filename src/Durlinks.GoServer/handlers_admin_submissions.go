package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// decideSubmissionBatch distinguishes "this batch does not exist" from "this
// batch was already decided" (P3-6/L3): a batch review that changes 0 rows
// used to look like a success, and a single review of a missing entry
// reported 409 "already handled" instead of 404.
var (
	errSubmissionNotFound       = errors.New("投稿不存在")
	errSubmissionAlreadyHandled = errors.New("该批次已处理")
)

// ---------- Submission batch (submission ID) management endpoints ----------

// handleAdminSubmissionBatches GET /api/admin/submissions/batches?state=0&page=1&size=20&q=
// state: 0 pending / 1 approved / 2 rejected / 3 partially approved, -1 means all.
// q matches the batch code, the submitter IP, or an item title/URL inside the batch.
func (a *App) handleAdminSubmissionBatches(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	state := -1
	if v := strings.TrimSpace(qs.Get("state")); v != "" {
		// Unknown filter values are rejected, like the check list does for
		// status — silently treating them as "all" hides a caller bug.
		n, err := strconv.Atoi(v)
		if err != nil || n < -1 || n > 3 {
			writeErr(w, http.StatusBadRequest, "未知的投稿状态")
			return
		}
		state = n
	}
	page, _ := strconv.Atoi(qs.Get("page"))
	if page < 1 {
		page = 1
	}
	// Canonical name is pageSize (like the check list); size stays as a
	// fallback alias for cached pages. Over the 200 cap it clamps to 200
	// instead of silently resetting to 20.
	size := queryInt(r, "pageSize", 0)
	if size == 0 {
		size = queryInt(r, "size", 20)
	}
	size = clamp(size, 1, 200)
	items, total, page, err := a.querySubmissionBatches(state, page, size, qs.Get("q"))
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	counts, _ := a.countSubmissionBatches()
	// Rule count for the "IP 管理" tab badge; a failure here must not break the list.
	ipRules := 0
	if rules, err := a.listIPRules(); err == nil {
		ipRules = len(rules)
	}
	writeOK(w, map[string]any{"items": items, "total": total, "page": page, "pageSize": size, "counts": counts, "ipRules": ipRules})
}

// handleAdminSubmissionBatchDetail GET /api/admin/submissions/batches/{id}
func (a *App) handleAdminSubmissionBatchDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "投稿不存在")
		return
	}
	detail, err := a.getSubmissionDetail(id)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if detail == nil {
		writeErr(w, http.StatusNotFound, "投稿不存在")
		return
	}
	writeOK(w, detail)
}

// submissionRecognizeItem is one recognition result for a submitted link, for
// display in the review dialog only. LinkID lets the frontend match the result
// to its row. HasInfo is true when the recognition produced anything the
// reviewer can use (a real title, a summary, tags or a platform); it is not
// the same as TaskItem.Recognized, which only the LLM path sets — the
// page-meta fallback fills a usable title/summary without setting it.
type submissionRecognizeItem struct {
	LinkID    int    `json:"linkId"`
	URL       string `json:"url"`
	Title     string `json:"title"`
	LinkType  string `json:"linkType"`
	GroupName string `json:"groupName"`
	Platform  string `json:"platform"`
	Summary   string `json:"summary"`
	// MemoryPoint and the five adoptable fields (Version/Remark/
	// ExtractCode/ExpireAt/SubLinks) ride along so the review editor
	// can prefill/adopt them from the AI draft (original-filled wins,
	// AI fills blanks); the recognition pipeline now actually produces
	// them (linkInfoSchema), stated-only per the prompt.
	MemoryPoint string   `json:"memoryPoint"`
	Version     string   `json:"version"`
	Remark      string   `json:"remark"`
	ExtractCode string   `json:"extractCode"`
	ExpireAt    string   `json:"expireAt"`
	SubLinks    []string `json:"subLinks"`
	Tags        []string `json:"tags"`
	Recognized  bool     `json:"recognized"`
	Reason      string   `json:"reason"`
	HasInfo     bool     `json:"hasInfo"`
	// State is the entry's SubmissionState at recognition time; only
	// pending entries are archived/stashed for adoption.
	State int `json:"state"`
	// RecognizedAt is when this result was produced (archived results
	// carry their original time so the dialog can say 上次识别）.
	RecognizedAt string `json:"recognizedAt,omitempty"`
}

// handleRecognizeSubmissionBatch POST /api/admin/submissions/batches/{id}/recognize
// Recognizes every URL in the batch with the task-center pipeline
// (recognizeTaskLine, default LLM config with the page-meta fallback) and
// returns the results for display. Recognition writes no link content, no
// batch status and no ImportTasks row; the one write is archiving each
// pending entry's result on its row (AiRecogJson/AiRecogAt) so reopening
// the dialog restores the preview instead of paying for a second model
// call. With 1C, checking
// "采用 AI 识别结果" makes the next approval write the checked fields
// to the library. A batch holds at most 10 links, and the whole request is
// bounded by recognizeTotalBudget (L1): without it, 10 slow lines at 35s
// each would take ~105s behind a proxy that cuts at ~30s. A single
// unrecognizable line never fails the batch: it comes back as a fallback
// item with hasInfo=false.
func (a *App) handleRecognizeSubmissionBatch(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "投稿不存在")
		return
	}
	detail, err := a.getSubmissionDetail(id)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if detail == nil {
		writeErr(w, http.StatusNotFound, "投稿不存在")
		return
	}
	cfg, err := a.defaultLLMConfig()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	items := detail.Items
	out := make([]submissionRecognizeItem, len(items))
	// L1 (global logic 2026-12-10): the whole request is bounded — 10 slow
	// lines at 35s each would take ~105s behind a proxy that cuts at ~30s.
	// Unfinished lines come back as fallbacks, the request still returns 200.
	totalCtx, totalCancel := context.WithTimeout(r.Context(), recognizeTotalBudget)
	defer totalCancel()
	const workers = 4
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i := range items {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(totalCtx, recognizeBudget)
			defer cancel()
			out[i] = toSubmissionRecognizeItem(items[i].ID, a.recognizeTaskLine(ctx, cfg, items[i].URL))
			out[i].State = items[i].State
		}(i)
	}
	wg.Wait()
	// Archive pending entries' results on their rows (overwrite on
	// re-recognize; a no-info round clears the previous archive so the
	// reopened dialog matches the last run). The Url guard keeps a
	// result from landing on an entry whose address was edited while
	// recognition was in flight, and the state guard keeps decided
	// entries archive-free. Best-effort: a failed archive write only
	// loses the restore, never the results being returned now.
	now := time.Now().UTC()
	for i, it := range out {
		if items[i].State != SubmissionPending {
			continue
		}
		out[i].RecognizedAt = isoTime(now)
		if it.HasInfo {
			raw, err := json.Marshal(out[i])
			if err != nil {
				continue
			}
			if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "AiRecogJson" = ?, "AiRecogAt" = ?
				WHERE "Id" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()+` AND "Url" = ?`),
				string(raw), a.db.now(), it.LinkID, SubmissionPending, items[i].URL); err != nil {
				a.logf("存档投稿 AI 识别结果失败 #%d：%s", it.LinkID, err)
			}
		} else {
			if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "AiRecogJson" = '', "AiRecogAt" = NULL
				WHERE "Id" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()+` AND "Url" = ?`),
				it.LinkID, SubmissionPending, items[i].URL); err != nil {
				a.logf("清除投稿 AI 识别存档失败 #%d：%s", it.LinkID, err)
			}
		}
	}
	recognized := 0
	for _, it := range out {
		if it.Recognized {
			recognized++
		}
	}
	a.auditLog(r, auditSubmissionRecognize, "submission_batch", auditID(id),
		auditDetailf("投稿批次 AI 识别 %d 条，识别成功 %d 条", len(items), recognized))
	writeOK(w, map[string]any{"id": id, "items": out})
}

// toSubmissionRecognizeItem converts a TaskItem into the review-dialog shape,
// computing HasInfo from the content actually present.
func toSubmissionRecognizeItem(linkID int, item TaskItem) submissionRecognizeItem {
	tags := item.Tags
	if tags == nil {
		tags = []string{}
	}
	subs := item.SubLinks
	if subs == nil {
		subs = []string{}
	}
	return submissionRecognizeItem{
		LinkID: linkID, URL: item.URL, Title: item.Title, LinkType: item.LinkType,
		GroupName: item.GroupName, Platform: item.Platform, Summary: item.Summary,
		MemoryPoint: item.MemoryPoint, Version: item.Version, Remark: item.Remark,
		ExtractCode: item.ExtractCode, ExpireAt: item.ExpireAt, SubLinks: subs,
		Tags: tags, Recognized: item.Recognized, Reason: item.Reason,
		HasInfo: recognitionHasInfo(item),
	}
}

// recognitionHasInfo reports whether the recognition produced anything the
// reviewer can use. The LLM's Recognized flag alone is not enough: the
// page-meta fallback fills a usable title/summary without setting it, and a
// bare domain (or the raw line echoed back when no domain parses) is not
// information either.
func recognitionHasInfo(item TaskItem) bool {
	if item.Summary != "" || item.Platform != "" || len(item.Tags) > 0 {
		return true
	}
	// The five adoptable fields count on their own: a result that only
	// found the extract code (or version/remark/expiry/sub-links) is
	// still worth showing, archiving and offering for adoption.
	if strings.TrimSpace(item.Version) != "" || strings.TrimSpace(item.Remark) != "" ||
		strings.TrimSpace(item.ExtractCode) != "" || strings.TrimSpace(item.ExpireAt) != "" ||
		len(item.SubLinks) > 0 {
		return true
	}
	if weakTitle(item.Title, item.URL) {
		return false
	}
	return strings.TrimSpace(item.Title) != strings.TrimSpace(item.URL)
}

// aiAdoptItem is one recognition result the reviewer chose to adopt on approval
// (1C: "采用 AI 识别结果" checkbox in the batch detail modal). Fields lists
// the per-field checkboxes the reviewer left checked — only those fields are
// adopted, unchecked fields keep the submitted values. Mode is the
// 覆盖原内容/追加到原内容 toggle ("overwrite" default, "append"): overwrite
// replaces checked fields with the AI values, append merges them into the
// submitted values (see appendAdoptValue). A nil Fields (old clients) means
// the legacy title+tags adoption. The frontend sends exactly what it
// displayed, so the approved content matches what the reviewer saw — the
// backend never re-runs recognition here.
type aiAdoptItem struct {
	LinkID      int      `json:"linkId"`
	Fields      []string `json:"fields"`
	Mode        string   `json:"mode"`
	Title       string   `json:"title"`
	LinkType    string   `json:"linkType"`
	GroupName   string   `json:"groupName"`
	Platform    string   `json:"platform"`
	Version     string   `json:"version"`
	Summary     string   `json:"summary"`
	Remark      string   `json:"remark"`
	MemoryPoint string   `json:"memoryPoint"`
	ExtractCode string   `json:"extractCode"`
	ExpireAt    string   `json:"expireAt"`
	SubLinks    []string `json:"subLinks"`
	Tags        []string `json:"tags"`
}

type aiAdopt struct {
	items []aiAdoptItem
}

// aiAdoptRequest is the optional approve body {useAi, items}, shared by the
// batch and single-entry approve endpoints (narrow single-adopt logic L2).
type aiAdoptRequest struct {
	UseAI bool          `json:"useAi"`
	Items []aiAdoptItem `json:"items"`
}

// handleAdminBatchDecision POST /api/admin/submissions/batches/{id}/approve|reject
// Approve/reject the whole batch; only processes entries still in pending state.
// Optional body {useAi, items}: with useAi the approval adopts the checked AI
// fields for the matching pending links (1C). No body (old callers,
// reject) means plain approval with the submitted text. The single-entry
// approve endpoint accepts the same body for one link.
func (a *App) handleAdminBatchDecision(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "投稿不存在")
		return
	}
	approve := strings.HasSuffix(r.URL.Path, "/approve")
	var req aiAdoptRequest
	if err := decodeJSON(r, &req, 512<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "参数不正确")
		return
	}
	var adopt *aiAdopt
	if approve && req.UseAI {
		adopt = &aiAdopt{items: req.Items}
	}
	n, adopted, err := a.decideSubmissionBatch(id, approve, adopt)
	if err != nil {
		// P3-6/L3: a missing batch is 404, an already-decided one is 409 —
		// never a 200 with "affected: 0" that reads as success.
		switch {
		case errors.Is(err, errSubmissionNotFound):
			writeErr(w, http.StatusNotFound, "投稿不存在")
		case errors.Is(err, errSubmissionAlreadyHandled):
			writeErr(w, http.StatusConflict, "该批次已处理")
		default:
			writeInternalErr(w, err)
		}
		return
	}
	batchAction := auditSubmissionReject
	if approve {
		batchAction = auditSubmissionApprove
	}
	a.auditLog(r, batchAction, "submission_batch", auditID(id), auditDetailf("投稿批次审核，影响 %d 条", n))
	writeOK(w, map[string]any{"id": id, "affected": n, "approved": approve, "adopted": adopted})
}

// handleAdminBatchDecide POST /api/admin/submissions/batches/decide  body: {ids: [1,2], approve: true}
// Batch review for the checkbox selection in the admin list. Each batch runs in its
// own transaction (via decideSubmissionBatch), so one bad id never blocks the rest;
// failures are reported per id instead of failing the whole request.
func (a *App) handleAdminBatchDecide(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs     []int `json:"ids"`
		Approve bool  `json:"approve"`
	}
	if err := decodeJSON(r, &req, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "参数不正确")
		return
	}
	if len(req.IDs) == 0 {
		writeErr(w, http.StatusBadRequest, "请先选择投稿")
		return
	}
	if len(req.IDs) > 100 {
		writeErr(w, http.StatusBadRequest, "一次最多处理 100 批投稿")
		return
	}
	seen := map[int]bool{}
	affected := 0
	failed := []int{}
	already := []int{}
	for _, id := range req.IDs {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		n, _, err := a.decideSubmissionBatch(id, req.Approve, nil)
		if err != nil {
			// P3-6/L3: already-decided ids are reported separately so the
			// admin can tell "already handled" apart from a real failure;
			// missing ids and other errors go to failed.
			if errors.Is(err, errSubmissionAlreadyHandled) {
				already = append(already, id)
				continue
			}
			a.logf("批量审核投稿 #%d 失败：%s", id, err)
			failed = append(failed, id)
			continue
		}
		affected += n
	}
	batchAction := auditSubmissionReject
	if req.Approve {
		batchAction = auditSubmissionApprove
	}
	a.auditLog(r, batchAction, "submission_batch", "", auditDetailf("投稿批次批量审核，影响 %d 条，失败 %d 批", affected, failed))
	writeOK(w, map[string]any{"affected": affected, "approved": req.Approve, "failed": failed, "already": already})
}

// decideSubmissionBatch approves/rejects one whole batch. The review update and batch
// status recalculation must happen in the same transaction: a crash between the two
// steps would leave dirty state where "all entries reviewed but the batch still pending",
// with no self-healing logic.
// adopt (nil = no adoption) carries the reviewer's checked AI fields (1C);
// returns (affected, adopted, err).
func (a *App) decideSubmissionBatch(id int, approve bool, adopt *aiAdopt) (int, int, error) {
	tx, err := a.db.sql.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	if err := a.lockLinkWriteOrder(tx); err != nil {
		return 0, 0, err
	}

	// Batch approval must also apply user-entered categories: first fetch the
	// original fields of pending entries, then apply categories/tags uniformly
	// after the update and clear PendingTags (same logic as single-entry review).
	var pendings []pendingMeta
	if approve {
		// Lock the pending rows (PG, Id order) before snapshotting
		// their metadata: a concurrent admin edit of tags/group either
		// commits first (snapshot sees it) or waits for the review —
		// approval never applies a stale PendingTags over manual tags.
		pendingQuery := `SELECT "Id","GroupName",COALESCE("Platform",''),COALESCE("PendingTags",''),"Url"
			FROM "Links" WHERE "SubmissionId" = ? AND "SubmissionState" = ? AND "IsDeleted" = ` + a.db.False() + ` ORDER BY "Id"`
		if a.db.pg {
			pendingQuery += ` FOR UPDATE`
		}
		rows, err := tx.Query(a.db.Rebind(pendingQuery), id, SubmissionPending)
		if err != nil {
			return 0, 0, err
		}
		for rows.Next() {
			var m pendingMeta
			if err := rows.Scan(&m.id, &m.group, &m.platform, &m.tags, &m.url); err != nil {
				rows.Close()
				return 0, 0, err
			}
			pendings = append(pendings, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, 0, err
		}
	}

	if !approve && a.db.pg {
		// Same row locks on the reject path (Id order): an edit in
		// flight finishes first instead of writing into a rejected row.
		rows, err := tx.Query(a.db.Rebind(`SELECT "Id" FROM "Links"
			WHERE "SubmissionId" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()+` ORDER BY "Id" FOR UPDATE`), id, SubmissionPending)
		if err != nil {
			return 0, 0, err
		}
		for rows.Next() {
			var linkID int
			if err := rows.Scan(&linkID); err != nil {
				rows.Close()
				return 0, 0, err
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, 0, err
		}
	}

	// 1C adoption runs BEFORE the approve UPDATE below: its title write is
	// guarded by SubmissionState=pending, which only holds while the rows
	// are still pending. (An earlier version ran it after the UPDATE, so the
	// guard never matched and nothing was adopted.)
	adopted := 0
	if approve && adopt != nil && len(adopt.items) > 0 && len(pendings) > 0 {
		adopted, err = a.applyAdoptedAIQ(tx, pendings, adopt.items)
		if err != nil {
			return 0, 0, err
		}
	}

	var res sql.Result
	if approve {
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
			WHERE "SubmissionId" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()),
			SubmissionApproved, id, SubmissionPending)
	} else {
		res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = `+a.db.True()+`, "IsHidden" = `+a.db.True()+`,
			"SubmissionState" = ?, "AiRecogJson" = '', "AiRecogAt" = NULL
			WHERE "SubmissionId" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()),
			SubmissionRejected, id, SubmissionPending)
	}
	if err != nil {
		return 0, 0, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		// P3-6/L3: 0 rows changed means either the batch never existed or
		// every entry was already decided — tell the caller which one
		// instead of returning a silent "success 0". Any adoption above is
		// rolled back with the transaction (deferred Rollback).
		var total int
		if err := tx.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "SubmissionId" = ?`), id).Scan(&total); err != nil {
			return 0, 0, err
		}
		if total == 0 {
			return 0, 0, errSubmissionNotFound
		}
		return 0, 0, errSubmissionAlreadyHandled
	}
	if approve && len(pendings) > 0 {
		if err := a.applyPendingMetaQ(tx, pendings); err != nil {
			return 0, 0, err
		}
	}
	if err := a.syncBatchStatusQ(tx, id); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	if approve && len(pendings) > 0 {
		// Newly published rows queue for icon resolution (pending rows
		// never got any); async like the import tail, and rows already
		// carrying an icon are skipped by iconCandidates.
		ids := make([]int, 0, len(pendings))
		for _, m := range pendings {
			ids = append(ids, m.id)
		}
		a.startIconsForIDs(ids)
	}
	return int(n), adopted, nil
}

// appendAdoptValue merges an AI value into the submitted original for
// 追加到原内容 mode. Semantics per field:
//   - title: space-joined ("原标题 AI标题"), skipped when already contained
//   - summary/remark/memoryPoint: newline-joined, skipped when contained
//   - groupName/platform: comma-merged multi-value atoms, deduped
//     (EqualFold); the system default group 未分类 drops out
//   - version: "原 / AI" when different; extractCode: space-joined codes
//   - linkType/expireAt: single-value fields with no meaningful append —
//     the original wins, except a blank/default （普通网址） original takes
//     the AI value
//
// A blank original always takes the AI value. The edit-prefill mirror in
// admin.js (appendAdoptValueJS) implements the same rules.
func appendAdoptValue(field, orig, ai string) string {
	orig = strings.TrimSpace(orig)
	ai = strings.TrimSpace(ai)
	if orig == "" {
		return ai
	}
	contains := func(hay, needle string) bool {
		return strings.Contains(strings.ToLower(hay), strings.ToLower(needle))
	}
	switch field {
	case "title":
		if contains(orig, ai) {
			return orig
		}
		return orig + " " + ai
	case "summary", "remark", "memoryPoint":
		if contains(orig, ai) {
			return orig
		}
		return orig + "\n" + ai
	case "groupName", "platform":
		atoms := splitCategoryNames(orig)
		if field == "groupName" {
			kept := atoms[:0]
			for _, g := range atoms {
				if g != "未分类" {
					kept = append(kept, g)
				}
			}
			atoms = kept
		}
		for _, g := range splitCategoryNames(ai) {
			if !containsFold(atoms, g) {
				atoms = append(atoms, g)
			}
		}
		if len(atoms) == 0 {
			return ai
		}
		return strings.Join(atoms, ",")
	case "version":
		if contains(orig, ai) {
			return orig
		}
		return orig + " / " + ai
	case "extractCode":
		if contains(orig, ai) {
			return orig
		}
		return orig + " " + ai
	case "linkType":
		if orig == "普通网址" {
			return ai
		}
		return orig
	default: // expireAt and anything else single-value
		return orig
	}
}

// mergeAdoptList appends AI entries after the originals, trimmed and
// deduped (EqualFold) — tags and sub-links in append mode, and plain
// dedupe of the AI list in overwrite mode.
func mergeAdoptList(orig, ai []string) []string {
	var out []string
	for _, v := range append(append([]string{}, orig...), ai...) {
		if v = strings.TrimSpace(v); v != "" && !containsFold(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// applyAdoptedAIQ applies the reviewer's checked AI fields to the pending
// links of this batch, inside the approval transaction. Only payload entries
// naming a still-pending link of this batch are applied; anything else
// (foreign link ids, already-decided entries) is ignored. A repeated linkId
// in the payload is last-wins. Per-field checkboxes: ai.Fields lists the
// checked fields and only those are adopted (unchecked keep the submitted
// values); a nil Fields (old clients) adopts title+tags as before. A checked
// field whose AI value is empty adopts nothing. A title is applied when the
// AI title is non-empty and not a weak (bare-domain) fallback for the link's
// URL (M1: the recognizer fills a bare domain when it cannot find a title,
// and that must never silently overwrite the submitter's real title); tags
// replace (overwrite) or merge into (append) the submitted PendingTags and
// applyPendingMetaQ (called next)
// writes them through the usual replaceTags path and clears PendingTags.
// Group/platform adoption also updates the pendingMeta snapshot so the
// category dictionaries learn the adopted names. Tags are intentionally not
// capped to the public submission entry's 10-tag / 24-rune limits: this is
// the admin-edit path (replaceTags), not the public submission path. Returns
// how many links had at least one field applied ("adopted" counts by
// selection, not by diff — an AI value identical to the submitted one still
// counts).
func (a *App) applyAdoptedAIQ(tx *sql.Tx, pendings []pendingMeta, items []aiAdoptItem) (int, error) {
	byID := make(map[int]aiAdoptItem, len(items))
	for _, it := range items {
		if it.LinkID > 0 {
			byID[it.LinkID] = it
		}
	}
	adopted := 0
	for i := range pendings {
		ai, ok := byID[pendings[i].id]
		if !ok {
			continue
		}
		checked := func(field string) bool {
			if ai.Fields == nil {
				return field == "title" || field == "tags"
			}
			for _, f := range ai.Fields {
				if f == field {
					return true
				}
			}
			return false
		}
		appendMode := ai.Mode == "append"
		// Original values, read inside the approval transaction and
		// guarded by the pending state: append mode merges into them,
		// and a row another admin already decided is skipped entirely
		// (tags/sub-links included, not just the scalar UPDATE).
		orig := map[string]string{}
		{
			var title, linkType, groupName, platform, version, summary, remark, memoryPoint, extractCode, expireAt sql.NullString
			err := tx.QueryRow(a.db.Rebind(`SELECT "Title","LinkType","GroupName","Platform","Version","Summary","Remark","MemoryPoint","ExtractCode","ExpireAt"
				FROM "Links" WHERE "Id" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()),
				pendings[i].id, SubmissionPending).Scan(&title, &linkType, &groupName, &platform, &version, &summary, &remark, &memoryPoint, &extractCode, &expireAt)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return 0, err
			}
			for col, v := range map[string]sql.NullString{
				"Title": title, "LinkType": linkType, "GroupName": groupName, "Platform": platform,
				"Version": version, "Summary": summary, "Remark": remark, "MemoryPoint": memoryPoint,
				"ExtractCode": extractCode, "ExpireAt": expireAt,
			} {
				orig[col] = v.String
			}
		}
		// Scalar columns: checked + non-empty AI value, truncated to the
		// same caps the admin edit path enforces. Overwrite replaces the
		// submitted value; append merges via appendAdoptValue.
		type colVal struct{ col, val string }
		var sets []colVal
		add := func(field, col, val string, cap int) {
			val = strings.TrimSpace(val)
			if !checked(field) || val == "" {
				return
			}
			if appendMode {
				val = appendAdoptValue(field, orig[col], val)
			}
			sets = append(sets, colVal{col, truncateRunes(val, cap)})
		}
		title := strings.TrimSpace(ai.Title)
		// M1: a bare-domain fallback title is not information — skip the
		// title (other checked fields may still be adopted). weakTitle also
		// covers the empty title; the explicit URL equality covers an AI
		// title that echoes the whole URL back.
		if title == "" || weakTitle(title, pendings[i].url) || title == pendings[i].url {
			title = ""
		}
		add("title", "Title", title, linkCapTitle)
		add("linkType", "LinkType", ai.LinkType, linkCapLinkType)
		add("groupName", "GroupName", ai.GroupName, linkCapGroup)
		add("platform", "Platform", ai.Platform, linkCapPlatform)
		add("version", "Version", ai.Version, linkCapVersion)
		add("summary", "Summary", ai.Summary, linkCapSummary)
		add("remark", "Remark", ai.Remark, linkCapRemark)
		add("memoryPoint", "MemoryPoint", ai.MemoryPoint, linkCapMemoryPoint)
		add("extractCode", "ExtractCode", ai.ExtractCode, linkCapExtractCode)
		// ExpireAt: the admin edit path bounds it by length only, but an
		// adopted AI value must be an actual date (the recognition
		// prompt's YYYY-MM-DD contract). An invalid value adopts
		// nothing for this field instead of failing the whole approval
		// or storing model prose as an expiry; the submitted value (if
		// any) stays. Valid slash dates normalize to dashes.
		if exp, ok := normalizeExpireAtValue(ai.ExpireAt); ok {
			add("expireAt", "ExpireAt", exp, linkCapExpireAt)
		}
		var tags []string
		if checked("tags") {
			if appendMode {
				// Merge into the submitted PendingTags, deduped.
				var submitted []string
				_ = json.Unmarshal([]byte(pendings[i].tags), &submitted)
				tags = mergeAdoptList(submitted, ai.Tags)
			} else {
				tags = mergeAdoptList(nil, ai.Tags)
			}
		}
		var subs []SubLinkDto
		if checked("subLinks") {
			var urls []string
			if appendMode {
				rows, err := tx.Query(a.db.Rebind(`SELECT "Url" FROM "LinkSubLinks" WHERE "LinkId" = ? ORDER BY "SortOrder"`), pendings[i].id)
				if err != nil {
					return 0, err
				}
				for rows.Next() {
					var u string
					if err := rows.Scan(&u); err != nil {
						rows.Close()
						return 0, err
					}
					urls = append(urls, u)
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return 0, err
				}
			}
			for _, u := range mergeAdoptList(urls, ai.SubLinks) {
				// Drop unusable AI URLs before replaceSubLinks: a checked
				// subLinks field whose values are all dangerous/overlong
				// must adopt nothing, not wipe the submitted sub-links
				// (replaceSubLinks deletes first, then skips invalid).
				if len(u) > linkCapURLBytes {
					continue
				}
				if _, err := sanitizeLinkURL(u); err != nil {
					continue
				}
				subs = append(subs, SubLinkDto{URL: u})
			}
		}
		if len(sets) == 0 && len(tags) == 0 && len(subs) == 0 {
			continue
		}
		if len(sets) > 0 {
			// L1: guard the write with the pending state, so a link another
			// admin decided between the snapshot SELECT and this UPDATE is
			// not rewritten. If it was decided meanwhile, skip the rest too.
			parts := make([]string, len(sets))
			args := make([]any, 0, len(sets)+2)
			for j, sv := range sets {
				parts[j] = `"` + sv.col + `" = ?`
				args = append(args, sv.val)
			}
			args = append(args, pendings[i].id, SubmissionPending)
			res, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET `+strings.Join(parts, ", ")+
				` WHERE "Id" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()), args...)
			if err != nil {
				return 0, err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			for _, sv := range sets {
				switch sv.col {
				case "GroupName":
					pendings[i].group = sv.val
				case "Platform":
					pendings[i].platform = sv.val
				}
			}
		}
		if len(tags) > 0 {
			raw, err := json.Marshal(tags)
			if err != nil {
				return 0, err
			}
			pendings[i].tags = string(raw)
		}
		if len(subs) > 0 {
			if err := a.replaceSubLinks(tx, pendings[i].id, subs); err != nil {
				return 0, err
			}
		}
		adopted++
	}
	return adopted, nil
}

// ---------- IP allow/deny lists and submission count ranking ----------

// handleAdminIPStats GET /api/admin/submissions/ips?onlyWhite=1&limit=100
func (a *App) handleAdminIPStats(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	onlyWhite := qs.Get("onlyWhite") == "1" || qs.Get("onlyWhite") == "true"
	limit, _ := strconv.Atoi(qs.Get("limit"))
	stats, err := a.listIPStats(onlyWhite, limit)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	rules, err := a.listIPRules()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"stats": stats, "rules": rules})
}

// handleAdminSetIPRule POST /api/admin/submissions/ips  body: {ip, kind, note}
// kind: 1 allowlist / 2 denylist / 0 remove rule.
func (a *App) handleAdminSetIPRule(w http.ResponseWriter, r *http.Request) {
	var req SubmitIpRuleRequest
	if err := decodeJSON(r, &req, 8<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "参数不正确")
		return
	}
	ip := strings.TrimSpace(req.IP)
	if ip == "" {
		writeErr(w, http.StatusBadRequest, "请填写 IP")
		return
	}
	// Accept a single IP or a CIDR block; reject invalid input outright to keep the allowlist from becoming a dead comment.
	if strings.Contains(ip, "/") {
		if _, _, err := net.ParseCIDR(ip); err != nil {
			writeErr(w, http.StatusBadRequest, "IP 段格式不正确，应形如 192.168.1.0/24")
			return
		}
	} else if net.ParseIP(ip) == nil {
		writeErr(w, http.StatusBadRequest, "IP 格式不正确")
		return
	}
	if req.Kind != IPRuleWhite && req.Kind != IPRuleBlack && req.Kind != IPRuleNone {
		writeErr(w, http.StatusBadRequest, "规则类型不正确")
		return
	}
	if err := a.setIPRule(ip, req.Kind, strings.TrimSpace(req.Note)); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditSubmissionIPRule, "ip_rule", ip, auditDetailf("投稿 IP 规则 %s kind=%d", ip, req.Kind))
	writeOK(w, map[string]any{"ip": ip, "kind": req.Kind})
}

// handleAdminDeleteIPRule DELETE /api/admin/submissions/ips/{ip}
func (a *App) handleAdminDeleteIPRule(w http.ResponseWriter, r *http.Request) {
	ip := strings.TrimSpace(r.PathValue("ip"))
	if ip == "" {
		writeErr(w, http.StatusBadRequest, "IP 不能为空")
		return
	}
	if err := a.setIPRule(ip, IPRuleNone, ""); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditSubmissionIPRule, "ip_rule", ip, "删除投稿 IP 规则 "+ip)
	writeOK(w, map[string]any{"ip": ip})
}

// ---------- Notification channel configuration ----------

// maskWebhookURL hides every access_token value of a DingTalk robot webhook URL.
// The host/path stay visible so the admin can tell which robot is configured,
// but the token itself never leaves the server in a GET response or page render.
// URLs without an access_token parameter are returned unchanged.
// P3-9: every occurrence is masked (the old code only masked the first
// one), and the parameter name is matched case-insensitively.
func maskWebhookURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	q := strings.Index(raw, "?")
	if q < 0 {
		return raw
	}
	head, query := raw[:q+1], raw[q+1:]
	frag := ""
	if h := strings.Index(query, "#"); h >= 0 {
		frag, query = query[h:], query[:h]
	}
	parts := strings.Split(query, "&")
	for i, p := range parts {
		kv := strings.SplitN(p, "=", 2)
		if len(kv) == 2 && strings.EqualFold(kv[0], "access_token") {
			parts[i] = kv[0] + "=********"
		}
	}
	return head + strings.Join(parts, "&") + frag
}

func (a *App) notifyToDto(cfg *NotifyConfig) NotifyConfigDto {
	// D1: the notify mask is the shared full mask (maskSecret); there is no
	// separate per-field masking rule anymore.
	dto := NotifyConfigDto{
		DingEnabled: cfg.DingEnabled, DingWebhook: maskWebhookURL(cfg.DingWebhook), DingSecret: maskSecret(cfg.DingSecret),
		MailEnabled: cfg.MailEnabled, SmtpHost: cfg.SmtpHost, SmtpPort: cfg.SmtpPort,
		SmtpUser: cfg.SmtpUser, SmtpPassword: maskSecret(cfg.SmtpPassword),
		MailFrom: cfg.MailFrom, MailTo: cfg.MailTo, UseTLS: cfg.UseTLS, Template: cfg.Template,
		HasPassword:   strings.TrimSpace(cfg.SmtpPassword) != "",
		DigestEnabled: cfg.DigestEnabled, DigestCron: digestCronOrDefault(cfg.DigestCron),
	}
	if cfg.DigestLastSentAt != nil {
		dto.DigestLastSentAt = isoTime(*cfg.DigestLastSentAt)
	}
	if cfg.DigestLastDeliveredAt != nil {
		dto.DigestLastDeliveredAt = isoTime(*cfg.DigestLastDeliveredAt)
	}
	// Next fire time, so the admin can verify the cron expression at a glance.
	// Shown only while the digest is on; an invalid expression shows nothing
	// (the save endpoint rejects invalid expressions, so this is unreachable
	// in practice — a corrupt row must not break the settings page).
	if cfg.DigestEnabled {
		if sched, err := parseCronExpr(dto.DigestCron); err == nil {
			if next, ok := sched.nextFire(time.Now(), 366*24*time.Hour); ok {
				dto.DigestNextRun = isoTime(next)
			}
		}
	}
	matrix, tpl := a.loadNotifyMatrix()
	dto.Matrix = matrix
	dto.CheckTemplate = tpl.Check
	dto.FeedbackTemplate = tpl.Feedback
	return dto
}

// handleGetNotifyConfig GET /api/admin/notify
func (a *App) handleGetNotifyConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := a.loadNotifyConfig()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, a.notifyToDto(cfg))
}

// handleSaveNotifyConfig PUT /api/admin/notify
// Returning ******** or leaving password/signing-secret fields empty means "keep
// the original value", so they are not wiped when editing other fields.
func (a *App) handleSaveNotifyConfig(w http.ResponseWriter, r *http.Request) {
	var req NotifyConfigRequest
	if err := decodeJSON(r, &req, 32<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "参数不正确")
		return
	}
	// Hold digestMu across load + save: the digest tick advances the
	// watermark under the same lock, and a save that loaded the old
	// watermark before the tick (and wrote it back after) would roll the
	// watermark back and re-send the same digest a minute later.
	a.digestMu.Lock()
	defer a.digestMu.Unlock()
	old, err := a.loadNotifyConfig()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	cfg := &NotifyConfig{
		DingEnabled: req.DingEnabled, DingWebhook: strings.TrimSpace(req.DingWebhook),
		MailEnabled: req.MailEnabled, SmtpHost: strings.TrimSpace(req.SmtpHost),
		SmtpPort: req.SmtpPort, SmtpUser: strings.TrimSpace(req.SmtpUser),
		MailFrom: strings.TrimSpace(req.MailFrom), MailTo: strings.TrimSpace(req.MailTo),
		UseTLS: req.UseTLS, Template: strings.TrimSpace(req.Template),
		DigestEnabled: req.DigestEnabled, DigestCron: digestCronOrDefault(req.DigestCron),
		// The digest watermark is carried over, then advanced below when
		// this save (re-)enables the digest or changes its schedule, so
		// neither ever backfills failures from before the save. The
		// last-delivered time is never reset by saving settings.
		DigestLastSentAt:      old.DigestLastSentAt,
		DigestLastDeliveredAt: old.DigestLastDeliveredAt,
	}
	// D1: "masked or empty means keep" is full-value equality with the
	// shared sentinel (isMaskedValue), the same rule as the LLM key.
	if d := strings.TrimSpace(req.DingSecret); d != "" && !isMaskedValue(d) {
		cfg.DingSecret = d
	} else {
		cfg.DingSecret = old.DingSecret
	}
	// A masked webhook (what GET returns) means "keep the saved value": the
	// token never reaches the browser, so the frontend cannot send it back.
	if w := strings.TrimSpace(req.DingWebhook); w != "" && w == maskWebhookURL(old.DingWebhook) {
		cfg.DingWebhook = old.DingWebhook
	}
	if p := strings.TrimSpace(req.SmtpPassword); p != "" && !isMaskedValue(p) {
		cfg.SmtpPassword = p
	} else {
		cfg.SmtpPassword = old.SmtpPassword
	}
	if cfg.Template == "" {
		cfg.Template = defaultNotifyTemplate
	}
	// Weekly digest: an invalid cron expression is rejected here, so a bad
	// value can never be stored (the tick only ever sees valid expressions).
	// Enabling the digest without a channel is allowed: it simply does not
	// push until a channel is configured (the UI hint says so).
	// An expression that parses but can never fire (e.g. February 31) is
	// rejected too: it would otherwise save fine and silently never push.
	if sched, err := parseCronExpr(cfg.DigestCron); err != nil {
		writeErr(w, http.StatusBadRequest, "推送时间 cron 表达式不正确："+err.Error())
		return
	} else if !sched.everFires() {
		writeErr(w, http.StatusBadRequest, "推送时间 cron 表达式没有触发点（如 2 月 31 日不存在），请检查日期与月份的组合")
		return
	} else if err := validateDigestCronInterval(sched); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// (Re-)enabling or rescheduling starts the digest clock now: advance
	// the watermark to the save moment (never backwards) so the first
	// digest after this save covers only failures from now on, instead
	// of immediately backfilling the past interval at the next tick.
	// Saving with the digest already on and the schedule unchanged
	// (channel edits etc.) leaves the watermark alone.
	cronChanged := strings.Join(strings.Fields(digestCronOrDefault(old.DigestCron)), " ") != strings.Join(strings.Fields(cfg.DigestCron), " ")
	if cfg.DigestEnabled && (!old.DigestEnabled || cronChanged) {
		now := time.Now()
		if cfg.DigestLastSentAt == nil || cfg.DigestLastSentAt.Before(now) {
			cfg.DigestLastSentAt = &now
		}
	}
	if cfg.DingEnabled && cfg.DingWebhook == "" {
		writeErr(w, http.StatusBadRequest, "启用钉钉通知时请填写 webhook 地址")
		return
	}
	if cfg.DingWebhook != "" {
		if _, err := validatePublicHTTPURL(cfg.DingWebhook); err != nil {
			writeErr(w, http.StatusBadRequest, "钉钉 webhook 地址不安全："+err.Error())
			return
		}
	}
	if cfg.MailEnabled && (cfg.SmtpHost == "" || cfg.MailTo == "") {
		writeErr(w, http.StatusBadRequest, "启用邮件通知时请填写 SMTP 主机与收件人")
		return
	}
	// P3-9: validate the SMTP port while mail is enabled; port 0 / negative /
	// 99999 used to be stored and only failed later at send time.
	if cfg.MailEnabled && (cfg.SmtpPort < 1 || cfg.SmtpPort > 65535) {
		writeErr(w, http.StatusBadRequest, "SMTP 端口需在 1–65535 之间")
		return
	}
	// Matrix/templates: pointers, omitted keeps current values.
	oldMatrix, oldTpl := a.loadNotifyMatrix()
	matrix, tpl := oldMatrix, oldTpl
	if req.Matrix != nil {
		matrix = *req.Matrix
	}
	if req.CheckTemplate != nil {
		tpl.Check = strings.TrimSpace(*req.CheckTemplate)
	}
	if req.FeedbackTemplate != nil {
		tpl.Feedback = strings.TrimSpace(*req.FeedbackTemplate)
	}
	if !validNotifyTemplate(tpl.Check) || !validNotifyTemplate(tpl.Feedback) ||
		!validNotifyTemplate(cfg.Template) {
		writeErr(w, http.StatusBadRequest, "通知模板太长（最多 "+itoa(notifyTemplateMax)+" 字）")
		return
	}
	if err := a.saveNotifyConfig(cfg); err != nil {
		writeInternalErr(w, err)
		return
	}
	if err := a.saveNotifyMatrix(matrix, tpl); err != nil {
		writeInternalErr(w, err)
		return
	}
	// Changed-item names only: webhook / secret / password values never
	// enter the audit log (masked-or-empty submissions kept the old
	// value above, so a difference here is a real rotation/change).
	var notifyChanged []string
	if cfg.DingEnabled != old.DingEnabled {
		notifyChanged = append(notifyChanged, "钉钉开关")
	}
	if cfg.DingWebhook != old.DingWebhook {
		notifyChanged = append(notifyChanged, "webhook 已变更")
	}
	if cfg.DingSecret != old.DingSecret {
		notifyChanged = append(notifyChanged, "钉钉密钥已轮换")
	}
	if cfg.MailEnabled != old.MailEnabled {
		notifyChanged = append(notifyChanged, "邮件开关")
	}
	if cfg.SmtpHost != old.SmtpHost {
		notifyChanged = append(notifyChanged, "SMTP 主机已变更")
	}
	if cfg.SmtpPort != old.SmtpPort {
		notifyChanged = append(notifyChanged, "SMTP 端口已变更")
	}
	if cfg.SmtpUser != old.SmtpUser {
		notifyChanged = append(notifyChanged, "SMTP 账号已变更")
	}
	if cfg.SmtpPassword != old.SmtpPassword {
		notifyChanged = append(notifyChanged, "SMTP 密码已轮换")
	}
	if cfg.MailFrom != old.MailFrom {
		notifyChanged = append(notifyChanged, "发件人已变更")
	}
	if cfg.MailTo != old.MailTo {
		notifyChanged = append(notifyChanged, "收件人已变更")
	}
	if cfg.UseTLS != old.UseTLS {
		notifyChanged = append(notifyChanged, "TLS 开关")
	}
	oldTemplate := old.Template
	if oldTemplate == "" {
		oldTemplate = defaultNotifyTemplate
	}
	if cfg.Template != oldTemplate {
		notifyChanged = append(notifyChanged, "模板已变更")
	}
	if cfg.DigestEnabled != old.DigestEnabled {
		notifyChanged = append(notifyChanged, "周报开关")
	}
	if cronChanged {
		notifyChanged = append(notifyChanged, "周报计划已变更")
	}
	if matrix != oldMatrix {
		notifyChanged = append(notifyChanged, "通知矩阵已变更")
	}
	if tpl != oldTpl {
		notifyChanged = append(notifyChanged, "事件模板已变更")
	}
	a.auditLog(r, auditSettingsUpdate, "settings", "notify",
		auditDetailf("通知设置变更：钉钉=%v 邮件=%v 周报=%v；%s", cfg.DingEnabled, cfg.MailEnabled, cfg.DigestEnabled,
			auditChangedDetail(notifyChanged)))
	writeOK(w, a.notifyToDto(cfg))
}

// handleTestNotify POST /api/admin/notify/test —— Send a test notification using the currently saved config.
func (a *App) handleTestNotify(w http.ResponseWriter, r *http.Request) {
	cfg, err := a.loadNotifyConfig()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if !cfg.DingEnabled && !cfg.MailEnabled {
		writeErr(w, http.StatusBadRequest, "请先启用至少一个通知渠道")
		return
	}
	text := renderNotify(cfg.Template, notifyPayload{
		Code: "S202612030042", IP: "127.0.0.1", Count: 1, Library: "测试发布库",
		Items: []string{"1. 这是一条测试投稿 https://example.com/test"}, At: time.Now(),
	})
	errs := a.dispatchNotify(text)
	a.auditLog(r, auditNotifyTest, "settings", "notify",
		auditDetailf("发送通知测试（钉钉=%v 邮件=%v；结果：%s）", cfg.DingEnabled, cfg.MailEnabled,
			map[bool]string{true: "成功", false: "失败"}[len(errs) == 0]))
	if len(errs) > 0 {
		// The response body may contain intranet info; log it server-side only and return fixed text to the client.
		for _, e := range errs {
			a.logf("通知测试失败：%s", e)
		}
		writeErr(w, http.StatusBadGateway, "通知发送失败，请检查服务端日志")
		return
	}
	writeOK(w, map[string]any{"ok": true})
}
