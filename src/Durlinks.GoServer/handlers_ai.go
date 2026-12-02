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
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ======================= LLM calls (OpenAI-compatible protocol) =======================

// chatURL normalizes a user-provided endpoint into an OpenAI chat/completions URL.
// Supports three formats: …/v1, …/v1/chat/completions, and a bare domain (adds /v1 automatically).
func chatURL(endpoint string) string {
	e := strings.TrimSuffix(strings.TrimSpace(endpoint), "/")
	low := strings.ToLower(e)
	if strings.HasSuffix(low, "/chat/completions") {
		return e
	}
	if strings.HasSuffix(low, "/v1") || strings.HasSuffix(low, "/v1beta") {
		return e + "/chat/completions"
	}
	return e + "/v1/chat/completions"
}

// anthropicMessagesURL normalizes the endpoint into an Anthropic Messages API URL.
func anthropicMessagesURL(endpoint string) string {
	e := strings.TrimSuffix(strings.TrimSpace(endpoint), "/")
	low := strings.ToLower(e)
	if strings.HasSuffix(low, "/v1/messages") || strings.HasSuffix(low, "/messages") {
		return e
	}
	if strings.HasSuffix(low, "/v1") || strings.HasSuffix(low, "/v1beta") {
		return e + "/messages"
	}
	return e + "/v1/messages"
}

// geminiGenerateURL normalizes the endpoint into a Gemini generateContent URL.
func geminiGenerateURL(endpoint, model string) string {
	e := strings.TrimSuffix(strings.TrimSpace(endpoint), "/")
	low := strings.ToLower(e)
	if strings.HasSuffix(low, ":generatecontent") {
		return e
	}
	if strings.HasSuffix(low, "/v1beta") {
		return e + "/models/" + url.PathEscape(model) + ":generateContent"
	}
	if strings.HasSuffix(low, "/models") {
		return e + "/" + url.PathEscape(model) + ":generateContent"
	}
	return e + "/v1beta/models/" + url.PathEscape(model) + ":generateContent"
}

// responsesURL normalizes the endpoint into an OpenAI Responses API URL.
func responsesURL(endpoint string) string {
	e := strings.TrimSuffix(strings.TrimSpace(endpoint), "/")
	low := strings.ToLower(e)
	if strings.HasSuffix(low, "/v1/responses") || strings.HasSuffix(low, "/responses") {
		return e
	}
	if strings.HasSuffix(low, "/v1") {
		return e + "/responses"
	}
	return e + "/v1/responses"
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
		return "", fmt.Errorf("模型返回错误: %s", parsed.Error.Message)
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
var llmThrottle struct {
	mu     sync.Mutex
	lastAt time.Time
}

func (a *App) throttleLLM(ctx context.Context) error {
	minInterval := 100 * time.Millisecond
	if a.cfg != nil && a.cfg.BatchEnrich.MinIntervalMs > 0 {
		minInterval = time.Duration(a.cfg.BatchEnrich.MinIntervalMs) * time.Millisecond
	}
	if minInterval <= 0 {
		return nil
	}
	// Inside the lock, only compute the wait deadline for this request; never
	// sleep while holding the lock, so a single long wait doesn't block all LLM requests.
	llmThrottle.mu.Lock()
	now := time.Now()
	var wait time.Duration
	// A zero lastAt means the service just started: let the first request through
	// directly (otherwise "last call in year 1 AD" yields a negative wait, and
	// throttling would never take effect).
	if !llmThrottle.lastAt.IsZero() {
		wait = minInterval - now.Sub(llmThrottle.lastAt)
		if wait < 0 {
			wait = 0
		}
	}
	llmThrottle.lastAt = now.Add(wait)
	llmThrottle.mu.Unlock()
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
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

// recognizeBudget is the per-line ceiling including the page-source fetch that
// now happens before the model call. Background tasks have no browser or proxy
// waiting on them, so the extra headroom costs nothing.
const recognizeBudget = llmRecognizeTimeout + 10*time.Second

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
			return cerr.Error()
		}
		return cerr.Error()
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "模型接口超时（连接或读取超时）"
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return "无法连接模型接口：" + ue.Err.Error()
	}
	return err.Error()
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

