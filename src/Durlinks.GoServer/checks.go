package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Link validity checks.
//
// Three ways to run them, all producing the same status on the same row:
//   - manual: the admin selects rows (or all / failed) in the task center and
//     presses 检测 — one background job, progress polled by the page;
//   - scheduled: a goroutine wakes every minute and, when "CheckSettings" says the
//     configured interval has elapsed, checks the least-recently-checked links;
//   - AI-assisted: after a run (or on demand) the model explains a failure and
//     suggests a fix, stored next to the row.
//
// Status values are deliberately small and stable, because they are shown as
// badges and drive the notification summary:
//
//	""            never checked
//	ok            HTTP 2xx
//	broken        4xx / 410 — the page is gone
//	blocked       401 / 403 / 451 — needs login or refuses bots
//	warn          5xx, 429, redirect loops — reachable but unhealthy
//	unreachable   DNS / connect / TLS failure
//	timeout       no answer within the budget
//	unsupported   not an http(s) link (magnet / ed2k / thunder / ftp)

const (
	checkOK          = "ok"
	checkBroken      = "broken"
	checkBlocked     = "blocked"
	checkWarn        = "warn"
	checkUnreachable = "unreachable"
	checkTimeout     = "timeout"
	checkUnsupported = "unsupported"

	checkTimeoutPerLink = 12 * time.Second
	checkWorkers        = 6
	checkMaxPerRun      = 500
	checkAIItemsPerRun  = 20
)

// checkStatusLabels maps status → admin-facing label (shared with the frontend by
// sending both fields, so JS never duplicates the wording).
var checkStatusLabels = map[string]string{
	"":               "未检测",
	checkOK:          "有效",
	checkBroken:      "失效",
	checkBlocked:     "受限",
	checkWarn:        "异常",
	checkUnreachable: "无法访问",
	checkTimeout:     "超时",
	checkUnsupported: "不支持",
}

func checkStatusLabel(s string) string {
	if l, ok := checkStatusLabels[s]; ok {
		return l
	}
	return s
}

// checkSuccess reports whether a status counts as healthy; the notification only
// lists the rest.
func checkSuccess(s string) bool {
	return s == checkOK || s == checkUnsupported || s == ""
}

// checkFailed reports a status that means the link does not open: the list greys
// those rows out (浅灰底) so dead links stop competing with working ones.
//
// 受限 (blocked, 401/403/451) is deliberately excluded — those pages usually open
// fine in a browser and only refuse automated probes; 不支持 (magnet/ed2k/thunder)
// and 未检测 are not "broken" either.
func checkFailed(s string) bool {
	switch s {
	case checkBroken, checkWarn, checkUnreachable, checkTimeout:
		return true
	}
	return false
}

// linkCheckClient is the outbound client for validity probes: public IPs only
// (dial-time check), http+https, redirects followed up to 5 hops.
var linkCheckClient = pageFetchClient()

type checkResult struct {
	Status    string
	HTTP      int
	FinalURL  string
	Err       string
	LatencyMs int
}

// cleanCheckURL validates the probe target before any network activity. Malformed
// input and non-web schemes share the existing unsupported status, but retain
// distinct explanations so the admin knows whether to fix the URL or its scheme.
func cleanCheckURL(raw string) (string, string) {
	value := strings.TrimSpace(extractFirstURL(raw))
	if value == "" {
		return "", "链接为空"
	}
	u, err := url.Parse(value)
	if err != nil {
		return "", "链接格式无效：" + truncateRunes(err.Error(), 100)
	}
	if scheme := strings.ToLower(u.Scheme); scheme != "http" && scheme != "https" {
		return "", "仅支持检测 http/https 链接"
	}
	if u.Hostname() == "" {
		return "", "网页链接缺少主机名"
	}
	return u.String(), ""
}

