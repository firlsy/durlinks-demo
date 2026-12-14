package main

import (
	"net/http"
	"strconv"
	"strings"
)

// 站点图标相关接口（配合 site_icon.go）
//
//   GET  /api/admin/link-icons?ids=1,2,3  列表页保存后短轮询，取回后台解析好的图标
//   POST /api/admin/link-icons/run        批量补图标（历史数据），后台执行
//   GET  /api/admin/link-icons/status     补图标进度
//   POST /api/admin/link-icons/cancel     取消补图标

// parseIDList accepts "ids=1,2,3" as well as repeated ids parameters.
// The result is capped at iconLookupMax while parsing, so a query string
// with a million ids cannot allocate an unbounded slice/map before the
// lookup's own cap applies.
func parseIDList(r *http.Request) []int {
	seen := map[int]bool{}
	var out []int
	for _, raw := range r.URL.Query()["ids"] {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			id, err := strconv.Atoi(part)
			if err != nil || id <= 0 || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
			if len(out) >= iconLookupMax {
				return out
			}
		}
	}
	return out
}

// handleLinkIcons GET /api/admin/link-icons?ids=
// Reads from the list page right after a save: icons are resolved in the
// background, so the page asks once or twice instead of blocking the save.
func (a *App) handleLinkIcons(w http.ResponseWriter, r *http.Request) {
	ids := parseIDList(r)
	items, err := a.linkIconsByIDs(ids)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"items": items})
}

type iconRunRequest struct {
	IDs   []int  `json:"ids"`
	Scope string `json:"scope"` // selected | all
	Limit int    `json:"limit"`
}

// handleRunIconBackfill POST /api/admin/link-icons/run
// Resolves icons for the selected rows (or the whole library when nothing is
// selected). Requires network I/O per host, so it runs as a background job the
// page polls, exactly like 检测.
func (a *App) handleRunIconBackfill(w http.ResponseWriter, r *http.Request) {
	var req iconRunRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	scope := req.Scope
	if scope == "" {
		if len(req.IDs) > 0 {
			scope = "selected"
		} else {
			scope = "all"
		}
	}
	if scope != "selected" && scope != "all" {
		writeErr(w, http.StatusBadRequest, "未知的补图标范围")
		return
	}
	targets, err := a.iconCandidates(req.IDs, scope, req.Limit, true)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(targets) == 0 {
		writeErr(w, http.StatusBadRequest, "没有缺少图标的链接，无需补图标")
		return
	}
	if !a.startIconRun(targets, scope) {
		writeErr(w, http.StatusConflict, "已有补图标任务在运行，请稍候")
		return
	}
	a.auditLog(r, auditIconBackfillStart, "icon_task", "",
		auditDetailf("启动图标补全 scope=%s 共 %d 条", scope, len(targets)))
	writeOK(w, globalIconJob.snapshot())
}

// handleIconStatus GET /api/admin/link-icons/status
func (a *App) handleIconStatus(w http.ResponseWriter, r *http.Request) {
	writeOK(w, globalIconJob.snapshot())
}

// handleCancelIconBackfill POST /api/admin/link-icons/cancel
func (a *App) handleCancelIconBackfill(w http.ResponseWriter, r *http.Request) {
	if !globalIconJob.requestCancel() {
		writeErr(w, http.StatusBadRequest, "没有正在运行的补图标任务")
		return
	}
	a.auditLog(r, auditIconBackfillCancel, "icon_task", "", "取消图标补全")
	writeOK(w, map[string]any{"cancelling": true})
}
