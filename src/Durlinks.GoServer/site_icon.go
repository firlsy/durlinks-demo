package main

// 站点图标（favicon）解析
//
// 列表里每条链接名称前的小图标，原来是「来源」字母徽标（链 / AI / 投）。现在改成
// 站点自己的 favicon：保存链接后立刻在后台解析并写回 IconUrl，列表直接渲染图片，
// 解析不出来时保留原来的字母徽标当占位，因此任何失败都不会让列表出现破图或空块。
//
// 解析顺序与取舍：
//  1. 页面 <head> 里的 <link rel="...icon..."> 候选：向量 / 大尺寸优先，26px 的方格
//     用 180x180 的 apple-touch-icon 比 16x16 的 .ico 清楚得多；
//  2. 都不可用时退回 <页面主机>/favicon.ico —— 绝大多数站点只放在这里；
//  3. 每个候选都要真正拿到图片字节才算成功：不少站点对不存在的 favicon.ico 回
//     200 + HTML，只看状态码会把 HTML 存成图标。
//
// 失败处理（都不阻断保存、不影响任何既有交互）：
//   - URL 无效（非 http/https、缺主机名）→ 不发起请求，直接记无效；
//   - 页面打不开 / 没有可用候选 → 图标留空，界面回落到字母徽标；
//   - 超过预算（6 秒）→ 记超时并同样回落，不排队重试。
//
// 主机级缓存（成功与失败都缓存 30 分钟）让同一站点的多条链接只抓一次：导入几千条
// 链接也不会把目标站点打爆，重复保存同一条链接也不会反复出网。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// iconFetchTimeout caps the whole resolution (page + candidates). Saving a link
	// must not hang on a slow site: the work happens in a goroutine, and this budget
	// bounds how long that goroutine can linger.
	iconFetchTimeout = 6 * time.Second
	// iconPageBytes limits how much of the page we read just to find <link rel=icon>.
	iconPageBytes = 384 << 10
	// iconMaxBytes is both the download cap and the "is this really an icon" size
	// ceiling; favicons are a few KB, so anything larger is not one.
	iconMaxBytes = 256 << 10
	// iconCacheTTL keeps repeated hosts cheap. Failures are cached too, otherwise a
	// single dead domain would be re-fetched on every save and every backfill run.
	iconCacheTTL = 30 * time.Minute
	// iconMaxCandidates bounds the probe loop so one hostile page cannot make us
	// request dozens of URLs.
	iconMaxCandidates = 6

	iconWorkers   = 4
	iconMaxPerRun = 400
	iconLookupMax = 200
)

// Resolution statuses. They are logged and counted by the backfill job; the UI only
// distinguishes "has an icon" from "placeholder".
const (
	iconOK      = "ok"
	iconNone    = "none"
	iconTimeout = "timeout"
	iconInvalid = "invalid"
)

// iconUserAgent mirrors the page-meta fetch: some sites serve a stripped page (or a
// challenge) to unknown agents, and the challenge page carries no icon link.
const iconUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36 durlinks/1.0"

// iconHTTPClient is the public-IP-only client (dial-time SSRF check, 5 redirects).
// A variable so tests can point it at an httptest server on loopback.
var iconHTTPClient = pageFetchClient()

type iconResult struct {
	URL    string
	Status string
}

func (r iconResult) ok() bool { return r.Status == iconOK && r.URL != "" }

// ---------- Host cache ----------

// siteIconCache remembers what each host answered (failures included), so a 7000-link
// library does not hammer the same domain once per row.
const siteIconCacheMax = 2048

var siteIconCache = newTTLCache[string](siteIconCacheMax, func(string) time.Duration {
	return iconCacheTTL
})

// ---------- Resolution ----------