// checkOneLink probes a single URL. HEAD is cheap, but GET is used only when the
// server explicitly rejects HEAD. Network, timeout and redirect failures are not
// method-specific, so repeating them with GET would only obscure the real error.
func (a *App) checkOneLink(ctx context.Context, rawURL string) checkResult {
	start := time.Now()
	target, invalid := cleanCheckURL(rawURL)
	if invalid != "" {
		return checkResult{Status: checkUnsupported, Err: invalid}
	}

	ctx, cancel := context.WithTimeout(ctx, checkTimeoutPerLink)
	defer cancel()

	resp, err := a.doCheckRequest(ctx, http.MethodHead, target)
	if err != nil {
		return checkRequestError(resp, target, err, start)
	}
	if checkNeedsGET(resp.StatusCode) {
		closeCheckResponse(resp)
		resp, err = a.doCheckRequest(ctx, http.MethodGet, target)
		if err != nil {
			return checkRequestError(resp, target, err, start)
		}
	}
	defer closeCheckResponse(resp)

	res := classifyCheckStatus(resp.StatusCode)
	res.HTTP = resp.StatusCode
	res.FinalURL = checkFinalURL(resp, target)
	res.LatencyMs = int(time.Since(start) / time.Millisecond)
	if res.Status != checkOK {
		res.Err = fmt.Sprintf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return res
}

func checkNeedsGET(code int) bool {
	return code == http.StatusMethodNotAllowed || code == http.StatusForbidden ||
		code == http.StatusBadRequest || code == http.StatusNotImplemented
}

func checkFinalURL(resp *http.Response, fallback string) string {
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
		return resp.Request.URL.String()
	}
	return fallback
}

// checkRequestError preserves the last redirect response (useful HTTP/final-URL
// context) and always closes it. http.Client may return both on redirect refusal.
func checkRequestError(resp *http.Response, target string, err error, started time.Time) checkResult {
	res := classifyCheckError(err, time.Since(started))
	res.FinalURL = checkFinalURL(resp, target)
	if resp != nil {
		res.HTTP = resp.StatusCode
	}
	closeCheckResponse(resp)
	return res
}

func (a *App) doCheckRequest(ctx context.Context, method, target string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36 durlinks/1.0")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,*/*;q=0.8")
	if method == http.MethodGet {
		// Keep a fallback probe from downloading a whole installer.
		req.Header.Set("Range", "bytes=0-2047")
	}
	return linkCheckClient.Do(req)
}

// closeCheckResponse deliberately does not drain the body. A peer that stalls a
// ranged GET body must not hold up completion after its headers already decided
// the result; skipping reuse of that one connection is the safer trade-off.
func closeCheckResponse(resp *http.Response) {
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
}

func classifyCheckStatus(code int) checkResult {
	switch {
	case code >= 200 && code < 300:
		return checkResult{Status: checkOK}
	case code == http.StatusUnauthorized, code == http.StatusForbidden, code == http.StatusUnavailableForLegalReasons:
		return checkResult{Status: checkBlocked}
	case code == http.StatusNotFound, code == http.StatusGone:
		return checkResult{Status: checkBroken}
	case code == http.StatusRequestTimeout, code == http.StatusGatewayTimeout:
		return checkResult{Status: checkTimeout}
	case code == http.StatusTooManyRequests:
		return checkResult{Status: checkWarn}
	case code >= 300 && code < 400:
		// Still a 3xx after following redirects: loop or a redirect the client refuses.
		return checkResult{Status: checkWarn}
	case code >= 400 && code < 500:
		return checkResult{Status: checkBroken}
	case code >= 500:
		return checkResult{Status: checkWarn}
	}
	return checkResult{Status: checkWarn}
}

func classifyCheckError(err error, elapsed time.Duration) checkResult {
	ms := int(elapsed / time.Millisecond)
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return checkResult{Status: checkTimeout, Err: "超过 " + shortDuration(checkTimeoutPerLink) + " 未响应", LatencyMs: ms}
	}
	if errors.Is(err, context.Canceled) {
		return checkResult{Status: checkWarn, Err: "检测已取消", LatencyMs: ms}
	}

	// Strip *url.Error before storing the message: its Error method includes the
	// full URL, which may contain credentials or private query parameters.
	detail := checkErrorDetail(err)
	low := strings.ToLower(detail)
	switch {
	case strings.Contains(low, "重定向"), strings.Contains(low, "redirect"):
		return checkResult{Status: checkWarn, Err: "重定向失败：" + detail, LatencyMs: ms}
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return checkResult{Status: checkUnreachable, Err: "域名解析失败：" + detail, LatencyMs: ms}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return checkResult{Status: checkUnreachable, Err: detail, LatencyMs: ms}
	}
	switch {
	case strings.Contains(low, "connection refused"), strings.Contains(low, "no such host"),
		strings.Contains(low, "nodename nor servname"), strings.Contains(low, "tls"),
		strings.Contains(low, "certificate"), strings.Contains(low, "connection reset"),
		strings.Contains(low, "no route to host"), strings.Contains(low, "network is unreachable"):
		return checkResult{Status: checkUnreachable, Err: detail, LatencyMs: ms}
	}
	return checkResult{Status: checkWarn, Err: detail, LatencyMs: ms}
}

