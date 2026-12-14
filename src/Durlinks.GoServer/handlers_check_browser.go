package main

import (
	"errors"
	"net/http"
)

// Browser claim / heartbeat / report endpoints (the page-side worker in
// admin.js talks to these; see check_browser.go for the semantics).
//
//	POST /api/admin/checks/tasks/{id}/claim     {claimedBy} → {task, targets:[{id,url}]}
//	POST /api/admin/checks/tasks/{id}/heartbeat {claimedBy} → CheckTaskDto
//	POST /api/admin/checks/tasks/{id}/results   {claimedBy, results:[{linkId,result,latencyMs,detail?}]}
//	                                               → {task, accepted, skipped, nextTargets?, done}
//
// Errors are the usual {message} shape: 400 bad request / illegal state,
// 403 the task belongs to another tab, 404 no such task, 409 the claim is
// held by another live tab or the lease expired (re-claim instead).

type browserClaimRequest struct {
	ClaimedBy string `json:"claimedBy"`
}

type browserReportRequest struct {
	ClaimedBy string                   `json:"claimedBy"`
	Results   []browserCheckResultItem `json:"results"`
}

func (a *App) writeBrowserCheckErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errCheckTaskBadID):
		writeErr(w, http.StatusBadRequest, "任务编号无效")
	case errors.Is(err, errCheckTaskNotFound):
		writeErr(w, http.StatusNotFound, "任务不存在")
	case errors.Is(err, errBrowserClaimForbidden):
		writeErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, errBrowserClaimConflict), errors.Is(err, errBrowserLeaseExpired), errors.Is(err, errBrowserReportConflict):
		writeErr(w, http.StatusConflict, err.Error())
	default:
		writeErr(w, http.StatusBadRequest, err.Error())
	}
}

// handleClaimBrowserCheckTask POST /api/admin/checks/tasks/{id}/claim
func (a *App) handleClaimBrowserCheckTask(w http.ResponseWriter, r *http.Request) {
	t, err := a.loadCheckTaskFromRequest(r)
	if err != nil {
		a.writeCheckTaskErr(w, err)
		return
	}
	var req browserClaimRequest
	if err := decodeJSON(r, &req, 1<<16); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	claimed, targets, err := a.claimBrowserCheckTask(t.ID, req.ClaimedBy)
	if err != nil {
		a.writeBrowserCheckErr(w, err)
		return
	}
	if targets == nil {
		targets = []browserCheckTarget{}
	}
	writeOK(w, browserClaimResponse{Task: a.checkTaskDto(claimed, false), Targets: targets})
}

// handleHeartbeatBrowserCheckTask POST /api/admin/checks/tasks/{id}/heartbeat
func (a *App) handleHeartbeatBrowserCheckTask(w http.ResponseWriter, r *http.Request) {
	t, err := a.loadCheckTaskFromRequest(r)
	if err != nil {
		a.writeCheckTaskErr(w, err)
		return
	}
	var req browserClaimRequest
	if err := decodeJSON(r, &req, 1<<16); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	out, err := a.heartbeatBrowserCheckTask(t.ID, req.ClaimedBy)
	if err != nil {
		a.writeBrowserCheckErr(w, err)
		return
	}
	writeOK(w, a.checkTaskDto(out, false))
}

// handleReportBrowserCheckResults POST /api/admin/checks/tasks/{id}/results
func (a *App) handleReportBrowserCheckResults(w http.ResponseWriter, r *http.Request) {
	t, err := a.loadCheckTaskFromRequest(r)
	if err != nil {
		a.writeCheckTaskErr(w, err)
		return
	}
	var req browserReportRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	resp, err := a.reportBrowserCheckResults(t.ID, req.ClaimedBy, req.Results)
	if err != nil {
		a.writeBrowserCheckErr(w, err)
		return
	}
	writeOK(w, resp)
}