// iconTargetURL validates the link before any network activity. Multi-line URL
// fields (one link can carry several addresses) resolve from the first one, the
// same address the row itself points at.
func iconTargetURL(rawURL string) (*url.URL, bool) {
	value := strings.TrimSpace(extractFirstURL(rawURL))
	if value == "" {
		return nil, false
	}
	u, err := url.Parse(value)
	if err != nil {
		return nil, false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "" {
		// People paste "example.com" without a scheme; imported rows may keep such a
		// value, and the icon still lives on the https host.
		value = "https://" + strings.TrimLeft(value, "/")
		if u, err = url.Parse(value); err != nil {
			return nil, false
		}
		scheme = "https"
	}
	switch scheme {
	case "http", "https":
	default:
		return nil, false // magnet / ed2k / thunder / ftp: no page, no icon
	}
	if u.Hostname() == "" {
		return nil, false
	}
	u.Fragment = ""
	return u, true
}

// resolveSiteIcon finds a usable icon for the link. It never returns an error
// status for programming reasons: everything is folded into iconResult.
func (a *App) resolveSiteIcon(ctx context.Context, rawURL string) iconResult {
	target, valid := iconTargetURL(rawURL)
	if !valid {
		return iconResult{Status: iconInvalid}
	}
	host := strings.ToLower(target.Hostname())
	if cached, ok := siteIconCache.Get(host); ok {
		if cached == "" {
			return iconResult{Status: iconNone}
		}
		return iconResult{URL: cached, Status: iconOK}
	}

	ctx, cancel := context.WithTimeout(ctx, iconFetchTimeout)
	defer cancel()

	pageURL := target
	candidates := []string{}
	body, final, err := a.fetchIconPage(ctx, target)
	if final != nil {
		pageURL = final
	}
	if err == nil {
		candidates = parseIconCandidates(string(body), pageURL)
	}
	if len(candidates) > iconMaxCandidates {
		candidates = candidates[:iconMaxCandidates]
	}
	// The well-known location goes last: an explicit <link rel=icon> is the site
	// telling us where its icon is.
	candidates = append(candidates, faviconFallback(pageURL)...)

	seen := map[string]bool{}
	for _, candidate := range candidates {
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		if ctx.Err() != nil {
			break
		}
		if a.iconRespondsWithImage(ctx, candidate) {
			siteIconCache.Put(host, candidate)
			return iconResult{URL: candidate, Status: iconOK}
		}
	}

	siteIconCache.Put(host, "")
	if ctx.Err() != nil {
		a.logf("站点图标解析超时（%s）", host)
		return iconResult{Status: iconTimeout}
	}
	return iconResult{Status: iconNone}
}

// fetchIconPage GETs the page whose head lists the icon candidates. Non-HTML
// responses are reported as an error (the caller then only tries /favicon.ico),
// but the final URL is still returned: a redirect may have moved the site to a
// different host, and the fallback must point at the host we actually landed on.
func (a *App) fetchIconPage(ctx context.Context, target *url.URL) ([]byte, *url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", iconUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.6")

	resp, err := iconHTTPClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	final := target
	if resp.Request != nil && resp.Request.URL != nil {
		final = resp.Request.URL
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return nil, final, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if ct := strings.ToLower(resp.Header.Get("Content-Type")); ct != "" &&
		!strings.Contains(ct, "html") && !strings.Contains(ct, "xml") {
		return nil, final, errors.New("非 HTML 页面")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, iconPageBytes))
	if err != nil {
		return nil, final, err
	}
	return body, final, nil
}

var (
	iconLinkTagRe = regexp.MustCompile(`(?is)<link\b[^>]*>`)
	iconAttrRe    = regexp.MustCompile(`(?is)([a-z][a-z0-9:_-]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+))`)
	iconSizeRe    = regexp.MustCompile(`(?i)(\d+)\s*x\s*(\d+)`)
)