func checkErrorDetail(err error) string {
	for err != nil {
		var urlErr *url.Error
		if !errors.As(err, &urlErr) || urlErr.Err == nil {
			break
		}
		err = urlErr.Err
	}
	if err == nil {
		return "未知网络错误"
	}
	return truncateRunes(err.Error(), 160)
}

// extractFirstURL keeps the check from failing on a multi-line "链接" cell.
func extractFirstURL(raw string) string {
	if u := extractURL(raw); u != "" {
		return u
	}
	for _, line := range splitLines(raw) {
		if u := extractURL(line); u != "" {
			return u
		}
	}
	return strings.TrimSpace(raw)
}

// ---------- Settings (one row, id=1) ----------

type CheckSettings struct {
	Enabled       bool
	IntervalHours int
	Notify        bool
	AiAuto        bool
	LastRunAt     *time.Time
	LastRunStatus string
	UpdatedAt     time.Time
}

func (a *App) loadCheckSettings() (CheckSettings, error) {
	var (
		s         CheckSettings
		lastRun   any
		updatedAt any
		enabled   any
		notify    any
		aiAuto    any
	)
	err := a.db.sql.QueryRow(`SELECT "Enabled","IntervalHours","Notify","AiAuto","LastRunAt","LastRunStatus","UpdatedAt" FROM "CheckSettings" WHERE "Id" = 1`).
		Scan(&enabled, &s.IntervalHours, &notify, &aiAuto, &lastRun, &s.LastRunStatus, &updatedAt)
	if err == sql.ErrNoRows {
		return CheckSettings{IntervalHours: 24, Notify: true}, nil
	}
	if err != nil {
		return s, err
	}
	s.Enabled = scanBool(enabled)
	s.Notify = scanBool(notify)
	s.AiAuto = scanBool(aiAuto)
	if lastRun != nil {
		if t := scanTime(lastRun); !t.IsZero() {
			s.LastRunAt = &t
		}
	}
	s.UpdatedAt = scanTime(updatedAt)
	if s.IntervalHours <= 0 {
		s.IntervalHours = 24
	}
	return s, nil
}

func (a *App) saveCheckSettings(s CheckSettings) error {
	_, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckSettings" SET "Enabled" = ?, "IntervalHours" = ?, "Notify" = ?, "AiAuto" = ?, "UpdatedAt" = ? WHERE "Id" = 1`),
		a.db.BoolValue(s.Enabled), s.IntervalHours, a.db.BoolValue(s.Notify), a.db.BoolValue(s.AiAuto), isoTime(time.Now()))
	return err
}

func (a *App) markCheckRun(at time.Time, status string) {
	_, _ = a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckSettings" SET "LastRunAt" = ?, "LastRunStatus" = ?, "UpdatedAt" = ? WHERE "Id" = 1`),
		isoTime(at), status, isoTime(time.Now()))
}

// ---------- Background job ----------

type CheckJobStatus struct {
	Running         bool    `json:"running"`
	Scope           string  `json:"scope"`
	Total           int     `json:"total"`
	Done            int     `json:"done"`
	Ok              int     `json:"ok"`
	Failed          int     `json:"failed"`
	Unsupported     int     `json:"unsupported"`
	Message         string  `json:"message"`
	StartedAt       *string `json:"startedAt"`
	FinishedAt      *string `json:"finishedAt"`
	CancelRequested bool    `json:"cancelRequested"`
}

