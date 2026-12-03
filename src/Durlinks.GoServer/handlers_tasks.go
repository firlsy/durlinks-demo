package main

import (
	"context"
	"encoding/json"
	"errors"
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
	taskRunning  = "running"
	taskReady    = "ready"
	taskFailed   = "failed"
	taskImported = "imported"

	maxTaskLines = 100 // matches the old per-request recognition cap
)

// TaskItem is one recognized row, aligned with the 新建链接 draft columns so the
// frontend can reuse the draft editor verbatim.
type TaskItem struct {
	RawText     string   `json:"rawText"`
	URL         string   `json:"url"`
	Title       string   `json:"title"`
	LinkType    string   `json:"linkType"`
	GroupName   string   `json:"groupName"`
	Platform    string   `json:"platform"`
	Summary     string   `json:"summary"`
	Tags        []string `json:"tags"`
	Version     string   `json:"version"`
	Remark      string   `json:"remark"`
	ExtractCode string   `json:"extractCode"`
	ExpireAt    string   `json:"expireAt"`
	SubLinks    []string `json:"subLinks"`
	Recognized  bool     `json:"recognized"`
	Reason      string   `json:"reason"`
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
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "ImportTasks"
		("LibraryId","Text","Status","ItemCount","DoneCount","ItemsJson","Message","CreatedAt","UpdatedAt")
		VALUES (?,?,?,?,?,?,?,?,?)`),
		libArg, text, taskRunning, len(lines), 0, "[]", "排队中…", isoTime(now), isoTime(now))
	if err != nil {
		a.logf("创建识别任务失败：%v", err)
		return nil
	}
	id64, err := res.LastInsertId()
	if err != nil || id64 <= 0 {
		// pgx without RETURNING does not report LastInsertId; fall back to max(Id).
		var id int
		if err2 := a.db.sql.QueryRow(`SELECT MAX("Id") FROM "ImportTasks"`).Scan(&id); err2 == nil {
			id64 = int64(id)
		}
	}
	id := int(id64)
	if id <= 0 {
		return nil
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
			ctx, cancel := context.WithTimeout(context.Background(), recognizeBudget)
			defer cancel()
			results[i] = a.recognizeTaskLine(ctx, cfg, lines[i])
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
	failedRows := 0
	for _, it := range results {
		if it.Recognized {
			recognized++
		} else if it.Reason != "" {
			failedRows++
		}
	}
	status := taskReady
	msg := "识别完成：" + itoa(recognized) + "/" + itoa(len(results)) + " 行由模型识别"
	if cfg == nil {
		msg = "未配置可用模型：已按网页标题与简介填充基础信息"
	}
	if failedRows > 0 {
		msg += "，" + itoa(failedRows) + " 行失败（可预览后手动补全）"
	}
	a.updateTaskProgress(taskID, status, len(results), msg, results)
}

// recognizeTaskLine is one row: LLM recognition when a model is configured,
// otherwise the page's own title/description so the row is still useful.
func (a *App) recognizeTaskLine(ctx context.Context, cfg *LlmConfig, line string) TaskItem {
	item := taskItemFallback(line)
	if cfg != nil {
		info := a.recognizeLink(ctx, cfg, line)
		applyLinkInfo(&item, info)
		return item
	}
	// A security-verification page ("安全验证" / "Just a moment…") is not site
	// content; using it would write the challenge into the title/summary.
	if meta := a.pageMetaFor(ctx, line); meta != nil && !meta.isSecurityVerification() {
		if meta.Title != "" {
			item.Title = meta.Title
		}
		if b := pageMetaBlurb(meta); b != "" {
			item.Summary = b
		}
	}
	return item
}

// taskItemFallback builds the minimum row even when nothing is known.
func taskItemFallback(line string) TaskItem {
	u := extractURL(line)
	if u == "" {
		u = line
	}
	title := extractDomain(u)
	if title == "" {
		title = line
	}
	return TaskItem{
		RawText: line, URL: u, Title: title, LinkType: "普通网址",
		GroupName: "未分类", Tags: []string{}, SubLinks: []string{},
	}
}

// applyLinkInfo merges the Recognized result, keeping the source-derived
// title/summary even when the model failed (same rule as the sync handler).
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
	item.Reason = info.Reason
}

func (a *App) updateTaskProgress(id int, status string, done int, message string, items []TaskItem) {
	_, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "ImportTasks" SET "Status" = ?, "DoneCount" = ?, "Message" = ?, "ItemsJson" = ?, "UpdatedAt" = ? WHERE "Id" = ?`),
		status, done, message, encodeTaskItems(items), isoTime(time.Now()), id)
	if err != nil {
		a.logf("更新识别任务 #%d 失败：%v", id, err)
	}
}

