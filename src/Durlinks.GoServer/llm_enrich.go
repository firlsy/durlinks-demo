package main

// Single-link and batch AI enrichment (id7 stage 4): enrichOne / applyEnrich /
// handleEnrich plus the batchEnricher background task. Moved verbatim from
// handlers_ai.go (plus the enrichResult type from llm_tags.go); same package,
// no signature changes. handlers_ai.go is deleted after this move.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

type enrichResult struct {
	Tags    []string
	Summary string
	// MemoryPoint is the AI draft of the admin-only one-line memory hint
	// (Links.MemoryPoint, JSON memoryPoint): when the admin would reach
	// for this link, not what it is. A draft only — applyEnrich fills it
	// solely into an empty column and never overwrites a human's text.
	MemoryPoint string
}

// Model-output caps for enrichment. The prompt asks for at most 4 short
// tags and a one-line summary, but model output is untrusted input: a
// runaway response must not land unbounded tags (each one a dictionary
// write in applyEnrich) or an over-long summary in the database. Clamping
// (not rejecting) is right here — enrichment is a background nicety, and
// a truncated result beats failing the whole batch.
const (
	maxEnrichTags     = 4
	maxEnrichTagRunes = 50
	// maxMemoryPointDraftRunes caps an AI memory-point draft well below
	// the column cap (linkCapMemoryPoint): the prompt asks for one line
	// of at most 40 chars, so a 200-char model answer is not a memory
	// point. Human edits may still use the full column.
	maxMemoryPointDraftRunes = 100
)

// clampEnrichResult is the single exit gate for enrichResult values:
// tags are trimmed, EqualFold-deduped, length- and count-capped, the
// summary is trimmed and capped at linkCapSummary, and the memory-point
// draft is cleaned against the summary (enrichOne additionally cleans it
// against the title, which this gate does not know). enrichOne,
// githubFallbackResult and applyEnrich all pass through it, so no caller
// can write an unclamped result.
func clampEnrichResult(r enrichResult) enrichResult {
	tags := dedupeFoldStrings(r.Tags, maxEnrichTags)
	for i, tag := range tags {
		tags[i] = clampRunes(tag, maxEnrichTagRunes)
	}
	// Truncation can make two distinct tags identical; dedupe again.
	r.Tags = dedupeFoldStrings(tags, maxEnrichTags)
	r.Summary = clampRunes(strings.TrimSpace(r.Summary), linkCapSummary)
	r.MemoryPoint = cleanMemoryPointDraft(r.MemoryPoint, "", r.Summary)
	return r
}

// cleanMemoryPointDraft is the exit gate for an AI memory-point draft,
// shared by enrichment and recognition: whitespace is collapsed to one
// line, the text is capped at maxMemoryPointDraftRunes runes, and a draft that
// merely echoes the title or the summary — or that describes a
// security-verification / download thank-you page instead of the link —
// is dropped entirely. A memory point that repeats what the row already
// says is worse than none: the admin reads it to recall when to use the
// link. Human-written memory points never pass through here; the task
// clamp bounds their length only.
func cleanMemoryPointDraft(draft, title, summary string) string {
	s := clampRunes(strings.Join(strings.Fields(draft), " "), maxMemoryPointDraftRunes)
	if s == "" {
		return ""
	}
	if looksLikeVerificationText(s) || looksLikeInterstitialText(s, false) {
		return ""
	}
	if echoOf(s, title) || echoOf(s, summary) {
		return ""
	}
	return s
}

// echoOf reports whether draft merely repeats other: EqualFold after
// trimming whitespace and one trailing sentence mark, so a summary copied
// back with a 。 appended still counts as an echo.
func echoOf(draft, other string) bool {
	normalize := func(s string) string {
		return strings.TrimRight(strings.Join(strings.Fields(s), " "), "。.!！?？")
	}
	o := normalize(other)
	return o != "" && strings.EqualFold(normalize(draft), o)
}