type checkJob struct {
	mu     sync.Mutex
	status CheckJobStatus
	cancel bool
}

var globalCheckJob = &checkJob{}

func (j *checkJob) snapshot() CheckJobStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.status
}

func (j *checkJob) start(scope string, total int) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.status.Running {
		return false
	}
	now := isoTime(time.Now())
	j.status = CheckJobStatus{Running: true, Scope: scope, Total: total, Message: "检测中…", StartedAt: &now}
	j.cancel = false
	return true
}

func (j *checkJob) requestCancel() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.status.Running {
		return false
	}
	j.cancel = true
	j.status.CancelRequested = true
	j.status.Message = "正在取消…"
	return true
}

func (j *checkJob) update(fn func(*CheckJobStatus)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	fn(&j.status)
}

func (j *checkJob) isCancelled() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.cancel
}

type checkTarget struct {
	ID  int
	URL string
}

// checkCandidates picks the rows a run will probe. "all" mirrors the scheduler:
// never-checked first, then the least recently checked, capped per run so a
// 100k-link library cannot turn one click into an hour-long job.
func (a *App) checkCandidates(ids []int, scope string, limit int) ([]checkTarget, error) {
	if limit <= 0 || limit > checkMaxPerRun {
		limit = checkMaxPerRun
	}
	condition := `"IsDeleted" = ` + a.db.False()
	args := []any{}
	switch scope {
	case "selected":
		if len(ids) == 0 {
			return nil, errors.New("请先勾选要检测的链接")
		}
		if len(ids) > limit {
			ids = ids[:limit]
		}
		placeholders := make([]string, len(ids))
		for i, id := range ids {
			placeholders[i] = "?"
			args = append(args, id)
		}
		condition += ` AND "Id" IN (` + strings.Join(placeholders, ",") + `)`
		order := ` ORDER BY "SortOrder","Id"`
		return a.queryCheckTargets(condition+order, args)
	case "failed":
		condition += ` AND "CheckStatus" IN ('broken','blocked','warn','unreachable','timeout')`
		order := fmt.Sprintf(` ORDER BY "CheckedAt" LIMIT %d`, limit)
		return a.queryCheckTargets(condition+order, args)
	default: // all
		order := fmt.Sprintf(` ORDER BY CASE WHEN "CheckedAt" IS NULL THEN 0 ELSE 1 END, "CheckedAt" LIMIT %d`, limit)
		return a.queryCheckTargets(condition+order, args)
	}
}