// llmStatusMessage keeps the upstream response body out of error messages (it can echo
// request details); the body is logged server-side instead.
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
		a.logf("LLM 上游返回 HTTP %d: %s", resp.StatusCode, truncate(string(payload), 300))
		category, retryAfter := classifyLLMStatus(resp.StatusCode, payload, resp.Header)
		return "", &llmCallError{
			category: category, retryAfter: retryAfter,
			err: fmt.Errorf("%s", llmStatusMessage(resp.StatusCode)),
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

// extractJSONBlock handles ```json wrapping as well as surrounding explanatory text.
func extractJSONBlock(text string) string {
	s := strings.TrimSpace(text)
	if i := strings.Index(s, "```"); i >= 0 {
		s = s[i+3:]
		s = strings.TrimPrefix(s, "json")
		s = strings.TrimPrefix(s, "JSON")
		if j := strings.Index(s, "```"); j >= 0 {
			s = s[:j]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

type enrichResult struct {
	Tags    []string
	Summary string
}

var (
	tagBareVersionRE = regexp.MustCompile(`^(?:\d+(?:\.\d+)*|版本\d+(?:\.\d+)*)$`)
	// Organization names, site names, and status words don't make good content tags; keeping them would bloat the tag library.
	tagNoiseRE   = regexp.MustCompile(`(?i)(基金会|社区|有限公司|股份|科技|软件|ltd|inc|llc|gmbh|co\.?kg|corporation|company|team|project|foundation|systems|solutions|official|官方|https?|www\.|镜像站|镜像源|下载站)`)
	tagGenericRE = regexp.MustCompile(`(?i)^(下载|镜像|镜像站|官网|普通网址|网址|链接|网络|repo|org|com|net|html|iso|img|vhd|qcow2|下载镜像|安装镜像|系统安装镜像|启动安装镜像|云服务器镜像|最新|稳定版|正式版|滚动版|有效|待验证|已归档|需授权|常用|linux发行版|linux 发行版|dvd)$`)
	// Collapse long-accumulated synonyms/organization-suffixed tags into canonical names.
	tagCanonical = map[string]string{
		"arm64": "aarch64", "amd64": "x86_64", "x64": "x86_64", "x86-64": "x86_64",
		"debianproject（spi）": "Debian", "debianproject(spi)": "Debian",
		"canonical ltd.": "Ubuntu", "canonical ltd": "Ubuntu", "canonicalltd.": "Ubuntu", "canonicalltd": "Ubuntu",
		"openatomopeneuler（开放原子开源基金会）":      "openEuler",
		"rockyenterprisesoftwarefoundation": "Rocky Linux",
		"almalinuxosfoundation":             "AlmaLinux",
		"archlinux社区":                       "Arch Linux",
		"thefreebsdproject":                 "FreeBSD",
		"fedoraproject（redhat赞助）":           "Fedora",
		"linuxmintteam":                     "Linux Mint",
		"suse/opensuseproject":              "openSUSE",
		"麒麟软件有限公司":                          "Kylin",
		"redhat/centosproject":              "CentOS",
		"腾讯云":                               "Tencent Cloud",
		"ixsystems·inc.":                    "TrueNAS",
		"武汉深之度科技有限公司":                       "Deepin",
		"统信软件技术有限公司":                        "UOS",
		"proxmoxserversolutionsgmbh":        "Proxmox VE",
		"offensivesecurity":                 "Kali Linux",
		"阿里云计算有限公司":                         "Alibaba Cloud Linux",
		"manjarogmbh&co.kg":                 "Manjaro",
		"飞牛网络科技（深圳）有限公司":                    "飞牛 NAS",
		"dvd": "DVD ISO", "dvd镜像": "DVD ISO", "dvd安装镜像": "DVD ISO", "dvd iso": "DVD ISO",
		"iso镜像": "ISO", "iso": "ISO",
		"netinst安装镜像": "Netinst ISO", "网络安装镜像": "Netinst ISO", "网络安装": "Netinst ISO",
		"minimal安装镜像": "Minimal ISO", "最小化安装": "Minimal ISO", "最小安装": "Minimal ISO",
		"最小安装iso": "Minimal ISO", "minimal镜像": "Minimal ISO", "minimal iso": "Minimal ISO",
		"almalinux 10.2": "AlmaLinux 10", "almalinux 10.3": "AlmaLinux 10",
		"alibaba cloud linux 2": "Alibaba Cloud Linux", "alibaba cloud linux 3": "Alibaba Cloud Linux",
		"alibaba cloud linux 4": "Alibaba Cloud Linux",
	}
)

// cleanTag applies canonical-name mapping first, then whitespace/punctuation cleanup;
// the mapping must run before noise filtering, otherwise tags like "ArchLinux社区"
// would be dropped entirely instead of converging to "Arch Linux".
func cleanTag(raw string) string {
	name := strings.TrimSpace(raw)
	name = strings.Trim(name, `"'“”‘’[](){}，,。;；:：`)
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return ""
	}
	if canonical, ok := tagCanonical[strings.ToLower(name)]; ok {
		return canonical
	}
	return name
}

// normalizeTag decides whether a tag should enter the tag library and returns its
// canonical name; an empty return means discard.
func normalizeTag(raw string) string {
	name := cleanTag(raw)
	if name == "" {
		return ""
	}
	if tagBareVersionRE.MatchString(name) || tagNoiseRE.MatchString(name) || tagGenericRE.MatchString(name) {
		return ""
	}
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "://") {
		return ""
	}
	return name
}

// tagWorkflowKeep holds manually maintained status tags, which are not LLM content
// tags; they must be preserved when tidying up historical tags.
var tagWorkflowKeep = map[string]bool{
	"待验证": true, "稳定版": true, "已归档": true, "有效": true,
	"需授权": true, "正式版": true, "滚动版": true, "最新": true, "常用": true, "商业版": true,
}

// normalizeExistingTag differs from normalizeTag: it keeps manually maintained
// status tags instead of treating them as noise and deleting them.
func normalizeExistingTag(raw string) string {
	name := strings.TrimSpace(raw)
	if tagWorkflowKeep[strings.ToLower(name)] {
		return name
	}
	return normalizeTag(raw)
}

// normalizeTags converges model-produced tags into a small set of canonical, non-nested tags.
func normalizeTags(raw []string, max int) []string {
	type candidate struct {
		name string
		key  string
	}
	var candidates []candidate
	seen := map[string]bool{}
	for _, t := range raw {
		name := normalizeTag(t)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		candidates = append(candidates, candidate{name: name, key: key})
	}

	// For mutually nested tags keep only the more specific one: AlmaLinux + AlmaLinux 10 => AlmaLinux 10.
	kept := make([]candidate, 0, len(candidates))
	for i, c := range candidates {
		redundant := false
		for j, other := range candidates {
			if i == j || len(other.key) <= len(c.key) {
				continue
			}
			if strings.HasPrefix(other.key, c.key+" ") {
				redundant = true
				break
			}
		}
		if !redundant {
			kept = append(kept, c)
		}
	}
	if max > 0 && len(kept) > max {
		kept = kept[:max]
	}
	out := make([]string, 0, len(kept))
	for _, c := range kept {
		out = append(out, c.name)
	}
	return out
}

// enrichOne generates tags and a summary for a single link.
func (a *App) enrichOne(ctx context.Context, cfg *LlmConfig, title, linkURL, remark string) (enrichResult, error) {
	// GitHub repos carry an author-written About; fetch it before prompting so the
	// summary describes what the project does instead of guessing from the title.
	about := a.githubAboutFor(ctx, linkURL)
	schema := `{"tags":["标签1","标签2","标签3"],"summary":"一句话摘要"}`
	prompt := "请依据【名称】和【链接指向的实际内容】为这条下载链接生成标签与摘要。\n" +
		"标签规则：\n" +
		"1. 最多4个短标签，只描述资源本身：项目/发行版名（yt-dlp、AlmaLinux、Windows、Chrome）、大版本（AlmaLinux 10，禁止单独写 10）、架构（x86_64、aarch64）、语言或资源类型（GitHub 项目、开源项目、DVD ISO、QCOW2）。\n" +
		"2. 不要输出公司名、基金会、社区、项目组、域名、镜像站名、状态词（稳定/最新/待验证/有效/归档）、孤立数字或泛词（下载、镜像、官网、Linux发行版）。\n" +
		"3. 名称优先，链接只用于补充确认版本、架构和镜像形态；两者不一致时以名称为准。\n" +
		"4. 提供 GitHub 仓库信息时，摘要必须优先采用其中的 About：用一句话说明这个项目是做什么的（英文 About 可译成中文），可以补充主要语言或主题；绝对不能写「无法确认」「无法识别」「未知」这类推辞。\n" +
		"5. 除 GitHub 仓库信息外你无法访问互联网；信息不足时按名称与域名概括，宁可笼统也不要臆造细节。\n" +
		"6. 标签之间不要互相包含，同类只保留最具体的一个。\n" +
		"7. GitHub 仓库的主题（topics）与主要语言可作为标签候选，但仍受上面两条标签规则约束。\n" +
		"摘要：不超过40字，说明这是什么资源，尽量包含项目名、版本、架构或镜像类型中可确认的信息。\n" +
		"只输出 JSON：" + schema + "\n" +
		githubAboutContext(about) +
		"\n名称：" + title + "\n链接：" + linkURL + "\n备注：" + remark

	text, err := a.callChat(ctx, cfg, "你是软件发行版与下载资源整理助手，只输出合法 JSON，不要解释。", prompt, 600)
	if err != nil {
		// The About is already a usable answer: don't fail the whole enrichment
		// just because the model timed out or the key ran out of quota.
		if about != nil {
			a.logf("AI 补料失败，改用 GitHub About 生成摘要（%s）：%v", about.FullName, err)
			return githubFallbackResult(about), nil
		}
		return enrichResult{}, err
	}
	var parsed struct {
		Tags    []string `json:"tags"`
		Summary string   `json:"summary"`
	}
	if err := json.Unmarshal([]byte(extractJSONBlock(text)), &parsed); err != nil {
		if about != nil {
			a.logf("AI 补料输出无法解析，改用 GitHub About 生成摘要（%s）：%v", about.FullName, err)
			return githubFallbackResult(about), nil
		}
		return enrichResult{}, fmt.Errorf("解析模型输出失败: %w", err)
	}
	result := enrichResult{
		Tags:    normalizeTags(parsed.Tags, 4),
		Summary: strings.TrimSpace(parsed.Summary),
	}
	// "优先把 About 写进摘要": reject refusals / empty output and fall back to
	// the repository description verbatim.
	if about != nil && about.Description != "" && (result.Summary == "" || weakSummary(result.Summary)) {
		result.Summary = githubAboutSummary(about)
	}
	return result, nil
}

// githubFallbackResult builds tags and a summary purely from repository metadata.
func githubFallbackResult(about *githubAbout) enrichResult {
	if about == nil {
		return enrichResult{}
	}
	tags := []string{"GitHub"}
	if about.Language != "" {
		tags = append(tags, about.Language)
	}
	tags = append(tags, about.Topics...)
	return enrichResult{
		Tags:    normalizeTags(tags, 4),
		Summary: githubRepoBlurb(about),
	}
}

// defaultLLMConfig returns the default usable config: prefer IsDefault, then earliest created.
func (a *App) defaultLLMConfig() (*LlmConfig, error) {
	list, err := a.queryLlmConfigs(` WHERE "IsConfigured" = ` + a.db.True() + ` ORDER BY "IsDefault" DESC, "Id" LIMIT 1`)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	return &list[0], nil
}

// applyEnrich writes enrichment results back to a link (tags are only added, never removed).
// overwriteSummary controls whether an existing summary is overwritten: true for
// user-initiated single enrichment and batch mode "all"; batch mode "missing" must
// pass false, otherwise user-written summaries would be silently overwritten (data loss).
func (a *App) applyEnrich(linkID int, r enrichResult, overwriteSummary bool) error {
	tx, err := a.db.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if r.Summary != "" {
		summarySQL := `UPDATE "Links" SET "Summary" = ? WHERE "Id" = ?`
		if !overwriteSummary {
			// Only write when the original summary is empty; never touch user-written content
			summarySQL = `UPDATE "Links" SET "Summary" = ? WHERE "Id" = ? AND COALESCE("Summary",'') = '' AND "IsDeleted" = ` + a.db.False()
		}
		if _, err := tx.Exec(a.db.Rebind(summarySQL), r.Summary, linkID); err != nil {
			return err
		}
	}
	// Query existing linked tags first to avoid duplicate inserts hitting the composite primary key
	existing := map[string]bool{}
	rows, err := tx.Query(a.db.Rebind(`SELECT tg."Name" FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id"=lt."TagId" WHERE lt."LinkId" = ?`), linkID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err == nil {
			existing[strings.ToLower(n)] = true
		}
	}
	rows.Close()

	for _, name := range r.Tags {
		if existing[strings.ToLower(name)] {
			continue
		}
		existing[strings.ToLower(name)] = true
		var tagID int
		if err := tx.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Tags" WHERE "Name" = ?`), name).Scan(&tagID); err == sql.ErrNoRows {
			if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "Tags" ("Name") VALUES (?) ON CONFLICT ("Name") DO NOTHING`), name); err != nil {
				return err
			}
			if err := tx.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Tags" WHERE "Name" = ?`), name).Scan(&tagID); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkTags" ("LinkId","TagId") VALUES (?,?) ON CONFLICT ("LinkId","TagId") DO NOTHING`), linkID, tagID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// handleEnrich POST /api/admin/ai/enrich/{id}
func (a *App) handleEnrich(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	var (
		title, linkURL string
		remark         sql.NullString
	)
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title","Url",COALESCE("Remark",'') FROM "Links" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()), id).
		Scan(&title, &linkURL, &remark)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	if err != nil {
		writeInternalErr(w, err)
		return
	}

	cfg, err := a.defaultLLMConfig()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if cfg == nil {
		// GitHub links still have a usable source without any LLM: the repo About.
		if about := a.githubAboutFor(r.Context(), linkURL); about != nil {
			result := githubFallbackResult(about)
			if err := a.applyEnrich(id, result, true); err != nil {
				writeInternalErr(w, err)
				return
			}
			writeOK(w, map[string]any{"tags": result.Tags, "summary": result.Summary})
			return
		}
		writeErr(w, http.StatusBadRequest, "尚未配置可用的 LLM，请先到「LLM 设置」填写接口与密钥")
		return
	}

	result, err := a.enrichOne(r.Context(), cfg, title, linkURL, remark.String)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "AI 补料失败："+err.Error())
		return
	}
	if err := a.applyEnrich(id, result, true); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"tags": result.Tags, "summary": result.Summary})
}

