package main

import (
	"bytes"
	"context"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/html/charset"
)

// pageMeta is the readable part of a public web page's <head>: the site itself
// tells the model what the link is far more reliably than a bare domain does.
// A pasted "https://www.kuakeq.com" used to come back as an empty row because
// the model only saw the domain; the page's own <title>/description fixes that.
type pageMeta struct {
	Title       string
	SiteName    string
	Description string
	Keywords    string
	Heading     string
}

func (m *pageMeta) usable() bool {
	return m != nil && (m.Title != "" || m.Description != "" || m.Keywords != "" || m.Heading != "")
}

// verificationStrongPhrases mark an anti-bot / security-check page wherever they
// appear: a page titled "安全验证" is not the site's real content, and feeding
// it to the model produces rows that describe the challenge instead of the site.
var verificationStrongPhrases = []string{
	"安全验证", "安全检测", "安全检查", "安全确认", "人机验证", "访问验证",
	"滑动验证", "风险验证", "异常验证", "环境异常", "完成验证",
	"just a moment", "attention required", "checking your browser",
	"checking if the site connection is secure", "verify you are human",
	"verify you're human", "verification successful", "one more step",
	"are you a robot", "请稍候", "正在验证", "访问受限",
}

// verificationVendorPhrases only count in the short fields (title / site name /
// heading): a long description mentioning Cloudflare can be a normal article,
// but a title reading "Cloudflare" or "验证码" is a challenge page.
var verificationVendorPhrases = []string{
	"cloudflare", "ddos-guard", "incapsula", "sucuri", "perimeterx",
	"datadome", "akamai", "imperva", "阿里云盾", "瑞数", "腾讯防水墙",
	"验证码", "captcha",
}

// isSecurityVerification reports a page that is an anti-bot challenge rather
// than the site's own content (Cloudflare interstitial, WAF block, captcha).
// Callers must drop such pages: the model has nothing real to read there.
func (m *pageMeta) isSecurityVerification() bool {
	if m == nil {
		return false
	}
	short := strings.ToLower(m.Title + " " + m.SiteName + " " + m.Heading)
	all := short + " " + strings.ToLower(m.Description+" "+m.Keywords)
	for _, p := range verificationStrongPhrases {
		if strings.Contains(all, p) {
			return true
		}
	}
	for _, p := range verificationVendorPhrases {
		if strings.Contains(short, p) {
			return true
		}
	}
	return false
}

// looksLikeVerificationText reports text that describes an anti-bot challenge
// rather than real site content. Model output fields are short, so both phrase
// sets apply anywhere in the text; used to keep stored rows clean even when
// the model answers with the verification page's own wording.
func looksLikeVerificationText(s string) bool {
	if s == "" {
		return false
	}
	l := strings.ToLower(s)
	for _, p := range verificationStrongPhrases {
		if strings.Contains(l, p) {
			return true
		}
	}
	for _, p := range verificationVendorPhrases {
		if strings.Contains(l, p) {
			return true
		}
	}
	return false
}

// downloadInterstitialPhrases mark a download-trigger page ("Thanks for
// downloading…"): the click starts a file download and the page itself says
// nothing about what the file is. Feeding it to the model produces rows
// titled "Thanks for downloading" with no platform or type — the URL's own
// path and parameters (dv=win, build=stable) carry the real information, so
// recognition must infer from the URL instead. Phrases are deliberately
// specific: a normal product page titled "Download Visual Studio Code" is
// real content and must not match. Like the verification phrases, they are
// layered: strong phrases match anywhere, weak ones only in the short
// fields — a download-manager product page whose description mentions
// 正在下载 is real content, not a thank-you page.
var downloadInterstitialStrong = []string{
	"thanks for downloading", "thank you for downloading",
	"下载即将开始", "download will begin", "download will start",
	"if your download", "如果下载没有", "若下载未",
}

var downloadInterstitialWeak = []string{
	"感谢下载", "谢谢下载", "正在为您下载", "正在下载", "下载马上开始",
	"your download",
}

// isDownloadInterstitial reports a download-trigger page rather than content
// about the link. Callers drop such pages and let the model infer from the
// URL itself, the same way verification pages are dropped.
func (m *pageMeta) isDownloadInterstitial() bool {
	if m == nil {
		return false
	}
	short := strings.ToLower(m.Title + " " + m.SiteName + " " + m.Heading)
	all := short + " " + strings.ToLower(m.Description)
	for _, p := range downloadInterstitialStrong {
		if strings.Contains(all, p) {
			return true
		}
	}
	for _, p := range downloadInterstitialWeak {
		if strings.Contains(short, p) {
			return true
		}
	}
	return false
}

// looksLikeInterstitialText reports model output that echoes a download
// thank-you page; such wording must never reach a stored row. Titles are
// short, so both phrase sets apply; summaries only get the strong set — a
// real summary may legitimately mention 正在下载.
func looksLikeInterstitialText(s string, summary bool) bool {
	if s == "" {
		return false
	}
	l := strings.ToLower(s)
	for _, p := range downloadInterstitialStrong {
		if strings.Contains(l, p) {
			return true
		}
	}
	if summary {
		return false
	}
	for _, p := range downloadInterstitialWeak {
		if strings.Contains(l, p) {
			return true
		}
	}
	return false
}

var (
	pageTitleRe    = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	pageMetaTagRe  = regexp.MustCompile(`(?is)<meta\s+[^>]*>`)
	pageMetaKeyRe  = regexp.MustCompile(`(?is)(?:name|property|itemprop)\s*=\s*["']([^"']+)["']`)
	pageMetaValRe  = regexp.MustCompile(`(?is)content\s*=\s*["']([^"']*)["']`)
	pageH1Re       = regexp.MustCompile(`(?is)<h1[^>]*>(.*?)</h1>`)
	pageAnyTagRe   = regexp.MustCompile(`(?s)<[^>]+>`)
	pageSpaceRe    = regexp.MustCompile(`\s+`)
	pageMetaClient = pageFetchClient()
)

