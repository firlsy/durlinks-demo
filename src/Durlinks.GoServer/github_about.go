package main

import (
	"context"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// GitHub repo "About" lookup.
//
// The model has no internet access. A bare https://github.com/owner/repo link is
// therefore little more than a domain to it: when the title is a free-form name,
// enrichment used to answer "无法确认这是什么资源". The repository About (the
// description the author writes above the file list) is the single most reliable
// statement of what a repo does, so we fetch it first and make it the primary
// source for the summary.

// githubAPIBase / githubHTMLBase are variables so tests can point them at a
// local httptest server.
var (
	githubAPIBase  = "https://api.github.com"
	githubHTMLBase = "https://github.com"

	// githubHTTPClient reuses the SSRF-hardened public egress client (https only,
	// every resolved address must be public, redirects re-validated).
	githubHTTPClient = publicHTTPClient()
)

// githubToken returns an optional personal access token. Without one the public
// API allows 60 requests/hour per IP; the About cache plus the HTML fallback
// keep batch enrichment usable, and a token lifts the limit to 5000/hour.
func githubToken() string { return strings.TrimSpace(os.Getenv("DURLINKS_GITHUB_TOKEN")) }

// githubRepoRef identifies github.com/{owner}/{repo}.
type githubRepoRef struct {
	Owner string
	Repo  string
}

func (r githubRepoRef) FullName() string { return r.Owner + "/" + r.Repo }

func (r githubRepoRef) apiURL() string {
	return githubAPIBase + "/repos/" + url.PathEscape(r.Owner) + "/" + url.PathEscape(r.Repo)
}

func (r githubRepoRef) htmlURL() string {
	return githubHTMLBase + "/" + url.PathEscape(r.Owner) + "/" + url.PathEscape(r.Repo)
}

// githubAbout is the subset of repository metadata used for summaries and tags.
type githubAbout struct {
	FullName    string
	Description string
	Topics      []string
	Language    string
	Homepage    string
	Stars       int
	Archived    bool
	Fork        bool
	License     string
}

// githubReservedOwners lists first path segments that are GitHub features rather
// than user/org names, e.g. github.com/topics/... or github.com/settings/...
var githubReservedOwners = map[string]bool{
	"about": true, "account": true, "apps": true, "blog": true, "codespaces": true,
	"collections": true, "contact": true, "copilot": true, "customer-stories": true,
	"dashboard": true, "discussions": true, "enterprise": true, "events": true,
	"explore": true, "features": true, "git-guides": true, "home": true, "issues": true,
	"join": true, "login": true, "logout": true, "marketplace": true, "mobile": true,
	"new": true, "notifications": true, "organizations": true, "orgs": true,
	"pricing": true, "pulls": true, "readme": true, "resources": true, "search": true,
	"security": true, "settings": true, "site": true, "sitemap": true, "solutions": true,
	"sponsors": true, "stars": true, "team": true, "topics": true, "trending": true,
	"users": true, "watching": true,
}

var githubNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// parseGitHubRepo accepts the URL shapes that actually appear in links:
// https://github.com/o/r, http://github.com/o/r, github.com/o/r,
// www.github.com/o/r, .../o/r.git, .../o/r/tree/main, with query/fragment.
func parseGitHubRepo(raw string) (githubRepoRef, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return githubRepoRef{}, false
	}
	// Links are often stored without a scheme; url.Parse would read the whole
	// string as a path and lose the host.
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return githubRepoRef{}, false
	}
	host := strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
	if host != "github.com" {
		return githubRepoRef{}, false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 {
		return githubRepoRef{}, false
	}
	owner := strings.TrimSpace(parts[0])
	repo := strings.TrimSuffix(strings.TrimSpace(parts[1]), ".git")
	// /owner/repo/issues etc. are still that repo; deeper paths just stop at repo.
	if githubReservedOwners[strings.ToLower(owner)] {
		return githubRepoRef{}, false
	}
	if !githubNameRe.MatchString(owner) || !githubNameRe.MatchString(repo) {
		return githubRepoRef{}, false
	}
	return githubRepoRef{Owner: owner, Repo: repo}, true
}

// ---------- short-lived cache ----------

