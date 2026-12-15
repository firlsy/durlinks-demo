package main

// LLM protocol client (id7 stage 3): endpoint normalization, response parsing,
// throttling, retry policy, status classification, callChat / callChatOnce.
// Moved verbatim from handlers_ai.go; same package, no signature changes.
// Only depends on ssrf.go's validateEndpointURL and httpx.go's llmHTTPClient().

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ======================= LLM calls (OpenAI-compatible protocol) =======================

// parseLLMEndpoint parses a configured endpoint for path joining. The
// userinfo/query/fragment are dropped defensively: validateEndpointURL
// rejects them at save/probe/call time, but a legacy stored value must not
// smuggle them into the request URL through string concatenation.
func parseLLMEndpoint(endpoint string) (*url.URL, bool) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Host == "" {
		return nil, false
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	u.Path = strings.TrimSuffix(u.Path, "/")
	u.RawPath = ""
	return u, true
}

// joinLLMPath appends path segments to the endpoint's path via url.URL
// instead of string concatenation, so the result is always a well-formed
// URL on the configured scheme+host.
func joinLLMPath(u *url.URL, segments ...string) string {
	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + strings.Join(segments, "/")
	return u.String()
}

// chatURL normalizes a user-provided endpoint into an OpenAI chat/completions URL.
// Supports three formats: …/v1, …/v1/chat/completions, and a bare domain (adds /v1 automatically).
func chatURL(endpoint string) string {
	u, ok := parseLLMEndpoint(endpoint)
	if !ok {
		return ""
	}
	low := strings.ToLower(u.Path)
	switch {
	case strings.HasSuffix(low, "/chat/completions"):
		return u.String()
	case strings.HasSuffix(low, "/v1"), strings.HasSuffix(low, "/v1beta"):
		return joinLLMPath(u, "chat", "completions")
	default:
		return joinLLMPath(u, "v1", "chat", "completions")
	}
}

// anthropicMessagesURL normalizes the endpoint into an Anthropic Messages API URL.
func anthropicMessagesURL(endpoint string) string {
	u, ok := parseLLMEndpoint(endpoint)
	if !ok {
		return ""
	}
	low := strings.ToLower(u.Path)
	switch {
	case strings.HasSuffix(low, "/messages"):
		return u.String()
	case strings.HasSuffix(low, "/v1"), strings.HasSuffix(low, "/v1beta"):
		return joinLLMPath(u, "messages")
	default:
		return joinLLMPath(u, "v1", "messages")
	}
}

// geminiGenerateURL normalizes the endpoint into a Gemini generateContent URL.
func geminiGenerateURL(endpoint, model string) string {
	u, ok := parseLLMEndpoint(endpoint)
	if !ok {
		return ""
	}
	low := strings.ToLower(u.Path)
	if strings.HasSuffix(low, ":generatecontent") {
		return u.String()
	}
	var prefix string
	switch {
	case strings.HasSuffix(low, "/v1beta"):
		prefix = u.Path + "/models/"
	case strings.HasSuffix(low, "/models"):
		prefix = u.Path + "/"
	default:
		prefix = u.Path + "/v1beta/models/"
	}
	u.Path = prefix + model + ":generateContent"
	if esc := prefix + url.PathEscape(model) + ":generateContent"; esc != u.Path {
		u.RawPath = esc
	}
	return u.String()
}

// responsesURL normalizes the endpoint into an OpenAI Responses API URL.
func responsesURL(endpoint string) string {
	u, ok := parseLLMEndpoint(endpoint)
	if !ok {
		return ""
	}
	low := strings.ToLower(u.Path)
	switch {
	case strings.HasSuffix(low, "/responses"):
		return u.String()
	case strings.HasSuffix(low, "/v1"):
		return joinLLMPath(u, "responses")
	default:
		return joinLLMPath(u, "v1", "responses")
	}
}

type chatChoice struct {
	Message struct {
		Content string `json:"content"`
	} `json:"message"`
}

type textPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type chatResponse struct {
	Choices []chatChoice `json:"choices"`
	Error   *struct {
		Message string `json:"message"`
	} `json:"error"`
	Content []textPart `json:"content"`
	Output  []struct {
		Content []textPart `json:"content"`
	} `json:"output"`
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
}

// Sentinel errors let the retry loop classify empty / malformed output without
// matching message strings.
var (
	errLLMEmpty  = errors.New("模型没有返回内容")
	errLLMFormat = errors.New("响应不是合法 JSON")
)

// extractChatText parses model output according to the protocol; the probe sends
// different auth headers per protocol, and real calls must parse by protocol too,
// otherwise Anthropic/Gemini end up "passing the probe test but failing actual use".
func extractChatText(payload []byte, protocol string) (string, error) {
	var parsed chatResponse
	if err := json.Unmarshal(payload, &parsed); err != nil {
		return "", fmt.Errorf("%w: %v", errLLMFormat, err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return "", fmt.Errorf("模型返回错误: %s", sanitizeUpstreamMessage(parsed.Error.Message))
	}
	var b strings.Builder
	switch protocol {
	case "anthropic":
		for _, p := range parsed.Content {
			b.WriteString(p.Text)
		}
	case "gemini":
		for _, c := range parsed.Candidates {
			for _, p := range c.Content.Parts {
				b.WriteString(p.Text)
			}
		}
	case "openai_responses":
		for _, o := range parsed.Output {
			for _, p := range o.Content {
				b.WriteString(p.Text)
			}
		}
	default:
		if len(parsed.Choices) > 0 {
			// An empty content string is a failure, not success: returning it early
			// skipped the "empty" retry category and broke downstream JSON parsing.
			if s := strings.TrimSpace(parsed.Choices[0].Message.Content); s != "" {
				return s, nil
			}
		}
	}
	if s := strings.TrimSpace(b.String()); s != "" {
		return s, nil
	}
	return "", errLLMEmpty
}

// llmThrottle enforces the global minimum request interval, preventing batch
// enrichment from hammering the LLM API at maximum concurrency and exhausting the quota.
//
// Reservations are BOUNDED. The old scheme pushed lastAt one interval
// further into the future per caller with no limit, and a caller that
// cancelled while waiting never released its slot — so under sustained
// load (or a burst of cancellations) later callers waited ever longer for
// slots nobody was going to use. Now:
//   - a reservation whose wait exceeds maxLLMThrottleWait(interval), or
//     that would queue behind maxLLMThrottleQueue waiters, is refused
//     with errLLMThrottleBusy instead of reserving;
//   - cancelling while waiting releases the slot and pulls every later
//     reservation one interval earlier (waiters are woken to recompute).
var llmThrottle struct {
	mu      sync.Mutex
	lastAt  time.Time // latest reserved slot; zero = nothing reserved yet
	waiters []*llmThrottleWaiter
}

type llmThrottleWaiter struct {
	slot     time.Time
	interval time.Duration
	wake     chan struct{} // buffered(1): "your slot moved, recompute"
}

const (
	// maxLLMThrottleQueue bounds how many callers may be waiting on the
	// throttle at once. Real concurrency is far lower (batch ≤ 8 workers,
	// recognition ≤ 4); beyond this something is piling up requests.
	maxLLMThrottleQueue = 128
	// maxLLMThrottleInterval caps a configured MinIntervalMs so a stray
	// huge config value cannot park callers (or overflow the duration).
	maxLLMThrottleInterval = 60 * time.Second
)

var errLLMThrottleBusy = errors.New("模型请求排队过多，请稍后重试")

// maxLLMThrottleWait is the longest a caller may be asked to wait for a
// throttle slot: at least 5s (a 100ms interval still admits a healthy
// burst), scaling with the configured interval, never more than 60s.
func maxLLMThrottleWait(interval time.Duration) time.Duration {
	wait := 16 * interval
	if wait < 5*time.Second {
		wait = 5 * time.Second
	}
	if wait > 60*time.Second {
		wait = 60 * time.Second
	}
	return wait
}

func (a *App) throttleLLM(ctx context.Context) error {
	minInterval := 100 * time.Millisecond
	if a.cfg != nil && a.cfg.BatchEnrich.MinIntervalMs > 0 {
		minInterval = time.Duration(a.cfg.BatchEnrich.MinIntervalMs) * time.Millisecond
	}
	if minInterval > maxLLMThrottleInterval {
		minInterval = maxLLMThrottleInterval
	}
	if minInterval <= 0 {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Reserve a slot under the lock; never sleep while holding it.
	llmThrottle.mu.Lock()
	now := time.Now()
	slot := now
	if !llmThrottle.lastAt.IsZero() && llmThrottle.lastAt.Add(minInterval).After(now) {
		slot = llmThrottle.lastAt.Add(minInterval)
	}
	if slot.Sub(now) > maxLLMThrottleWait(minInterval) || len(llmThrottle.waiters) >= maxLLMThrottleQueue {
		llmThrottle.mu.Unlock()
		return errLLMThrottleBusy
	}
	llmThrottle.lastAt = slot
	if !slot.After(now) {
		llmThrottle.mu.Unlock()
		return nil
	}
	waiter := &llmThrottleWaiter{slot: slot, interval: minInterval, wake: make(chan struct{}, 1)}
	llmThrottle.waiters = append(llmThrottle.waiters, waiter)
	llmThrottle.mu.Unlock()

	for {
		llmThrottle.mu.Lock()
		wait := time.Until(waiter.slot)
		llmThrottle.mu.Unlock()
		if wait <= 0 {
			removeLLMThrottleWaiter(waiter, false)
			return nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
			removeLLMThrottleWaiter(waiter, false)
			return nil
		case <-waiter.wake:
			timer.Stop()
			// Slot moved earlier (a predecessor cancelled): recompute.
		case <-ctx.Done():
			timer.Stop()
			removeLLMThrottleWaiter(waiter, true)
			return ctx.Err()
		}
	}
}

// removeLLMThrottleWaiter unregisters a waiter. When release is true (the
// caller cancelled before its slot), the reservation is given back: every
// later waiter shifts one interval earlier and is woken, and lastAt
// retreats by the same interval, so the queue never waits on a dead slot.
func removeLLMThrottleWaiter(waiter *llmThrottleWaiter, release bool) {
	llmThrottle.mu.Lock()
	defer llmThrottle.mu.Unlock()
	idx := -1
	for i, w := range llmThrottle.waiters {
		if w == waiter {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	llmThrottle.waiters = append(llmThrottle.waiters[:idx], llmThrottle.waiters[idx+1:]...)
	if !release {
		return
	}
	for _, w := range llmThrottle.waiters {
		if w.slot.After(waiter.slot) {
			w.slot = w.slot.Add(-waiter.interval)
			select {
			case w.wake <- struct{}{}:
			default:
			}
		}
	}
	if llmThrottle.lastAt.After(waiter.slot) || llmThrottle.lastAt.Equal(waiter.slot) {
		llmThrottle.lastAt = llmThrottle.lastAt.Add(-waiter.interval)
	}
}

// llmCallError carries a retry category plus an optional server-provided delay, so the
// retry loop can honor the configured policy without inspecting error strings.
type llmCallError struct {
	category   string
	retryAfter time.Duration
	err        error
}

func (e *llmCallError) Error() string { return e.err.Error() }
func (e *llmCallError) Unwrap() error { return e.err }

// llmRecognizeTimeout bounds one line's model call (GitHub lookup aside).
// It must stay below the front reverse proxy's read timeout (~30s in the test
// deployment): otherwise the proxy cuts the response first and the admin only
// sees a bare "recognition failed", with the real cause buried in the log.
const llmRecognizeTimeout = 25 * time.Second

// llmBackgroundRecognizeTimeout bounds one line's model call inside a
// background recognition task. No browser or reverse proxy waits on a task,
// and reasoning-style models routinely need more than the synchronous 25s,
// so the background budget is 60s. Synchronous recognition keeps
// llmRecognizeTimeout so its response still beats the proxy cutoff.
const llmBackgroundRecognizeTimeout = 60 * time.Second

// recognizeBudget is the per-line ceiling including the page-source fetch that
// now happens before the model call. Background tasks have no browser or proxy
// waiting on them, so the extra headroom costs nothing.
const recognizeBudget = llmRecognizeTimeout + 10*time.Second

// backgroundRecognizeBudget is recognizeBudget for background tasks: page
// fetch headroom plus the 60s model budget.
const backgroundRecognizeBudget = llmBackgroundRecognizeTimeout + 10*time.Second

// recognizeTotalBudget bounds a whole synchronous recognition request: the
// front reverse proxy cuts the connection at ~30s, so a request that runs
// longer surfaces as a bare proxy error with no reason at all. 25s leaves
// room for the response to travel back; lines that did not finish in time
// come back as fallbacks with a reason, not as a failed request. It is a
// var (not a const) so tests can shrink it and prove the bound.
var recognizeTotalBudget = 25 * time.Second

// shortDuration renders a duration for admin-facing messages ("25 秒").
func shortDuration(d time.Duration) string {
	if d >= time.Second && d%time.Second == 0 {
		return strconv.Itoa(int(d/time.Second)) + " 秒"
	}
	return d.String()
}

// describeLLMError turns a model failure into a sentence the admin can act on:
// timeout, unreachable host, wrong key, rate limit, quota, empty or malformed
// output. Recognition used to report every one of these as "识别失败".
func describeLLMError(err error, timeout time.Duration) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "模型接口超时（" + shortDuration(timeout) + "内没有返回）"
	case errors.Is(err, context.Canceled):
		return "请求被中断（页面关闭或前置反向代理提前断开）"
	case errors.Is(err, errLLMEmpty):
		return "模型返回空内容"
	case errors.Is(err, errLLMFormat):
		return "模型返回的不是合法 JSON"
	}
	var cerr *llmCallError
	if errors.As(err, &cerr) {
		switch cerr.category {
		case "timeout":
			return "模型接口超时（连接或读取超时）"
		case "network":
			return "无法连接模型接口（域名解析失败、网络不通或被防火墙拦截）"
		case "rate_limit":
			return "上游限流（HTTP 429），请稍后重试或提高配额"
		case "quota":
			return "上游额度不足或计费异常，请检查账户余额"
		case "empty":
			return "模型返回空内容"
		case "server":
			return sanitizeUpstreamText(cerr.Error(), 300)
		}
		return sanitizeUpstreamText(cerr.Error(), 300)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "模型接口超时（连接或读取超时）"
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return "无法连接模型接口：" + sanitizeUpstreamText(ue.Err.Error(), 300)
	}
	return sanitizeUpstreamText(err.Error(), 300)
}

// defaultRetryOn is the built-in transient set used by the "default" policy.
var defaultRetryOn = map[string]bool{
	"empty": true, "rate_limit": true, "server": true, "timeout": true, "network": true,
}

// shouldRetryLLM applies the saved policy: "all" retries every classified failure,
// "transient" follows the admin's checked error types, "default" uses the built-in set.
func shouldRetryLLM(policy, retryOn, category string) bool {
	if category == "" {
		return false
	}
	switch normalizeRetryPolicy(policy) {
	case "all":
		return true
	case "transient":
		for _, part := range strings.Split(retryOn, ",") {
			if strings.TrimSpace(part) == category {
				return true
			}
		}
		return false
	default:
		return defaultRetryOn[category]
	}
}

// llmRetryBaseDelay is a variable so tests can shorten backoff; production starts at 500 ms.
var llmRetryBaseDelay = 500 * time.Millisecond

// llmRetryDelay is exponential backoff starting at llmRetryBaseDelay, capped at 8 s.
func llmRetryDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 4 {
		attempt = 4
	}
	d := llmRetryBaseDelay << attempt
	if d <= 0 || d > 8*time.Second {
		return 8 * time.Second
	}
	return d
}

// classifyLLMStatus maps an HTTP failure onto a retry category. Quota exhaustion is
// separated from ordinary rate limiting: retrying a dead quota just burns attempts.
func classifyLLMStatus(code int, body []byte, h http.Header) (string, time.Duration) {
	var retryAfter time.Duration
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs > 0 && secs <= 60 {
			retryAfter = time.Duration(secs) * time.Second
		}
	}
	low := strings.ToLower(string(body))
	switch {
	case code == 429:
		if strings.Contains(low, "quota") || strings.Contains(low, "billing") || strings.Contains(low, "insufficient") {
			return "quota", retryAfter
		}
		return "rate_limit", retryAfter
	case code == 402:
		return "quota", retryAfter
	case code >= 500:
		return "server", retryAfter
	default:
		return "", retryAfter
	}
}