// ======================= Batch enrichment (background task) =======================

type batchEnricher struct {
	mu         sync.Mutex
	status     BatchEnrichStatus
	cancel     bool
	cancelFn   context.CancelFunc
	jobContext context.Context
}

var globalBatch = &batchEnricher{}

func (b *batchEnricher) snapshot() BatchEnrichStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status
}

func (b *batchEnricher) start(mode string) (context.Context, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.status.Running {
		return nil, false
	}
	now := isoTime(time.Now())
	b.status = BatchEnrichStatus{Running: true, Mode: mode, Message: "准备中…", StartedAt: &now}
	b.cancel = false
	ctx, cf := context.WithCancel(context.Background())
	b.cancelFn = cf
	b.jobContext = ctx
	return ctx, true
}

func (b *batchEnricher) requestCancel() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.status.Running {
		return false
	}
	b.cancel = true
	b.status.CancelRequested = true
	b.status.Message = "正在取消…"
	if b.cancelFn != nil {
		b.cancelFn() // Immediately abort in-flight LLM HTTP requests
	}
	return true
}

func (b *batchEnricher) isCancelled() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cancel
}

func (b *batchEnricher) update(fn func(*BatchEnrichStatus)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fn(&b.status)
}

// handleStartBatchEnrich POST /api/admin/ai/enrich/batch
func (a *App) handleStartBatchEnrich(w http.ResponseWriter, r *http.Request) {
	var req BatchEnrichRequest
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
		writeErr(w, http.StatusBadRequest, "尚未配置可用的 LLM，请先到「LLM 设置」填写接口与密钥")
		return
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != "all" {
		mode = "missing"
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 200000 {
		limit = 200000
	}
	concurrency := req.Concurrency
	if concurrency <= 0 {
		concurrency = 3
	}
	concurrency = clamp(concurrency, 1, 8)

	// Table selection takes priority: only enrich selected IDs, ignore the "count" limit
	var linkIDs []int
	seen := make(map[int]bool, len(req.LinkIDs))
	for _, id := range req.LinkIDs {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		linkIDs = append(linkIDs, id)
		if len(linkIDs) >= 200000 {
			break
		}
	}

	jobCtx, started := globalBatch.start(mode)
	if !started {
		writeJSON(w, http.StatusConflict, map[string]any{"message": "已有批量补料任务正在运行", "status": globalBatch.snapshot()})
		return
	}
	if len(linkIDs) > 0 {
		globalBatch.update(func(s *BatchEnrichStatus) {
			s.Selected = len(linkIDs)
			s.Message = fmt.Sprintf("已选 %d 条，准备中…", len(linkIDs))
		})
	}

	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				globalBatch.update(func(s *BatchEnrichStatus) {
					s.Running = false
					s.Message = fmt.Sprintf("任务异常：%v", rec)
					now := isoTime(time.Now())
					s.FinishedAt = &now
				})
			}
		}()
		a.runBatchEnrich(jobCtx, cfg, mode, limit, concurrency, req.LibraryID, linkIDs)
	}()

	writeOK(w, map[string]any{"started": true, "status": globalBatch.snapshot()})
}