type githubCacheItem struct {
	about *githubAbout
	until time.Time
}

var githubAboutCache = struct {
	sync.Mutex
	m map[string]githubCacheItem
}{m: map[string]githubCacheItem{}}

const (
	githubCacheHitTTL  = 30 * time.Minute
	githubCacheMissTTL = 5 * time.Minute
	githubCacheMax     = 512
)

func githubCacheGet(key string) (*githubAbout, bool) {
	githubAboutCache.Lock()
	defer githubAboutCache.Unlock()
	it, ok := githubAboutCache.m[key]
	if !ok || time.Now().After(it.until) {
		return nil, false
	}
	return it.about, true
}

func githubCachePut(key string, about *githubAbout) {
	githubAboutCache.Lock()
	defer githubAboutCache.Unlock()
	ttl := githubCacheHitTTL
	if about == nil {
		ttl = githubCacheMissTTL
	}
	if len(githubAboutCache.m) >= githubCacheMax {
		now := time.Now()
		for k, v := range githubAboutCache.m {
			if now.After(v.until) {
				delete(githubAboutCache.m, k)
			}
		}
		if len(githubAboutCache.m) >= githubCacheMax {
			githubAboutCache.m = map[string]githubCacheItem{}
		}
	}
	githubAboutCache.m[key] = githubCacheItem{about: about, until: time.Now().Add(ttl)}
}

// githubAboutFor looks up the About of the first GitHub repo referenced by a
// link. Returns nil for non-GitHub links, missing repos and network failures —
// callers must treat it as optional context, never as a hard dependency.
func (a *App) githubAboutFor(ctx context.Context, rawURL string) *githubAbout {
	ref, ok := parseGitHubRepo(rawURL)
	if !ok {
		return nil
	}
	key := strings.ToLower(ref.FullName())
	if about, ok := githubCacheGet(key); ok {
		return about
	}
	about := a.fetchGitHubAbout(ctx, ref)
	githubCachePut(key, about)
	return about
}

// githubGate stops hammering the public API after it reports rate limiting:
// without a token the budget is 60 requests/hour, and a 100-line import would
// otherwise spend a timeout per line for nothing.
var githubGate struct {
	mu           sync.Mutex
	blockedUntil time.Time
}

func githubBlocked() bool {
	githubGate.mu.Lock()
	defer githubGate.mu.Unlock()
	return time.Now().Before(githubGate.blockedUntil)
}

func githubBlockFor(d time.Duration) {
	githubGate.mu.Lock()
	defer githubGate.mu.Unlock()
	until := time.Now().Add(d)
	if until.After(githubGate.blockedUntil) {
		githubGate.blockedUntil = until
	}
}

// Network failures (no route, DNS, TLS) are remembered too: on a server that
// cannot reach GitHub at all, every link would otherwise pay the full timeout.
// Three consecutive failures pause lookups for five minutes, then probe again.
var githubFailures struct {
	mu    sync.Mutex
	count int
	until time.Time
}

func githubNoteResult(reachable bool) {
	githubFailures.mu.Lock()
	defer githubFailures.mu.Unlock()
	if reachable {
		githubFailures.count = 0
		githubFailures.until = time.Time{}
		return
	}
	githubFailures.count++
	if githubFailures.count >= 3 {
		githubFailures.until = time.Now().Add(5 * time.Minute)
	}
}

func githubBackoffActive() bool {
	githubFailures.mu.Lock()
	defer githubFailures.mu.Unlock()
	if githubFailures.until.IsZero() {
		return false
	}
	if time.Now().After(githubFailures.until) {
		githubFailures.count = 0
		githubFailures.until = time.Time{}
		return false
	}
	return true
}