// parseIconCandidates pulls <link rel="...icon..."> targets out of a page head and
// orders them by how well they will render at 26px: vector first, then declared
// large sizes, then whatever is left.
func parseIconCandidates(pageHTML string, base *url.URL) []string {
	if base == nil || pageHTML == "" {
		return nil
	}
	type candidate struct {
		url   string
		score int
	}
	var list []candidate
	seen := map[string]bool{}
	for _, tag := range iconLinkTagRe.FindAllString(pageHTML, 80) {
		attrs := iconTagAttrs(tag)
		rel := strings.ToLower(attrs["rel"])
		// rel="preload" / "stylesheet" etc. are not icons; "apple-touch-icon",
		// "shortcut icon" and "mask-icon" all contain "icon".
		if !strings.Contains(rel, "icon") {
			continue
		}
		href := strings.TrimSpace(attrs["href"])
		if href == "" || strings.HasPrefix(strings.ToLower(href), "data:") {
			continue // inline data URIs cannot be re-served to another origin
		}
		abs := iconAbsoluteURL(base, href)
		if abs == "" || seen[abs] {
			continue
		}
		seen[abs] = true

		score := 0
		switch {
		case strings.Contains(rel, "apple-touch"):
			score += 20
		case strings.Contains(rel, "shortcut"):
			score += 5
		}
		if strings.Contains(rel, "mask") {
			score -= 10
		}
		typ := strings.ToLower(attrs["type"])
		switch {
		case strings.Contains(typ, "svg"):
			// 向量图标在 26px 的方格里永远清晰，排在最前面
			score += 50
		case strings.Contains(typ, "png"):
			score += 10
		}
		if m := iconSizeRe.FindStringSubmatch(attrs["sizes"]); len(m) == 3 {
			w, _ := strconv.Atoi(m[1])
			h, _ := strconv.Atoi(m[2])
			if w >= 64 && h >= 64 {
				score += 25
			} else if w >= 32 {
				score += 10
			}
		}
		list = append(list, candidate{url: abs, score: score})
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].score > list[j].score })
	out := make([]string, 0, len(list))
	for _, c := range list {
		out = append(out, c.url)
	}
	return out
}

// iconTagAttrs reads the attributes of one <link> tag. Unquoted values are
// accepted because hand-written templates still use them.
func iconTagAttrs(tag string) map[string]string {
	attrs := map[string]string{}
	for _, m := range iconAttrRe.FindAllStringSubmatch(tag, 16) {
		if len(m) < 5 {
			continue
		}
		name := strings.ToLower(m[1])
		val := m[2]
		if val == "" {
			val = m[3]
		}
		if val == "" {
			val = m[4]
		}
		if _, exists := attrs[name]; exists {
			continue
		}
		attrs[name] = html.UnescapeString(val)
	}
	return attrs
}

// iconAbsoluteURL resolves href against the page URL and rejects schemes a
// browser would refuse to load in an <img>.
func iconAbsoluteURL(base *url.URL, href string) string {
	ref, err := url.Parse(strings.TrimSpace(href))
	if err != nil {
		return ""
	}
	u := base.ResolveReference(ref)
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return ""
	}
	if u.Hostname() == "" {
		return ""
	}
	u.Fragment = ""
	return u.String()
}

// faviconFallback is the conventional location on the host we ended up on.
func faviconFallback(pageURL *url.URL) []string {
	if pageURL == nil || pageURL.Host == "" {
		return nil
	}
	scheme := strings.ToLower(pageURL.Scheme)
	if scheme != "http" && scheme != "https" {
		scheme = "https"
	}
	root := &url.URL{Scheme: scheme, Host: pageURL.Host, Path: "/favicon.ico"}
	return []string{root.String()}
}

// iconRespondsWithImage checks a candidate for real image bytes.
func (a *App) iconRespondsWithImage(ctx context.Context, iconURL string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, iconURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", iconUserAgent)
	req.Header.Set("Accept", "image/avif,image/webp,image/png,image/svg+xml,image/*;q=0.8,*/*;q=0.5")
	// Icons are often behind the same hotlink protection as images; a same-origin
	// referer is what a browser would send from the site itself.
	if u, perr := url.Parse(iconURL); perr == nil {
		req.Header.Set("Referer", u.Scheme+"://"+u.Host+"/")
	}

	resp, err := iconHTTPClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, iconMaxBytes+1))
	if err != nil || len(body) == 0 || len(body) > iconMaxBytes {
		return false
	}
	return iconBytesAreImage(body, resp.Header.Get("Content-Type"))
}

