package main

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// Check-task queue endpoints (the task list the detection page renders, and
// the per-task controls). The contract for the browser-source agent (part 2)
// and the UI agent (part 3) is:
//
//	GET  /api/admin/checks/tasks?page=&pageSize=&status=
//	     → {items:[CheckTaskDto...], total, page, pageSize, counts:{total,queued,running,paused,done,stopped,cancelled,failed}}
//	     Items are active tasks first (queued/running/paused), then terminal
//	     tasks, newest first within each group. status filters by exact
//	     status; anything else is 400.
//	GET  /api/admin/checks/tasks/{id} → CheckTaskDto (targetIds included for
//	     scope=selected; claimedBy/claimedAt/leaseUntil for browser tasks).
//	POST /api/admin/checks/tasks/{id}/pause   — only running → paused, else 400
//	POST /api/admin/checks/tasks/{id}/resume  — only paused → queued, else 400
//	POST /api/admin/checks/tasks/{id}/stop    — only running/paused → stopped, else 400
//	POST /api/admin/checks/tasks/{id}/cancel  — only queued → cancelled, else 400
//
// All four control calls return the updated CheckTaskDto. All error responses
// are the usual {message} shape. Claim/heartbeat endpoints for browser tasks
// are part 2's work, on top of the ClaimedBy/ClaimedAt/LeaseUntil columns.

type CheckTaskPage struct {
	Items    []CheckTaskDto `json:"items"`
	Total    int            `json:"total"`
	Page     int            `json:"page"`
	PageSize int            `json:"pageSize"`
	Counts   map[string]int `json:"counts"`
}

// handleListCheckTasks GET /api/admin/checks/tasks
func (a *App) handleListCheckTasks(w http.ResponseWriter, r *http.Request) {
	page := queryInt(r, "page", 1)
	if page < 1 {
		page = 1
	}
	size := clamp(queryInt(r, "pageSize", taskPageSize), 1, taskMaxPageSize)
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	switch status {
	case "", checkTaskQueued, checkTaskRunning, checkTaskPaused, checkTaskDone,
		checkTaskStopped, checkTaskCancelled, checkTaskFailed:
	default:
		writeErr(w, http.StatusBadRequest, "未知的筛选状态")
		return
	}
	where := "1 = 1"
	args := []any{}
	if status != "" {
		where += ` AND "Status" = ?`
		args = append(args, status)
	}
	var total int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "CheckTasks" WHERE `+where), args...).Scan(&total); err != nil {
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
	// A P1-2 / B P1-1: active tasks first (so a newly submitted task is
	// visible and reachable on page 1), newest first within each group.
	// The old ORDER BY "Id" ASC only ever showed the oldest 20 tasks.
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id" FROM "CheckTasks" WHERE `+where+` ORDER BY CASE WHEN "Status" IN ('queued','running','paused') THEN 0 ELSE 1 END, "Id" DESC LIMIT ? OFFSET ?`),
		append(args, size, (page-1)*size)...)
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
	items := make([]CheckTaskDto, 0, len(ids))
	for _, id := range ids {
		if t, err := a.loadCheckTask(id); err == nil {
			// Logic A L6: the list never consumes TargetIDs; brief DTO.
			items = append(items, a.checkTaskDto(t, false))
		}
	}
	counts, err := a.checkTaskStatusCounts()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, CheckTaskPage{Items: items, Total: total, Page: page, PageSize: size, Counts: counts})
}

func (a *App) checkTaskStatusCounts() (map[string]int, error) {
	counts := map[string]int{
		"total": 0, checkTaskQueued: 0, checkTaskRunning: 0, checkTaskPaused: 0,
		checkTaskDone: 0, checkTaskStopped: 0, checkTaskCancelled: 0, checkTaskFailed: 0,
	}
	rows, err := a.db.sql.Query(`SELECT "Status", COUNT(*) FROM "CheckTasks" GROUP BY "Status"`)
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

// handleGetCheckTask GET /api/admin/checks/tasks/{id}
func (a *App) handleGetCheckTask(w http.ResponseWriter, r *http.Request) {
	t, err := a.loadCheckTaskFromRequest(r)
	if err != nil {
		a.writeCheckTaskErr(w, err)
		return
	}
	// Logic A L6: the detail dialog is the only consumer of TargetIDs.
	writeOK(w, a.checkTaskDto(t, true))
}

func (a *App) loadCheckTaskFromRequest(r *http.Request) (*CheckTask, error) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		return nil, errCheckTaskBadID
	}
	return a.loadCheckTask(id)
}