// llmStatusMessage is the admin-facing summary of an upstream HTTP failure.
func llmStatusMessage(code int) string {
	switch {
	case code == 401 || code == 403:
		return "认证失败（HTTP " + itoa(code) + "），请检查 API Key"
	case code == 404:
		return "接口不存在（HTTP 404），请检查接口地址与协议"
	case code == 429:
		return "上游限流或额度不足（HTTP 429）"
	case code >= 500:
		return "上游服务异常（HTTP " + itoa(code) + "）"
	default:
		return "上游返回 HTTP " + itoa(code)
	}
}

var (
	// Assignment forms, including JSON-quoted keys/values:
	// api_key=…, "api_key": "…", 'password': '…', x-api-key: …
	upstreamSecretAssignRe = regexp.MustCompile(`(?i)["']?\b((?:x-)?api[_-]?key|access[_-]?token|refresh[_-]?token|client[_-]?secret|private[_-]?key|auth|authorization|password|passwd|secret|token)["']?(\s*[:=]\s*)["']?[^\s,;'"）)\]}]+`)
	// Space forms with no separator: "API key abc123", "access token is …".
	upstreamSecretSpaceRe = regexp.MustCompile(`(?i)\b(api\s*key|access\s*token|auth\s*token|secret\s*key)(\s*[:=]?\s+(?:is\s+)?)[A-Za-z0-9._~+/=-]{6,}`)
	// Query-string credentials: ?key=…&api_key=…&access_token=…
	upstreamQueryCredRe = regexp.MustCompile(`(?i)([?&](?:key|api[_-]?key|access[_-]?token|refresh[_-]?token|auth|token|password|secret)=)[^&\s"'）)\]}]+`)
	upstreamBearerRe    = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]+`)
	// JWTs (three base64url segments, header starts with eyJ).
	upstreamJWTRe = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	// Well-known key prefixes, wherever they appear bare.
	upstreamKeyPrefixRe = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AIza[0-9A-Za-z_-]{20,}|xox[baprs]-[A-Za-z0-9-]{10,}|glpat-[A-Za-z0-9_-]{16,}|hf_[A-Za-z0-9]{20,}|npm_[A-Za-z0-9]{20,}|pypi-[A-Za-z0-9_-]{20,}|dop_v1_[a-f0-9]{32,}|shpat_[a-fA-F0-9]{32,}|AIzaSy[0-9A-Za-z_-]{20,})\b`)
	upstreamURLCredRe   = regexp.MustCompile(`(?i)\b(https?://)[^/\s@]+@`)
	upstreamSpaceRe     = regexp.MustCompile(`\s+`)
)