func (a *App) queryCheckTargets(whereOrder string, args []any) ([]checkTarget, error) {
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id","Url" FROM "Links" WHERE `+whereOrder), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []checkTarget
	for rows.Next() {
		var t checkTarget
		if err := rows.Scan(&t.ID, &t.URL); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// startCheckRun launches the job in the background and returns false when one is
// already running (manual click + scheduler must not interleave).
func (a *App) startCheckRun(targets []checkTarget, scope string) bool {
	if !globalCheckJob.start(scope, len(targets)) {
		return false
	}
	go a.runCheckJob(targets, scope)
	return true
}

func (a *App) runCheckJob(targets []checkTarget, scope string) {
	started := time.Now()
	defer func() {
		if rec := recover(); rec != nil {
			globalCheckJob.update(func(s *CheckJobStatus) {
				s.Running = false
				s.Message = fmt.Sprintf("检测异常：%v", rec)
				now := isoTime(time.Now())
				s.FinishedAt = &now
			})
		}
	}()

	var (
		mu                                    sync.Mutex
		done, okCount, failCount, unsupported int
		failedIDs                             []int
	)

	sem := make(chan struct{}, checkWorkers)
	var wg sync.WaitGroup
	for _, t := range targets {
		if globalCheckJob.isCancelled() {
			break
		}
		wg.Add(1)
		go func(t checkTarget) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(context.Background(), checkTimeoutPerLink+2*time.Second)
			defer cancel()
			res := a.checkOneLink(ctx, t.URL)
			a.storeCheckResult(t.ID, res)

			mu.Lock()
			done++
			if res.Status == checkUnsupported {
				unsupported++
			} else if res.Status == checkOK {
				okCount++
			} else {
				failCount++
				if len(failedIDs) < checkMaxPerRun {
					failedIDs = append(failedIDs, t.ID)
				}
			}
			n, good, bad, skip := done, okCount, failCount, unsupported
			mu.Unlock()
			globalCheckJob.update(func(s *CheckJobStatus) {
				s.Done, s.Ok, s.Failed, s.Unsupported = n, good, bad, skip
			})
		}(t)
	}
	wg.Wait()

	cancelled := globalCheckJob.isCancelled()
	finalOK := okCount
	msg := fmt.Sprintf("检测完成：%d 条，有效 %d，异常 %d", done, finalOK, failCount)
	if unsupported > 0 {
		msg += fmt.Sprintf("，不支持 %d", unsupported)
	}
	if cancelled {
		msg = fmt.Sprintf("已取消：已检测 %d 条，异常 %d", done, failCount)
	}
	globalCheckJob.update(func(s *CheckJobStatus) {
		s.Running = false
		s.Done, s.Ok, s.Failed, s.Unsupported = done, finalOK, failCount, unsupported
		s.Message = msg
		now := isoTime(time.Now())
		s.FinishedAt = &now
	})
	a.markCheckRun(started, msg)

	settings, err := a.loadCheckSettings()
	if err != nil {
		a.logf("读取检测设置失败：%v", err)
		return
	}
	// Scheduled runs wake the admin through the existing channels; a manual run
	// already has the result on screen.
	if settings.Notify && failCount > 0 && scope != "selected" {
		a.notifyCheckFailures(msg, targets, failedIDs)
	}
	if settings.AiAuto && failCount > 0 {
		if cfg, err := a.defaultLLMConfig(); err == nil && cfg != nil {
			a.analyzeCheckFailures(failedIDs, checkAIItemsPerRun)
		}
	}
}

func (a *App) storeCheckResult(id int, res checkResult) {
	checked := isoTime(time.Now())
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckStatus" = ?, "CheckHttp" = ?, "CheckError" = ?, "CheckLatency" = ?, "CheckedAt" = ?, "CheckAi" = '', "CheckAiAt" = NULL WHERE "Id" = ?`),
		res.Status, res.HTTP, res.Err, res.LatencyMs, checked, id); err != nil {
		a.logf("写入检测结果失败 #%d：%v", id, err)
	}
}

func (a *App) notifyCheckFailures(summary string, targets []checkTarget, failedIDs []int) {
	if len(failedIDs) == 0 {
		return
	}
	type sample struct{ title, url, status, reason string }
	var samples []sample
	ids := failedIDs
	if len(ids) > 8 {
		ids = ids[:8]
	}
	for _, id := range ids {
		var s sample
		_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title","Url","CheckStatus","CheckError" FROM "Links" WHERE "Id" = ?`), id).
			Scan(&s.title, &s.url, &s.status, &s.reason)
		samples = append(samples, s)
	}
	var b strings.Builder
	b.WriteString("【链接检测】" + summary + "\n")
	b.WriteString("检测范围：" + checkScopeLabel(globalCheckJob.snapshot().Scope) + "，共 " + itoa(len(targets)) + " 条\n")
	if len(samples) > 0 {
		b.WriteString("异常示例：\n")
		for _, s := range samples {
			line := "- " + s.title + " " + s.url + " → " + checkStatusLabel(s.status)
			if s.reason != "" {
				line += "（" + s.reason + "）"
			}
			b.WriteString(line + "\n")
		}
	}
	b.WriteString("时间：" + time.Now().Format("2006-01-02 15:04:05") + "\n")
	b.WriteString("进入管理端「任务中心 → 链接检测」可查看详情或交给 AI 分析。")
	errs := a.dispatchNotify(b.String())
	if len(errs) > 0 {
		a.logf("检测异常通知发送失败：%s", strings.Join(errs, "；"))
	}
}

func checkScopeLabel(scope string) string {
	switch scope {
	case "selected":
		return "手动检测（选中）"
	case "failed":
		return "手动检测（失败项）"
	case "scheduled":
		return "定时检测"
	default:
		return "手动检测（全部）"
	}
}

// ---------- AI analysis ----------

