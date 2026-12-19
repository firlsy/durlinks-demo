package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html/charset"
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
//	ok            HTTP 2xx (and not a bot-challenge page served as 200)
//	broken        4xx / 410 — the page is gone
//	blocked       401 / 403 / 451, and 503 when the body carries a challenge
//	              marker — needs login, refuses bots, or serves a challenge
//	              page instead of the content. A 503 whose HEAD response
//	              does not declare text/html is not sniffed and stays
//	              blocked.
//	warn          5xx (including a 503 without challenge markers), 429,
//	              redirect loops — reachable but unhealthy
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

// checkFailedStatuses is the single definition of "failed": every place that
// counts, filters, greys out or re-checks failed links (dlinks filter, public
// page, detection panel, re-check scope) uses this set, so the numbers always
// agree.
//
// blocked (401/403/451) counts as failed: the page does not open for the
// visitor either, even if it usually opens fine in a browser.
func checkFailedStatuses() []string {
	return []string{checkBroken, checkBlocked, checkWarn, checkUnreachable, checkTimeout}
}

// checkFailedSQL renders the set as a SQL IN list for the given column
// expression, e.g. checkFailedSQL(`l."CheckStatus"`).
func checkFailedSQL(col string) string {
	quoted := make([]string, 0, len(checkFailedStatuses()))
	for _, s := range checkFailedStatuses() {
		quoted = append(quoted, "'"+s+"'")
	}
	return col + ` IN (` + strings.Join(quoted, ",") + `)`
}

// checkFailed reports a status that means the link does not open: the list greys
// those rows out (浅灰底) so dead links stop competing with working ones.
//
// 不支持 (magnet/ed2k/thunder) and 未检测 are not "broken".
func checkFailed(s string) bool {
	for _, f := range checkFailedStatuses() {
		if s == f {
			return true
		}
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
	// Page observation for content-change monitoring (server probes
	// of HTML pages only): the extracted <title>, parking markers,
	// and whether a *trusted* body was read. PageBodyRead is only
	// true for a 2xx, non-challenge body whose GET landing matches
	// the probe landing (see fetchCheckPage); an error page, a
	// challenge wall or a differently-landing secondary GET leaves
	// all three zero, so it can neither build a content baseline
	// nor feed the title/parking judgement.
	PageTitle    string
	PageParked   bool
	PageBodyRead bool
	// PageChallenge marks a bot-challenge body: content monitoring
	// must not build even the domain baseline from that probe, nor
	// judge drift from it — the wall is not the linked page.
	PageChallenge bool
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
		// 503 只有正文含挑战标记才判 blocked（争议点 2C，2026-12-10）：真过载
		// 的 503 没有挑战页，降级为 warn——仍算失效（前台照样灰化），只是
		// 标签与周汇总统计口径不同。嗅探只对 text/html 跑（与 200 嗅探一致，
		// 避免把下载/API 响应误读为挑战页）；嗅探失败（读不到正文）也降级，
		// 没有证据就不判 blocked。嗅探命中时 Err 留下证据（与 200 路径的
		// “疑似人机验证页”对应），否则管理员只能从状态反推判定依据。
		if resp.StatusCode == http.StatusServiceUnavailable && isHTMLResponse(resp) {
			if a.fetchCheckPage(ctx, target, resp).challenge {
				res.PageChallenge = true
				res.Err = "HTTP 503 Service Unavailable（正文含人机验证标记）"
			} else {
				res.Status = checkWarn
			}
		}
		return res
	}
	// A 200 can still be a bot-challenge page: Cloudflare Turnstile / human
	// verification often answers 200 with challenge HTML, and HEAD never reads
	// a body, so a bare 200 would be recorded as "ok" while a visitor hits the
	// verification wall. When the HEAD response claims text/html, fetch the
	// first 8 KB with a ranged GET and sniff it for challenge markers; a hit
	// reclassifies the link as blocked. The sniff runs only for text/html (a
	// download or API response must never be misread as a challenge page),
	// and a sniff failure (network error, unreadable body) leaves the
	// original ok verdict untouched — a probe error must not turn a reachable
	// link into a blocked one.
	//
	// Known limitation (browser source): a no-cors fetch returns an opaque
	// success for the same 200 verification page and can neither see the
	// status code nor read the body, so the browser probe fundamentally
	// cannot tell a challenge page from a real page. Browser ok is therefore
	// treated as a weak signal in storeCheckResultSource, never overwriting
	// a server verdict.
	if isHTMLResponse(resp) {
		page := a.fetchCheckPage(ctx, target, resp)
		// Only a trusted body (2xx, not a challenge wall, secondary
		// GET landing on the same URL as the HEAD probe) becomes a
		// content observation. A challenge page's title ("Attention
		// Required"…) or an error page's title must never become
		// the baseline or be compared against it — fetchCheckPage
		// already zeroes those, and this guard keeps the rule at
		// the assignment site too.
		if page.bodyRead {
			res.PageTitle = page.title
			res.PageParked = page.parked
			res.PageBodyRead = true
		}
		if page.challenge {
			res.PageChallenge = true
			res.Status = checkBlocked
			res.Err = "疑似人机验证页（HTTP 200 返回验证页面）"
		}
	}
	return res
}

