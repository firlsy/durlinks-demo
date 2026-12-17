package main

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"time"
)

// CheckRowDto is one row of the 链接检测 table: the link plus its latest result.
type CheckRowDto struct {
	ID          int     `json:"id"`
	Title       string  `json:"title"`
	URL         string  `json:"url"`
	LinkType    string  `json:"linkType"`
	LibraryID   *int    `json:"libraryId"`
	LibraryName *string `json:"libraryName"`
	Status      string  `json:"status"`
	StatusLabel string  `json:"statusLabel"`
	// Source is which probe produced the current status ('server' /
	// 'browser', '' when never checked). Admin-only, like HTTP / error.
	Source    string  `json:"source"`
	HTTP      int     `json:"http"`
	Error     string  `json:"error"`
	LatencyMs int     `json:"latencyMs"`
	CheckedAt *string `json:"checkedAt"`
	Ai        string  `json:"ai"`
	AiAt      *string `json:"aiAt"`
	// AutoHiddenAt is set when Phase 3 auto-hide hid the row; the
	// checks table shows it next to the grey-link state.
	AutoHiddenAt *string `json:"autoHiddenAt"`
	// ManualOkAt/ManualOkBy are the 人工可用 mark: the checks table
	// shows who vouched for the row (Source is then 'manual').
	ManualOkAt *string `json:"manualOkAt"`
	ManualOkBy string  `json:"manualOkBy"`
	// ContentChangedAt/ContentChangeReason: the content monitor flag.
	ContentChangedAt    *string `json:"contentChangedAt"`
	ContentChangeReason string  `json:"contentChangeReason"`
}

type CheckGroup struct {
	LibraryID   *int   `json:"libraryId"`
	LibraryName string `json:"libraryName"`
	Total       int    `json:"total"`
	OK          int    `json:"ok"`
	Failed      int    `json:"failed"`
	Unchecked   int    `json:"unchecked"`
	// P3-14: unsupported rows are counted explicitly (like checkCounts does),
	// so OK + Failed + Unchecked + Unsupported always equals Total.
	Unsupported int           `json:"unsupported"`
	Items       []CheckRowDto `json:"items"`
}

type CheckPage struct {
	Items    []CheckRowDto  `json:"items"` // Kept for API compatibility; Groups is the admin-page view.
	Groups   []CheckGroup   `json:"groups"`
	Grouped  bool           `json:"grouped"`
	Total    int            `json:"total"`
	Page     int            `json:"page"`
	PageSize int            `json:"pageSize"`
	Counts   map[string]int `json:"counts"`
}

