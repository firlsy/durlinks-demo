package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Recognition as a background task
//
// Recognition of 100 lines can take minutes, and the old modal kept the browser
// waiting on the request (closing it lost everything). A task is now persisted
// first and recognized in the background, so the admin can close the window and
// come back to the task center to preview / edit / delete / import it.

const (
	taskRunning = "running"
	// taskImporting is the atomic import claim: exactly one importer moves
	// ready/failed → importing, everyone else (second import, cancel,
	// edit, retry, delete) loses with 409 until it lands imported or
	// reverts. Transient like running; a crash mid-import leaves it for
	// the startup reset (same treatment as running recognition).
	taskImporting = "importing"
	taskReady     = "ready"
	taskFailed    = "failed"
	taskImported  = "imported"
	taskCancelled = "cancelled"

	maxTaskLines = 100 // matches the old per-request recognition cap

	// List defaults: 20 rows fit a 1080p viewport at the compact row height.
	taskPageSize    = 20
	taskMaxPageSize = 100
)

// TaskPage is the paged shape of GET /api/admin/import/tasks: the current page
// plus global status counts. The tab badges must count all tasks, not just the
// page being viewed, so counts are computed over the whole table.
type TaskPage struct {
	Items    []ImportTaskDto `json:"items"`
	Total    int             `json:"total"`
	Page     int             `json:"page"`
	PageSize int             `json:"pageSize"`
	Counts   map[string]int  `json:"counts"`
}

// TaskItem is one recognized row, aligned with the 新建链接 draft columns so the
// frontend can reuse the draft editor verbatim.
type TaskItem struct {
	RawText   string   `json:"rawText"`
	URL       string   `json:"url"`
	Title     string   `json:"title"`
	LinkType  string   `json:"linkType"`
	GroupName string   `json:"groupName"`
	Platform  string   `json:"platform"`
	Summary   string   `json:"summary"`
	Tags      []string `json:"tags"`
	// MemoryPoint is the admin-only memory hint: the recognition draft
	// lands here for review/edit, and a manual edit wins over the draft
	// (applyLinkInfo only fills an empty value).
	MemoryPoint string   `json:"memoryPoint"`
	Version     string   `json:"version"`
	Remark      string   `json:"remark"`
	ExtractCode string   `json:"extractCode"`
	ExpireAt    string   `json:"expireAt"`
	SubLinks    []string `json:"subLinks"`
	Recognized  bool     `json:"recognized"`
	Reason      string   `json:"reason"`
	// SummaryFrom records summary provenance ("local" for deterministic
	// URL inference, "github"/"page"/"ai" otherwise) so the merge into a
	// task row does not lose where the draft came from.
	SummaryFrom string `json:"summaryFrom,omitempty"`
}

type ImportTaskDto struct {
	ID          int        `json:"id"`
	LibraryID   int        `json:"libraryId"`
	LibraryName string     `json:"libraryName"`
	Status      string     `json:"status"`
	ItemCount   int        `json:"itemCount"`
	DoneCount   int        `json:"doneCount"`
	Message     string     `json:"message"`
	Text        string     `json:"text"`
	Items       []TaskItem `json:"items"`
	// Preview is a short "title / title" line for the list; the full rows are
	// only sent by the detail endpoint (100 rows per task is far too much for a list).
	Preview   string `json:"preview"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

// taskRunGuard keeps one recognition run per task: retry while running is refused
// instead of racing two workers writing the same row.
type taskRunSet struct {
	mu sync.Mutex
	m  map[int]bool
}

var taskRunGuard = &taskRunSet{m: map[int]bool{}}

func (g *taskRunSet) acquire(id int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.m[id] {
		return false
	}
	g.m[id] = true
	return true
}

func (g *taskRunSet) release(id int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.m, id)
}

func (g *taskRunSet) running(id int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.m[id]
}

// linkLinesForTask trims the pasted text and keeps only lines that carry a link.
func linkLinesForTask(text string) []string {
	var out []string
	for _, l := range strings.FieldsFunc(text, func(c rune) bool { return c == '\n' || c == '\r' }) {
		if s := strings.TrimSpace(l); s != "" && importLinkPattern.MatchString(s) {
			out = append(out, s)
		}
	}
	return out
}

func (a *App) taskLibraryName(id int) string {
	var name string
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Name" FROM "PublishLibraries" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()), id).Scan(&name)
	if err != nil {
		return ""
	}
	return name
}

// taskPreviewLine joins the first n titles for the task list.
func taskPreviewLine(items []TaskItem, n int) string {
	var parts []string
	for _, it := range items {
		if len(parts) >= n {
			break
		}
		s := strings.TrimSpace(it.Title)
		if s == "" {
			s = it.URL
		}
		if s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " / ")
}

func (a *App) loadTask(id int) (*ImportTaskDto, error) {
	var (
		t                    ImportTaskDto
		libID                *int
		itemsRaw             string
		createdAt, updatedAt any
	)
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id","LibraryId","Text","Status","ItemCount","DoneCount","ItemsJson","Message","CreatedAt","UpdatedAt"
		FROM "ImportTasks" WHERE "Id" = ?`), id).
		Scan(&t.ID, &libID, &t.Text, &t.Status, &t.ItemCount, &t.DoneCount, &itemsRaw, &t.Message, &createdAt, &updatedAt)
	if err != nil {
		return nil, err
	}
	if libID != nil {
		t.LibraryID = *libID
		t.LibraryName = a.taskLibraryName(*libID)
	}
	t.CreatedAt = isoTime(scanTime(createdAt))
	t.UpdatedAt = isoTime(scanTime(updatedAt))
	if !decodeTaskItems(itemsRaw, &t.Items) {
		t.Items = []TaskItem{}
	}
	return &t, nil
}

var errTaskSiteHidden = errors.New("任务目标发布库已全站隐藏")

// taskSiteHidden reports whether the task targets a site-hidden library.
// Such tasks are invisible and frozen (get/update/retry/import blocked);
// cancel/delete stay allowed so they can still be cleaned up.
func (a *App) taskSiteHidden(t *ImportTaskDto) (bool, error) {
	if t == nil || t.LibraryID <= 0 {
		return false, nil
	}
	return a.db.isSiteHiddenLibrary(t.LibraryID)
}

func decodeTaskItems(raw string, dst *[]TaskItem) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		*dst = []TaskItem{}
		return true
	}
	if err := json.Unmarshal([]byte(raw), dst); err != nil {
		return false
	}
	if *dst == nil {
		*dst = []TaskItem{}
	}
	return true
}