// isCheckTaskBusinessErr reports whether err is a business error from the
// task control functions (illegal transition / stale state), as opposed to
// a lower-level DB error. The control functions in check_tasks.go return
// business errors as plain fmt.Errorf messages ("只能…" for an illegal
// transition, "任务…" for a state that changed under the caller); driver
// errors pass through unwrapped, so anything else reaching the handlers
// is a DB error. Keep the prefixes in sync with check_tasks.go when a
// control function gains a new business message.
func isCheckTaskBusinessErr(err error) bool {
	msg := err.Error()
	return strings.HasPrefix(msg, "只能") ||
		strings.HasPrefix(msg, "任务已结束") ||
		strings.HasPrefix(msg, "任务状态已变化")
}

func (a *App) writeCheckTaskErr(w http.ResponseWriter, err error) {
	if errors.Is(err, errCheckTaskBadID) {
		writeErr(w, http.StatusBadRequest, "任务编号无效")
		return
	}
	if errors.Is(err, errCheckTaskNotFound) {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	// A P3-9: only business errors are 400. Anything else is a lower-level
	// DB error — it must not be presented as a client error (nor leak the
	// raw driver message); writeInternalErr logs it and answers 500.
	if isCheckTaskBusinessErr(err) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeInternalErr(w, err)
}

func (a *App) handlePauseCheckTask(w http.ResponseWriter, r *http.Request) {
	t, err := a.loadCheckTaskFromRequest(r)
	if err != nil {
		a.writeCheckTaskErr(w, err)
		return
	}
	out, err := a.pauseCheckTask(t.ID)
	if err != nil {
		a.writeCheckTaskErr(w, err)
		return
	}
	a.auditLog(r, auditCheckTaskPause, "check_task", auditID(t.ID), "暂停检测任务")
	writeOK(w, a.checkTaskDto(out, false))
}

func (a *App) handleResumeCheckTask(w http.ResponseWriter, r *http.Request) {
	t, err := a.loadCheckTaskFromRequest(r)
	if err != nil {
		a.writeCheckTaskErr(w, err)
		return
	}
	out, err := a.resumeCheckTask(t.ID)
	if err != nil {
		a.writeCheckTaskErr(w, err)
		return
	}
	a.auditLog(r, auditCheckTaskResume, "check_task", auditID(t.ID), "恢复检测任务")
	writeOK(w, a.checkTaskDto(out, false))
}

func (a *App) handleStopCheckTask(w http.ResponseWriter, r *http.Request) {
	t, err := a.loadCheckTaskFromRequest(r)
	if err != nil {
		a.writeCheckTaskErr(w, err)
		return
	}
	out, err := a.stopCheckTask(t.ID)
	if err != nil {
		a.writeCheckTaskErr(w, err)
		return
	}
	a.auditLog(r, auditCheckTaskStop, "check_task", auditID(t.ID), "停止检测任务")
	writeOK(w, a.checkTaskDto(out, false))
}

func (a *App) handleCancelCheckTask(w http.ResponseWriter, r *http.Request) {
	t, err := a.loadCheckTaskFromRequest(r)
	if err != nil {
		a.writeCheckTaskErr(w, err)
		return
	}
	out, err := a.cancelCheckTask(t.ID)
	if err != nil {
		a.writeCheckTaskErr(w, err)
		return
	}
	a.auditLog(r, auditCheckTaskCancel, "check_task", auditID(t.ID), "取消检测任务")
	writeOK(w, a.checkTaskDto(out, false))
}