// cleanPageText unescapes entities, drops tags and collapses whitespace.
func cleanPageText(s string) string {
	s = pageAnyTagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	s = pageSpaceRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

// parsePageMeta pulls the first usable title/description/keywords and the first
// <h1> out of a page. Later tags never overwrite an earlier non-empty value, so
// the explicit description wins over og:description fallbacks.
func parsePageMeta(page string) pageMeta {
	var m pageMeta
	desc := map[string]string{}
	for _, tag := range pageMetaTagRe.FindAllString(page, 64) {
		km := pageMetaKeyRe.FindStringSubmatch(tag)
		if len(km) < 2 {
			continue
		}
		vm := pageMetaValRe.FindStringSubmatch(tag)
		if len(vm) < 2 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(km[1]))
		val := cleanPageText(vm[1])
		if val == "" {
			continue
		}
		switch key {
		case "description", "og:description", "twitter:description":
			desc[key] = val
		case "keywords":
			if m.Keywords == "" {
				m.Keywords = val
			}
		case "og:site_name", "application-name", "apple-mobile-web-app-title":
			if m.SiteName == "" {
				m.SiteName = val
			}
		case "og:title", "twitter:title":
			if m.Title == "" {
				m.Title = val
			}
		}
	}
	for _, key := range []string{"description", "og:description", "twitter:description"} {
		if v := desc[key]; v != "" {
			m.Description = v
			break
		}
	}
	if m.Title == "" {
		if t := pageTitleRe.FindStringSubmatch(page); len(t) > 1 {
			m.Title = cleanPageText(t[1])
		}
	}
	if h := pageH1Re.FindStringSubmatch(page); len(h) > 1 {
		m.Heading = cleanPageText(h[1])
	}
	m.Title = truncateRunes(m.Title, 160)
	m.SiteName = truncateRunes(m.SiteName, 80)
	m.Description = truncateRunes(m.Description, 300)
	m.Keywords = truncateRunes(m.Keywords, 200)
	m.Heading = truncateRunes(m.Heading, 120)
	return m
}

// fetchPageMeta GETs the page and reads its head. Only public hosts are
// reachable (dial-time IP check in pageFetchClient), the body is capped at
// 512KB, and any failure is silent: the model call still proceeds without it.
func (a *App) fetchPageMeta(ctx context.Context, rawURL string) *pageMeta {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return nil
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36 durlinks/1.0")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.6")

	resp, err := pageMetaClient.Do(req)
	if err != nil {
		a.logf("网页信息获取失败（%s）：%v", u.Host, err)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	if ct := strings.ToLower(resp.Header.Get("Content-Type")); ct != "" && !strings.Contains(ct, "html") {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return nil
	}
	// Chinese sites still ship GBK/GB18030 pages; without this the meta text
	// arrives as replacement characters and the model gets nothing usable.
	if decoded, derr := charset.NewReader(bytes.NewReader(body), resp.Header.Get("Content-Type")); derr == nil {
		if b2, rerr := io.ReadAll(io.LimitReader(decoded, 512<<10)); rerr == nil && len(b2) > 0 {
			body = b2
		}
	}
	m := parsePageMeta(string(body))
	if !m.usable() {
		return nil
	}
	return &m
}

// pageMetaCache keeps repeated hosts from being fetched once per line; an import
// of 100 links often points at the same site several times.
const pageMetaCacheMax = 1024

var pageMetaCache = newTTLCache[*pageMeta](pageMetaCacheMax, func(*pageMeta) time.Duration {
	return 20 * time.Minute
})

// pageMetaFor returns the cached page description, fetching it on first use.
func (a *App) pageMetaFor(ctx context.Context, rawURL string) *pageMeta {
	target := extractURL(rawURL)
	if target == "" {
		return nil
	}
	key := strings.ToLower(strings.TrimSuffix(target, "/"))
	if m, ok := pageMetaCache.Get(key); ok {
		return m
	}
	m := a.fetchPageMeta(ctx, target)
	pageMetaCache.Put(key, m)
	return m
}

// pageMetaContext renders the page info block for the recognition prompt.
func pageMetaContext(m *pageMeta) string {
	if !m.usable() {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n网页源码信息（抓取自该链接的页面）：\n")
	if m.Title != "" {
		b.WriteString("标题：" + m.Title + "\n")
	}
	if m.SiteName != "" {
		b.WriteString("站点名称：" + m.SiteName + "\n")
	}
	if m.Description != "" {
		b.WriteString("简介：" + m.Description + "\n")
	}
	if m.Keywords != "" {
		b.WriteString("关键词：" + m.Keywords + "\n")
	}
	if m.Heading != "" {
		b.WriteString("页面主标题：" + m.Heading + "\n")
	}
	return b.String()
}

// pageMetaBlurb is the fallback summary when the model fails or returns
// something useless (empty / "无法确认").
func pageMetaBlurb(m *pageMeta) string {
	if m == nil {
		return ""
	}
	if m.Description != "" {
		return m.Description
	}
	if m.Keywords != "" {
		return m.Keywords
	}
	return m.Heading
}

// weakTitle reports a title that carries no information: empty, or merely the
// domain the link points at ("kuakeq.com" / "www.kuakeq.com").
func weakTitle(title, rawURL string) bool {
	t := strings.ToLower(strings.TrimSpace(title))
	if t == "" {
		return true
	}
	d := strings.ToLower(extractDomain(extractURL(rawURL)))
	if d == "" {
		return false
	}
	return t == d || t == "www."+d || "www."+t == d
}