func encodeTaskItems(items []TaskItem) string {
	if items == nil {
		items = []TaskItem{}
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// createTask inserts the row first, then recognizes in the background, so the
// HTTP request returns immediately and the task never gets lost on close.
func (a *App) createTask(text string, libraryID int, lines []string) *ImportTaskDto {
	now := time.Now().UTC()
	var libArg any
	if libraryID > 0 {
		libArg = libraryID
	}
	insertSQL := `INSERT INTO "ImportTasks"
		("LibraryId","Text","Status","ItemCount","DoneCount","ItemsJson","Message","CreatedAt","UpdatedAt")
		VALUES (?,?,?,?,?,?,?,?,?)`
	insertArgs := []any{libArg, text, taskRunning, len(lines), 0, "[]", "排队中…", isoTime(now), isoTime(now)}
	// The id comes back with RETURNING on Postgres (pgx never reports it via
	// LastInsertId); SQLite reports it via LastInsertId. No MAX(Id) fallback:
	// under concurrent creates it can hand back another task's id and start
	// recognition on (and return) the wrong row.
	var id int
	if a.db.pg {
		if err := a.db.sql.QueryRow(a.db.Rebind(insertSQL+` RETURNING "Id"`), insertArgs...).Scan(&id); err != nil {
			a.logf("创建识别任务失败：%v", err)
			return nil
		}
	} else {
		res, err := a.db.sql.Exec(a.db.Rebind(insertSQL), insertArgs...)
		if err != nil {
			a.logf("创建识别任务失败：%v", err)
			return nil
		}
		id64, err := res.LastInsertId()
		if err != nil || id64 <= 0 {
			a.logf("创建识别任务失败：LastInsertId err=%v id=%d", err, id64)
			return nil
		}
		id = int(id64)
	}
	go a.runTaskRecognition(id, lines)
	t, _ := a.loadTask(id)
	return t
}

// runTaskRecognition recognizes each line (4 workers, same as the old sync
// handler), updating progress as it goes so the task center shows movement.
func (a *App) runTaskRecognition(taskID int, lines []string) {
	if !taskRunGuard.acquire(taskID) {
		return
	}
	defer taskRunGuard.release(taskID)
	if len(lines) == 0 {
		a.updateTaskProgress(taskID, taskFailed, 0, "没有可识别的链接", []TaskItem{})
		return
	}

	cfg, cfgErr := a.defaultLLMConfig()
	if cfgErr != nil {
		a.logf("识别任务 #%d 读取模型配置失败：%v", taskID, cfgErr)
	}
	results := make([]TaskItem, len(lines))
	done := 0
	var mu sync.Mutex
	items := make([]TaskItem, len(lines))

	const workers = 4
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i := range lines {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(context.Background(), backgroundRecognizeBudget)
			defer cancel()
			results[i] = a.recognizeTaskLineWithModelTimeout(ctx, cfg, lines[i], llmBackgroundRecognizeTimeout)
			mu.Lock()
			items[i] = results[i]
			done++
			snapshot := append([]TaskItem(nil), items...)
			n := done
			mu.Unlock()
			// Persist progress in place: a closed browser must not lose finished rows.
			a.updateTaskProgress(taskID, taskRunning, n, "识别中…", snapshot)
		}(i)
	}
	wg.Wait()

	recognized := 0
	localRows := 0
	failedRows := 0
	for _, it := range results {
		if it.Recognized {
			recognized++
			if strings.HasPrefix(it.Reason, "本地推断") {
				localRows++
			}
		} else if it.Reason != "" {
			failedRows++
		}
	}
	status := taskReady
	msg := "识别完成：" + itoa(recognized) + "/" + itoa(len(results)) + " 行已识别"
	if localRows > 0 {
		msg += "（其中 " + itoa(localRows) + " 行本地推断）"
	}
	if cfg == nil {
		msg = "未配置可用模型：已按网页标题与简介填充基础信息"
		if localRows > 0 {
			msg += "，" + itoa(localRows) + " 行下载链接已本地推断"
		}
	}
	if failedRows > 0 {
		msg += "，" + itoa(failedRows) + " 行失败（可预览后手动补全）"
	}
	a.updateTaskProgress(taskID, status, len(results), msg, results)
}

// recognizeTaskLine is one row: LLM recognition when a model is configured,
// otherwise the page's own title/description so the row is still useful.
// Synchronous callers (submission recognition) keep the 25s model budget.
func (a *App) recognizeTaskLine(ctx context.Context, cfg *LlmConfig, line string) TaskItem {
	return a.recognizeTaskLineWithModelTimeout(ctx, cfg, line, llmRecognizeTimeout)
}

func (a *App) recognizeTaskLineWithModelTimeout(ctx context.Context, cfg *LlmConfig, line string, modelTimeout time.Duration) TaskItem {
	item := taskItemFallback(line)
	if cfg != nil {
		info := a.recognizeLinkWithModelTimeout(ctx, cfg, line, modelTimeout)
		applyLinkInfo(&item, info)
		return item
	}
	// A security-verification page ("安全验证" / "Just a moment…") is not site
	// content; using it would write the challenge into the title/summary,
	// and it is not evidence of a download either, so it also suppresses
	// local download inference below.
	meta := a.pageMetaFor(ctx, line)
	// No model: a download thank-you / direct link is still inferable from
	// the URL alone (dv=win, build=stable), so it lands recognized instead
	// of as a bare-URL row. A download-trigger page ("Thanks for
	// downloading…") names the act, not the file, so the URL draft beats
	// it — but a fetched page with normal content (an ordinary /download
	// landing page) outranks URL guessing and suppresses inference.
	if meta == nil || meta.isDownloadInterstitial() {
		if local, ok := localDownloadInference(line, meta != nil && meta.isDownloadInterstitial()); ok {
			local.Reason = localInferenceReason("未配置可用模型")
			applyLinkInfo(&item, local)
			return item
		}
	}
	if meta != nil && !meta.isSecurityVerification() && !meta.isDownloadInterstitial() {
		if meta.Title != "" {
			item.Title = meta.Title
		}
		if b := pageMetaBlurb(meta); b != "" {
			item.Summary = b
		}
	}
	// Page titles/descriptions are untrusted too: same caps as model output.
	clampTaskItem(&item)
	return item
}

// taskItemFallback builds the minimum row even when nothing is known.
func taskItemFallback(line string) TaskItem {
	u := extractURL(line)
	if u == "" {
		u = line
	}
	title := fallbackTitle(u)
	return TaskItem{
		RawText: line, URL: u, Title: title, LinkType: "普通网址",
		GroupName: "未分类", Tags: []string{}, SubLinks: []string{},
	}
}

// Recognition model-output caps. The prompt asks for at most 5 tags and
// short fields, but model output is untrusted: whatever lands in a task
// row is persisted as ItemsJson and later imported, so fields are clamped
// at this exit (truncate, not reject — the row is an editable draft the
// admin reviews before import, unlike a file restore).
const (
	maxRecognizeTags     = 5
	maxRecognizeTagRunes = 50
	// maxTaskRawTextRunes bounds one pasted line kept in a task row
	// (persisted as ItemsJson and echoed to the frontend).
	maxTaskRawTextRunes = 4000
	// maxTaskTagsInput bounds how many raw tags clampTaskItemCaps
	// examines; the kept set is capped far below this.
	maxTaskTagsInput = 512
)

// clampMultiValueField caps a comma-separated group/platform field at
// maxAtoms atoms of at most atomRunes each, deduped EqualFold, in linear
// time. It is the truncation counterpart of validateParsedLink's
// rejection for the same fields.
func clampMultiValueField(v string, maxAtoms, atomRunes int) string {
	// Bound the split: a model/client field of megabytes of duplicate
	// atoms must not allocate a slice per atom just to keep maxAtoms.
	v = clampRunes(v, (maxAtoms+1)*(atomRunes+1))
	atoms := dedupeFoldStrings(splitMultiValue(v), maxAtoms)
	for i, atom := range atoms {
		atoms[i] = clampRunes(atom, atomRunes)
	}
	return strings.Join(dedupeFoldStrings(atoms, maxAtoms), ",")
}

// clampTaskItem bounds every field of one task row to the same caps the
// import pipeline enforces, so a model response (or an edited draft sent
// back by the client) can never persist or import an unbounded row.
func clampTaskItem(it *TaskItem) {
	clampTaskItemCaps(it, maxRecognizeTags, maxRecognizeTagRunes)
}

// clampTaskItemCaps is clampTaskItem with explicit tag caps: model output
// gets the strict recognition caps, an admin-edited draft gets the looser
// import caps (the admin may legitimately add more tags than the model).
func clampTaskItemCaps(it *TaskItem, maxTags, tagRunes int) {
	it.RawText = clampRunes(strings.TrimSpace(it.RawText), maxTaskRawTextRunes)
	// URL: at most maxImportURLLines lines and linkCapURLBytes total,
	// the same bounds the import pipeline enforces.
	urlLines := splitLines(it.URL)
	if len(urlLines) > maxImportURLLines {
		urlLines = urlLines[:maxImportURLLines]
	}
	it.URL = clampRunes(strings.Join(urlLines, "\n"), linkCapURLBytes)
	it.Title = clampRunes(strings.TrimSpace(it.Title), linkCapTitle)
	it.LinkType = clampRunes(strings.TrimSpace(it.LinkType), linkCapLinkType)
	it.GroupName = clampMultiValueField(it.GroupName, maxImportGroupAtoms, linkCapGroup)
	it.Platform = clampMultiValueField(it.Platform, maxImportPlatformAtoms, linkCapPlatform)
	it.Summary = clampRunes(strings.TrimSpace(it.Summary), linkCapSummary)
	// Length only, no echo guard: this clamp also bounds the admin's own
	// edited draft, and a human may legitimately write a memory point
	// that repeats the title. AI drafts are echo-guarded earlier, in
	// clampLinkInfo / cleanMemoryPointDraft.
	it.MemoryPoint = clampRunes(strings.TrimSpace(it.MemoryPoint), linkCapMemoryPoint)
	it.Version = clampRunes(strings.TrimSpace(it.Version), linkCapVersion)
	it.Remark = clampRunes(strings.TrimSpace(it.Remark), linkCapRemark)
	it.ExtractCode = clampRunes(strings.TrimSpace(it.ExtractCode), linkCapExtractCode)
	it.ExpireAt = clampRunes(strings.TrimSpace(it.ExpireAt), linkCapExpireAt)
	rawTags := it.Tags
	if len(rawTags) > maxTaskTagsInput {
		rawTags = rawTags[:maxTaskTagsInput]
	}
	tags := dedupeFoldStrings(rawTags, maxTags)
	for i, tag := range tags {
		tags[i] = clampRunes(tag, tagRunes)
	}
	it.Tags = dedupeFoldStrings(tags, maxTags)
	if it.Tags == nil {
		it.Tags = []string{}
	}
	subs := make([]string, 0, min(len(it.SubLinks), maxImportSubLinks))
	for _, sub := range it.SubLinks {
		sub = strings.TrimSpace(sub)
		if sub == "" || len(sub) > linkCapURLBytes {
			continue
		}
		subs = append(subs, sub)
		if len(subs) >= maxImportSubLinks {
			break
		}
	}
	it.SubLinks = subs
	it.Reason = clampRunes(strings.TrimSpace(it.Reason), 500)
}

// applyLinkInfo merges the Recognized result, keeping the source-derived
// title/summary even when the model failed (same rule as the sync handler).
// The merged row is clamped: model fields are untrusted input.
func applyLinkInfo(item *TaskItem, info linkInfo) {
	if info.Title != "" {
		item.Title = info.Title
	}
	if info.Recognized {
		item.Recognized = true
		if info.LinkType != "" {
			item.LinkType = info.LinkType
		}
		if info.GroupName != "" {
			item.GroupName = info.GroupName
		}
		item.Platform = info.Platform
		item.Tags = info.Tags
		if item.Tags == nil {
			item.Tags = []string{}
		}
	}
	if item.Summary == "" && info.Summary != "" {
		item.Summary = info.Summary
	}
	// Manual edit wins: the draft only fills an empty memory point, the
	// same non-overwrite rule applyEnrich uses for the stored column.
	if item.MemoryPoint == "" && info.MemoryPoint != "" {
		item.MemoryPoint = info.MemoryPoint
	}
	// The five adoptable fields follow the same fill-empty rule: a value
	// already on the row (manual edit / submitted text) is never
	// overwritten by the AI draft. Sub-link titles stop at linkInfo —
	// TaskItem carries URL strings (the wire/archive contract).
	if item.Version == "" {
		item.Version = info.Version
	}
	if item.Remark == "" {
		item.Remark = info.Remark
	}
	if item.ExtractCode == "" {
		item.ExtractCode = info.ExtractCode
	}
	if item.ExpireAt == "" {
		item.ExpireAt = info.ExpireAt
	}
	if len(item.SubLinks) == 0 && len(info.SubLinks) > 0 {
		subs := make([]string, 0, len(info.SubLinks))
		for _, sub := range info.SubLinks {
			subs = append(subs, sub.URL)
		}
		item.SubLinks = subs
	}
	item.Reason = info.Reason
	if info.SummaryFrom != "" {
		item.SummaryFrom = info.SummaryFrom
	}
	clampTaskItem(item)
}

func (a *App) updateTaskProgress(id int, status string, done int, message string, items []TaskItem) {
	_, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "ImportTasks" SET "Status" = ?, "DoneCount" = ?, "Message" = ?, "ItemsJson" = ?, "UpdatedAt" = ? WHERE "Id" = ?`),
		status, done, message, encodeTaskItems(items), isoTime(time.Now()), id)
	if err != nil {
		a.logf("更新识别任务 #%d 失败：%v", id, err)
	}
}

// ---------- HTTP handlers ----------

// handleListImportTasks GET /api/admin/import/tasks?page=&pageSize=&status=&q=
// status: "" (all) | running | ready | failed | imported | cancelled; anything else is 400.
// q matches the pasted text, the recognized rows (ItemsJson) and the status
// message. The page is clamped to the last page, like queryLinksClamped.
func (a *App) handleListImportTasks(w http.ResponseWriter, r *http.Request) {
	page := queryInt(r, "page", 1)
	if page < 1 {
		page = 1
	}
	size := clamp(queryInt(r, "pageSize", taskPageSize), 1, taskMaxPageSize)
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	switch status {
	case "", taskRunning, taskImporting, taskReady, taskFailed, taskImported, taskCancelled:
	default:
		writeErr(w, http.StatusBadRequest, "未知的筛选状态")
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))

	where, args := taskListWhere(a, status, q)
	var total int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "ImportTasks" WHERE `+where), args...).Scan(&total); err != nil {
		writeInternalErr(w, err)
		return
	}
	maxPage := 1
	if total > 0 {
		maxPage = (total + size - 1) / size
	}
	if page > maxPage {
		page = maxPage
	}
	// LIMIT/OFFSET are %d-formatted ints from clamped values, never user strings.
	rows, err := a.db.sql.Query(a.db.Rebind(fmt.Sprintf(`SELECT "Id" FROM "ImportTasks" WHERE %s ORDER BY "Id" DESC LIMIT %d OFFSET %d`, where, size, (page-1)*size)), args...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	ids := []int{}
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}
	out := make([]ImportTaskDto, 0, len(ids))
	for _, id := range ids {
		if t, err := a.loadTask(id); err == nil && t != nil {
			t.Preview = taskPreviewLine(t.Items, 2)
			t.Items = nil
			out = append(out, *t)
		}
	}
	counts, err := a.taskStatusCounts()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, TaskPage{Items: out, Total: total, Page: page, PageSize: size, Counts: counts})
}

