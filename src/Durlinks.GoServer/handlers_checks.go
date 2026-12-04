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
	HTTP        int     `json:"http"`
	Error       string  `json:"error"`
	LatencyMs   int     `json:"latencyMs"`
	CheckedAt   *string `json:"checkedAt"`
	Ai          string  `json:"ai"`
	AiAt        *string `json:"aiAt"`
}

type CheckGroup struct {
	LibraryID   *int          `json:"libraryId"`
	LibraryName string        `json:"libraryName"`
	Total       int           `json:"total"`
	OK          int           `json:"ok"`
	Failed      int           `json:"failed"`
	Unchecked   int           `json:"unchecked"`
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

// handleListChecks GET /api/admin/checks?status=&q=&page=&size=
// status: "" (all) | unchecked | failed | one of the concrete statuses.
func (a *App) handleListChecks(w http.ResponseWriter, r *http.Request) {
	page := queryInt(r, "page", 1)
	if page < 1 {
		page = 1
	}
	size := queryInt(r, "size", 50)
	if size <= 0 || size > 200 {
		size = 50
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	q := strings.TrimSpace(queryString(r, "q"))
	libraryID := queryInt(r, "libraryId", 0)
	grouped := r.URL.Query().Get("grouped") == "1" && libraryID <= 0

	where := `l."IsDeleted" = ` + a.db.False()
	args := []any{}
	switch status {
	case "":
	case "unchecked":
		where += ` AND l."CheckStatus" = ''`
	case "failed":
		where += ` AND l."CheckStatus" IN ('broken','blocked','warn','unreachable','timeout')`
	case "ok", checkBroken, checkBlocked, checkWarn, checkUnreachable, checkTimeout, checkUnsupported:
		where += ` AND l."CheckStatus" = ?`
		args = append(args, status)
	default:
		writeErr(w, http.StatusBadRequest, "未知的筛选状态")
		return
	}
	if q != "" {
		where += ` AND (l."Title" LIKE ? OR l."Url" LIKE ?)`
		like := "%" + q + "%"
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
		l."CheckStatus", l."CheckHttp", l."CheckError", l."CheckLatency", l."CheckedAt", l."CheckAi", l."CheckAiAt"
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
			httpCode, latency int
		)
		if err := rows.Scan(&it.ID, &it.Title, &it.URL, &it.LinkType, &libID, &libName,
			&it.Status, &httpCode, &it.Error, &latency, &checkedAt, &it.Ai, &aiAt); err != nil {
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
func (a *App) checkGrouped(where string, args []any, preview int) ([]CheckGroup, error) {
	if preview <= 0 || preview > 50 {
		preview = 20
	}
	const failedSQL = `l."CheckStatus" IN ('broken','blocked','warn','unreachable','timeout')`
	query := `SELECT COALESCE(l."LibraryId",0), COALESCE(lib."Name",''),
		COUNT(*),
		COALESCE(SUM(CASE WHEN l."CheckStatus" = 'ok' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN ` + failedSQL + ` THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN l."CheckStatus" = '' THEN 1 ELSE 0 END),0)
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
		if err := rows.Scan(&libKey, &group.LibraryName, &group.Total, &group.OK, &group.Failed, &group.Unchecked); err != nil {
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
		l."CheckStatus", l."CheckHttp", l."CheckError", l."CheckLatency", l."CheckedAt", l."CheckAi", l."CheckAiAt"
		FROM "Links" l LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"
		WHERE ` + groupWhere + `
		ORDER BY CASE WHEN l."CheckStatus" IN ('broken','blocked','warn','unreachable','timeout') THEN 0
			WHEN l."CheckStatus" = '' THEN 1 ELSE 2 END,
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
			httpCode, latency int
		)
		if err := rows.Scan(&it.ID, &it.Title, &it.URL, &it.LinkType, &libID, &libName,
			&it.Status, &httpCode, &it.Error, &latency, &checkedAt, &it.Ai, &aiAt); err != nil {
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
		switch it.Status {
		case checkOK:
			groups[last].OK++
		case "":
			groups[last].Unchecked++
		case checkUnsupported:
		default:
			groups[last].Failed++
		}
		groups[last].Items = append(groups[last].Items, it)
	}
	return groups
}

// checkCounts powers the summary chips: total / ok / failed / unchecked.
func (a *App) checkCounts() (map[string]int, error) {
	out := map[string]int{}
	var total, ok, failed, unchecked, unsupported int
	err := a.db.sql.QueryRow(`
		SELECT COUNT(*),
			COALESCE(SUM(CASE WHEN "CheckStatus" = 'ok' THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN "CheckStatus" IN ('broken','blocked','warn','unreachable','timeout') THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN "CheckStatus" = '' THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN "CheckStatus" = 'unsupported' THEN 1 ELSE 0 END),0)
		FROM "Links" WHERE "IsDeleted" = `+a.db.False()).Scan(&total, &ok, &failed, &unchecked, &unsupported)
	if err != nil {
		return nil, err
	}
	out["total"] = total
	out["ok"] = ok
	out["failed"] = failed
	out["unchecked"] = unchecked
	out["unsupported"] = unsupported
	return out, nil
}

type checkRunRequest struct {
	IDs   []int  `json:"ids"`
	Scope string `json:"scope"` // selected | all | failed
}

// handleRunChecks POST /api/admin/checks/run
// Starts a background run; the page polls /checks/status for progress.
func (a *App) handleRunChecks(w http.ResponseWriter, r *http.Request) {
	var req checkRunRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	scope := req.Scope
	switch scope {
	case "selected", "failed":
	case "all", "":
		scope = "all"
	default:
		writeErr(w, http.StatusBadRequest, "未知的检测范围")
		return
	}
	targets, err := a.checkCandidates(req.IDs, scope, checkMaxPerRun)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(targets) == 0 {
		writeErr(w, http.StatusBadRequest, "没有需要检测的链接")
		return
	}
	if !a.startCheckRun(targets, scope) {
		writeErr(w, http.StatusConflict, "已有检测任务在运行，请稍候")
		return
	}
	writeOK(w, globalCheckJob.snapshot())
}

// handleCheckStatus GET /api/admin/checks/status
func (a *App) handleCheckStatus(w http.ResponseWriter, r *http.Request) {
	writeOK(w, globalCheckJob.snapshot())
}

// handleCancelChecks POST /api/admin/checks/cancel
func (a *App) handleCancelChecks(w http.ResponseWriter, r *http.Request) {
	if !globalCheckJob.requestCancel() {
		writeErr(w, http.StatusBadRequest, "没有正在运行的检测任务")
		return
	}
	writeOK(w, map[string]any{"cancelling": true})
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
	if len(ids) == 0 {
		targets, err := a.checkCandidates(nil, "failed", checkAIItemsPerRun)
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
	if len(ids) > checkAIItemsPerRun {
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
	if analyzed == 0 && failed > 0 {
		writeErr(w, http.StatusBadGateway, "AI 分析失败："+lastErr)
		return
	}
	msg := "AI 已分析 " + itoa(analyzed) + " 条"
	if failed > 0 {
		msg += "，失败 " + itoa(failed) + " 条"
	}
	writeOK(w, map[string]any{"analyzed": analyzed, "failed": failed, "message": msg})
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