// checkChallengeMarkers are case-insensitive substrings of the first 8 KB of
// an HTML body that identify a bot-challenge / human-verification page. The
// table is deliberately small and Cloudflare-flavoured: that is the
// verification wall users actually hit. Two strings are deliberately NOT in
// this table, even though a challenge page contains them (争议点 1B，
// 2026-12-10):
//   - "turnstile": a normal page can embed Turnstile only for a comment form
//     while the link itself still opens fine, so matching it misjudges
//     readable pages as blocked.
//   - "challenges.cloudflare.com": the same form page loads the Turnstile
//     api.js from that host, so on its own it misjudges exactly the same
//     pages — and together with a strong marker it adds nothing, because
//     the marker below already identifies the page. It is not a standalone
//     marker, and there is no combination rule: strong markers match on
//     their own.
//
// A real challenge page always carries at least one marker below in the
// first 8 KB ("Verify you are human" / "Attention Required" / cf-challenge /
// challenge-platform), so dropping the two weak signals loses no real
// detection — except a Turnstile-only soft gate with no interstitial text,
// which is the accepted cost of tightening (it shows a checkbox, not a wall).
var checkChallengeMarkers = []string{
	"cf-challenge",
	"cf-browser-verification",
	"cdn-cgi/challenge-platform",
	"verify you are human",
	"attention required",
}

// checkPageInfo is what one ranged-GET body read yields: challenge
// markers for the verdict, plus — only for a trusted body — the
// title/parking observation for content-change monitoring.
// bodyRead means "trusted content observation", not merely "bytes
// arrived": it stays false for a non-2xx body, a challenge wall, a
// body that no longer claims to be HTML, and a secondary GET that
// landed on a different URL than the HEAD probe.
type checkPageInfo struct {
	challenge bool
	title     string
	parked    bool
	bodyRead  bool
}