// taskListWhere builds the WHERE clause (and args) for the task list: an exact
// status match plus a q search over the pasted text, the recognized rows and
// the status message. q is LIKE-escaped, unlike the checks list (P3-1).
func taskListWhere(a *App, status, q string) (string, []any) {
	where := a.db.siteVisibleTaskCond(`"ImportTasks"`)
	args := []any{}
	if status != "" {
		where += ` AND "Status" = ?`
		args = append(args, status)
	}
	if q != "" {
		like := "%" + escapeLike(q) + "%"
		op := a.db.likeOp()
		where += ` AND ("Text" ` + op + ` ? ESCAPE '\' OR "ItemsJson" ` + op + ` ? ESCAPE '\' OR "Message" ` + op + ` ? ESCAPE '\')`
		args = append(args, like, like, like)
	}
	return where, args
}

// taskStatusCounts counts tasks per status over the whole table (unfiltered:
// the tab badges show global numbers, like checkCounts on the checks page).
// "total" is the sum of all statuses.
func (a *App) taskStatusCounts() (map[string]int, error) {
	counts := map[string]int{"total": 0, taskRunning: 0, taskImporting: 0, taskReady: 0, taskFailed: 0, taskImported: 0, taskCancelled: 0}
	rows, err := a.db.sql.Query(`SELECT "Status", COUNT(*) FROM "ImportTasks" WHERE ` + a.db.siteVisibleTaskCond(`"ImportTasks"`) + ` GROUP BY "Status"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		counts[status] = n
		counts["total"] += n
	}
	return counts, rows.Err()
}

// handleApplyTaskDefaultLibrary POST /api/admin/import/tasks/apply-default-library
// Points every not-yet-imported task at the given library, except the ones the
// admin overrode per row (excludeIds). "Default" therefore means two things:
// new tasks land here, and every task the admin never pointed elsewhere follows
// along when the default changes. Imported tasks are untouched: their rows
// already live in a library.
func (a *App) handleApplyTaskDefaultLibrary(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LibraryID  int   `json:"libraryId"`
		ExcludeIDs []int `json:"excludeIds"`
	}
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.LibraryID <= 0 {
		writeErr(w, http.StatusBadRequest, "请选择发布库")
		return
	}
	resolved, err := a.db.resolveLibraryID(&req.LibraryID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if resolved == nil {
		writeErr(w, http.StatusBadRequest, "发布库不存在或已全站隐藏")
		return
	}
	// Cancelled tasks still follow the default library: they have not been
	// imported yet, so their target is as undecided as a ready one's.
	// (ExcludeIDs still protects tasks whose library was set individually.)
	where := `"Status" IN ('ready','running','failed','cancelled') AND ` + a.db.siteVisibleTaskCond(`"ImportTasks"`)
	// The resolve above ran outside any transaction: a library hidden
	// between resolve and update must not become the tasks' target. Run
	// the whole retarget in one transaction, taking the global lock
	// order (Links, LinkTags, then the library row) and re-checking the
	// target under its row lock, like the link write paths do.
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
	if ok, err := a.db.lockVisibleLibraryQ(tx, *resolved); err != nil {
		writeInternalErr(w, err)
		return
	} else if !ok {
		writeErr(w, http.StatusBadRequest, "发布库不存在或已全站隐藏")
		return
	}
	if len(req.ExcludeIDs) == 0 {
		res, err := tx.Exec(a.db.Rebind(`UPDATE "ImportTasks" SET "LibraryId" = ? WHERE `+where), *resolved)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		n, _ := res.RowsAffected()
		if err := tx.Commit(); err != nil {
			writeInternalErr(w, err)
			return
		}
		a.auditLog(r, auditRecognizeApplyDefaultLibrary, "recognize_task", "",
			auditDetailf("识别任务改默认发布库 %d，影响 %d 个任务，排除 %d 个", *resolved, n, len(req.ExcludeIDs)))
		writeOK(w, map[string]any{"updated": n, "libraryId": *resolved})
		return
	}
	// A NOT IN list cannot be chunked across statements (the first chunk's
	// update would touch rows a later chunk meant to exclude), and one
	// statement with every excluded id can exceed SQLite's variable
	// limit. So resolve the candidate ids first, drop the excluded set
	// in Go, and update in maxINChunk-sized IN slices. The status /
	// visibility predicate is rechecked in every UPDATE, so a task that
	// left the candidate state after the SELECT is not moved.
	excluded := make(map[int]bool, len(req.ExcludeIDs))
	for _, id := range req.ExcludeIDs {
		if id > 0 {
			excluded[id] = true
		}
	}
	rows, err := tx.Query(`SELECT "Id" FROM "ImportTasks" WHERE ` + where)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	var targets []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		if !excluded[id] {
			targets = append(targets, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeInternalErr(w, err)
		return
	}
	rows.Close()
	var n int64
	for _, chunk := range chunkInts(targets, maxINChunk) {
		res, err := tx.Exec(a.db.Rebind(`UPDATE "ImportTasks" SET "LibraryId" = ? WHERE `+where+` AND "Id" IN (`+placeholders(len(chunk))+`)`),
			append([]any{*resolved}, intsToArgs(chunk)...)...)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		affected, _ := res.RowsAffected()
		n += affected
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditRecognizeApplyDefaultLibrary, "recognize_task", "",
		auditDetailf("识别任务改默认发布库 %d，影响 %d 个任务，排除 %d 个", *resolved, n, len(req.ExcludeIDs)))
	writeOK(w, map[string]any{"updated": n, "libraryId": *resolved})
}

// handleGetImportTask GET /api/admin/import/tasks/{id}
func (a *App) handleGetImportTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "任务编号无效")
		return
	}
	t, err := a.loadTask(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	if hidden, err := a.taskSiteHidden(t); err != nil {
		writeInternalErr(w, err)
		return
	} else if hidden {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	writeOK(w, t)
}

// handleCreateImportTask POST /api/admin/import/tasks
// Creates the task and returns at once; recognition continues in the background.
func (a *App) handleCreateImportTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text      string `json:"text"`
		LibraryID *int   `json:"libraryId"`
	}
	if err := decodeJSON(r, &req, 4<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	lines := linkLinesForTask(req.Text)
	if len(lines) == 0 {
		writeErr(w, http.StatusBadRequest, "没有识别到链接：仅支持 http/https/ftp/magnet/ed2k/thunder 链接")
		return
	}
	if len(lines) > maxTaskLines {
		writeErr(w, http.StatusBadRequest, "单次最多识别 "+itoa(maxTaskLines)+" 行，请分次提交")
		return
	}
	libID, err := a.db.resolveLibraryID(req.LibraryID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if libID == nil {
		if req.LibraryID != nil && *req.LibraryID > 0 {
			writeErr(w, http.StatusBadRequest, "发布库不存在或已全站隐藏")
		} else {
			writeErr(w, http.StatusBadRequest, "没有可用的发布库（全部已全站隐藏）")
		}
		return
	}
	target := *libID
	// Re-check right before writing: hidden between resolve and create
	// must not spawn a task for the hidden library.
	if hidden, err := a.db.isSiteHiddenLibrary(target); err != nil {
		writeInternalErr(w, err)
		return
	} else if hidden {
		writeErr(w, http.StatusBadRequest, "发布库不存在或已全站隐藏")
		return
	}
	t := a.createTask(strings.TrimSpace(req.Text), target, lines)
	if t == nil {
		writeInternalErr(w, errors.New("识别任务写入失败"))
		return
	}
	a.auditLog(r, auditRecognizeCreate, "recognize_task", auditID(t.ID), auditDetailf("创建识别任务，共 %d 条", len(t.Items)))
	writeOK(w, t)
}

// handleUpdateImportTask PUT /api/admin/import/tasks/{id}
// Edits the recognized rows (preview → 保存修改) and/or the target library.
func (a *App) handleUpdateImportTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "任务编号无效")
		return
	}
	t, err := a.loadTask(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	if hidden, err := a.taskSiteHidden(t); err != nil {
		writeInternalErr(w, err)
		return
	} else if hidden {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	if t.Status == taskImporting {
		writeErr(w, http.StatusConflict, "任务正在导入中，请稍后再修改")
		return
	}
	var req struct {
		LibraryID *int        `json:"libraryId"`
		Items     *[]TaskItem `json:"items"`
		DryRun    bool        `json:"dryRun"`
	}
	if err := decodeJSON(r, &req, 8<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	libID := t.LibraryID
	if req.LibraryID != nil && *req.LibraryID > 0 {
		resolved, err := a.db.resolveLibraryID(req.LibraryID)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if resolved == nil {
			writeErr(w, http.StatusBadRequest, "发布库不存在或已全站隐藏")
			return
		}
		libID = *resolved
	}
	items := t.Items
	if req.Items != nil {
		// A task is created from at most maxTaskLines lines; an edited
		// draft with more rows than that is not a legitimate edit.
		if len(*req.Items) > maxTaskLines {
			writeErr(w, http.StatusBadRequest, "单次最多 "+itoa(maxTaskLines)+" 行")
			return
		}
		items = normalizeTaskItems(*req.Items)
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "ImportTasks" SET "LibraryId" = ?, "ItemsJson" = ?, "ItemCount" = ?, "UpdatedAt" = ? WHERE "Id" = ? AND "Status" <> ?`),
		libID, encodeTaskItems(items), len(items), isoTime(time.Now()), id, taskImporting)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusConflict, "任务正在导入中，请稍后再修改")
		return
	}
	a.auditLog(r, auditRecognizeUpdate, "recognize_task", auditID(id), auditDetailf("编辑识别任务，共 %d 条", len(items)))
	if out, err := a.loadTask(id); err == nil {
		writeOK(w, out)
		return
	}
	writeOK(w, map[string]any{"updated": true})
}