// iconBytesAreImage decides from the bytes, not just the header: a 404 handler
// that returns a styled HTML page as 200 text/html or, worse, image/png would
// otherwise be stored as the link's icon.
func iconBytesAreImage(body []byte, contentType string) bool {
	if len(body) == 0 {
		return false
	}
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "text/html") || strings.Contains(ct, "text/plain") {
		return false
	}
	switch {
	case bytes.HasPrefix(body, []byte("\x89PNG\r\n\x1a\n")): // PNG
		return true
	case bytes.HasPrefix(body, []byte{0xFF, 0xD8, 0xFF}): // JPEG
		return true
	case bytes.HasPrefix(body, []byte("GIF87a")), bytes.HasPrefix(body, []byte("GIF89a")): // GIF
		return true
	case len(body) > 12 && bytes.HasPrefix(body, []byte("RIFF")) && string(body[8:12]) == "WEBP": // WebP
		return true
	case bytes.HasPrefix(body, []byte{0x00, 0x00, 0x01, 0x00}): // ICO
		return true
	case bytes.HasPrefix(body, []byte("BM")): // BMP
		return true
	}
	head := body
	if len(head) > 512 {
		head = head[:512]
	}
	trimmed := bytes.TrimSpace(head)
	if bytes.HasPrefix(trimmed, []byte("<svg")) ||
		(bytes.HasPrefix(trimmed, []byte("<?xml")) && bytes.Contains(trimmed, []byte("<svg"))) {
		return true
	}
	// 以 "<" 开头却不是 SVG 的，基本都是错误页（HTML / XML 文档），无论
	// Content-Type 声明成什么都不能当图标。
	if len(trimmed) > 0 && trimmed[0] == '<' {
		return false
	}
	// Last resort: an explicit image type with bytes we do not recognise (AVIF,
	// HEIC, some icon formats start with metadata). Trust it only when the body is
	// not a document, which the checks above already excluded.
	return strings.HasPrefix(ct, "image/")
}

// ---------- Persistence ----------