// enrichOne generates tags and a summary for a single link.
func (a *App) enrichOne(ctx context.Context, cfg *LlmConfig, title, linkURL, remark string) (enrichResult, error) {
	// GitHub repos carry an author-written About; fetch it before prompting so the
	// summary describes what the project does instead of guessing from the title.
	about := a.githubAboutFor(ctx, linkURL)
	schema := `{"tags":["标签1","标签2","标签3"],"summary":"一句话摘要","memoryPoint":"一句话记忆点"}`
	prompt := "请依据【名称】和【链接指向的实际内容】为这条下载链接生成标签、摘要与记忆点。\n" +
		"标签规则：\n" +
		"1. 最多4个短标签，只描述资源本身：项目/发行版名（yt-dlp、AlmaLinux、Windows、Chrome）、大版本（AlmaLinux 10，禁止单独写 10）、架构（x86_64、aarch64）、语言或资源类型（GitHub 项目、开源项目、DVD ISO、QCOW2）。\n" +
		"2. 不要输出公司名、基金会、社区、项目组、域名、镜像站名、状态词（稳定/最新/待验证/有效/归档）、孤立数字或泛词（下载、镜像、官网、Linux发行版）。\n" +
		"3. 名称优先，链接只用于补充确认版本、架构和镜像形态；两者不一致时以名称为准。\n" +
		"4. 提供 GitHub 仓库信息时，摘要必须优先采用其中的 About：用一句话说明这个项目是做什么的（英文 About 可译成中文），可以补充主要语言或主题；绝对不能写「无法确认」「无法识别」「未知」这类推辞。\n" +
		"5. 除 GitHub 仓库信息外你无法访问互联网；信息不足时按名称与域名概括，宁可笼统也不要臆造细节。\n" +
		"6. 标签之间不要互相包含，同类只保留最具体的一个。\n" +
		"7. GitHub 仓库的主题（topics）与主要语言可作为标签候选，但仍受上面两条标签规则约束。\n" +
		"摘要：不超过40字，说明这是什么资源，尽量包含项目名、版本、架构或镜像类型中可确认的信息。\n" +
		"记忆点：面向管理员的一句话记忆提示，不超过40字，说明什么时候会用到这条链接（如「适合查 X 时用」「装机/排障时先看这个」），不要复述名称或摘要；信息不足以判断用途时留空字符串。\n" +
		"只输出 JSON：" + schema + "\n" +
		githubAboutContext(about) +
		"\n名称：" + title + "\n链接：" + linkURL + "\n备注：" + remark

	text, err := a.callChat(ctx, cfg, "你是软件发行版与下载资源整理助手，只输出合法 JSON，不要解释。", prompt, 600)
	if err != nil {
		// The About is already a usable answer: don't fail the whole enrichment
		// just because the model timed out or the key ran out of quota.
		if about != nil {
			a.logf("AI 补料失败，改用 GitHub About 生成摘要（%s）：%v", about.FullName, err)
			return githubFallbackResult(about), nil
		}
		return enrichResult{}, err
	}
	var parsed struct {
		Tags        []string `json:"tags"`
		Summary     string   `json:"summary"`
		MemoryPoint string   `json:"memoryPoint"`
	}
	if err := json.Unmarshal([]byte(extractJSONBlock(text)), &parsed); err != nil {
		if about != nil {
			a.logf("AI 补料输出无法解析，改用 GitHub About 生成摘要（%s）：%v", about.FullName, err)
			return githubFallbackResult(about), nil
		}
		return enrichResult{}, fmt.Errorf("解析模型输出失败: %w", err)
	}
	result := enrichResult{
		Tags:        normalizeTags(parsed.Tags, maxEnrichTags),
		Summary:     strings.TrimSpace(parsed.Summary),
		MemoryPoint: parsed.MemoryPoint,
	}
	// "优先把 About 写进摘要": reject refusals / empty output and fall back to
	// the repository description verbatim.
	if about != nil && about.Description != "" && (result.Summary == "" || weakSummary(result.Summary)) {
		result.Summary = githubAboutSummary(about)
	}
	// Clean the draft against the final title/summary pair (the summary may
	// just have been replaced by the About): an echo of either is dropped.
	result.MemoryPoint = cleanMemoryPointDraft(result.MemoryPoint, title, result.Summary)
	return clampEnrichResult(result), nil
}

// githubFallbackResult builds tags and a summary purely from repository
// metadata. MemoryPoint stays empty: repository metadata says what the
// project is, not when the admin would reach for it — inventing a memory
// hint from the About would just echo the summary.
func githubFallbackResult(about *githubAbout) enrichResult {
	if about == nil {
		return enrichResult{}
	}
	tags := []string{"GitHub"}
	if about.Language != "" {
		tags = append(tags, about.Language)
	}
	tags = append(tags, about.Topics...)
	return clampEnrichResult(enrichResult{
		Tags:    normalizeTags(tags, maxEnrichTags),
		Summary: githubRepoBlurb(about),
	})
}