func (a *App) fetchGitHubAbout(ctx context.Context, ref githubRepoRef) *githubAbout {
	if githubBlocked() || githubBackoffActive() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ref.apiURL(), nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "durlinks/1.0")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token := githubToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := githubHTTPClient.Do(req)
	if err != nil {
		githubNoteResult(false)
		a.logf("GitHub 仓库信息获取失败（%s）：%v", ref.FullName(), err)
		return nil
	}
	defer resp.Body.Close()
	githubNoteResult(true)

	switch resp.StatusCode {
	case http.StatusOK:
		var d struct {
			FullName    string   `json:"full_name"`
			Description string   `json:"description"`
			Topics      []string `json:"topics"`
			Language    string   `json:"language"`
			Homepage    string   `json:"homepage"`
			Stars       int      `json:"stargazers_count"`
			Archived    bool     `json:"archived"`
			Fork        bool     `json:"fork"`
			License     *struct {
				SpdxID string `json:"spdx_id"`
			} `json:"license"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d); err != nil {
			a.logf("GitHub 仓库信息解析失败（%s）：%v", ref.FullName(), err)
			return nil
		}
		about := &githubAbout{
			FullName:    nz(strings.TrimSpace(d.FullName), ref.FullName()),
			Description: cleanGitHubDescription(d.Description),
			Topics:      cleanTopics(d.Topics, 8),
			Language:    strings.TrimSpace(d.Language),
			Homepage:    strings.TrimSpace(d.Homepage),
			Stars:       d.Stars,
			Archived:    d.Archived,
			Fork:        d.Fork,
		}
		if d.License != nil {
			about.License = strings.TrimSpace(d.License.SpdxID)
		}
		if about.Description == "" && len(about.Topics) == 0 && about.Language == "" {
			// Nothing usable; treat as a miss so we do not burn cache space.
			return nil
		}
		return about
	case http.StatusNotFound:
		// Private, deleted, or a path that is not a repo (issues page, gist, ...).
		return nil
	case http.StatusForbidden, http.StatusTooManyRequests:
		// Public API rate limit. The repository page carries the same About in its
		// meta description, so fall back to scraping it once, then stop calling the
		// API for a while so a large batch does not wait on timeouts.
		a.logf("GitHub API 限流（%s），改用页面摘要", ref.FullName())
		about := a.fetchGitHubHTMLAbout(ctx, ref)
		githubBlockFor(10 * time.Minute)
		return about
	default:
		a.logf("GitHub 仓库信息获取失败（%s）：HTTP %d", ref.FullName(), resp.StatusCode)
		return nil
	}
}

var (
	githubMetaTagRe     = regexp.MustCompile(`(?is)<meta\s+[^>]*>`)
	githubMetaNameRe    = regexp.MustCompile(`(?is)(?:name|property)\s*=\s*["']([^"']+)["']`)
	githubMetaContentRe = regexp.MustCompile(`(?is)content\s*=\s*["']([^"']*)["']`)
	githubTopicRe       = regexp.MustCompile(`(?is)<a[^>]+class="[^"]*topic-tag[^"]*"[^>]*>\s*([^<]+?)\s*</a>`)
	// "GTA6 PC移植版. Contribute to owner/repo development by creating an account on GitHub."
	githubContributeRe = regexp.MustCompile(`(?is)\.?\s*Contribute to .*?development by creating an account on GitHub\.?\s*$`)
)

// fetchGitHubHTMLAbout reads the repository page's meta description. Used only
// when the API is rate-limited; failures are silent and non-fatal.
func (a *App) fetchGitHubHTMLAbout(ctx context.Context, ref githubRepoRef) *githubAbout {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ref.htmlURL(), nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; durlinks/1.0)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")

	resp, err := githubHTTPClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil
	}
	desc := parseGitHubMetaDescription(string(body))
	if desc == "" {
		return nil
	}
	return &githubAbout{
		FullName:    ref.FullName(),
		Description: desc,
		Topics:      parseGitHubTopics(string(body)),
	}
}

// parseGitHubMetaDescription extracts and cleans the About text from a repo
// page's <meta name="description"> or og:description tag.
func parseGitHubMetaDescription(page string) string {
	for _, tag := range githubMetaTagRe.FindAllString(page, 32) {
		nm := githubMetaNameRe.FindStringSubmatch(tag)
		if len(nm) < 2 {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(nm[1]))
		if name != "description" && name != "og:description" {
			continue
		}
		cm := githubMetaContentRe.FindStringSubmatch(tag)
		if len(cm) < 2 {
			continue
		}
		if d := cleanGitHubDescription(html.UnescapeString(cm[1])); d != "" {
			return d
		}
	}
	return ""
}

func parseGitHubTopics(page string) []string {
	var out []string
	for _, m := range githubTopicRe.FindAllStringSubmatch(page, 12) {
		if len(m) < 2 {
			continue
		}
		if t := strings.TrimSpace(html.UnescapeString(m[1])); t != "" {
			out = append(out, t)
		}
	}
	return cleanTopics(out, 8)
}

// cleanGitHubDescription trims the boilerplate GitHub appends to meta
// descriptions and collapses whitespace.
func cleanGitHubDescription(s string) string {
	s = html.UnescapeString(strings.TrimSpace(s))
	s = githubContributeRe.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(s), " ")
	s = strings.Trim(s, " \t\r\n.-–—|")
	return s
}

func cleanTopics(in []string, max int) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		t := strings.TrimSpace(raw)
		if t == "" || len([]rune(t)) > 40 || seen[strings.ToLower(t)] {
			continue
		}
		seen[strings.ToLower(t)] = true
		out = append(out, t)
		if max > 0 && len(out) >= max {
			break
		}
	}
	return out
}

// githubAboutContext renders the About block injected into LLM prompts.
func githubAboutContext(about *githubAbout) string {
	if about == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nGitHub 仓库信息（About 由仓库作者填写，是判断用途最可靠的依据，摘要必须优先采用）：\n")
	b.WriteString("仓库：")
	b.WriteString(about.FullName)
	b.WriteString("\nAbout：")
	if about.Description != "" {
		b.WriteString(about.Description)
	} else {
		b.WriteString("（仓库未填写 About）")
	}
	if len(about.Topics) > 0 {
		b.WriteString("\n主题：")
		b.WriteString(strings.Join(about.Topics, "、"))
	}
	if about.Language != "" {
		b.WriteString("\n主要语言：")
		b.WriteString(about.Language)
	}
	if about.Archived {
		b.WriteString("\n状态：仓库已归档")
	}
	b.WriteString("\n")
	return b.String()
}

// githubAboutSummary is the deterministic fallback when the model is unable to
// produce a usable sentence: the About text itself becomes the summary.
func githubAboutSummary(about *githubAbout) string {
	if about == nil {
		return ""
	}
	return truncateRunes(about.Description, 120)
}

// githubRepoBlurb covers repositories that never filled in an About: at least
// name the language / topics instead of leaving the summary blank.
// RepoName returns the repository part of "owner/repo", used as the title when
// the model fails but the About is available.
func (g *githubAbout) RepoName() string {
	if g == nil {
		return ""
	}
	if i := strings.LastIndex(g.FullName, "/"); i >= 0 && i+1 < len(g.FullName) {
		return g.FullName[i+1:]
	}
	return g.FullName
}

func githubRepoBlurb(about *githubAbout) string {
	if about == nil {
		return ""
	}
	if s := githubAboutSummary(about); s != "" {
		return s
	}
	head := "GitHub 开源仓库"
	if about.Language != "" {
		head += "（" + about.Language + "）"
	}
	if len(about.Topics) > 0 {
		topics := about.Topics
		if len(topics) > 3 {
			topics = topics[:3]
		}
		return head + "，主题：" + strings.Join(topics, "、")
	}
	return head
}

// weakSummary reports summaries that carry no information: refusals, "unknown",
// a sentence too short to describe anything, or text that merely describes a
// security-verification page (which is anti-bot chrome, not site content).
func weakSummary(s string) bool {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) < 6 {
		return true
	}
	l := strings.ToLower(s)
	for _, w := range []string{
		"无法确认", "无法识别", "无法确定", "无法判断", "无法获取", "无法访问",
		"未知", "不清楚", "暂无信息", "没有足够", "信息不足", "无法得知",
		"这是一个github项目", "这是一个开源项目", "一个github仓库", "github上的项目",
		"安全验证", "安全检测", "人机验证", "验证码",
		"just a moment", "checking your browser", "verify you are human",
	} {
		if strings.Contains(l, w) {
			return true
		}
	}
	return false
}

func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	cut := strings.TrimSpace(string(r[:max]))
	return cut + "…"
}