// handleListChecks GET /api/admin/checks?status=&q=&page=&pageSize=
// status: "" (all) | unchecked | failed | one of the concrete statuses.
func (a *App) handleListChecks(w http.ResponseWriter, r *http.Request) {
	page := queryInt(r, "page", 1)
	if page < 1 {
		page = 1
	}
	// Canonical name is pageSize (like the link lists); size stays as a
	// fallback alias for cached pages. Over the 1000 cap it clamps to 1000
	// instead of silently resetting to 50.
	size := queryInt(r, "pageSize", 0)
	if size == 0 {
		size = queryInt(r, "size", 50)
	}
	size = clamp(size, 1, adminMaxPageSize)
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	q := strings.TrimSpace(queryString(r, "q"))
	libraryID := queryInt(r, "libraryId", 0)
	grouped := r.URL.Query().Get("grouped") == "1" && libraryID <= 0

	// M1 (global logic 2026-12-10): the check list never shows pending
	// submissions — they are not probed, so they have no check state.
	where := `l."IsDeleted" = ` + a.db.False() + ` AND l."SubmissionState" <> 1 AND ` + a.db.siteVisibleLinkCond("l")
	args := []any{}
	switch status {
	case "":
	case "unchecked":
		where += ` AND l."CheckStatus" = ''`
	case "failed":
		// Manual-ok rows are ok by construction; explicit guard for
		// inconsistent marked-but-failed rows, matching checkCounts.
		where += ` AND ` + checkFailedSQL(`l."CheckStatus"`) + ` AND l."ManualOkAt" IS NULL`
	case "contentChanged":
		where += ` AND l."ContentChangedAt" IS NOT NULL`
	case "ok", checkBroken, checkBlocked, checkWarn, checkUnreachable, checkTimeout, checkUnsupported:
		where += ` AND l."CheckStatus" = ?`
		args = append(args, status)
	default:
		writeErr(w, http.StatusBadRequest, "未知的筛选状态")
		return
	}
	if q != "" {
		where += ` AND (l."Title" LIKE ? ESCAPE '\' OR l."Url" LIKE ? ESCAPE '\')`
		like := "%" + escapeLike(q) + "%"
		args = append(args, like, like)
	}
	if libraryID > 0 {
		where += ` AND l."LibraryId" = ?`
		args = append(args, libraryID)
	}

	var total int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" l WHERE `+where), args...).Scan(&total); err != nil {
		writeInternalErr(w, err)
		return
	}
	if grouped {
		groups, err := a.checkGrouped(where, args, 20)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		counts, err := a.checkCounts()
		if err != nil {
			counts = map[string]int{}
		}
		writeOK(w, CheckPage{Items: []CheckRowDto{}, Groups: groups, Grouped: true, Total: total, Page: 1, PageSize: size, Counts: counts})
		return
	}
	offset := (page - 1) * size
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT l."Id", l."Title", l."Url", l."LinkType", lib."Id", lib."Name",
		l."CheckStatus", l."CheckHttp", l."CheckError", l."CheckLatency", l."CheckedAt", l."CheckAi", l."CheckAiAt", l."CheckSource", l."AutoHiddenAt", l."ManualOkAt", COALESCE(l."ManualOkBy", ''), l."ContentChangedAt", COALESCE(l."ContentChangeReason", '')
		FROM "Links" l LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"
		WHERE `+where+` ORDER BY lib."SortOrder", lib."Id", l."SortOrder", l."Id" LIMIT ? OFFSET ?`), append(args, size, offset)...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer rows.Close()

	items := []CheckRowDto{}
	for rows.Next() {
		var (
			it                CheckRowDto
			libID             sql.NullInt64
			libName           sql.NullString
			checkedAt, aiAt   any
			autoHiddenAt      any
			manualOkAt        any
			contentChangedAt  any
			httpCode, latency int
		)
		if err := rows.Scan(&it.ID, &it.Title, &it.URL, &it.LinkType, &libID, &libName,
			&it.Status, &httpCode, &it.Error, &latency, &checkedAt, &it.Ai, &aiAt, &it.Source, &autoHiddenAt, &manualOkAt, &it.ManualOkBy, &contentChangedAt, &it.ContentChangeReason); err != nil {
			writeInternalErr(w, err)
			return
		}
		it.LibraryID = nullableInt(libID)
		it.LibraryName = nullableString(libName)
		it.HTTP = httpCode
		it.LatencyMs = latency
		it.StatusLabel = checkStatusLabel(it.Status)
		if t := scanTime(checkedAt); !t.IsZero() {
			s := isoTime(t)
			it.CheckedAt = &s
		}
		if t := scanTime(aiAt); !t.IsZero() {
			s := isoTime(t)
			it.AiAt = &s
		}
		if t := scanTime(autoHiddenAt); !t.IsZero() {
			s := isoTime(t)
			it.AutoHiddenAt = &s
		}
		if t := scanTime(manualOkAt); !t.IsZero() {
			s := isoTime(t)
			it.ManualOkAt = &s
		}
		if t := scanTime(contentChangedAt); !t.IsZero() {
			s := isoTime(t)
			it.ContentChangedAt = &s
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}

	counts, err := a.checkCounts()
	if err != nil {
		counts = map[string]int{}
	}
	writeOK(w, CheckPage{Items: items, Groups: groupCheckRows(items), Total: total, Page: page, PageSize: size, Counts: counts})
}

// checkGrouped builds the default task-center overview: every publishing library
// gets one section, with aggregate counters and a small preview. The full rows stay
// page-sized; expanding a library reuses the normal paginated list.
//
// N+1 note (P3-14): this runs 1 aggregate query + 1 preview query per
// library (LIMIT 20 each). Merging the previews into one query would need a
// per-group LIMIT — either a window function (ROW_NUMBER() OVER (PARTITION
// BY ...), portable across SQLite/PostgreSQL but a bigger rewrite of the
// ordering) or loading the whole table and slicing in Go (unbounded
// memory). Libraries number in the tens at most, so the per-library
// queries stay cheap; revisit if library counts grow into the hundreds.
func (a *App) checkGrouped(where string, args []any, preview int) ([]CheckGroup, error) {
	if preview <= 0 || preview > 50 {
		preview = 20
	}
	// Manual-ok rows count as OK (their status is pinned to ok) and
	// never as failed/unchecked/unsupported, even if an inconsistent
	// row kept another status under the mark — the categories stay
	// mutually exclusive, so OK+Failed+Unchecked+Unsupported=Total.
	failedSQL := checkFailedSQL(`l."CheckStatus"`) + ` AND l."ManualOkAt" IS NULL`
	query := `SELECT COALESCE(l."LibraryId",0), COALESCE(lib."Name",''),
		COUNT(*),
		COALESCE(SUM(CASE WHEN l."CheckStatus" = 'ok' OR l."ManualOkAt" IS NOT NULL THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN ` + failedSQL + ` THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN l."CheckStatus" = '' AND l."ManualOkAt" IS NULL THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN l."CheckStatus" = 'unsupported' AND l."ManualOkAt" IS NULL THEN 1 ELSE 0 END),0)
		FROM "Links" l LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"
		WHERE ` + where + `
		GROUP BY l."LibraryId", lib."Name", lib."SortOrder", lib."Id"
		ORDER BY CASE WHEN lib."SortOrder" IS NULL THEN 1 ELSE 0 END, lib."SortOrder", lib."Id"`
	rows, err := a.db.sql.Query(a.db.Rebind(query), args...)
	if err != nil {
		return nil, err
	}
	groups := make([]CheckGroup, 0)
	for rows.Next() {
		var (
			libKey int
			group  CheckGroup
		)
		if err := rows.Scan(&libKey, &group.LibraryName, &group.Total, &group.OK, &group.Failed, &group.Unchecked, &group.Unsupported); err != nil {
			rows.Close()
			return nil, err
		}
		if libKey > 0 {
			id := libKey
			group.LibraryID = &id
		}
		if strings.TrimSpace(group.LibraryName) == "" {
			group.LibraryName = "未分配发布库"
		}
		group.Items = make([]CheckRowDto, 0)
		groups = append(groups, group)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	for i := range groups {
		items, err := a.checkGroupItems(where, args, groups[i].LibraryID, preview)
		if err != nil {
			return nil, err
		}
		groups[i].Items = items
	}
	return groups, nil
}

func (a *App) checkGroupItems(where string, args []any, libraryID *int, limit int) ([]CheckRowDto, error) {
	groupWhere := where
	groupArgs := append([]any{}, args...)
	if libraryID != nil {
		groupWhere += ` AND l."LibraryId" = ?`
		groupArgs = append(groupArgs, *libraryID)
	} else {
		groupWhere += ` AND l."LibraryId" IS NULL`
	}
	query := `SELECT l."Id", l."Title", l."Url", l."LinkType", lib."Id", lib."Name",
		l."CheckStatus", l."CheckHttp", l."CheckError", l."CheckLatency", l."CheckedAt", l."CheckAi", l."CheckAiAt", l."CheckSource", l."AutoHiddenAt", l."ManualOkAt", COALESCE(l."ManualOkBy", ''), l."ContentChangedAt", COALESCE(l."ContentChangeReason", '')
		FROM "Links" l LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"
		WHERE ` + groupWhere + `
		ORDER BY CASE WHEN ` + checkFailedSQL(`l."CheckStatus"`) + ` AND l."ManualOkAt" IS NULL THEN 0
			WHEN l."CheckStatus" = '' AND l."ManualOkAt" IS NULL THEN 1 ELSE 2 END,
			CASE WHEN l."CheckedAt" IS NULL THEN 1 ELSE 0 END,
			l."CheckedAt" DESC, l."SortOrder", l."Id" LIMIT ?`
	rows, err := a.db.sql.Query(a.db.Rebind(query), append(groupArgs, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]CheckRowDto, 0)
	for rows.Next() {
		var (
			it                CheckRowDto
			libID             sql.NullInt64
			libName           sql.NullString
			checkedAt, aiAt   any
			autoHiddenAt      any
			manualOkAt        any
			contentChangedAt  any
			httpCode, latency int
		)
		if err := rows.Scan(&it.ID, &it.Title, &it.URL, &it.LinkType, &libID, &libName,
			&it.Status, &httpCode, &it.Error, &latency, &checkedAt, &it.Ai, &aiAt, &it.Source, &autoHiddenAt, &manualOkAt, &it.ManualOkBy, &contentChangedAt, &it.ContentChangeReason); err != nil {
			return nil, err
		}
		it.LibraryID = nullableInt(libID)
		it.LibraryName = nullableString(libName)
		it.HTTP = httpCode
		it.LatencyMs = latency
		it.StatusLabel = checkStatusLabel(it.Status)
		if t := scanTime(checkedAt); !t.IsZero() {
			s := isoTime(t)
			it.CheckedAt = &s
		}
		if t := scanTime(aiAt); !t.IsZero() {
			s := isoTime(t)
			it.AiAt = &s
		}
		if t := scanTime(autoHiddenAt); !t.IsZero() {
			s := isoTime(t)
			it.AutoHiddenAt = &s
		}
		if t := scanTime(manualOkAt); !t.IsZero() {
			s := isoTime(t)
			it.ManualOkAt = &s
		}
		if t := scanTime(contentChangedAt); !t.IsZero() {
			s := isoTime(t)
			it.ContentChangedAt = &s
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// groupCheckRows groups only the current page. The query orders rows by library,
// so this stays linear and avoids loading an entire large library into memory.
func groupCheckRows(items []CheckRowDto) []CheckGroup {
	groups := make([]CheckGroup, 0)
	for _, it := range items {
		last := len(groups) - 1
		sameLibrary := last >= 0 && ((groups[last].LibraryID == nil && it.LibraryID == nil) ||
			(groups[last].LibraryID != nil && it.LibraryID != nil && *groups[last].LibraryID == *it.LibraryID))
		if !sameLibrary {
			name := "未分配发布库"
			if it.LibraryName != nil && strings.TrimSpace(*it.LibraryName) != "" {
				name = *it.LibraryName
			}
			groups = append(groups, CheckGroup{LibraryID: it.LibraryID, LibraryName: name, Items: make([]CheckRowDto, 0)})
			last++
		}
		groups[last].Total++
		// A manual-ok row counts as OK whatever status an inconsistent
		// row kept under the mark, matching checkCounts/checkGrouped,
		// so the four categories always sum to Total.
		if it.ManualOkAt != nil {
			groups[last].OK++
		} else {
			switch it.Status {
			case checkOK:
				groups[last].OK++
			case "":
				groups[last].Unchecked++
			case checkUnsupported:
				// P3-14: counted explicitly, like checkCounts does — leaving
				// this case empty made OK + Failed + Unchecked < Total.
				groups[last].Unsupported++
			default:
				groups[last].Failed++
			}
		}
		groups[last].Items = append(groups[last].Items, it)
	}
	return groups
}

// checkCounts powers the summary chips: total / ok / failed / unchecked
// (manual-ok rows count as ok — marking pins the status, and the ok
// bucket also takes any inconsistent marked row outright — and are
// explicitly excluded from failed / unchecked / unsupported /
// browserFailed / autohidden, so the four buckets stay mutually
// exclusive and sum to total, and an inconsistent marked row can
// never inflate the anomaly chips or the 重检灰链 button count),
// plus the grey-link count behind the 重检灰链 button. Pending submissions
// (SubmissionState = 1) are excluded from every count, exactly like the
// check list above and the probe candidates: they are never probed, so
// counting them (mostly as "unchecked") would inflate the chips beyond
// what the list can show.
func (a *App) checkCounts() (map[string]int, error) {
	out := map[string]int{}
	var total, ok, failed, unchecked, unsupported, autohidden, browserFailed, contentChanged int
	err := a.db.sql.QueryRow(`
		SELECT COUNT(*),
			COALESCE(SUM(CASE WHEN l."CheckStatus" = 'ok' OR l."ManualOkAt" IS NOT NULL THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN `+checkFailedSQL(`l."CheckStatus"`)+` AND l."ManualOkAt" IS NULL THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN l."CheckStatus" = '' AND l."ManualOkAt" IS NULL THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN l."CheckStatus" = 'unsupported' AND l."ManualOkAt" IS NULL THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN l."AutoHiddenAt" IS NOT NULL AND l."ManualOkAt" IS NULL THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN `+checkFailedSQL(`l."CheckStatus"`)+` AND COALESCE(l."CheckSource",'') = 'browser' AND l."ManualOkAt" IS NULL THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN l."ContentChangedAt" IS NOT NULL THEN 1 ELSE 0 END),0)
		FROM "Links" l WHERE l."IsDeleted" = `+a.db.False()+` AND l."SubmissionState" <> 1 AND `+a.db.siteVisibleLinkCond("l")).Scan(&total, &ok, &failed, &unchecked, &unsupported, &autohidden, &browserFailed, &contentChanged)
	if err != nil {
		return nil, err
	}
	out["total"] = total
	out["ok"] = ok
	out["failed"] = failed
	out["unchecked"] = unchecked
	out["unsupported"] = unsupported
	out["autohidden"] = autohidden
	// browserFailed: the subset of failed judged by the browser probe
	// (same failed-state set and scope, CheckSource='browser'), so the
	// UI can separate "浏览器判定异常" from server-confirmed failures.
	out["browserFailed"] = browserFailed
	out["contentChanged"] = contentChanged
	return out, nil
}

type checkRunRequest struct {
	IDs    []int  `json:"ids"`
	Scope  string `json:"scope"`  // selected | all | failed | autohidden
	Source string `json:"source"` // server (default) | browser
}

// handleRunChecks POST /api/admin/checks/run
// Submits a detection task to the queue (check_tasks.go) and returns at once
// with the task id and queue position. Re-submitting the same scope+source
// while a task is active returns that existing task (deduplicated=true)
// instead of creating an overlapping run. The page polls /checks/status for
// progress.
func (a *App) handleRunChecks(w http.ResponseWriter, r *http.Request) {
	var req checkRunRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	task, err := a.submitCheckTask(req.Scope, req.Source, checkTaskOriginManual, req.IDs, false)
	if err != nil {
		// Validation rejections are the caller's to fix (400, message
		// shown); DB/internal failures are 500 with no detail leaked.
		if isCheckSubmitValidationErr(err) {
			writeErr(w, http.StatusBadRequest, err.Error())
		} else {
			writeInternalErr(w, err)
		}
		return
	}
	a.ensureCheckQueueWorker()
	a.wakeCheckQueue()
	// Logic A L6: the submit response never consumes TargetIDs; brief DTO.
	a.auditLog(r, auditCheckTaskCreate, "check_task", auditID(task.ID), auditDetailf("提交检测任务 scope=%s source=%s 共 %d 条（去重命中既有任务=%v）", task.Scope, task.Source, task.Total, task.Deduplicated))
	writeOK(w, a.checkTaskDto(task, false))
}

// handleCheckStatus GET /api/admin/checks/status
// Compatibility choice (a): still returns the currently running task's
// progress in the old CheckJobStatus shape, so the old polling page
// (pollCheckStatus / pollStandaloneCheck, which read running/total/done/ok/
// failed/startedAt/finishedAt/message) keeps working unchanged. Two extras
// ride along: taskId (the task behind the numbers, 0 for legacy in-memory
// runs) and queue (active queued/running/paused tasks, oldest first).
// When nothing is running, the most recently finished task is returned with
// running=false, so the page still sees the final message.
func (a *App) handleCheckStatus(w http.ResponseWriter, r *http.Request) {
	queue := a.listActiveCheckTaskDtos()
	var task *CheckTask
	for _, t := range queue {
		if t.Status == checkTaskRunning {
			task = t
			break
		}
	}
	if task == nil {
		task, _ = a.loadLatestFinishedCheckTask()
	}
	if task == nil {
		snap := globalCheckJob.snapshot()
		writeOK(w, a.checkStatusResponse(snap, 0, queue))
		return
	}
	snap := CheckJobStatus{
		Running:     task.Status == checkTaskRunning,
		Scope:       task.Scope,
		Total:       task.Total,
		Done:        task.Done,
		Ok:          task.Ok,
		Failed:      task.Failed,
		Unsupported: task.Unsupported,
		Message:     task.Message,
		StartedAt:   checkTaskTimePtr(task.StartedAt),
		FinishedAt:  checkTaskTimePtr(task.FinishedAt),
	}
	writeOK(w, a.checkStatusResponse(snap, task.ID, queue))
}

func (a *App) checkStatusResponse(snap CheckJobStatus, taskID int, queue []*CheckTask) map[string]any {
	// B P3-6 (N+1): checkTaskDto runs one COUNT per active task for
	// queuePosition. Not eliminated here on purpose: the COUNT lives
	// inside checkTaskDto (check_tasks.go), so precomputing positions in
	// this handler could not suppress it — it would only add a query on
	// top. The queue here holds active tasks only (typically 0–3), so
	// the cost is a few COUNTs per 1.5s poll; revisit if active-task
	// counts grow.
	items := make([]CheckTaskDto, 0, len(queue))
	for _, t := range queue {
		items = append(items, a.checkTaskDto(t, false))
	}
	return map[string]any{
		"running": snap.Running, "scope": snap.Scope, "total": snap.Total,
		"done": snap.Done, "ok": snap.Ok, "failed": snap.Failed,
		"unsupported": snap.Unsupported, "message": snap.Message,
		"startedAt": snap.StartedAt, "finishedAt": snap.FinishedAt,
		"cancelRequested": snap.CancelRequested,
		"taskId":          taskID, "queue": items,
	}
}

// listActiveCheckTaskDtos returns queued/running/paused tasks, oldest first
// (submission order = queue order). Ids are collected first and the rows
// closed before loading each task: the SQLite pool has a single connection,
// so querying inside the rows loop would deadlock (the outer rows hold the
// only connection while the inner query waits for it).
func (a *App) listActiveCheckTaskDtos() []*CheckTask {
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id" FROM "CheckTasks"
		WHERE "Status" IN ('queued','running','paused') ORDER BY "Id" ASC`))
	if err != nil {
		return nil
	}
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil
	}
	var out []*CheckTask
	for _, id := range ids {
		if t, err := a.loadCheckTask(id); err == nil {
			out = append(out, t)
		}
	}
	return out
}