// handleRetryImportTask POST /api/admin/import/tasks/{id}/retry
func (a *App) handleRetryImportTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "任务编号无效")
		return
	}
	t, err := a.loadTask(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	if hidden, err := a.taskSiteHidden(t); err != nil {
		writeInternalErr(w, err)
		return
	} else if hidden {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	if t.Status == taskImporting {
		writeErr(w, http.StatusConflict, "任务正在导入中，请稍后再试")
		return
	}
	lines := linkLinesForTask(t.Text)
	if len(lines) == 0 {
		writeErr(w, http.StatusBadRequest, "任务里没有可识别的链接")
		return
	}
	// A cancelled task keeps its recognition rows: cancelling is reversible,
	// so retry restores the kept rows to ready instead of discarding them
	// and re-running recognition (which could also return a different
	// result if the model fluctuates). Only a cancelled task with no rows
	// re-runs recognition below.
	if t.Status == taskCancelled && len(t.Items) > 0 {
		a.updateTaskProgress(id, taskReady, len(t.Items), "", t.Items)
		a.auditLog(r, auditRecognizeRetry, "recognize_task", auditID(id),
			auditDetailf("重试识别任务（恢复已取消任务的 %d 条识别结果）", len(t.Items)))
		writeOK(w, map[string]any{"started": true, "restored": true})
		return
	}
	if !taskRunGuard.acquire(id) {
		writeErr(w, http.StatusConflict, "该任务正在识别中")
		return
	}
	taskRunGuard.release(id)
	a.updateTaskProgress(id, taskRunning, 0, "重新识别中…", []TaskItem{})
	go a.runTaskRecognition(id, lines)
	a.auditLog(r, auditRecognizeRetry, "recognize_task", auditID(id),
		auditDetailf("重试识别任务（重新识别 %d 条）", len(lines)))
	writeOK(w, map[string]any{"started": true})
}

// handleCancelImportTask POST /api/admin/import/tasks/{id}/cancel
// "取消导入" is not a delete: the task record stays, but it leaves the import
// queue — it cannot be imported (single or batch) and drops out of the batch
// selection. Retry (重新识别) is the way back: a cancelled task that still
// has recognition rows is restored to ready with its rows kept, one with no
// rows re-runs recognition. Only a task waiting to be imported (ready /
// failed) can be cancelled; a running task must finish first, an imported
// one is already in a library.
func (a *App) handleCancelImportTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "任务编号无效")
		return
	}
	t, err := a.loadTask(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	switch t.Status {
	case taskCancelled:
		writeOK(w, map[string]any{"cancelled": true, "status": taskCancelled})
		return
	case taskImporting:
		writeErr(w, http.StatusConflict, "任务正在导入中，无法取消")
		return
	case taskRunning:
		writeErr(w, http.StatusConflict, "任务正在识别中，请稍后再取消")
		return
	case taskImported:
		writeErr(w, http.StatusConflict, "任务已导入，无法取消")
		return
	}
	// Keep the old failure reason (if any): the message doubles as the
	// diagnosis shown under the row, and overwriting it would erase it.
	msg := "已取消导入"
	if t.Message != "" {
		msg = t.Message + "；已取消导入"
	}
	// The status predicate makes the transition atomic: if a retry (or the
	// recognition worker) moved the task to running between the read above
	// and this write, the UPDATE matches nothing and the cancel loses.
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "ImportTasks" SET "Status" = ?, "Message" = ?, "UpdatedAt" = ? WHERE "Id" = ? AND "Status" IN ('ready','failed')`),
		taskCancelled, msg, isoTime(time.Now()), id)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// Lost the race: answer from the task's current state.
		if t2, err2 := a.loadTask(id); err2 == nil {
			switch t2.Status {
			case taskCancelled:
				writeOK(w, map[string]any{"cancelled": true, "status": taskCancelled})
				return
			case taskImporting:
				writeErr(w, http.StatusConflict, "任务正在导入中，无法取消")
				return
			case taskRunning:
				writeErr(w, http.StatusConflict, "任务正在识别中，请稍后再取消")
				return
			case taskImported:
				writeErr(w, http.StatusConflict, "任务已导入，无法取消")
				return
			}
		}
		writeErr(w, http.StatusConflict, "任务状态已变化，请刷新后重试")
		return
	}
	a.auditLog(r, auditRecognizeCancel, "recognize_task", auditID(id), "取消识别任务")
	writeOK(w, map[string]any{"cancelled": true, "status": taskCancelled})
}

// handleDeleteImportTask DELETE /api/admin/import/tasks/{id}
// Tasks are transient working data, so this is a hard delete.
func (a *App) handleDeleteImportTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "任务编号无效")
		return
	}
	if taskRunGuard.running(id) {
		writeErr(w, http.StatusConflict, "任务正在识别中，请稍后再删除")
		return
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`DELETE FROM "ImportTasks" WHERE "Id" = ? AND "Status" <> ?`), id, taskImporting)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if t, lerr := a.loadTask(id); lerr == nil && t.Status == taskImporting {
			writeErr(w, http.StatusConflict, "任务正在导入中，请稍后再删除")
			return
		}
	}
	a.auditLog(r, auditRecognizeDelete, "recognize_task", auditID(id), "删除识别任务")
	writeOK(w, map[string]any{"deleted": true})
}

// handleImportImportTask POST /api/admin/import/tasks/{id}/import
// Writes the (possibly edited) rows into the chosen library, deduplicating by URL.
func (a *App) handleImportImportTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "任务编号无效")
		return
	}
	t, err := a.loadTask(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	if hidden, err := a.taskSiteHidden(t); err != nil {
		writeInternalErr(w, err)
		return
	} else if hidden {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	// Only a task waiting to be imported may be imported: a cancelled task
	// left the queue on purpose, a running one has partial rows, and an
	// imported one is already in a library.
	switch t.Status {
	case taskImporting:
		writeErr(w, http.StatusConflict, "任务正在导入中")
		return
	case taskRunning:
		writeErr(w, http.StatusConflict, "任务正在识别中，请稍后再导入")
		return
	case taskImported:
		writeErr(w, http.StatusConflict, "任务已导入")
		return
	case taskCancelled:
		writeErr(w, http.StatusConflict, "任务已取消导入")
		return
	}
	var req struct {
		LibraryID *int        `json:"libraryId"`
		Items     *[]TaskItem `json:"items"`
		DryRun    bool        `json:"dryRun"`
	}
	if err := decodeJSON(r, &req, 16<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	libID := t.LibraryID
	if req.LibraryID != nil && *req.LibraryID > 0 {
		resolved, err := a.db.resolveLibraryID(req.LibraryID)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if resolved == nil {
			writeErr(w, http.StatusBadRequest, "发布库不存在或已全站隐藏")
			return
		}
		libID = *resolved
	}
	if libID <= 0 {
		writeErr(w, http.StatusBadRequest, "请选择要导入的发布库")
		return
	}
	items := t.Items
	if req.Items != nil {
		if len(*req.Items) > maxTaskLines {
			writeErr(w, http.StatusBadRequest, "单次最多 "+itoa(maxTaskLines)+" 行")
			return
		}
		items = *req.Items
	}
	if req.DryRun {
		// 预演： plan the rows against the target library without
		// claiming the task or writing links; status stays ready.
		var parsed []*parsedLink
		for _, it := range normalizeTaskItems(items) {
			if pl := parsedLinkFromTaskItem(it); pl != nil {
				parsed = append(parsed, pl)
			}
		}
		if len(parsed) == 0 {
			writeErr(w, http.StatusBadRequest, "没有可导入的链接")
			return
		}
		report := a.planParsedLinksReport(parsed, libID, ImportAI)
		// Replaceable rows are a subset of the skipped duplicates (they
		// match auto-hidden links and are only offered for replacement
		// after the real import), so the count is phrased as part of
		// 重复跳过 — listing it beside 新增/跳过 summed past the total.
		msg := fmt.Sprintf("预演：将新增 %d 条，重复跳过 %d 条（其中可替换自动隐藏 %d 条，导入后另行确认），疑似变体 %d 条，失败 %d 条（尚未写入）",
			report.Imported, report.Skipped, report.ReplaceableCount, report.SuspectedDuplicateCount, report.Failed)
		writeOK(w, map[string]any{"dryRun": true, "total": len(parsed), "imported": report.Imported, "skipped": report.Skipped, "failed": report.Failed, "message": msg, "libraryId": libID, "replaceable": report.Replaceable, "replaceableCount": report.ReplaceableCount, "failures": report.Failures,
			"suspectedDuplicates": report.SuspectedDuplicates, "suspectedDuplicateCount": report.SuspectedDuplicateCount})
		return
	}
	imported, skipped, failed, msg, replaceable, failures, suspected, suspectedCount, err := a.importTaskRows(t, libID, normalizeTaskItems(items))
	if err != nil {
		if errors.Is(err, errTaskSiteHidden) {
			writeErr(w, http.StatusNotFound, "任务不存在")
			return
		}
		if errors.Is(err, errTaskStateChanged) {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a.auditLog(r, auditRecognizeImport, "recognize_task", auditID(id), auditDetailf("识别任务导入 %d 条，跳过 %d 条，失败 %d 条", imported, skipped, failed))
	writeOK(w, map[string]any{"imported": imported, "skipped": skipped, "failed": failed, "message": msg, "libraryId": libID, "replaceable": replaceable, "failures": failures,
		"suspectedDuplicates": suspected, "suspectedDuplicateCount": suspectedCount})
}

// importTaskRows writes the rows into the library and marks the task imported.
// Shared by the row-level 导入 button and the batch import, so both behave the same
// (per-row SAVEPOINT, URL dedupe, ImportSource=AI).
// replaceable lists the skipped rows that match auto-hidden failed links
// (Phase 3): the caller reports them so the frontend can offer a replace.
// errTaskStateChanged is returned when the task stopped waiting to be imported
// between the caller's status check and the final mark (a concurrent cancel):
// the single-import handler maps it to 409, the batch counts it as failed.
var errTaskStateChanged = errors.New("任务状态已变化，请刷新后重试")

func (a *App) importTaskRows(t *ImportTaskDto, libID int, items []TaskItem) (imported, skipped, failed int, msg string, replaceable []ReplaceLinkItem, failures []ImportFailure, suspected []SuspectedDuplicate, suspectedCount int, err error) {
	// Defence in depth against the hide-between-check-and-import race.
	if hidden, herr := a.taskSiteHidden(t); herr != nil {
		return 0, 0, 0, "", nil, nil, nil, 0, herr
	} else if hidden {
		return 0, 0, 0, "", nil, nil, nil, 0, errTaskSiteHidden
	}
	if libID <= 0 {
		return 0, 0, 0, "", nil, nil, nil, 0, errors.New("请选择要导入的发布库")
	}
	// Validate the target BEFORE the claim: resolveLibraryID rejects a
	// deleted or site-hidden library (isSiteHiddenLibrary alone let a
	// deleted target through — rows landed in a dead library and the
	// task was still marked imported). No claim is taken on failure,
	// so the task stays ready/failed for re-targeting; the batch
	// importer counts errTaskSiteHidden as a skipped task.
	if resolved, rerr := a.db.resolveLibraryID(&libID); rerr != nil {
		return 0, 0, 0, "", nil, nil, nil, 0, rerr
	} else if resolved == nil {
		return 0, 0, 0, "", nil, nil, nil, 0, fmt.Errorf("%w：目标发布库不存在、已删除或已全站隐藏", errTaskSiteHidden)
	}
	var parsed []*parsedLink
	for _, it := range items {
		if pl := parsedLinkFromTaskItem(it); pl != nil {
			parsed = append(parsed, pl)
		}
	}
	if len(parsed) == 0 {
		return 0, 0, 0, "", nil, nil, nil, 0, errors.New("没有可导入的链接")
	}
	// Atomic claim BEFORE writing any link: exactly one importer moves
	// ready/failed → importing. A concurrent second import or a cancel
	// that already landed matches 0 rows and writes nothing; a cancel
	// arriving after the claim likewise matches 0 rows (its guard is
	// ready/failed) and loses. The old order — write links, then guarded
	// mark — let a cancelled task's rows land anyway and let two imports
	// race the dedupe.
	prevStatus := t.Status
	if prevStatus != taskReady && prevStatus != taskFailed {
		prevStatus = taskReady
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "ImportTasks" SET "Status" = ?, "UpdatedAt" = ? WHERE "Id" = ? AND "Status" IN ('ready','failed')`),
		taskImporting, isoTime(time.Now()), t.ID)
	if err != nil {
		return 0, 0, 0, "", nil, nil, nil, 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, 0, 0, "", nil, nil, nil, 0, errTaskStateChanged
	}
	// Re-validate after the claim: a library deleted or hidden in
	// between must not receive the rows (and the task must not be
	// marked imported) — release the claim back to its prior status.
	if resolved, rerr := a.db.resolveLibraryID(&libID); rerr != nil || resolved == nil {
		a.revertTaskImportClaim(t.ID, prevStatus)
		if rerr != nil {
			return 0, 0, 0, "", nil, nil, nil, 0, rerr
		}
		return 0, 0, 0, "", nil, nil, nil, 0, fmt.Errorf("%w：目标发布库不存在、已删除或已全站隐藏", errTaskSiteHidden)
	}
	report := a.importParsedLinksReport(parsed, libID, ImportAI, nil, nil)
	imported, skipped, failed, replaceable, failures = report.Imported, report.Skipped, report.Failed, report.Replaceable, report.Failures
	msg = "已导入 " + itoa(imported) + " 条"
	if skipped > 0 {
		msg += "，跳过重复 " + itoa(skipped) + " 条"
	}
	if failed > 0 {
		msg += "，失败 " + itoa(failed) + " 条"
	}
	msg += suspectedNote(report.SuspectedDuplicateCount)
	res, err = a.db.sql.Exec(a.db.Rebind(`UPDATE "ImportTasks" SET "Status" = ?, "ItemsJson" = ?, "ItemCount" = ?, "Message" = ?, "UpdatedAt" = ? WHERE "Id" = ? AND "Status" = ?`),
		taskImported, encodeTaskItems(items), len(items), msg, isoTime(time.Now()), t.ID, taskImporting)
	if err != nil {
		a.revertTaskImportClaim(t.ID, prevStatus)
		return imported, skipped, failed, "", nil, failures, report.SuspectedDuplicates, report.SuspectedDuplicateCount, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// Claim lost mid-import (should not happen: every other transition
		// is guarded away from importing). Links are written; surface it.
		return imported, skipped, failed, "", nil, failures, report.SuspectedDuplicates, report.SuspectedDuplicateCount, errTaskStateChanged
	}
	return imported, skipped, failed, msg, replaceable, failures, report.SuspectedDuplicates, report.SuspectedDuplicateCount, nil
}