// saveLinkIcon writes the icon for one row. The UPDATE is keyed on the row's URL:
// if the URL was rewritten while the icon was being fetched, this answer belongs
// to a page that is no longer on the row and must be dropped. The row must also
// still be a published link at write time: a row deleted or turned into a
// pending submission while the fetch was in flight must not collect an icon
// (pending rows never get icon resolution — see iconCandidates — and a
// deleted row's icon would resurrect with it if it were ever restored).
func (a *App) saveLinkIcon(linkID int, storedURL, iconURL string) {
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IconUrl" = ?, "IconAt" = ? WHERE "Id" = ? AND "Url" = ? AND "IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1`),
		iconURL, a.db.now(), linkID, storedURL); err != nil {
		a.logf("保存站点图标失败（#%d）：%v", linkID, err)
	}
}

// refreshLinkIcon resolves the icon in the background. Saving a link must never
// wait for another site's HTTP response, so the request returns as soon as the
// row is committed; the list picks the icon up on its next load (or from the
// short polling the page does right after a save).
func (a *App) refreshLinkIcon(linkID int, storedURL string) {
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				a.logf("站点图标解析异常（#%d）：%v", linkID, rec)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), iconFetchTimeout+2*time.Second)
		defer cancel()
		res := a.resolveSiteIcon(ctx, storedURL)
		a.saveLinkIcon(linkID, storedURL, res.URL)
	}()
}

// sameSite reports whether two stored link values point at the same host. A
// multi-line URL field is compared by its first line, which is the address the
// row links to. Used to decide whether an existing icon is still valid after an
// edit: same host → keep it (and skip the extra request), different host → the
// old favicon belongs to another site and must be cleared.
func sameSite(oldURL, newURL string) bool {
	oldDomain := strings.ToLower(extractDomain(extractFirstURL(oldURL)))
	newDomain := strings.ToLower(extractDomain(extractFirstURL(newURL)))
	if oldDomain == "" || newDomain == "" {
		return false
	}
	return oldDomain == newDomain
}

// ---------- Backfill job ----------

// IconJobStatus is the progress payload of a 补图标 run (same shape as the link
// check job so the page can render it with the same progress strip).
type IconJobStatus struct {
	Running         bool    `json:"running"`
	Scope           string  `json:"scope"`
	Total           int     `json:"total"`
	Done            int     `json:"done"`
	Ok              int     `json:"ok"`
	Failed          int     `json:"failed"`
	Message         string  `json:"message"`
	StartedAt       *string `json:"startedAt"`
	FinishedAt      *string `json:"finishedAt"`
	CancelRequested bool    `json:"cancelRequested"`
}

type iconJob struct {
	mu     sync.Mutex
	status IconJobStatus
	cancel bool
}

var globalIconJob = &iconJob{}

func (j *iconJob) snapshot() IconJobStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.status
}

func (j *iconJob) start(scope string, total int) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.status.Running {
		return false
	}
	now := isoTime(time.Now())
	j.status = IconJobStatus{Running: true, Scope: scope, Total: total, Message: "补图标中…", StartedAt: &now}
	j.cancel = false
	return true
}

func (j *iconJob) requestCancel() bool {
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

func (j *iconJob) update(fn func(*IconJobStatus)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	fn(&j.status)
}

func (j *iconJob) isCancelled() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.cancel
}

type iconTarget struct {
	ID  int
	URL string
}

// iconCandidates picks the rows a run will resolve. Rows that already carry an
// icon are skipped, so pressing 补图标 twice only retries the misses; among the
// misses, the least recently attempted come first.
// excludeHidden distinguishes a fresh manual backfill (true: no new
// processing for site-hidden libraries) from the import tail (false: the
// import already started, so its icon resolution finishes even if the
// library was hidden mid-import — 2B).
func (a *App) iconCandidates(ids []int, scope string, limit int, excludeHidden bool) ([]iconTarget, error) {
	if limit <= 0 || limit > iconMaxPerRun {
		limit = iconMaxPerRun
	}
	// Pending-review submissions never get icon resolution (explicit
	// selection included): their rows are not published links yet.
	condition := `"IsDeleted" = ` + a.db.False() + ` AND "SubmissionState" <> 1 AND COALESCE("IconUrl", '') = ''`
	if excludeHidden {
		condition += ` AND ` + a.db.siteVisibleLinkCond(`"Links"`)
	}
	args := []any{}
	order := fmt.Sprintf(` ORDER BY CASE WHEN "IconAt" IS NULL THEN 0 ELSE 1 END, "IconAt", "SortOrder" LIMIT %d`, limit)
	if scope == "selected" {
		if len(ids) == 0 {
			return nil, errors.New("请先勾选要补图标的链接")
		}
		// Dedup and cap BEFORE building the IN list: limit ≤ iconMaxPerRun
		// (400) keeps placeholders under maxINChunk, and duplicates or
		// invalid ids must not eat the budget of real selections.
		seenIDs := make(map[int]bool, len(ids))
		unique := make([]int, 0, min(len(ids), limit))
		for _, id := range ids {
			if id <= 0 || seenIDs[id] {
				continue
			}
			seenIDs[id] = true
			unique = append(unique, id)
			if len(unique) >= limit {
				break
			}
		}
		ids = unique
		if len(ids) == 0 {
			return nil, errors.New("请先勾选要补图标的链接")
		}
		args = append(args, intsToArgs(ids)...)
		condition += ` AND "Id" IN (` + placeholders(len(ids)) + `)`
		// Explicit selection keeps the user's own order instead of the retry order.
		order = ` ORDER BY "SortOrder", "Id"` + fmt.Sprintf(` LIMIT %d`, limit)
	}
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id", "Url" FROM "Links" WHERE `+condition+order), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []iconTarget
	for rows.Next() {
		var t iconTarget
		if err := rows.Scan(&t.ID, &t.URL); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (a *App) startIconRun(targets []iconTarget, scope string) bool {
	if !globalIconJob.start(scope, len(targets)) {
		return false
	}
	go a.runIconJob(targets, scope)
	return true
}

// iconPending holds icon targets queued while a run is in progress (P2-3):
// imports flush every 500 rows while a run takes a while, so without a
// queue every batch after the first was silently dropped. Queued targets
// are drained by the finishing run, one iconMaxPerRun batch at a time.
// iconPendingIDs dedups by link id, so the same row is never queued twice.
// iconPendingMax bounds the queue: imports can flush 500 rows at a time
// for as long as a run lasts, and an unbounded queue would retain every
// target (and its URL string) until the run drains. Overflow targets are
// dropped — their rows keep the placeholder and the next manual 补图标
// run picks them up — and counted so callers can log the loss.
const iconPendingMax = 20000

var (
	iconPendingMu      sync.Mutex
	iconPending        []iconTarget
	iconPendingIDs     = map[int]bool{}
	iconPendingDropped int // cumulative overflow drops, for logging/tests
)

func iconPendingLen() int {
	iconPendingMu.Lock()
	defer iconPendingMu.Unlock()
	return len(iconPending)
}

// enqueueIcons queues targets up to iconPendingMax and returns how many
// were dropped for overflow (duplicates are not drops). Callers log the
// dropped count so a saturated queue is visible instead of silent.
func enqueueIcons(targets []iconTarget) (dropped int) {
	iconPendingMu.Lock()
	defer iconPendingMu.Unlock()
	for _, t := range targets {
		if iconPendingIDs[t.ID] {
			continue
		}
		if len(iconPending) >= iconPendingMax {
			dropped++
			iconPendingDropped++
			continue
		}
		iconPendingIDs[t.ID] = true
		iconPending = append(iconPending, t)
	}
	return dropped
}

func iconPendingDroppedCount() int {
	iconPendingMu.Lock()
	defer iconPendingMu.Unlock()
	return iconPendingDropped
}

func dequeueIcons(limit int) []iconTarget {
	iconPendingMu.Lock()
	defer iconPendingMu.Unlock()
	if len(iconPending) == 0 {
		return nil
	}
	n := min(len(iconPending), limit)
	out := iconPending[:n]
	iconPending = append([]iconTarget(nil), iconPending[n:]...)
	for _, t := range out {
		delete(iconPendingIDs, t.ID)
	}
	return out
}

// startIconsForIDs resolves icons for freshly imported rows, right after the import
// commits. It is asynchronous like the manual backfill, so the import response is
// not delayed; when a run is already in progress the rows queue up instead of
// being dropped (P2-3, L8), and the finishing run drains the queue. The
// candidate list is resolved in iconMaxPerRun chunks (M2): a 500-row flush
// must not lose its tail to the per-run cap.
func (a *App) startIconsForIDs(ids []int) {
	if len(ids) == 0 {
		return
	}
	for start := 0; start < len(ids); start += iconMaxPerRun {
		end := min(start+iconMaxPerRun, len(ids))
		targets, err := a.iconCandidates(ids[start:end], "selected", iconMaxPerRun, false)
		if err != nil {
			a.logf("导入后补图标跳过：%v", err)
			continue
		}
		if len(targets) == 0 {
			continue
		}
		if !a.startIconRun(targets, "import") {
			dropped := enqueueIcons(targets)
			if dropped > 0 {
				a.logf("补图标任务进行中，%d 条已排队，%d 条因队列已满（上限 %d）被丢弃，可稍后手动补图标", len(targets)-dropped, dropped, iconPendingMax)
			} else {
				a.logf("补图标任务进行中，%d 条已排队", len(targets))
			}
		}
	}
}

func (a *App) runIconJob(targets []iconTarget, scope string) {
	defer func() {
		if rec := recover(); rec != nil {
			globalIconJob.update(func(s *IconJobStatus) {
				s.Running = false
				s.Message = fmt.Sprintf("补图标异常：%v", rec)
				now := isoTime(time.Now())
				s.FinishedAt = &now
			})
		}
	}()

	var (
		mu                sync.Mutex
		done, okCnt, fail int
	)
	runBounded(targets, iconWorkers, globalIconJob.isCancelled, func(t iconTarget) {
		ctx, cancel := context.WithTimeout(context.Background(), iconFetchTimeout+2*time.Second)
		defer cancel()
		res := a.resolveSiteIcon(ctx, t.URL)
		// Failures are written too: IconAt then rotates this row behind the
		// never-attempted ones on the next run.
		a.saveLinkIcon(t.ID, t.URL, res.URL)

		mu.Lock()
		done++
		if res.ok() {
			okCnt++
		} else {
			fail++
		}
		n, good, bad := done, okCnt, fail
		mu.Unlock()
		globalIconJob.update(func(s *IconJobStatus) {
			s.Done, s.Ok, s.Failed = n, good, bad
		})
	})

	cancelled := globalIconJob.isCancelled()
	message := fmt.Sprintf("补图标完成：%d 条，成功 %d，失败 %d", done, okCnt, fail)
	if cancelled {
		message = fmt.Sprintf("已取消：处理 %d 条，成功 %d", done, okCnt)
	}
	now := isoTime(time.Now())
	globalIconJob.update(func(s *IconJobStatus) {
		s.Running = false
		s.Message = message
		s.FinishedAt = &now
	})
	a.logf("补图标任务结束 scope=%s：%s", scope, message)
	// Drain the queue (P2-3): imports enqueue while a run is in progress;
	// the finishing run starts the next batch. If starting fails (a manual
	// run grabbed the slot in between), the targets go back in the queue.
	if next := dequeueIcons(iconMaxPerRun); len(next) > 0 {
		// Queued targets are import tails that already started: drain
		// without re-screening for site-hidden (2B), only dropping rows
		// deleted or icon-resolved in the meantime.
		ids := make([]int, 0, len(next))
		for _, t := range next {
			ids = append(ids, t.ID)
		}
		fresh, err := a.iconCandidates(ids, "selected", iconMaxPerRun, false)
		if err != nil {
			a.logf("排队补图标复筛失败：%v", err)
		} else if len(fresh) > 0 && !a.startIconRun(fresh, "import") {
			if dropped := enqueueIcons(fresh); dropped > 0 {
				a.logf("排队补图标重新入队时丢弃 %d 条（队列已满，上限 %d）", dropped, iconPendingMax)
			}
		}
	}
}

// ---------- Lookup ----------

// iconLookupDto is the minimal row the list page needs to swap a placeholder for
// a freshly resolved favicon.
type iconLookupDto struct {
	ID      int    `json:"id"`
	IconURL string `json:"iconUrl"`
}

// linkIconsByIDs returns the icons of the given links (missing ones included with
// an empty iconUrl, so the caller knows the attempt has not landed yet).
func (a *App) linkIconsByIDs(ids []int) ([]iconLookupDto, error) {
	out := []iconLookupDto{}
	if len(ids) == 0 {
		return out, nil
	}
	if len(ids) > iconLookupMax {
		ids = ids[:iconLookupMax]
	}
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id", COALESCE("IconUrl", '') FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "SubmissionState" <> 1 AND `+a.db.siteVisibleLinkCond(`"Links"`)+` AND "Id" IN (`+placeholders(len(ids))+`)`), intsToArgs(ids)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var it iconLookupDto
		if err := rows.Scan(&it.ID, &it.IconURL); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}