// loadLatestFinishedCheckTask returns the most recently finished task
// (done/stopped/cancelled/failed), or nil when no task exists yet.
func (a *App) loadLatestFinishedCheckTask() (*CheckTask, error) {
	var id int
	err := a.db.sql.QueryRow(`SELECT "Id" FROM "CheckTasks"
		WHERE "Status" IN ('done','stopped','cancelled','failed')
		ORDER BY "FinishedAt" DESC, "Id" DESC LIMIT 1`).Scan(&id)
	if err != nil {
		return nil, err
	}
	return a.loadCheckTask(id)
}

// handleCancelChecks POST /api/admin/checks/cancel
// Legacy alias for stopping the currently running task (the old page's
// 取消 button). There is no task id in the request, so it stops whichever
// task is running; use POST /checks/tasks/{id}/stop for a specific task.
// Stopping keeps already-checked results, exactly like the old cancel did
// (the old run ended as "已取消：已检测 N 条…").
func (a *App) handleCancelChecks(w http.ResponseWriter, r *http.Request) {
	var running *CheckTask
	for _, t := range a.listActiveCheckTaskDtos() {
		if t.Status == checkTaskRunning {
			running = t
			break
		}
	}
	if running == nil {
		writeErr(w, http.StatusBadRequest, "没有正在运行的检测任务")
		return
	}
	if _, err := a.stopCheckTask(running.ID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a.auditLog(r, auditCheckTaskCancel, "check_task", auditID(running.ID), "取消正在运行的检测任务")
	writeOK(w, map[string]any{"cancelling": true, "taskId": running.ID})
}

// handleAnalyzeChecks POST /api/admin/checks/analyze {ids:[...]}
// AI-assisted analysis, on demand, for the selected rows (or the failures when
// no ids are given). Bounded to checkAIItemsPerRun per call.
func (a *App) handleAnalyzeChecks(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []int `json:"ids"`
	}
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
		writeErr(w, http.StatusBadRequest, "未配置可用的大模型，无法进行 AI 分析")
		return
	}
	ids := req.IDs
	skippedSiteHidden := 0
	if len(ids) > 0 {
		if len(ids) > 1000 {
			writeErr(w, http.StatusBadRequest, "单次最多选择 1000 条链接进行 AI 分析")
			return
		}
		// Dedupe (keep order), then one IN query classifies the rows:
		// manual analysis is a new processing action, so site-hidden rows
		// are stripped before the per-run cap; nonexistent/deleted ids are
		// dropped silently and never counted as site-hidden skips.
		seen := map[int]bool{}
		uniq := ids[:0]
		for _, id := range ids {
			if id > 0 && !seen[id] {
				seen[id] = true
				uniq = append(uniq, id)
			}
		}
		ids = uniq
		if len(ids) > 0 {
			visible := map[int]bool{}
			rows, err := a.db.sql.Query(a.db.Rebind(`SELECT l."Id", `+a.db.siteVisibleLinkCond("l")+` FROM "Links" l WHERE l."IsDeleted" = `+a.db.False()+` AND l."Id" IN (`+placeholders(len(ids))+`)`), intsToArgs(ids)...)
			if err != nil {
				writeInternalErr(w, err)
				return
			}
			for rows.Next() {
				var id int
				var vis any
				if err := rows.Scan(&id, &vis); err != nil {
					rows.Close()
					writeInternalErr(w, err)
					return
				}
				visible[id] = scanBool(vis)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				writeInternalErr(w, err)
				return
			}
			rows.Close()
			kept := ids[:0]
			for _, id := range ids {
				vis, exists := visible[id]
				if !exists {
					continue
				}
				if !vis {
					skippedSiteHidden++
					continue
				}
				kept = append(kept, id)
			}
			ids = kept
		}
	}
	if len(ids) == 0 && len(req.IDs) == 0 {
		excluded, err := a.db.siteHiddenLibraryIDs()
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		targets, err := a.checkCandidates(nil, "failed", checkAIItemsPerRun, excluded)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		for _, t := range targets {
			ids = append(ids, t.ID)
		}
	}
	if len(ids) == 0 {
		writeErr(w, http.StatusBadRequest, "没有需要分析的异常链接")
		return
	}
	// Over the per-run cap the tail is dropped, never silently: report how
	// many were skipped so the caller can run another round for the rest.
	skipped := 0
	if len(ids) > checkAIItemsPerRun {
		skipped = len(ids) - checkAIItemsPerRun
		ids = ids[:checkAIItemsPerRun]
	}

	analyzed, failed := 0, 0
	var lastErr string
	for _, id := range ids {
		ctx, cancel := context.WithTimeout(r.Context(), llmRecognizeTimeout)
		_, err := a.analyzeCheckRow(ctx, cfg, id)
		cancel()
		if err != nil {
			failed++
			lastErr = err.Error()
			continue
		}
		analyzed++
	}
	a.auditLog(r, auditCheckAnalyze, "check_task", "",
		auditDetailf("检测 AI 分析 %d 条，失败 %d 条，超限跳过 %d 条，全站隐藏跳过 %d 条",
			analyzed, failed, skipped, skippedSiteHidden))
	if analyzed == 0 && failed > 0 {
		writeErr(w, http.StatusBadGateway, "AI 分析失败："+lastErr)
		return
	}
	msg := "AI 已分析 " + itoa(analyzed) + " 条"
	if skippedSiteHidden > 0 {
		msg += "，全站隐藏库跳过 " + itoa(skippedSiteHidden) + " 条"
	}
	if failed > 0 {
		msg += "，失败 " + itoa(failed) + " 条"
	}
	if skipped > 0 {
		msg += "，另有 " + itoa(skipped) + " 条本次未分析（每轮最多 " + itoa(checkAIItemsPerRun) + " 条）"
	}
	writeOK(w, map[string]any{"analyzed": analyzed, "failed": failed, "skipped": skipped, "skippedSiteHidden": skippedSiteHidden, "message": msg})
}