// revertTaskImportClaim releases an import claim after a post-claim failure,
// restoring the pre-import status so the task can be imported again (the
// URL dedupe makes a retry after a partial write safe).
func (a *App) revertTaskImportClaim(id int, prevStatus string) {
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "ImportTasks" SET "Status" = ?, "UpdatedAt" = ? WHERE "Id" = ? AND "Status" = ?`),
		prevStatus, isoTime(time.Now()), id, taskImporting); err != nil {
		a.logf("释放识别任务 #%d 导入认领失败：%v", id, err)
	}
}

// handleBatchImportTasks POST /api/admin/import/tasks/batch-import
// Imports several selected tasks in one go, each into its own target library.
// Already-imported and cancelled tasks are skipped instead of re-scanned.
func (a *App) handleBatchImportTasks(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs    []int `json:"ids"`
		DryRun bool  `json:"dryRun"`
	}
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.IDs) == 0 {
		writeErr(w, http.StatusBadRequest, "请先勾选要导入的任务")
		return
	}
	if len(req.IDs) > 100 {
		writeErr(w, http.StatusBadRequest, "单次最多批量导入 100 个任务")
		return
	}
	if req.DryRun {
		a.planBatchImportTasks(w, req.IDs)
		return
	}
	var imported, skipped, failed, done, skippedTasks int
	var lastErr string
	var replaceable []ReplaceLinkItem
	var failures []ImportFailure
	var suspected []SuspectedDuplicate
	suspectedCount := 0
	seenReplaceable := map[int]bool{}
	for _, id := range req.IDs {
		t, err := a.loadTask(id)
		if err != nil {
			failed++
			lastErr = "任务 #" + itoa(id) + " 不存在"
			continue
		}
		if hidden, herr := a.taskSiteHidden(t); herr != nil {
			failed++
			lastErr = "任务 #" + itoa(id) + "：" + herr.Error()
			continue
		} else if hidden {
			skippedTasks++
			continue
		}
		if t.Status == taskRunning || taskRunGuard.running(id) {
			skippedTasks++
			continue
		}
		if t.Status == taskImported || t.Status == taskCancelled || t.Status == taskImporting {
			skippedTasks++
			continue
		}
		items := normalizeTaskItems(t.Items)
		if len(items) == 0 {
			skippedTasks++
			continue
		}
		imp, skip, fail, _, rep, taskFailures, taskSuspected, taskSuspectedCount, err := a.importTaskRows(t, t.LibraryID, items)
		if errors.Is(err, errTaskSiteHidden) || errors.Is(err, errTaskStateChanged) {
			skippedTasks++
			continue
		}
		if err != nil {
			failed++
			lastErr = "任务 #" + itoa(id) + "：" + err.Error()
			continue
		}
		imported += imp
		skipped += skip
		failed += fail
		// L7: two tasks can carry the same URL; the same old row would
		// otherwise be listed twice in the confirm dialog. Dedupe by
		// existingId across tasks (the per-call dedup only covers one).
		for _, f := range taskFailures {
			if len(failures) < maxImportFailureReport {
				failures = append(failures, f)
			}
		}
		suspectedCount += taskSuspectedCount
		for _, sd := range taskSuspected {
			if len(suspected) < maxSuspectedReport {
				suspected = append(suspected, sd)
			}
		}
		for _, r := range rep {
			if !seenReplaceable[r.ExistingID] {
				seenReplaceable[r.ExistingID] = true
				replaceable = append(replaceable, r)
			}
		}
		done++
	}
	msg := "批量导入完成：" + itoa(done) + " 个任务，新增 " + itoa(imported) + " 条"
	if skipped > 0 {
		msg += "，跳过重复 " + itoa(skipped) + " 条"
	}
	if skippedTasks > 0 {
		msg += "，忽略 " + itoa(skippedTasks) + " 个（识别中/已导入/已取消/空任务/全站隐藏）"
	}
	if failed > 0 {
		msg += "，失败 " + itoa(failed) + " 条"
	}
	msg += suspectedNote(suspectedCount)
	if done == 0 && lastErr != "" {
		writeErr(w, http.StatusBadRequest, lastErr)
		return
	}
	a.auditLog(r, auditRecognizeImport, "recognize_task", "", auditDetailf("识别任务批量导入 %d 个任务共 %d 条，跳过 %d 条，失败 %d 条", done, imported, skipped, failed))
	writeOK(w, map[string]any{
		"tasks": done, "imported": imported, "skipped": skipped,
		"failed": failed, "ignored": skippedTasks, "message": msg,
		"replaceable": replaceable, "failures": failures,
		"suspectedDuplicates": suspected, "suspectedDuplicateCount": suspectedCount,
	})
}

// planBatchImportTasks is the batch-import 预演： rows are grouped by
// target library and planned through the shared pipeline once per
// library, so a URL carried by two tasks dedupes in the preview
// exactly as it will across the sequential real imports. Task
// statuses are untouched and nothing is written.
func (a *App) planBatchImportTasks(w http.ResponseWriter, ids []int) {
	byLib := map[int][]*parsedLink{}
	var libOrder []int
	done, ignored, failedTasks := 0, 0, 0
	var lastErr string
	for _, id := range ids {
		t, err := a.loadTask(id)
		if err != nil {
			failedTasks++
			lastErr = "任务 #" + itoa(id) + " 不存在"
			continue
		}
		if hidden, herr := a.taskSiteHidden(t); herr != nil {
			failedTasks++
			lastErr = "任务 #" + itoa(id) + "：" + herr.Error()
			continue
		} else if hidden || t.Status == taskRunning || taskRunGuard.running(id) ||
			t.Status == taskImported || t.Status == taskCancelled || t.Status == taskImporting {
			ignored++
			continue
		}
		items := normalizeTaskItems(t.Items)
		var parsed []*parsedLink
		for _, it := range items {
			if pl := parsedLinkFromTaskItem(it); pl != nil {
				parsed = append(parsed, pl)
			}
		}
		if len(parsed) == 0 || t.LibraryID <= 0 {
			ignored++
			continue
		}
		if _, ok := byLib[t.LibraryID]; !ok {
			libOrder = append(libOrder, t.LibraryID)
		}
		byLib[t.LibraryID] = append(byLib[t.LibraryID], parsed...)
		done++
	}
	var imported, skipped, failed, suspectedCount, total int
	var replaceable []ReplaceLinkItem
	var failures []ImportFailure
	var suspected []SuspectedDuplicate
	seenReplaceable := map[int]bool{}
	for _, libID := range libOrder {
		rows := byLib[libID]
		total += len(rows)
		report := a.planParsedLinksReport(rows, libID, ImportAI)
		imported += report.Imported
		skipped += report.Skipped
		failed += report.Failed
		suspectedCount += report.SuspectedDuplicateCount
		for _, f := range report.Failures {
			if len(failures) < maxImportFailureReport {
				failures = append(failures, f)
			}
		}
		for _, sd := range report.SuspectedDuplicates {
			if len(suspected) < maxSuspectedReport {
				suspected = append(suspected, sd)
			}
		}
		for _, rp := range report.Replaceable {
			if !seenReplaceable[rp.ExistingID] {
				seenReplaceable[rp.ExistingID] = true
				replaceable = append(replaceable, rp)
			}
		}
	}
	if done == 0 && lastErr != "" {
		writeErr(w, http.StatusBadRequest, lastErr)
		return
	}
	// Same subset phrasing as the single-task dry run: replaceable is
	// part of 重复跳过 (deduped by existingId across tasks), not an
	// additional bucket on top of 新增+跳过+失败.
	msg := fmt.Sprintf("预演：%d 个任务将新增 %d 条，重复跳过 %d 条（其中可替换自动隐藏 %d 条，导入后另行确认），疑似变体 %d 条，失败 %d 条（尚未写入）",
		done, imported, skipped, len(replaceable), suspectedCount, failed)
	if ignored > 0 {
		msg += "；忽略 " + itoa(ignored) + " 个（识别中/已导入/已取消/空任务/全站隐藏）"
	}
	writeOK(w, map[string]any{
		"dryRun": true, "tasks": done, "total": total, "imported": imported, "skipped": skipped,
		"failed": failed, "ignored": ignored, "message": msg,
		"replaceable": replaceable, "replaceableCount": len(replaceable), "failures": failures,
		"suspectedDuplicates": suspected, "suspectedDuplicateCount": suspectedCount,
	})
}

// normalizeTaskItems trims fields, drops empty rows (all columns blank)
// and clamps every field to the import caps. Edited drafts arrive from
// the client, so this is also the bound on what gets persisted as
// ItemsJson: tags/sub-links/atoms are count-capped here, not just at
// import time.
func normalizeTaskItems(items []TaskItem) []TaskItem {
	out := make([]TaskItem, 0, len(items))
	for _, it := range items {
		it.Title = strings.TrimSpace(it.Title)
		it.URL = strings.TrimSpace(it.URL)
		if it.Title == "" && it.URL == "" {
			continue
		}
		if it.URL == "" {
			it.URL = extractURL(it.RawText)
		}
		clampTaskItemCaps(&it, maxImportTags, maxImportTagRunes)
		out = append(out, it)
	}
	return out
}

// parsedLinkFromTaskItem converts one edited task row into the import shape, so
// task imports share the Excel import path (SAVEPOINT per row + URL dedupe).
func parsedLinkFromTaskItem(it TaskItem) *parsedLink {
	u := strings.TrimSpace(it.URL)
	if u == "" {
		u = extractURL(it.RawText)
	}
	if u == "" {
		return nil
	}
	if safe, err := sanitizeMultilineURL(u); err == nil {
		u = safe
	} else {
		return nil
	}
	title := strings.TrimSpace(it.Title)
	if title == "" {
		title = fallbackTitle(u)
	}
	pl := &parsedLink{
		LinkType:    nz(it.LinkType, "普通网址"),
		GroupName:   nz(it.GroupName, "未分类"),
		Title:       title,
		URL:         u,
		URLs:        splitLines(u),
		ExtractCode: strPtrOrNil(it.ExtractCode),
		ExpireAt:    strPtrOrNil(it.ExpireAt),
		Platform:    strPtrOrNil(it.Platform),
		Version:     strPtrOrNil(it.Version),
		Remark:      strPtrOrNil(it.Remark),
		Summary:     strPtrOrNil(it.Summary),
		MemoryPoint: strPtrOrNil(it.MemoryPoint),
	}
	for _, line := range it.SubLinks {
		line = strings.TrimSpace(line)
		if line == "" || len(line) > linkCapURLBytes {
			continue
		}
		if _, err := sanitizeLinkURL(line); err != nil {
			continue
		}
		pl.SubLinks = append(pl.SubLinks, struct {
			URL   string
			Title *string
		}{URL: line})
		if len(pl.SubLinks) >= maxImportSubLinks {
			break
		}
	}
	// Linear EqualFold dedup (the old ToLower key merged names EqualFold
	// keeps apart, e.g. İ/i), capped at the import tag limits.
	tags := dedupeFoldStrings(it.Tags, maxImportTags)
	for i, tag := range tags {
		tags[i] = clampRunes(tag, maxImportTagRunes)
	}
	pl.Tags = dedupeFoldStrings(tags, maxImportTags)
	return pl
}