// defaultLLMConfig returns the default usable config: prefer IsDefault, then earliest created.
func (a *App) defaultLLMConfig() (*LlmConfig, error) {
	list, err := a.queryLlmConfigs(` WHERE "IsConfigured" = ` + a.db.True() + ` ORDER BY "IsDefault" DESC, "Id" LIMIT 1`)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	return &list[0], nil
}

// applyEnrich writes enrichment results back to a link (tags are only added, never removed).
// overwriteSummary controls whether an existing summary is overwritten: true for
// user-initiated single enrichment and batch mode "all"; batch mode "missing" must
// pass false, otherwise user-written summaries would be silently overwritten (data loss).
// The memory point ignores overwriteSummary: the AI draft only ever fills an
// empty column, in every mode — a human's memory hint is personal shorthand
// the model cannot improve on, and single enrichment must not clobber it.
func (a *App) applyEnrich(linkID int, r enrichResult, overwriteSummary bool) error {
	_, err := a.applyEnrichReport(linkID, r, overwriteSummary)
	return err
}

// applyEnrichReport is applyEnrich plus whether the memory-point draft
// actually landed (the column was empty). The single-link handler
// reports the draft back only when it was filled: echoing a draft that
// lost to an existing human note would read as "written" when it was
// discarded.
func (a *App) applyEnrichReport(linkID int, r enrichResult, overwriteSummary bool) (memoryFilled bool, err error) {
	// Defense in depth: enrichOne already clamps, but applyEnrich is the
	// write gate, so an unclamped result from any future caller is still
	// bounded here (tags count/length, summary at linkCapSummary).
	r = clampEnrichResult(r)
	tx, err := a.db.sql.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Global lock order (Links, LinkTags, then dictionary): the tag
	// writes below touch the Tags dictionary, and without the table
	// locks a concurrent category write could deadlock against this
	// transaction on PostgreSQL.
	if err := a.lockLinkWriteOrder(tx); err != nil {
		return false, err
	}

	// A pending-review submission (SubmissionState=1) is not an enrichable
	// link: its content is the submitter's, awaiting a human decision, and
	// explicit-id enrichment must not rewrite it. Deleted rows likewise.
	// The link row is locked (PG FOR UPDATE) and re-checked under that
	// lock, so a concurrent delete/review serializes against the
	// enrichment instead of landing between check and tag writes.
	eligibleQuery := `SELECT "Id" FROM "Links" WHERE "Id" = ? AND "IsDeleted" = ` + a.db.False() + ` AND "SubmissionState" <> 1`
	if a.db.pg {
		eligibleQuery += ` FOR UPDATE`
	}
	var eligibleID int
	if err := tx.QueryRow(a.db.Rebind(eligibleQuery), linkID).Scan(&eligibleID); err != nil {
		return false, err // sql.ErrNoRows when deleted/pending/gone
	}

	if r.Summary != "" {
		summarySQL := `UPDATE "Links" SET "Summary" = ? WHERE "Id" = ? AND "IsDeleted" = ` + a.db.False() + ` AND "SubmissionState" <> 1`
		if !overwriteSummary {
			// Only write when the original summary is empty; never touch user-written content
			summarySQL = `UPDATE "Links" SET "Summary" = ? WHERE "Id" = ? AND COALESCE("Summary",'') = '' AND "IsDeleted" = ` + a.db.False() + ` AND "SubmissionState" <> 1`
		}
		if _, err := tx.Exec(a.db.Rebind(summarySQL), r.Summary, linkID); err != nil {
			return false, err
		}
	}
	if r.MemoryPoint != "" {
		// Fill-only, pinned in the WHERE clause (not a read-then-write):
		// a human edit landing concurrently either wins the row lock first
		// (this UPDATE then matches nothing) or overwrites afterwards.
		memorySQL := `UPDATE "Links" SET "MemoryPoint" = ? WHERE "Id" = ? AND COALESCE("MemoryPoint",'') = '' AND "IsDeleted" = ` + a.db.False() + ` AND "SubmissionState" <> 1`
		res, err := tx.Exec(a.db.Rebind(memorySQL), r.MemoryPoint, linkID)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			memoryFilled = true
		}
	}
	// Query existing linked tags first to avoid duplicate inserts hitting the composite primary key.
	// Dedup by EqualFold (ToLower misses a few Unicode pairs, e.g. long s ſ
	// vs s) and reuse the dictionary spelling when one differs only by case,
	// like replaceTags does — otherwise a model returning "ai" next to an
	// existing "AI" recreates the case duplicate P1-1 closed.
	seenNames := newFoldSet(0)
	rows, err := tx.Query(a.db.Rebind(`SELECT tg."Name" FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id"=lt."TagId" WHERE lt."LinkId" = ?`), linkID)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err == nil {
			seenNames.add(n)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()

	// Resolve spellings first, create missing dictionary rows in
	// global sorted order, then link them.
	var names []string
	var missing []dictEntryInsert
	for _, raw := range r.Tags {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, existing, err := findFoldEntry(tx, "Tags", name, 0); err != nil {
			return false, err
		} else if existing != "" {
			name = existing
		} else if !seenNames.has(name) {
			missing = append(missing, dictEntryInsert{table: "Tags", name: name})
		}
		if !seenNames.add(name) {
			continue
		}
		names = append(names, name)
	}
	if err := a.insertDictEntriesSorted(tx, missing); err != nil {
		return false, err
	}
	for _, name := range names {
		var tagID int
		if err := tx.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Tags" WHERE "Name" = ?`), name).Scan(&tagID); err == sql.ErrNoRows {
			if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "Tags" ("Name") VALUES (?) ON CONFLICT ("Name") DO NOTHING`), name); err != nil {
				return false, err
			}
			if err := tx.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Tags" WHERE "Name" = ?`), name).Scan(&tagID); err != nil {
				return false, err
			}
		} else if err != nil {
			return false, err
		}
		if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkTags" ("LinkId","TagId") VALUES (?,?) ON CONFLICT ("LinkId","TagId") DO NOTHING`), linkID, tagID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return memoryFilled, nil
}