// fetchCheckPage reads the first 64 KB of the page body — from the
// probe response itself when it already was a GET, else one ranged
// GET — and extracts challenge markers, <title> and parking markers.
//
// The verdict still comes from the probe (HEAD, or the fallback GET)
// status, and challenge markers are sniffed in whatever body came
// back (a 503 challenge page must still classify as blocked). The
// content observation is stricter, because it is persisted as a
// baseline and compared against for months: title/parking are only
// recorded when the body itself is 2xx (206 from the Range request
// counts), is not a challenge wall, still claims HTML when it
// declares a type at all, and — for the secondary GET — landed on
// the same URL as the HEAD probe. Pairing a title read at one
// landing with the domain baseline of another would manufacture
// drift (or hide it), so a mismatched landing simply records no
// title/parking this round; the HEAD landing domain is still
// observed by evaluateContentChange. The cost is that a site whose
// GET consistently redirects somewhere its HEAD does not never
// builds a title baseline — acceptable next to a poisoned one.
//
// The body is charset-decoded per its Content-Type (falling back to
// the <meta charset> sniff charset.NewReader does) before the title
// is extracted, exactly like fetchPageMeta: Chinese sites still ship
// GBK/GB18030 pages, and storing the raw bytes would put invalid
// UTF-8 into a PostgreSQL TEXT column and roll back the whole
// verdict transaction (status, streak, auto-hide, history — all of
// it). validUTF8Text is the final belt either way.
//
// Any fetch/read failure returns the zero value (not a challenge, no
// observation): the caller keeps its original verdict and no content
// conclusion is drawn. Failures are silent by design rather than
// spamming the log once per challenged link.
func (a *App) fetchCheckPage(ctx context.Context, target string, probeResp *http.Response) checkPageInfo {
	var body []byte
	var bodyResp *http.Response
	secondary := false
	if probeResp != nil && probeResp.Request != nil && probeResp.Request.Method == http.MethodGet && probeResp.Body != nil {
		b, err := io.ReadAll(io.LimitReader(probeResp.Body, 65536))
		if err != nil {
			return checkPageInfo{}
		}
		body, bodyResp = b, probeResp
	} else {
		resp, err := a.doCheckRequest(ctx, http.MethodGet, target)
		if err != nil {
			return checkPageInfo{}
		}
		defer closeCheckResponse(resp)
		if resp.Body == nil {
			return checkPageInfo{}
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
		if err != nil {
			return checkPageInfo{}
		}
		body, bodyResp, secondary = b, resp, true
	}
	text := decodeCheckPageText(body, bodyResp.Header.Get("Content-Type"))
	low := strings.ToLower(text)
	var info checkPageInfo
	for _, m := range checkChallengeMarkers {
		if strings.Contains(low, m) {
			info.challenge = true
			break
		}
	}
	if info.challenge {
		return info
	}
	if bodyResp.StatusCode < 200 || bodyResp.StatusCode >= 300 {
		return info
	}
	if ct := strings.ToLower(bodyResp.Header.Get("Content-Type")); ct != "" && !strings.Contains(ct, "html") {
		return info
	}
	if secondary && normalizeCheckLanding(checkFinalURL(probeResp, target)) != normalizeCheckLanding(checkFinalURL(bodyResp, target)) {
		return info
	}
	info.bodyRead = true
	info.title = validUTF8Text(parsePageMeta(text).Title)
	info.parked = detectParkedPage(info.title, text)
	return info
}

// decodeCheckPageText converts a probe body to UTF-8 text using the
// declared charset (GBK/GB18030 and friends, via the same
// golang.org/x/net/html/charset reader fetchPageMeta uses; with no
// declared charset it sniffs the BOM / <meta charset>). A decode
// failure falls back to the raw bytes. Either way the result is
// forced to valid UTF-8, so nothing downstream — title extraction,
// parking markers, the TEXT columns — ever sees invalid sequences.
func decodeCheckPageText(body []byte, contentType string) string {
	if decoded, err := charset.NewReader(bytes.NewReader(body), contentType); err == nil {
		// GBK→UTF-8 expands Chinese text up to 1.5×; cap generously
		// so the decoded window covers roughly the raw 64 KB.
		if b, rerr := io.ReadAll(io.LimitReader(decoded, 3*65536)); rerr == nil && len(b) > 0 {
			return validUTF8Text(string(b))
		}
	}
	return validUTF8Text(string(body))
}

// normalizeCheckLanding canonicalises a probe landing URL for the
// HEAD-vs-GET comparison: scheme/host case, a trailing-dot host, a
// default port and the fragment (never sent to the server) do not
// make two landings different; path and query do.
func normalizeCheckLanding(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && !(scheme == "http" && port == "80") && !(scheme == "https" && port == "443") {
		host += ":" + port
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	out := scheme + "://" + host + path
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out
}

// isHTMLResponse reports whether the response claims to be an HTML document.
// The check uses the HEAD response: some servers omit Content-Type on HEAD
// while sending it on GET, so a missing header simply skips the sniff — a
// conservative default, since an undeclared body must never be treated as a
// challenge page.
func isHTMLResponse(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	return strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html")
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
		req.Header.Set("Range", "bytes=0-65535")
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
	case code == http.StatusServiceUnavailable:
		// 503 defaults to blocked (commonly a WAF / rate-limit challenge
		// page: Cloudflare "Attention Required" / "Service Unavailable"
		// interstitial), but checkOneLink downgrades it to warn when the
		// body carries no challenge markers (争议点 2C) — a genuinely
		// overloaded server is just unhealthy, while a 503 challenge page
		// answers with a wall instead of the content.
		// 429 stays warn — rate limiting is a "try again later" signal
		// from a server that is reachable and answering.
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

// markCheckRun records a scheduled-run attempt. LastRunAt only ever moves
// forward: a late-finishing older task (or a stop/cancel of one) must not
// rewind the scheduler clock and trigger an early re-submit.
func (a *App) markCheckRun(at time.Time, status string) {
	_, _ = a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckSettings" SET "LastRunAt" = ?, "LastRunStatus" = ?, "UpdatedAt" = ?
		WHERE "Id" = 1 AND ("LastRunAt" IS NULL OR "LastRunAt" <= ?)`),
		isoTime(at), status, isoTime(time.Now()), isoTime(at))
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
func (a *App) checkCandidates(ids []int, scope string, limit int, excluded []int) ([]checkTarget, error) {
	return a.checkCandidatesFiltered(ids, scope, limit, time.Time{}, excluded)
}

// checkScopeWhere builds the WHERE fragment, args and ORDER BY (without
// LIMIT) for a non-selected check scope. Shared by the single-shot candidate
// query, the submit-time target snapshot and the legacy-task materialisation
// so the three can never drift apart on what "all / failed / autohidden"
// means. A non-zero `since` adds the legacy multi-round filter (CheckedAt <=
// since, CreatedAt <= since); new tasks pass zero and freeze their target
// set in CheckTaskTargets instead (see check_tasks.go).
// checkBaseCond is the shared candidate base predicate: live, non-pending
// links outside the snapshot-excluded libraries. Selected and scope
// candidates both start from it so they can never drift.
func (a *App) checkBaseCond(excluded []int) string {
	// M1 (global logic 2026-12-10): pending submissions are never probed —
	// unreviewed content must not accumulate probe state (a streak built up
	// before approval would re-hide the link after a single later failure).
	return `l."IsDeleted" = ` + a.db.False() + ` AND l."SubmissionState" <> 1 AND ` + excludedLibrariesCond(excluded)
}

func (a *App) checkScopeWhere(scope string, since time.Time, excluded []int) (string, []any, string) {
	return a.checkScopeWhereBounds(scope, since, since, excluded)
}

// checkScopeWhereBounds is checkScopeWhere with separate cutoffs: links
// checked after checkedSince are excluded (legacy "already probed"
// semantics) and links created after createdBefore are excluded (not part
// of the task's submit-time set). Legacy materialisation passes StartedAt
// for the former and the task's CreatedAt for the latter.
func (a *App) checkScopeWhereBounds(scope string, checkedSince, createdBefore time.Time, excluded []int) (string, []any, string) {
	condition := a.checkBaseCond(excluded)
	var args []any
	if !checkedSince.IsZero() {
		condition += ` AND (l."CheckedAt" IS NULL OR l."CheckedAt" <= ?)`
		args = append(args, isoTime(checkedSince))
	}
	if !createdBefore.IsZero() {
		condition += ` AND l."CreatedAt" <= ?`
		args = append(args, isoTime(createdBefore))
	}
	switch scope {
	case "failed":
		// Manual-ok rows carry status 'ok', so they are already out;
		// the explicit ManualOkAt guard keeps a legacy/inconsistent
		// marked-but-failed row out of the re-check set too — the
		// admin's vouch outranks the probe either way.
		condition += ` AND ` + checkFailedSQL(`l."CheckStatus"`) + ` AND l."ManualOkAt" IS NULL`
		return condition, args, ` ORDER BY l."CheckedAt", l."Id"`
	case "autohidden":
		// Grey links: hidden by the Phase 3 auto-hide, not by hand. A
		// healthy verdict unhides them (see writeCheckResult); a manual
		// hide has no marker and is never in this set. Longest-hidden
		// first — those had the most time to recover.
		condition += ` AND l."AutoHiddenAt" IS NOT NULL AND l."ManualOkAt" IS NULL`
		return condition, args, ` ORDER BY l."AutoHiddenAt", l."Id"`
	default: // all: never-checked first, then least recently checked
		return condition, args, ` ORDER BY CASE WHEN l."CheckedAt" IS NULL THEN 0 ELSE 1 END, l."CheckedAt", l."Id"`
	}
}

// checkCandidatesFiltered is checkCandidates with a "checked since" cutoff.
// It now only serves single-shot callers (selected submit, AI analysis,
// counts) and the legacy-task materialisation: queue tasks themselves probe
// their CheckTaskTargets snapshot, so another task moving a link's
// CheckedAt can no longer steal this task's remaining targets. A zero
// `since` disables the time filter.
func (a *App) checkCandidatesFiltered(ids []int, scope string, limit int, since time.Time, excluded []int) ([]checkTarget, error) {
	if limit <= 0 || limit > checkMaxPerRun {
		limit = checkMaxPerRun
	}
	if scope == "selected" {
		if len(ids) == 0 {
			return nil, errors.New("请先勾选要检测的链接")
		}
		if len(ids) > limit {
			ids = ids[:limit]
		}
		args := make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
		condition := a.checkBaseCond(excluded) +
			` AND l."Id" IN (` + placeholders(len(ids)) + `)`
		return a.queryCheckTargets(condition+` ORDER BY l."SortOrder",l."Id"`, args)
	}
	condition, args, order := a.checkScopeWhere(scope, since, excluded)
	return a.queryCheckTargets(condition+order+fmt.Sprintf(` LIMIT %d`, limit), args)
}

// snapshotCheckTargetIDs returns the full ordered target id set for a new
// task (limit <= 0 means no cap: an all-scope task over a 70k-link library
// snapshots all 70k ids into CheckTaskTargets). A positive limit is the
// single-round (scheduled) cap.
func (a *App) snapshotCheckTargetIDs(scope string, excluded []int, limit int) ([]int, error) {
	condition, args, order := a.checkScopeWhere(scope, time.Time{}, excluded)
	q := `SELECT l."Id" FROM "Links" l WHERE ` + condition + order
	if limit > 0 {
		q += fmt.Sprintf(` LIMIT %d`, limit)
	}
	rows, err := a.db.sql.Query(a.db.Rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (a *App) queryCheckTargets(whereOrder string, args []any) ([]checkTarget, error) {
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT l."Id",l."Url" FROM "Links" l WHERE `+whereOrder), args...)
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

	runBounded(targets, checkWorkers, globalCheckJob.isCancelled, func(t checkTarget) {
		ctx, cancel := context.WithTimeout(context.Background(), checkTimeoutPerLink+2*time.Second)
		defer cancel()
		res := a.checkOneLink(ctx, t.URL)
		a.storeCheckResultForURL(t.ID, res, t.URL)
		// Counter rule shared with the queue tasks: a manual-ok row's
		// failed probe counts as ok (see effectiveCheckStatusForCount),
		// so this job's Failed, its message and the notification
		// 异常 count match the chips and the filtered samples.
		effective := effectiveCheckStatusForCount(res.Status, a.manualOkMarked(t.ID))

		mu.Lock()
		done++
		if effective == checkUnsupported {
			unsupported++
		} else if effective == checkOK {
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
	})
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
	// already has the result on screen. (The queue worker's finish() applies
	// the same rule to queue tasks.)
	if settings.Notify && failCount > 0 && scope != "selected" {
		a.notifyCheckFailures(scope, msg, len(targets), failedIDs)
	}
	if settings.AiAuto && failCount > 0 {
		if cfg, err := a.defaultLLMConfig(); err == nil && cfg != nil {
			a.analyzeCheckFailures(failedIDs, checkAIItemsPerRun)
		}
	}
}

func (a *App) storeCheckResult(id int, res checkResult) {
	a.storeCheckResultSource(id, res, checkTaskSourceServer)
}

// storeCheckResultForURL is storeCheckResult bound to the URL the probe
// actually fetched: if the row's URL changed while the probe was in
// flight, the verdict describes the old URL and must not land on the new
// one (see storeCheckResultTxForURL).
func (a *App) storeCheckResultForURL(id int, res checkResult, expectedURL string) {
	a.storeCheckResultSourceForURL(id, res, checkTaskSourceServer, expectedURL)
}

// storeCheckResultForURLTask is storeCheckResultForURL for a probe that
// ran inside check task taskID: the id is recorded on the CheckHistory
// row so the admin history can name the run that produced a verdict.
func (a *App) storeCheckResultForURLTask(id int, res checkResult, expectedURL string, taskID int) {
	a.storeCheckResultSourceForURLTask(id, res, checkTaskSourceServer, expectedURL, taskID)
}

// storeCheckResultSource writes one probe outcome onto a link row. The source
// marks which probe produced the current CheckStatus ('server' or 'browser'):
// a browser probe never writes an HTTP code (a no-cors fetch cannot see one),
// so CheckHttp is 0 for browser results and CheckError carries a short
// browser-side explanation instead. CheckAi is cleared either way — a fresh
// probe invalidates the previous failure analysis.
//
// Source strength (strongest first), fixed once and written here so every
// caller applies the same rule:
//
//  1. server verdict with an HTTP code (blocked / broken / ok, and warn /
//     timeout / unreachable with a code or a network diagnosis);
//  2. browser unreachable / timeout — an explicit failure, but it cannot see
//     status codes, and under an https admin page it cannot even reach http
//     targets (mixed-content blocking), so it may be a false negative;
//  3. browser ok — only an opaque no-cors success: it cannot tell a 200
//     verification page from a real page.
//
// A browser result therefore never overwrites a server result on the same
// row: the row keeps the stronger verdict (and its CheckedAt) exactly as the
// server probe left it. A server result always overwrites a browser one, and
// a browser result overwrites an older browser result or an empty row. The
// row is read first, so this is a deliberate last-write-wins with strength
// ordering, not an unconditional overwrite.
//
// Browser verdicts are display-only weak signals: they update
// CheckStatus/CheckSource/CheckedAt (and the task counters, which the
// caller owns), but they never drive the failure streak, the auto-hide or
// CheckFailedAt — only server failures do. A browser failure therefore
// cannot hide a link (mixed-content false negatives must not grey out
// working http links), does not start a digest "newly failed" streak, and
// a browser ok does not clear a server streak either: streak,
// CheckFailedAt and the hidden flags keep their previous values across
// any browser write. The next server probe decides from that preserved
// state.
func (a *App) storeCheckResultSource(id int, res checkResult, source string) {
	a.storeCheckResultSourceForURL(id, res, source, "")
}

// storeCheckResultSourceForURL is storeCheckResultSource with the probed
// URL bound to the write (empty expectedURL = unbound legacy callers; the
// deleted/pending guard still applies).
func (a *App) storeCheckResultSourceForURL(id int, res checkResult, source, expectedURL string) {
	a.storeCheckResultSourceForURLTask(id, res, source, expectedURL, 0)
}

// storeCheckResultSourceForURLTask is storeCheckResultSourceForURL with
// the owning check task named for the CheckHistory row (taskID <= 0 =
// no task, stored as NULL).
func (a *App) storeCheckResultSourceForURLTask(id int, res checkResult, source, expectedURL string, taskID int) {
	tx, err := a.db.sql.Begin()
	if err != nil {
		a.logf("写入检测结果失败 #%d：%v", id, err)
		return
	}
	defer tx.Rollback()
	if err := a.storeCheckResultTxForURLTask(tx, id, res, source, expectedURL, taskID); err != nil {
		a.logf("写入检测结果失败 #%d：%v", id, err)
		return
	}
	if err := tx.Commit(); err != nil {
		a.logf("写入检测结果失败 #%d：%v", id, err)
	}
}

// storeCheckResultTx is storeCheckResultSource inside a caller-owned
// transaction, so the browser report can land the link verdict, the
// snapshot flip and the task counters atomically (a rejected/duplicate
// report then writes nothing at all, streak included). It never commits
// or rolls back tx. A missing/unreadable link row only stamps CheckedAt,
// exactly like the standalone path.
func (a *App) storeCheckResultTx(tx *sql.Tx, id int, res checkResult, source string) error {
	return a.storeCheckResultTxForURL(tx, id, res, source, "")
}

// storeCheckResultTxForURL additionally binds the verdict to the URL the
// probe captured when it was dispatched (expectedURL, the row's Url at
// fetch/claim time). Inside the write transaction the row must still be
// live (not deleted), not a pending submission, and its current first URL
// must still match the probed one (normalizeURLKey over extractFirstURL,
// the same key dedup uses). On any mismatch the verdict is dropped
// entirely — not even CheckedAt is stamped, because stamping would mark
// the NEW url as freshly checked (scheduler rotation, "unchecked" chips)
// on the strength of a probe that never fetched it; the next run probes
// the current URL for real. Task progress is unaffected: the caller still
// counts the probe it ran. A manual hide is never touched by a probe
// either way (existing rule, kept in the streak logic below).
func (a *App) storeCheckResultTxForURL(tx *sql.Tx, id int, res checkResult, source, expectedURL string) error {
	return a.storeCheckResultTxForURLTask(tx, id, res, source, expectedURL, 0)
}

// storeCheckResultTxForURLTask is storeCheckResultTxForURL with the
// owning check task named for the CheckHistory row. History rule: a
// verdict that lands (RowsAffected > 0) appends an Applied=true row;
// a browser verdict that loses to a stronger server verdict already
// on the row (stampOnly) appends an Applied=false row, so the admin
// can see the browser probe happened without it masquerading as the
// judgement in force. Genuinely dropped verdicts — deleted/pending
// row, URL changed since dispatch, unreadable row — record nothing.
// The append is best-effort (SAVEPOINT-wrapped, see
// appendCheckHistoryBestEffort): a history failure never rolls back
// the verdict or the caller's batch transaction.
func (a *App) storeCheckResultTxForURLTask(tx *sql.Tx, id int, res checkResult, source, expectedURL string, taskID int) error {
	// Last line of defence against invalid UTF-8 or NUL bytes
	// reaching a TEXT column: on PostgreSQL one bad sequence (an
	// undecoded GBK title, a network error quoting raw bytes) or
	// one \x00 aborts the whole transaction and the verdict,
	// streak and history are all lost.
	// The probe already charset-decodes; this makes every caller —
	// browser reports included — safe by construction.
	res.Err = validUTF8Text(res.Err)
	res.FinalURL = validUTF8Text(res.FinalURL)
	res.PageTitle = validUTF8Text(res.PageTitle)
	// Read-modify-write under a row lock (PG: SELECT ... FOR UPDATE;
	// SQLite: the single-connection pool serialises the tx), so a server
	// and a browser probe landing concurrently on the same link cannot
	// lose a streak increment or let the weaker browser verdict overwrite
	// the server one it read before the server write landed. The browser
	// UPDATE additionally carries AND CheckSource<>'server' as a
	// conditional-write guard, checked via RowsAffected.
	selectSQL := `SELECT "Url","IsDeleted","SubmissionState","CheckStatus","CheckSource","CheckFailedAt","CheckFailStreak","AutoHiddenAt","IsHidden","ManualOkAt",COALESCE("ContentBaseTitle",''),COALESCE("ContentBaseFinalUrl",''),COALESCE("ContentLastTitle",''),COALESCE("ContentLastFinalUrl",''),"ContentChangedAt",COALESCE("ContentChangeReason",'') FROM "Links" WHERE "Id" = ?`
	if a.db.pg {
		selectSQL += ` FOR UPDATE`
	}
	var curURL, oldStatus, oldSource string
	var oldFailedAtRaw, oldAutoHiddenRaw, oldHiddenRaw, deletedRaw, manualOkAtRaw any
	var oldStreak, submissionState int
	var content contentState
	var contentChangedAtRaw any
	readErr := tx.QueryRow(a.db.Rebind(selectSQL), id).
		Scan(&curURL, &deletedRaw, &submissionState, &oldStatus, &oldSource, &oldFailedAtRaw, &oldStreak, &oldAutoHiddenRaw, &oldHiddenRaw, &manualOkAtRaw,
			&content.baseTitle, &content.baseFinalURL, &content.lastTitle, &content.lastFinalURL, &contentChangedAtRaw, &content.reason)
	if t := scanTime(contentChangedAtRaw); !t.IsZero() {
		content.changedAt = isoTime(t)
	}
	// Content-change evaluation (server probes only; a browser probe
	// cannot read the page). Computed once here so the manual-ok,
	// browser-loser and normal paths all fold the same observation.
	contentEvent := ""
	if source != checkTaskSourceBrowser {
		content, contentEvent = evaluateContentChange(content, extractFirstURL(curURL), res.FinalURL,
			contentObservation{title: res.PageTitle, parked: res.PageParked, bodyRead: res.PageBodyRead, challenge: res.PageChallenge},
			res.HTTP, isoTime(time.Now()))
	}
	contentChangedArg := func() any {
		if content.changedAt == "" {
			return nil
		}
		return content.changedAt
	}
	// contentSetSQL/contentArgs splice the content columns into an
	// UPDATE ... SET list (manual-ok stamp and the normal verdict
	// write share them).
	contentSetSQL := `"ContentBaseTitle" = ?, "ContentBaseFinalUrl" = ?, "ContentLastTitle" = ?, "ContentLastFinalUrl" = ?, "ContentChangedAt" = ?, "ContentChangeReason" = ?`
	contentArgs := func() []any {
		// evaluateContentChange already sanitises; repeat it at the
		// write site so the browser path (which skips evaluation but
		// still rewrites these columns) can never persist a legacy
		// invalid sequence or NUL byte either.
		return []any{
			validUTF8Text(content.baseTitle),
			validUTF8Text(content.baseFinalURL),
			validUTF8Text(content.lastTitle),
			validUTF8Text(content.lastFinalURL),
			contentChangedArg(),
			validUTF8Text(content.reason),
		}
	}
	// probeURL is the first URL the probe actually fetched, recorded on
	// the history row: the dispatch-time URL when bound, else the row's
	// current first URL (unbound legacy callers probed the row itself).
	probeURL := extractFirstURL(expectedURL)
	if probeURL == "" {
		probeURL = extractFirstURL(curURL)
	}
	probeURL = validUTF8Text(probeURL)
	stampOnly := func() error {
		// Stamp CheckedAt (the probe happened) without touching the
		// verdict or its streak. Deleted/pending rows are never stamped:
		// they are outside the check universe (candidates, list, counts).
		_, werr := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckedAt" = ? WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1`), isoTime(time.Now()), id)
		return werr
	}
	// stampBrowserLoser is stampOnly for a browser verdict that lost to
	// the server verdict on the row: stamp, then record the browser
	// verdict in history as Applied=false with the preserved
	// streak/hidden state, so "the browser said unreachable but the
	// server verdict stands" is visible instead of silently dropped.
	stampBrowserLoser := func() error {
		checked := isoTime(time.Now())
		wres, werr := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckedAt" = ? WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1`), checked, id)
		if werr != nil {
			return werr
		}
		if n, _ := wres.RowsAffected(); n == 0 {
			// Row left the check universe (deleted/pending): dropped
			// verdicts record no history, unapplied ones included.
			return nil
		}
		a.appendCheckHistoryBestEffort(tx, id, checkHistoryEntry{
			checkedAt: checked, res: res, source: source, taskID: taskID,
			url: probeURL, streakAfter: oldStreak, hiddenAfter: scanBool(oldHiddenRaw),
			applied: false,
		})
		return nil
	}
	// stampManualLoser is stampOnly for a probe verdict on a manual-ok
	// row: the admin's vouch outranks every probe, server and browser
	// alike, so the verdict does not land — CheckedAt is stamped (the
	// probe happened; task counters are the caller's and stay as they
	// are) and history records the verdict as Applied=false with
	// streakAfter=0 (a marked row has no failure streak) and the
	// row's current hidden state.
	stampManualLoser := func() error {
		checked := isoTime(time.Now())
		// The verdict does not land, but the content observation
		// does: manual-ok links are monitored like any other, the
		// mark only pins the availability judgement.
		wres, werr := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckedAt" = ?, `+contentSetSQL+` WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1`),
			append([]any{checked}, append(contentArgs(), id)...)...)
		if werr != nil {
			return werr
		}
		if n, _ := wres.RowsAffected(); n == 0 {
			return nil // left the check universe: no history, like other drops
		}
		a.appendCheckHistoryBestEffort(tx, id, checkHistoryEntry{
			checkedAt: checked, res: res, source: source, taskID: taskID,
			url: probeURL, streakAfter: 0, hiddenAfter: scanBool(oldHiddenRaw),
			applied: false, contentChange: contentEvent,
		})
		return nil
	}
	if readErr == sql.ErrNoRows {
		return nil // row is gone; nothing to write a verdict onto
	}
	if readErr != nil {
		// Unreadable row: writing on zero values would reset the streak
		// and CheckFailedAt, and a browser verdict might overwrite a
		// server verdict it cannot see. Stamp only; next probe retries.
		a.logf("读取链接 #%d 旧检测状态失败：%v", id, readErr)
		return stampOnly()
	}
	// URL/state binding: the verdict only describes the URL captured at
	// dispatch, on a live, reviewed row. Deleted, turned-pending or
	// URL-changed since dispatch → drop the verdict entirely (no stamp:
	// see storeCheckResultTxForURL).
	if scanBool(deletedRaw) || submissionState == 1 {
		return nil
	}
	if strings.TrimSpace(expectedURL) != "" &&
		normalizeURLKey(extractFirstURL(curURL)) != normalizeURLKey(extractFirstURL(expectedURL)) {
		return nil
	}
	oldFailedAt := scanTime(oldFailedAtRaw)
	oldAutoHidden := scanTime(oldAutoHiddenRaw)
	oldHidden := scanBool(oldHiddenRaw)
	// Manual-ok guard, judged BEFORE the browser-loser branch: a
	// marked row's verdict is the admin's, so neither a server failure
	// (which would otherwise start the streak toward auto-hide) nor a
	// browser verdict (whose loser rule only knows server-vs-browser)
	// may overwrite ok/manual. The probe still stamps CheckedAt and
	// lands in history as unapplied.
	if !scanTime(manualOkAtRaw).IsZero() {
		return stampManualLoser()
	}
	if source == checkTaskSourceBrowser && readErr == nil && oldSource == checkTaskSourceServer {
		// Stronger server verdict already on the row: neither a browser
		// ok (opaque, weak) nor a browser unreachable/timeout (possibly
		// a mixed-content false negative) replaces it.
		return stampBrowserLoser()
	}
	checked := isoTime(time.Now())
	// Streak / auto-hide / CheckFailedAt are server-only state (see the
	// storeCheckResultSource doc): a browser verdict preserves all three
	// exactly, whatever it says. In particular a browser failure does not
	// set CheckFailedAt, so it never counts as a digest "newly failed"
	// link, and mixed browser+server failures never add up toward the
	// auto-hide threshold.
	newStreak := oldStreak
	newHidden := oldHidden
	var newAutoHidden any
	if !oldAutoHidden.IsZero() {
		newAutoHidden = isoTime(oldAutoHidden)
	}
	var newFailedAt any
	if !oldFailedAt.IsZero() {
		newFailedAt = isoTime(oldFailedAt)
	}
	if source != checkTaskSourceBrowser {
		// CheckFailedAt is the start of the current (server) failure
		// streak:
		//   - new failure (was healthy, or only browser-failed) → now;
		//   - still failing under a server verdict → keep the streak
		//     start, so a re-probe does not re-count the link as "newly
		//     failed" next week (a legacy row whose streak start is
		//     unknown starts it now; a browser-era FailedAt does not
		//     backdate the server streak);
		//   - healthy again → NULL, the streak ends.
		newFailedAt = nil
		if checkFailed(res.Status) {
			if checkFailed(oldStatus) && oldSource != checkTaskSourceBrowser && !oldFailedAt.IsZero() {
				newFailedAt = isoTime(oldFailedAt)
			} else {
				newFailedAt = checked
			}
		}
		// Phase 3 auto-hide: the streak counts consecutive failed
		// SERVER probes (any failed status). The 3rd in a row hides the
		// link from the public list (IsHidden) and stamps AutoHiddenAt
		// so the hide can be told apart from a manual one; further
		// failures keep the original hide time. A healthy server
		// verdict ends the streak, and if this row was auto-hidden it
		// comes back (IsHidden off, marker cleared). A manual hide
		// (marker NULL) is never touched by a probe either way. The row
		// lock above makes the streak increment atomic against a
		// parallel probe of the same link.
		newStreak = 0
		newAutoHidden = nil
		if checkFailed(res.Status) {
			newStreak = oldStreak + 1
			if !oldAutoHidden.IsZero() {
				newHidden = true
				newAutoHidden = isoTime(oldAutoHidden)
			} else if newStreak >= 3 && !oldHidden {
				// The 3rd consecutive failure hides a visible link. A
				// link the admin hid by hand (oldHidden) keeps its
				// manual hide: stamping the auto-hide marker here
				// would let a later healthy probe undo the admin's
				// own choice.
				newHidden = true
				newAutoHidden = checked
			}
		} else if !oldAutoHidden.IsZero() {
			newHidden = false
		}
	}
	// The deleted/pending predicate rides on the UPDATE too (not just the
	// locked read), so the guard holds even where row locks do not.
	// The ManualOkAt predicate rides on the UPDATE too (not just the
	// locked read), so a mark landing between read and write — on an
	// engine/path without the row lock — still wins over this verdict.
	updateSQL := `UPDATE "Links" SET "CheckStatus" = ?, "CheckHttp" = ?, "CheckError" = ?, "CheckLatency" = ?, "CheckedAt" = ?, "CheckSource" = ?, "CheckFailedAt" = ?, "CheckFailStreak" = ?, "IsHidden" = ?, "AutoHiddenAt" = ?, "CheckAi" = '', "CheckAiAt" = NULL, ` + contentSetSQL + ` WHERE "Id" = ? AND "IsDeleted" = ` + a.db.False() + ` AND "SubmissionState" <> 1 AND "ManualOkAt" IS NULL`
	if source == checkTaskSourceBrowser {
		updateSQL += ` AND COALESCE("CheckSource",'') <> 'server'`
	}
	wres, err := tx.Exec(a.db.Rebind(updateSQL),
		append([]any{res.Status, res.HTTP, res.Err, res.LatencyMs, checked, source, newFailedAt, newStreak, a.db.BoolValue(newHidden), newAutoHidden},
			append(contentArgs(), id)...)...)
	if err != nil {
		return err
	}
	if n, _ := wres.RowsAffected(); n == 0 {
		// A manual-ok mark may have landed first (the UPDATE guard
		// above tripped on it): stamp + unapplied history, exactly
		// like the read-side manual branch.
		var nowManualOkAt any
		if qerr := tx.QueryRow(a.db.Rebind(`SELECT "ManualOkAt" FROM "Links" WHERE "Id" = ?`), id).Scan(&nowManualOkAt); qerr == nil && !scanTime(nowManualOkAt).IsZero() {
			return stampManualLoser()
		}
		if source == checkTaskSourceBrowser {
			// Guard tripped: a server verdict landed first. Keep it; stamp
			// CheckedAt and record the unapplied browser verdict, like
			// the read-side branch above (the stamp's own
			// deleted/pending guard makes it a no-op if the row left
			// the check universe instead).
			return stampBrowserLoser()
		}
		// The row left the check universe between the locked read and
		// the UPDATE (deleted / turned pending): verdict dropped.
		return nil
	}
	// The verdict landed: append its CheckHistory row in the same
	// transaction, best-effort (checked is the exact CheckedAt just
	// written; newStreak/newHidden are the state this verdict left —
	// for a browser verdict, the preserved server-side state).
	a.appendCheckHistoryBestEffort(tx, id, checkHistoryEntry{
		checkedAt: checked, res: res, source: source, taskID: taskID,
		url: probeURL, streakAfter: newStreak, hiddenAfter: newHidden,
		applied: true, contentChange: contentEvent,
	})
	return nil
}

// notifyCheckFailures sends the failure summary for a finished run. scope is
// the task scope ("all" / "failed" / "autohidden" / "scheduled" /
// "selected"); total is how many links the run probed.
func (a *App) notifyCheckFailures(scope, summary string, total int, failedIDs []int) {
	// Manual-ok rows are never failure samples: the probe may have
	// failed, but the admin already vouched for the link — waking
	// them about it (or listing it as 异常 with its ok status) would
	// contradict the mark. The in-memory failedIDs can still carry
	// rows marked after their probe was counted, so the filter lives
	// here, at the sample choke point. If every failure
	// was a marked row, no notification goes out at all.
	failedIDs = a.excludeManualOkIDs(failedIDs)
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
	var itemLines []string
	for _, s := range samples {
		line := "- " + s.title + " " + s.url + " → " + checkStatusLabel(s.status)
		if s.reason != "" {
			line += "（" + s.reason + "）"
		}
		itemLines = append(itemLines, line)
	}
	now := time.Now()
	var b strings.Builder
	b.WriteString("【链接检测】" + summary + "\n")
	b.WriteString("检测范围：" + checkScopeLabel(scope) + "，共 " + itoa(total) + " 条\n")
	if len(itemLines) > 0 {
		b.WriteString("异常示例：\n" + strings.Join(itemLines, "\n") + "\n")
	}
	b.WriteString("时间：" + notifyTimeVar(now) + "\n")
	b.WriteString("进入管理端「任务中心 → 链接检测」可查看详情或交给 AI 分析。")
	text := a.eventTemplateText(notifyEventCheck, map[string]string{
		"summary": summary, "scope": checkScopeLabel(scope),
		"total": itoa(total), "count": itoa(len(failedIDs)),
		"items": strings.Join(itemLines, "\n"), "time": notifyTimeVar(now),
	}, b.String())
	cfg, err := a.loadNotifyConfig()
	if err != nil {
		a.logf("检测异常通知配置读取失败：%v", err)
		return
	}
	errs := a.dispatchEventNotify(cfg, notifyEventCheck, text)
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
	case "autohidden":
		return "手动检测（灰链）"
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
	// Same exclusion as the notification samples, before the limit
	// truncation so marked rows never eat AI analysis slots.
	ids = a.excludeManualOkIDs(ids)
	if len(ids) == 0 {
		return
	}
	cfg, err := a.defaultLLMConfig()
	if err != nil || cfg == nil {
		return
	}
	if limit <= 0 || limit > checkAIItemsPerRun {
		limit = checkAIItemsPerRun
	}
	// The caller already caps ids at checkMaxPerRun before passing them in, so
	// this truncation only ever bites when limit < checkMaxPerRun: the AI pass
	// analyses the first `limit` failures and leaves the rest for the next run,
	// by design rather than by silent data loss.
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
	var manualOkAtRaw any
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title","Url","CheckStatus","CheckHttp","CheckError","ManualOkAt" FROM "Links" WHERE "Id" = ?`), id).
		Scan(&title, &linkURL, &status, &httpCode, &checkErr, &manualOkAtRaw)
	if err != nil {
		return "", err
	}
	if !scanTime(manualOkAtRaw).IsZero() {
		// Marked 人工可用： the admin already judged this link; an AI
		// failure note next to the ok/manual verdict would contradict
		// the mark (and the next mark-clear would keep the stale note).
		return "", errors.New("该链接已标记人工可用，无需分析")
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
			// The weekly digest has its own switch and schedule (Phase 2); it
			// is independent of the scheduled-check switch above.
			a.checkDigestTick()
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
	// The scheduler now only submits: if a manual task is running, the
	// scheduled task queues behind it instead of being dropped (the old tick
	// returned early while globalCheckJob was running). A scheduled task that
	// is already queued/running/paused is not submitted twice.
	if a.hasPendingScheduledCheckTask() {
		return
	}
	// Scheduled tasks keep the old single-round rhythm (one round of
	// checkMaxPerRun, least-recently-checked first) — only the submission path
	// changed, not the scope. (The old tick fetched 300 rows here; the queue
	// task uses the standard 500-per-round cap.)
	task, err := a.submitCheckTask("all", checkTaskSourceServer, checkTaskOriginScheduled, nil, true)
	if err != nil {
		if errors.Is(err, errNoCheckTargets) {
			// Permanent state (empty library), not a transient failure:
			// retrying every minute would log the same error forever. Advance
			// LastRunAt so the next attempt waits a full interval; transient
			// DB errors below keep the per-minute retry. This is the
			// submit-failure side of the LastRunAt rule — the terminal-state
			// side (finish/cancel advancing LastRunAt) lives in
			// check_tasks.go and is a different branch, not this one. The
			// errNoCheckTargets is the sentinel for this state.
			a.markCheckRun(time.Now(), "没有需要检测的链接")
			return
		}
		a.logf("提交定时检测任务失败：%v", err)
		return
	}
	a.ensureCheckQueueWorker()
	a.wakeCheckQueue()
	a.logf("定时链接检测已提交为任务 #%d：%d 条（周期 %d 小时）", task.ID, task.Total, settings.IntervalHours)
}