// runBatchEnrich fetches candidate links and consumes them at the given concurrency.
// When linkIDs is non-empty, only links selected in the table are processed.
func (a *App) runBatchEnrich(ctx context.Context, cfg *LlmConfig, mode string, limit, concurrency, libraryID int, linkIDs []int) {
	cond := `"IsDeleted" = ` + a.db.False()
	args := make([]any, 0, len(linkIDs)+1)
	if libraryID > 0 {
		cond += fmt.Sprintf(` AND "LibraryId" = %d`, libraryID)
	}
	if len(linkIDs) > 0 {
		marks := make([]string, len(linkIDs))
		for i, id := range linkIDs {
			marks[i] = "?"
			args = append(args, id)
		}
		cond += ` AND "Id" IN (` + strings.Join(marks, ",") + `)`
	}
	if mode == "missing" {
		// Empty summary OR no tags at all
		cond += ` AND (COALESCE("Summary",'') = '' OR NOT EXISTS (SELECT 1 FROM "LinkTags" lt WHERE lt."LinkId" = "Links"."Id"))`
	}
	queryLimit := limit
	if len(linkIDs) > 0 {
		queryLimit = len(linkIDs) // Selection mode is not limited by the "count" input
	}
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE `+cond+` ORDER BY "SortOrder","Id" LIMIT ?`), append(args, queryLimit)...)
	if err != nil {
		globalBatch.update(func(s *BatchEnrichStatus) {
			s.Running = false
			s.Message = "查询待补料链接失败：" + err.Error()
			now := isoTime(time.Now())
			s.FinishedAt = &now
		})
		return
	}
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()

	// In selection mode, process links in the user's selection order so progress maps to the selection one-to-one
	if len(linkIDs) > 0 {
		order := make(map[int]int, len(linkIDs))
		for i, id := range linkIDs {
			order[id] = i
		}
		sort.SliceStable(ids, func(i, j int) bool { return order[ids[i]] < order[ids[j]] })
	}

	globalBatch.update(func(s *BatchEnrichStatus) {
		s.Total = len(ids)
		s.Message = fmt.Sprintf("共 %d 条待补料", len(ids))
	})
	if len(ids) == 0 {
		globalBatch.update(func(s *BatchEnrichStatus) {
			s.Running = false
			s.Message = "没有需要补料的链接"
			now := isoTime(time.Now())
			s.FinishedAt = &now
		})
		return
	}

	jobs := make(chan int, concurrency)
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				// Finish immediately when ctx is cancelled (user clicks cancel); relying only
				// on isCancelled would withdraw all receivers while the producer is blocked
				// on jobs <- id, leaving the task permanently stuck
				if ctx.Err() != nil || globalBatch.isCancelled() {
					return
				}
				var (
					title, linkURL string
					remark         sql.NullString
				)
				qerr := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title","Url",COALESCE("Remark",'') FROM "Links" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()), id).
					Scan(&title, &linkURL, &remark)
				if qerr != nil {
					globalBatch.update(func(s *BatchEnrichStatus) {
						s.Processed++
						s.Failed++
					})
					continue
				}
				res, eerr := a.enrichOne(ctx, cfg, title, linkURL, remark.String)
				if eerr != nil {
					a.logf("批量补料失败 id=%d: %v", id, eerr)
					globalBatch.update(func(s *BatchEnrichStatus) {
						s.Processed++
						s.Failed++
						s.Message = fmt.Sprintf("进行中… %d/%d（失败 %d）", s.Processed, s.Total, s.Failed)
					})
					continue
				}
				// Only mode=all overwrites summaries; mode=missing fills gaps only, protecting user-written content
				aerr := a.applyEnrich(id, res, mode == "all")
				globalBatch.update(func(s *BatchEnrichStatus) {
					s.Processed++
					if aerr != nil {
						s.Failed++
					} else if res.Summary == "" && len(res.Tags) == 0 {
						s.Skipped++
					} else {
						s.Succeeded++
					}
					s.Message = fmt.Sprintf("进行中… %d/%d", s.Processed, s.Total)
				})
			}
		}()
	}
	// The producer must be cancellable, otherwise after all workers exit, jobs <- id
	// blocks forever, close(jobs)/wg.Wait()/status finalization never run, and the
	// task keeps showing "running"
sendLoop:
	for _, id := range ids {
		select {
		case jobs <- id:
		case <-ctx.Done():
			break sendLoop
		}
	}
	close(jobs)
	wg.Wait()

	globalBatch.update(func(s *BatchEnrichStatus) {
		s.Running = false
		now := isoTime(time.Now())
		s.FinishedAt = &now
		if s.CancelRequested {
			s.Message = fmt.Sprintf("已取消：处理 %d 条，成功 %d 条", s.Processed, s.Succeeded)
		} else {
			s.Message = fmt.Sprintf("完成：处理 %d 条，成功 %d，失败 %d，跳过 %d", s.Processed, s.Succeeded, s.Failed, s.Skipped)
		}
	})
}

// handleBatchEnrichStatus GET /api/admin/ai/enrich/batch/status
func (a *App) handleBatchEnrichStatus(w http.ResponseWriter, r *http.Request) {
	writeOK(w, globalBatch.snapshot())
}

// handleCancelBatchEnrich POST /api/admin/ai/enrich/batch/cancel
func (a *App) handleCancelBatchEnrich(w http.ResponseWriter, r *http.Request) {
	ok := globalBatch.requestCancel()
	writeOK(w, map[string]any{"requested": ok, "status": globalBatch.snapshot()})
}