// enrichResponse is the single-enrich response shape. memoryPoint is
// the draft only when it actually filled the empty column; when a
// human note already existed the draft was discarded and the field
// stays empty, so neither the UI nor an API caller mistakes it for a
// written value.
func enrichResponse(result enrichResult, memoryFilled bool) map[string]any {
	memoryPoint := ""
	if memoryFilled {
		memoryPoint = result.MemoryPoint
	}
	return map[string]any{"tags": result.Tags, "summary": result.Summary, "memoryPoint": memoryPoint}
}

// handleEnrich POST /api/admin/ai/enrich/{id}
func (a *App) handleEnrich(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	var (
		title, linkURL string
		remark         sql.NullString
	)
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title","Url",COALESCE("Remark",'') FROM "Links" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1 AND `+a.db.siteVisibleLinkCond(`"Links"`)), id).
		Scan(&title, &linkURL, &remark)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	if err != nil {
		writeInternalErr(w, err)
		return
	}

	cfg, err := a.defaultLLMConfig()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if cfg == nil {
		// GitHub links still have a usable source without any LLM: the repo About.
		if about := a.githubAboutFor(r.Context(), linkURL); about != nil {
			result := githubFallbackResult(about)
			filled, err := a.applyEnrichReport(id, result, true)
			if err != nil {
				writeInternalErr(w, err)
				return
			}
			writeOK(w, enrichResponse(result, filled))
			return
		}
		writeErr(w, http.StatusBadRequest, "尚未配置可用的 LLM，请先到「LLM 设置」填写接口与密钥")
		return
	}

	result, err := a.enrichOne(r.Context(), cfg, title, linkURL, remark.String)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "AI 补料失败："+err.Error())
		return
	}
	filled, err := a.applyEnrichReport(id, result, true)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, enrichResponse(result, filled))
}

// ======================= Batch enrichment (background task) =======================

type batchEnricher struct {
	mu         sync.Mutex
	status     BatchEnrichStatus
	cancel     bool
	cancelFn   context.CancelFunc
	jobContext context.Context
}

var globalBatch = &batchEnricher{}

func (b *batchEnricher) snapshot() BatchEnrichStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status
}

func (b *batchEnricher) start(mode string) (context.Context, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.status.Running {
		return nil, false
	}
	now := isoTime(time.Now())
	b.status = BatchEnrichStatus{Running: true, Mode: mode, Message: "准备中…", StartedAt: &now}
	b.cancel = false
	ctx, cf := context.WithCancel(context.Background())
	b.cancelFn = cf
	b.jobContext = ctx
	return ctx, true
}

func (b *batchEnricher) requestCancel() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.status.Running {
		return false
	}
	b.cancel = true
	b.status.CancelRequested = true
	b.status.Message = "正在取消…"
	if b.cancelFn != nil {
		b.cancelFn() // Immediately abort in-flight LLM HTTP requests
	}
	return true
}

func (b *batchEnricher) isCancelled() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cancel
}