// sanitizeUpstreamText redacts credentials from upstream text, collapses
// whitespace and bounds the length. Used for the admin-facing Reason
// (180 runes) and for the server log copy of an error body (300 runes) —
// the log must not keep what the UI is protected from.
func sanitizeUpstreamText(s string, limit int) string {
	s = upstreamBearerRe.ReplaceAllString(s, "$1 <redacted>")
	s = upstreamJWTRe.ReplaceAllString(s, "<redacted>")
	s = upstreamQueryCredRe.ReplaceAllString(s, "$1<redacted>")
	s = upstreamSecretAssignRe.ReplaceAllString(s, "$1$2<redacted>")
	s = upstreamSecretSpaceRe.ReplaceAllString(s, "$1$2<redacted>")
	s = upstreamKeyPrefixRe.ReplaceAllString(s, "<redacted>")
	s = upstreamURLCredRe.ReplaceAllString(s, "$1<redacted>@")
	s = upstreamSpaceRe.ReplaceAllString(strings.TrimSpace(s), " ")
	return truncateRunes(s, limit)
}

// sanitizeUpstreamMessage makes an upstream error message safe to show the
// admin: credentials redacted, whitespace collapsed, length bounded. The
// message itself ("chat_completions_disabled: use /v1/responses") is often
// the one actionable detail, so it travels into Reason instead of living
// only in the server log.
func sanitizeUpstreamMessage(s string) string {
	return sanitizeUpstreamText(s, 180)
}