// analyzeCheckFailures runs the model over failed rows in the background (used by
// auto-analysis after a run).
func (a *App) analyzeCheckFailures(ids []int, limit int) {
	cfg, err := a.defaultLLMConfig()
	if err != nil || cfg == nil {
		return
	}
	if limit <= 0 || limit > checkAIItemsPerRun {
		limit = checkAIItemsPerRun
	}
	if len(ids) > limit {
		ids = ids[:limit]
	}
	for _, id := range ids {
		ctx, cancel := context.WithTimeout(context.Background(), llmRecognizeTimeout)
		a.analyzeCheckRow(ctx, cfg, id)
		cancel()
	}
}

// analyzeCheckRow asks the model why a link failed and what to do about it. The
// result is stored as one sentence pair next to the row, so the table can show it
// without another round trip.
func (a *App) analyzeCheckRow(ctx context.Context, cfg *LlmConfig, id int) (string, error) {
	var (
		title, linkURL, status, checkErr, finalURL string
		httpCode                                   int
	)
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title","Url","CheckStatus","CheckHttp","CheckError" FROM "Links" WHERE "Id" = ?`), id).
		Scan(&title, &linkURL, &status, &httpCode, &checkErr)
	if err != nil {
		return "", err
	}
	if checkSuccess(status) {
		return "", errors.New("该链接状态正常，无需分析")
	}
	finalURL = extractFirstURL(linkURL)
	prompt := "链接检测结果如下，请判断异常原因并给出可执行的修复建议。\n" +
		"标题：" + title + "\n链接：" + finalURL + "\n" +
		"检测状态：" + checkStatusLabel(status) + "\nHTTP 状态码：" + itoa(httpCode) + "\n" +
		"错误信息：" + nz(checkErr, "（无）") + "\n" +
		"只输出 JSON：{\"cause\":\"一句话说明最可能的原因\",\"advice\":\"一句话给出修复建议（如更换链接、补提取码、更新域名、放行 UA 等）\"}"
	text, err := a.callChat(ctx, cfg, "你是链接巡检助手，只输出合法 JSON。", prompt, 400)
	if err != nil {
		return "", err
	}
	var parsed struct {
		Cause  string `json:"cause"`
		Advice string `json:"advice"`
	}
	note := ""
	if err := json.Unmarshal([]byte(extractJSONBlock(text)), &parsed); err == nil {
		cause := strings.TrimSpace(parsed.Cause)
		advice := strings.TrimSpace(parsed.Advice)
		if cause != "" || advice != "" {
			note = "原因：" + nz(cause, "未判断出") + "；建议：" + nz(advice, "人工复核")
		}
	}
	if note == "" {
		// Non-JSON answer: keep a trimmed sentence rather than losing the analysis.
		note = truncateRunes(strings.TrimSpace(text), 160)
	}
	if note == "" {
		return "", errors.New("模型未返回可用内容")
	}
	_, err = a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckAi" = ?, "CheckAiAt" = ? WHERE "Id" = ?`),
		note, isoTime(time.Now()), id)
	if err != nil {
		return "", err
	}
	return note, nil
}

// ---------- Scheduler ----------

// startCheckScheduler runs one ticker for the lifetime of the process. It is only
// started from main(), never in tests.
func (a *App) startCheckScheduler() {
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		// First tick after a minute, so startup (DB migration, seeding) settles first.
		for range ticker.C {
			a.checkScheduleTick()
		}
	}()
}

func (a *App) checkScheduleTick() {
	settings, err := a.loadCheckSettings()
	if err != nil || !settings.Enabled {
		return
	}
	if settings.IntervalHours <= 0 {
		settings.IntervalHours = 24
	}
	if settings.LastRunAt != nil && time.Since(*settings.LastRunAt) < time.Duration(settings.IntervalHours)*time.Hour {
		return
	}
	if globalCheckJob.snapshot().Running {
		return
	}
	targets, err := a.checkCandidates(nil, "all", 300)
	if err != nil || len(targets) == 0 {
		return
	}
	if a.startCheckRun(targets, "scheduled") {
		a.logf("定时链接检测开始：%d 条（周期 %d 小时）", len(targets), settings.IntervalHours)
	}
}