func (b *batchEnricher) update(fn func(*BatchEnrichStatus)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fn(&b.status)
}

// handleStartBatchEnrich POST /api/admin/ai/enrich/batch
func (a *App) handleStartBatchEnrich(w http.ResponseWriter, r *http.Request) {
	var req BatchEnrichRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg, err := a.defaultLLMConfig()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if cfg == nil {
		writeErr(w, http.StatusBadRequest, "尚未配置可用的 LLM，请先到「LLM 设置」填写接口与密钥")
		return
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != "all" {
		mode = "missing"
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 200000 {
		limit = 200000
	}
	concurrency := req.Concurrency
	if concurrency <= 0 {
		concurrency = 3
	}
	concurrency = clamp(concurrency, 1, 8)

	// Table selection takes priority: only enrich selected IDs, ignore the "count" limit
	var linkIDs []int
	seen := make(map[int]bool, len(req.LinkIDs))
	for _, id := range req.LinkIDs {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		linkIDs = append(linkIDs, id)
		if len(linkIDs) >= 200000 {
			break
		}
	}

	jobCtx, started := globalBatch.start(mode)
	if !started {
		writeJSON(w, http.StatusConflict, map[string]any{"message": "已有批量补料任务正在运行", "status": globalBatch.snapshot()})
		return
	}
	if len(linkIDs) > 0 {
		globalBatch.update(func(s *BatchEnrichStatus) {
			s.Selected = len(linkIDs)
			s.Message = fmt.Sprintf("已选 %d 条，准备中…", len(linkIDs))
		})
	}

	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				globalBatch.update(func(s *BatchEnrichStatus) {
					s.Running = false
					s.Message = fmt.Sprintf("任务异常：%v", rec)
					now := isoTime(time.Now())
					s.FinishedAt = &now
				})
			}
		}()
		a.runBatchEnrich(jobCtx, cfg, mode, limit, concurrency, req.LibraryID, linkIDs)
	}()
	a.auditLog(r, auditEnrichBatchStart, "enrich_task", "",
		auditDetailf("启动 AI 批量补料 mode=%s 上限=%d 并发=%d 选中=%d 发布库=%d", mode, limit, concurrency, len(linkIDs), req.LibraryID))
	writeOK(w, map[string]any{"started": true, "status": globalBatch.snapshot()})
}