// upstreamErrorMessage extracts the structured error message from an
// upstream response body (error.message / message / detail / errors[0]),
// never the raw body. Plain-text bodies are accepted only when short and
// not HTML, so an error page cannot flood the admin UI.
func upstreamErrorMessage(payload []byte) string {
	var decoded any
	if err := json.Unmarshal(payload, &decoded); err == nil {
		if msg := findUpstreamMessage(decoded, 0); msg != "" {
			return sanitizeUpstreamMessage(msg)
		}
		return ""
	}
	text := strings.TrimSpace(string(payload))
	if text == "" || strings.HasPrefix(text, "<") || len([]rune(text)) > 300 {
		return ""
	}
	return sanitizeUpstreamMessage(text)
}

func findUpstreamMessage(v any, depth int) string {
	if depth > 4 {
		return ""
	}
	switch node := v.(type) {
	case map[string]any:
		for _, key := range []string{"message", "detail", "error_description", "msg"} {
			if s, ok := node[key].(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
		if raw, ok := node["error"]; ok {
			if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
			if msg := findUpstreamMessage(raw, depth+1); msg != "" {
				return msg
			}
		}
		if raw, ok := node["errors"]; ok {
			return findUpstreamMessage(raw, depth+1)
		}
	case []any:
		for _, item := range node {
			if msg := findUpstreamMessage(item, depth+1); msg != "" {
				return msg
			}
		}
	}
	return ""
}

// llmStatusMessageWithBody appends the sanitized upstream message, when the
// body carries one, to the status summary.
func llmStatusMessageWithBody(code int, payload []byte) string {
	base := llmStatusMessage(code)
	msg := upstreamErrorMessage(payload)
	if msg == "" || strings.Contains(base, msg) {
		return base
	}
	return base + "：" + msg
}

// callChat sends a chat request and returns the raw model output, retrying transient
// failures according to the saved RetryPolicy / MaxRetries / RetryOn settings.
// The probe (probeLLM) uses different auth headers per protocol, so the request
// here must be built in the same protocol format, otherwise Anthropic / Gemini /
// OpenAI Responses end up "passing the test but failing the actual call".
func (a *App) callChat(ctx context.Context, cfg *LlmConfig, systemPrompt, userPrompt string, maxTokens int) (string, error) {
	if cfg == nil {
		return "", fmt.Errorf("未配置 LLM")
	}
	if !cfg.IsConfigured || strings.TrimSpace(cfg.ApiEndpoint) == "" || strings.TrimSpace(cfg.Model) == "" {
		return "", fmt.Errorf("LLM 尚未配置完成（需要接口地址、密钥与模型）")
	}
	if _, err := validateEndpointURL(cfg.ApiEndpoint); err != nil {
		return "", fmt.Errorf("LLM 接口地址被拒绝：%v", err)
	}
	if maxTokens <= 0 {
		maxTokens = 800
	}
	protocol := normalizeProtocol(cfg.Protocol)
	var endpoint string
	var body map[string]any
	headers := map[string]string{"Content-Type": "application/json"}
	switch protocol {
	case "anthropic":
		endpoint = anthropicMessagesURL(cfg.ApiEndpoint)
		headers["x-api-key"] = cfg.ApiKey
		headers["anthropic-version"] = "2023-06-01"
		body = map[string]any{
			"model": cfg.Model, "max_tokens": maxTokens, "system": systemPrompt,
			"messages": []map[string]string{{"role": "user", "content": userPrompt}},
		}
	case "gemini":
		endpoint = geminiGenerateURL(cfg.ApiEndpoint, cfg.Model)
		headers["x-goog-api-key"] = cfg.ApiKey
		body = map[string]any{
			"system_instruction": map[string]any{
				"parts": []map[string]string{{"text": systemPrompt}},
			},
			"contents": []map[string]any{{
				"role":  "user",
				"parts": []map[string]string{{"text": userPrompt}},
			}},
			"generationConfig": map[string]any{"maxOutputTokens": maxTokens},
		}
	case "openai_responses":
		endpoint = responsesURL(cfg.ApiEndpoint)
		headers["Authorization"] = "Bearer " + cfg.ApiKey
		body = map[string]any{
			"model": cfg.Model, "instructions": systemPrompt, "input": userPrompt,
			"max_output_tokens": maxTokens,
		}
	default:
		endpoint = chatURL(cfg.ApiEndpoint)
		headers["Authorization"] = "Bearer " + cfg.ApiKey
		body = map[string]any{
			"model":       cfg.Model,
			"messages":    []map[string]string{{"role": "system", "content": systemPrompt}, {"role": "user", "content": userPrompt}},
			"temperature": 0.3,
			"max_tokens":  maxTokens,
			// Most compatible endpoints support JSON mode; those that don't simply ignore this field
			"response_format": map[string]string{"type": "json_object"},
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	maxRetries := cfg.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	if maxRetries > 10 {
		maxRetries = 10
	}
	for attempt := 0; ; attempt++ {
		// Throttle every attempt: a retry must not bypass the global minimum interval.
		if err := a.throttleLLM(ctx); err != nil {
			return "", err
		}
		text, err := a.callChatOnce(ctx, endpoint, headers, raw, protocol)
		if err == nil {
			return text, nil
		}
		var cerr *llmCallError
		if !errors.As(err, &cerr) || attempt >= maxRetries ||
			!shouldRetryLLM(cfg.RetryPolicy, cfg.RetryOn, cerr.category) {
			return "", err
		}
		delay := llmRetryDelay(attempt)
		if cerr.retryAfter > delay {
			delay = cerr.retryAfter
		}
		if delay > 30*time.Second {
			delay = 30 * time.Second
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		}
	}
}

// callChatOnce performs one HTTP attempt and classifies its failure for the retry loop.
func (a *App) callChatOnce(ctx context.Context, endpoint string, headers map[string]string, body []byte, protocol string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := llmHTTPClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		category := "network"
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			category = "timeout"
		}
		return "", &llmCallError{category: category, err: fmt.Errorf("请求失败: %w", err)}
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		a.logf("LLM 上游返回 HTTP %d: %s", resp.StatusCode, sanitizeUpstreamText(string(payload), 300))
		category, retryAfter := classifyLLMStatus(resp.StatusCode, payload, resp.Header)
		return "", &llmCallError{
			category: category, retryAfter: retryAfter,
			err: fmt.Errorf("%s", llmStatusMessageWithBody(resp.StatusCode, payload)),
		}
	}
	text, err := extractChatText(payload, protocol)
	if err != nil {
		// A model-level error returned with HTTP 200 is usually an upstream hiccup;
		// treating it as "server" keeps it eligible for the default retry set.
		category := "server"
		switch {
		case errors.Is(err, errLLMFormat):
			category = "format"
		case errors.Is(err, errLLMEmpty):
			category = "empty"
		}
		return "", &llmCallError{category: category, err: err}
	}
	return text, nil
}