// ---------- HTTP handlers ----------

// handleListImportTasks GET /api/admin/import/tasks
func (a *App) handleListImportTasks(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.sql.Query(`SELECT "Id" FROM "ImportTasks" ORDER BY "Id" DESC LIMIT 100`)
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
	out := make([]ImportTaskDto, 0, len(ids))
	for _, id := range ids {
		if t, err := a.loadTask(id); err == nil && t != nil {
			t.Preview = taskPreviewLine(t.Items, 2)
			t.Items = nil
			out = append(out, *t)
		}
	}
	writeOK(w, out)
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
	target := 0
	if libID != nil {
		target = *libID
	}
	t := a.createTask(strings.TrimSpace(req.Text), target, lines)
	if t == nil {
		writeInternalErr(w, errors.New("识别任务写入失败"))
		return
	}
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
	var req struct {
		LibraryID *int        `json:"libraryId"`
		Items     *[]TaskItem `json:"items"`
	}
	if err := decodeJSON(r, &req, 8<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	libID := t.LibraryID
	if req.LibraryID != nil {
		resolved, err := a.db.resolveLibraryID(req.LibraryID)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if resolved != nil {
			libID = *resolved
		}
	}
	items := t.Items
	if req.Items != nil {
		items = normalizeTaskItems(*req.Items)
	}
	_, err = a.db.sql.Exec(a.db.Rebind(`UPDATE "ImportTasks" SET "LibraryId" = ?, "ItemsJson" = ?, "ItemCount" = ?, "UpdatedAt" = ? WHERE "Id" = ?`),
		libID, encodeTaskItems(items), len(items), isoTime(time.Now()), id)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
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
	lines := linkLinesForTask(t.Text)
	if len(lines) == 0 {
		writeErr(w, http.StatusBadRequest, "任务里没有可识别的链接")
		return
	}
	if !taskRunGuard.acquire(id) {
		writeErr(w, http.StatusConflict, "该任务正在识别中")
		return
	}
	taskRunGuard.release(id)
	a.updateTaskProgress(id, taskRunning, 0, "重新识别中…", []TaskItem{})
	go a.runTaskRecognition(id, lines)
	writeOK(w, map[string]any{"started": true})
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
	if _, err := a.db.sql.Exec(a.db.Rebind(`DELETE FROM "ImportTasks" WHERE "Id" = ?`), id); err != nil {
		writeInternalErr(w, err)
		return
	}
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
	var req struct {
		LibraryID *int        `json:"libraryId"`
		Items     *[]TaskItem `json:"items"`
	}
	if err := decodeJSON(r, &req, 16<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	libID := t.LibraryID
	if req.LibraryID != nil {
		resolved, err := a.db.resolveLibraryID(req.LibraryID)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if resolved != nil {
			libID = *resolved
		}
	}
	if libID <= 0 {
		writeErr(w, http.StatusBadRequest, "请选择要导入的发布库")
		return
	}
	items := t.Items
	if req.Items != nil {
		items = *req.Items
	}
	imported, skipped, failed, msg, err := a.importTaskRows(t, libID, normalizeTaskItems(items))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeOK(w, map[string]any{"imported": imported, "skipped": skipped, "failed": failed, "message": msg, "libraryId": libID})
}

// importTaskRows writes the rows into the library and marks the task imported.
// Shared by the row-level 导入 button and the batch import, so both behave the same
// (per-row SAVEPOINT, URL dedupe, ImportSource=AI).
func (a *App) importTaskRows(t *ImportTaskDto, libID int, items []TaskItem) (imported, skipped, failed int, msg string, err error) {
	if libID <= 0 {
		return 0, 0, 0, "", errors.New("请选择要导入的发布库")
	}
	var parsed []*parsedLink
	for _, it := range items {
		if pl := parsedLinkFromTaskItem(it); pl != nil {
			parsed = append(parsed, pl)
		}
	}
	if len(parsed) == 0 {
		return 0, 0, 0, "", errors.New("没有可导入的链接")
	}
	imported, skipped, failed = a.importParsedLinks(parsed, libID, ImportAI, nil, nil)
	msg = "已导入 " + itoa(imported) + " 条"
	if skipped > 0 {
		msg += "，跳过重复 " + itoa(skipped) + " 条"
	}
	if failed > 0 {
		msg += "，失败 " + itoa(failed) + " 条"
	}
	_, _ = a.db.sql.Exec(a.db.Rebind(`UPDATE "ImportTasks" SET "Status" = ?, "ItemsJson" = ?, "ItemCount" = ?, "Message" = ?, "UpdatedAt" = ? WHERE "Id" = ?`),
		taskImported, encodeTaskItems(items), len(items), msg, isoTime(time.Now()), t.ID)
	return imported, skipped, failed, msg, nil
}

// handleBatchImportTasks POST /api/admin/import/tasks/batch-import
// Imports several selected tasks in one go, each into its own target library.
// Already-imported tasks are skipped instead of re-scanned.
func (a *App) handleBatchImportTasks(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []int `json:"ids"`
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
	var imported, skipped, failed, done, skippedTasks int
	var lastErr string
	for _, id := range req.IDs {
		t, err := a.loadTask(id)
		if err != nil {
			failed++
			lastErr = "任务 #" + itoa(id) + " 不存在"
			continue
		}
		if t.Status == taskRunning || taskRunGuard.running(id) {
			skippedTasks++
			continue
		}
		if t.Status == taskImported {
			skippedTasks++
			continue
		}
		items := normalizeTaskItems(t.Items)
		if len(items) == 0 {
			skippedTasks++
			continue
		}
		imp, skip, fail, _, err := a.importTaskRows(t, t.LibraryID, items)
		if err != nil {
			failed++
			lastErr = "任务 #" + itoa(id) + "：" + err.Error()
			continue
		}
		imported += imp
		skipped += skip
		failed += fail
		done++
	}
	msg := "批量导入完成：" + itoa(done) + " 个任务，新增 " + itoa(imported) + " 条"
	if skipped > 0 {
		msg += "，跳过重复 " + itoa(skipped) + " 条"
	}
	if skippedTasks > 0 {
		msg += "，忽略 " + itoa(skippedTasks) + " 个（识别中/已导入/空任务）"
	}
	if failed > 0 {
		msg += "，失败 " + itoa(failed) + " 条"
	}
	if done == 0 && lastErr != "" {
		writeErr(w, http.StatusBadRequest, lastErr)
		return
	}
	writeOK(w, map[string]any{
		"tasks": done, "imported": imported, "skipped": skipped,
		"failed": failed, "ignored": skippedTasks, "message": msg,
	})
}

// normalizeTaskItems trims fields and drops empty rows (all columns blank).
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
		if it.Tags == nil {
			it.Tags = []string{}
		}
		if it.SubLinks == nil {
			it.SubLinks = []string{}
		}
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
		title = nz(extractDomain(u), u)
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
	}
	for _, line := range it.SubLinks {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if _, err := sanitizeLinkURL(line); err != nil {
			continue
		}
		pl.SubLinks = append(pl.SubLinks, struct {
			URL   string
			Title *string
		}{URL: line})
	}
	seen := map[string]bool{}
	for _, t := range it.Tags {
		t = strings.TrimSpace(t)
		if t == "" || seen[strings.ToLower(t)] {
			continue
		}
		seen[strings.ToLower(t)] = true
		pl.Tags = append(pl.Tags, t)
	}
	return pl
}