// runBatchEnrich fetches candidate links and consumes them at the given concurrency.
// When linkIDs is non-empty, only links selected in the table are processed.
func (a *App) runBatchEnrich(ctx context.Context, cfg *LlmConfig, mode string, limit, concurrency, libraryID int, linkIDs []int) {
	// Pending-review submissions are never enrichment candidates, whether
	// they arrive via explicit selection or the mode/limit scan.
	cond := `"IsDeleted" = ` + a.db.False() + ` AND "SubmissionState" <> 1 AND ` + a.db.siteVisibleLinkCond(`"Links"`)
	if libraryID > 0 {
		cond += fmt.Sprintf(` AND "LibraryId" = %d`, libraryID)
	}
	if mode == "missing" {
		// Empty summary OR no tags at all
		cond += ` AND (COALESCE("Summary",'') = '' OR NOT EXISTS (SELECT 1 FROM "LinkTags" lt WHERE lt."LinkId" = "Links"."Id"))`
	}
	// Explicit selections can carry up to 200000 ids; one IN (...) for all
	// of them would blow past SQLite's variable limit (and needlessly
	// approach PostgreSQL's). Query in maxINChunk slices and merge — the
	// selection-order sort below restores the user's order.
	var ids []int
	queryChunk := func(chunk []int, queryLimit int) error {
		c := cond
		args := make([]any, 0, len(chunk)+1)
		if len(chunk) > 0 {
			c += ` AND "Id" IN (` + placeholders(len(chunk)) + `)`
			args = append(args, intsToArgs(chunk)...)
		}
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE `+c+` ORDER BY "SortOrder","Id" LIMIT ?`), append(args, queryLimit)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int
			if err := rows.Scan(&id); err == nil {
				ids = append(ids, id)
			}
		}
		return rows.Err()
	}
	var queryErr error
	if len(linkIDs) > 0 {
		for _, chunk := range chunkInts(linkIDs, maxINChunk) {
			if queryErr = queryChunk(chunk, len(chunk)); queryErr != nil {
				break
			}
		}
	} else {
		queryErr = queryChunk(nil, limit)
	}
	if queryErr != nil {
		globalBatch.update(func(s *BatchEnrichStatus) {
			s.Running = false
			s.Message = "查询待补料链接失败：" + queryErr.Error()
			now := isoTime(time.Now())
			s.FinishedAt = &now
		})
		return
	}

	// In selection mode, process links in the user's selection order so progress maps to the selection one-to-one
	if len(linkIDs) > 0 {
		order := make(map[int]int, len(linkIDs))
		for i, id := range linkIDs {
			order[id] = i
		}
		sort.SliceStable(ids, func(i, j int) bool { return order[ids[i]] < order[ids[j]] })
	}

	globalBatch.update(func(s *BatchEnrichStatus) {
		s.Total = len(ids)
		s.Message = fmt.Sprintf("共 %d 条待补料", len(ids))
	})
	if len(ids) == 0 {
		globalBatch.update(func(s *BatchEnrichStatus) {
			s.Running = false
			s.Message = "没有需要补料的链接"
			now := isoTime(time.Now())
			s.FinishedAt = &now
		})
		return
	}

	jobs := make(chan int, concurrency)
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				// Finish immediately when ctx is cancelled (user clicks cancel); relying only
				// on isCancelled would withdraw all receivers while the producer is blocked
				// on jobs <- id, leaving the task permanently stuck
				if ctx.Err() != nil || globalBatch.isCancelled() {
					return
				}
				var (
					title, linkURL string
					remark         sql.NullString
				)
				// No site-hidden filter here: the candidate snapshot was
				// taken at batch start, and a started batch finishes even
				// if its library is hidden mid-run (2B).
				qerr := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title","Url",COALESCE("Remark",'') FROM "Links" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1`), id).
					Scan(&title, &linkURL, &remark)
				if qerr != nil {
					globalBatch.update(func(s *BatchEnrichStatus) {
						s.Processed++
						s.Failed++
					})
					continue
				}
				res, eerr := a.enrichOne(ctx, cfg, title, linkURL, remark.String)
				if eerr != nil {
					a.logf("批量补料失败 id=%d: %v", id, eerr)
					globalBatch.update(func(s *BatchEnrichStatus) {
						s.Processed++
						s.Failed++
						s.Message = fmt.Sprintf("进行中… %d/%d（失败 %d）", s.Processed, s.Total, s.Failed)
					})
					continue
				}
				// Only mode=all overwrites summaries; mode=missing fills gaps only, protecting user-written content
				aerr := a.applyEnrich(id, res, mode == "all")
				globalBatch.update(func(s *BatchEnrichStatus) {
					s.Processed++
					if aerr != nil {
						s.Failed++
					} else if res.Summary == "" && len(res.Tags) == 0 && res.MemoryPoint == "" {
						s.Skipped++
					} else {
						s.Succeeded++
					}
					s.Message = fmt.Sprintf("进行中… %d/%d", s.Processed, s.Total)
				})
			}
		}()
	}
	// The producer must be cancellable, otherwise after all workers exit, jobs <- id
	// blocks forever, close(jobs)/wg.Wait()/status finalization never run, and the
	// task keeps showing "running"
sendLoop:
	for _, id := range ids {
		select {
		case jobs <- id:
		case <-ctx.Done():
			break sendLoop
		}
	}
	close(jobs)
	wg.Wait()

	globalBatch.update(func(s *BatchEnrichStatus) {
		s.Running = false
		now := isoTime(time.Now())
		s.FinishedAt = &now
		if s.CancelRequested {
			s.Message = fmt.Sprintf("已取消：处理 %d 条，成功 %d 条", s.Processed, s.Succeeded)
		} else {
			s.Message = fmt.Sprintf("完成：处理 %d 条，成功 %d，失败 %d，跳过 %d", s.Processed, s.Succeeded, s.Failed, s.Skipped)
		}
	})
}

// handleBatchEnrichStatus GET /api/admin/ai/enrich/batch/status
func (a *App) handleBatchEnrichStatus(w http.ResponseWriter, r *http.Request) {
	writeOK(w, globalBatch.snapshot())
}

// handleCancelBatchEnrich POST /api/admin/ai/enrich/batch/cancel
func (a *App) handleCancelBatchEnrich(w http.ResponseWriter, r *http.Request) {
	ok := globalBatch.requestCancel()
	if ok {
		a.auditLog(r, auditEnrichBatchCancel, "enrich_task", "", "取消 AI 批量补料")
	}
	writeOK(w, map[string]any{"requested": ok, "status": globalBatch.snapshot()})
}