// handleGetCheckSettings GET /api/admin/checks/settings
func (a *App) handleGetCheckSettings(w http.ResponseWriter, r *http.Request) {
	s, err := a.loadCheckSettings()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, a.checkSettingsDto(s))
}

// handleSaveCheckSettings PUT /api/admin/checks/settings
func (a *App) handleSaveCheckSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled       bool `json:"enabled"`
		IntervalHours int  `json:"intervalHours"`
		Notify        bool `json:"notify"`
		AiAuto        bool `json:"aiAuto"`
	}
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.IntervalHours < 1 || req.IntervalHours > 720 {
		writeErr(w, http.StatusBadRequest, "检测周期需在 1–720 小时之间")
		return
	}
	s, err := a.loadCheckSettings()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	s.Enabled = req.Enabled
	s.IntervalHours = req.IntervalHours
	s.Notify = req.Notify
	s.AiAuto = req.AiAuto
	if err := a.saveCheckSettings(s); err != nil {
		writeInternalErr(w, err)
		return
	}
	out, err := a.loadCheckSettings()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditSettingsUpdate, "settings", "checks", auditDetailf("检测设置变更：定时=%v 周期=%d 小时 通知=%v AI=%v", req.Enabled, req.IntervalHours, req.Notify, req.AiAuto))
	writeOK(w, a.checkSettingsDto(out))
}

func (a *App) checkSettingsDto(s CheckSettings) map[string]any {
	var lastRun, nextRun any
	if s.LastRunAt != nil {
		lastRun = isoTime(*s.LastRunAt)
		if s.Enabled {
			nextRun = isoTime(s.LastRunAt.Add(time.Duration(s.IntervalHours) * time.Hour))
		}
	} else if s.Enabled {
		// Never ran: the scheduler picks it up on its next tick.
		nextRun = isoTime(time.Now())
	}
	return map[string]any{
		"enabled":       s.Enabled,
		"intervalHours": s.IntervalHours,
		"notify":        s.Notify,
		"aiAuto":        s.AiAuto,
		"lastRunAt":     lastRun,
		"lastRunStatus": s.LastRunStatus,
		"nextRunAt":     nextRun,
	}
}

// queryString reads a trimmed query parameter.
func queryString(r *http.Request, key string) string {
	return strings.TrimSpace(r.URL.Query().Get(key))
}
