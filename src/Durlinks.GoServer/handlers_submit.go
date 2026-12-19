package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// submitItem is one link within a submission (one draft row in the submission UI).
// Deliberately no MemoryPoint field: the memory point / internal note is
// admin-only (E round), a public submission must not be able to set it.
// A "memoryPoint" key in the payload is an unknown JSON field and is
// dropped by decodeJSON, so it reaches neither the row nor the raw
// snapshot; the admin fills it in during review editing instead
// (PUT /api/admin/links/{id}, which accepts pending rows).
type submitItem struct {
	LinkType    string   `json:"linkType"`
	Title       string   `json:"title"`
	URL         string   `json:"url"`
	GroupName   string   `json:"groupName"`
	Platform    string   `json:"platform"`
	Tags        []string `json:"tags"`
	Version     string   `json:"version"`
	Remark      string   `json:"remark"`
	SubLinks    []string `json:"subLinks"`
	ExtractCode string   `json:"extractCode"`
	ExpireAt    string   `json:"expireAt"`
}

// submitLinkRequest is the payload submitted by the client-side "投稿" dialog.
// The new version can carry 1-10 items per request; legacy single-item fields remain
// compatible so cached pages don't fail to submit.
type submitLinkRequest struct {
	LibraryID *int         `json:"libraryId"`
	Items     []submitItem `json:"items"`

	Title       string   `json:"title"`
	URL         string   `json:"url"`
	GroupName   string   `json:"groupName"`
	Platform    string   `json:"platform"`
	Tags        []string `json:"tags"`
	Summary     string   `json:"summary"`
	ExtractCode string   `json:"extractCode"`
	Version     string   `json:"version"`
	Remark      string   `json:"remark"`
	SubLinks    []string `json:"subLinks"`

	// Honeypot field: hidden with CSS, invisible to real users; bots fill it blindly and are silently dropped.
	Website string `json:"website"`
}

const (
	submitMaxBody   = 256 << 10
	submitMaxTags   = 10
	submitMaxTagLen = 24

	// submitErrInvalidURL marks a 400 whose cause is the submitted URL value
	// itself (empty, malformed, wrong scheme, overlong). The public frontend
	// redirects to the homepage on it instead of showing an inline error, so
	// every invalid-domain entry lands on "/" the same way. Only this class
	// carries the code; all other submission 400s stay code-less.
	submitErrInvalidURL = "invalid_url"

	// Free-text length caps are NOT re-declared here: they live in the shared
	// linkTextCaps table next to overlongText in handlers_links.go (admin
	// values — title 200, summary/remark 2000, group/platform 200 per atom,
	// version/extract/expire 100, URL 2000 bytes). Submission reads the same
	// numbers, so the two entries can never drift apart again.

	// At most 10 items per submission, and at most 10 submissions per IP per hour (whitelist is exempt from the count limit).
	submitMaxItemsPerBatch  = 10
	submitMaxBatchesPerHour = 10
	// At most 20 sub-links per item
	submitMaxSubLinks = 20
)

// Common netdisk domains: a hit auto-labels the link as "网盘", saving admins manual edits per entry.
var netdiskHosts = []string{
	"pan.baidu.com", "yun.baidu.com", "eyun.baidu.com",
	"aliyundrive.com", "alipan.com", "pan.quark.cn",
	"pan.xunlei.com", "cloud.189.cn", "caiyun.139.com",
	"115.com", "115cdn.com", "123pan.com", "123684.com",
	"weiyun.com", "mypikpak.com", "lanzou.com", "lanzoui.com",
	"lanzoux.com", "lanzouw.com", "jianguoyun.com", "ctfile.com",
}

var linkTypeWhitelist = []string{"下载直链", "普通网址", "网盘", "磁力"}

func isNetdiskHost(host string) bool {
	h := strings.ToLower(strings.TrimPrefix(host, "www."))
	for _, d := range netdiskHosts {
		if h == d || strings.HasSuffix(h, "."+d) {
			return true
		}
	}
	return false
}

// trustedProxy decides whether RemoteAddr is a source allowed to rewrite proxy headers.
// By default only BehindProxy=true with a loopback source is trusted; other proxies
// must be explicitly listed in TrustedProxies.
func (a *App) trustedProxy(r *http.Request) bool {
	if a.cfg == nil || !a.cfg.Security.BehindProxy {
		return false
	}
	ip := net.ParseIP(clientIP(r))
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	for _, raw := range a.cfg.Security.TrustedProxies {
		rule := strings.TrimSpace(raw)
		if rule == "" {
			continue
		}
		if strings.Contains(rule, "/") {
			if _, nw, err := net.ParseCIDR(rule); err == nil && nw.Contains(ip) {
				return true
			}
			continue
		}
		if p := net.ParseIP(rule); p != nil && p.Equal(ip) {
			return true
		}
	}
	return false
}

// realClientIP resolves the real client IP. X-Real-IP / X-Forwarded-For are read only
// from trusted proxies; direct connections or unknown proxies always use RemoteAddr,
// so LAN clients can't forge headers to bypass rate limiting and IP rules.
func (a *App) realClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return host
	}
	direct := ip.String()
	if !a.trustedProxy(r) {
		return direct
	}
	// CF-Connecting-IP first: Cloudflare overwrites it with the connecting
	// client, while X-Forwarded-For only appends — a client-supplied XFF
	// first entry would otherwise be taken as the real IP.
	if v := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); v != "" {
		if p := net.ParseIP(v); p != nil {
			return p.String()
		}
	}
	if v := strings.TrimSpace(r.Header.Get("X-Real-IP")); v != "" {
		if p := net.ParseIP(v); p != nil {
			return p.String()
		}
	}
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		first := strings.TrimSpace(strings.Split(v, ",")[0])
		if p := net.ParseIP(first); p != nil {
			return p.String()
		}
	}
	return direct
}

// parseLooseIPv4 parses inet_aton-style IPv4 forms (127.1, 2130706433,
// 0x7f000001, 0177.0.0.1) that net.ParseIP rejects but browsers and many
// resolvers still interpret as addresses. Returns nil for non-numeric hosts.
func parseLooseIPv4(host string) net.IP {
	parts := strings.Split(host, ".")
	if len(parts) > 4 {
		return nil
	}
	vals := make([]uint64, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			return nil
		}
		var v uint64
		var err error
		switch {
		case strings.HasPrefix(part, "0x") || strings.HasPrefix(part, "0X"):
			v, err = strconv.ParseUint(part[2:], 16, 64)
		case len(part) > 1 && part[0] == '0':
			v, err = strconv.ParseUint(part, 8, 64)
		default:
			v, err = strconv.ParseUint(part, 10, 64)
		}
		if err != nil {
			return nil
		}
		vals = append(vals, v)
	}
	// inet_aton: the last part absorbs the remaining bytes.
	n := len(vals)
	for i := 0; i < n-1; i++ {
		if vals[i] > 255 {
			return nil
		}
	}
	if vals[n-1] >= uint64(1)<<(8*(5-n)) {
		return nil
	}
	ip := make(net.IP, 4)
	for i := 0; i < n-1; i++ {
		ip[i] = byte(vals[i])
	}
	last := vals[n-1]
	for i := 3; i >= n-1; i-- {
		ip[i] = byte(last & 0xff)
		last >>= 8
	}
	return ip
}

// submitHostIsPrivate reports whether a submitted link host points at the
// server itself or the intranet: loopback/private/link-local/ULA/metadata
// literals (including loose IPv4 spellings) and localhost names. Public
// submissions must not plant links to internal addresses; the check/display
// paths would otherwise probe or expose them.
func submitHostIsPrivate(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		h == "metadata.google.internal" || h == "metadata.goog" {
		return true
	}
	ip := net.ParseIP(h)
	if ip == nil {
		ip = parseLooseIPv4(h)
	}
	if ip == nil {
		return false
	}
	if isForbiddenIP(ip) || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return true
	}
	if v6 := ip.To16(); v6 != nil && ip.To4() == nil && v6[0]&0xfe == 0xfc { // IPv6 ULA
		return true
	}
	return false
}

// normalizeSubmitURL completes the protocol and allows only http/https.
// Users habitually paste "pan.baidu.com/s/xxx"; add https:// here instead of erroring.
// Embedded credentials (userinfo) and private/loopback hosts are rejected:
// a public submission is displayed to every visitor and probed by the check
// tasks, so it must not carry credentials or point inside the network.
func normalizeSubmitURL(raw, lang string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New(tr(lang, "collectErrUrl"))
	}
	if len(s) > linkCapURLBytes {
		return "", errors.New(tr(lang, "collectErrTooLong"))
	}
	if !strings.Contains(s, "://") {
		s = "https://" + strings.TrimLeft(s, "/")
	}
	cleaned, err := sanitizeLinkURL(s)
	if err != nil {
		// sanitizeLinkURL is shared with the admin console (Chinese);
		// translate its one visitor-facing message here.
		if scheme, ok := strings.CutPrefix(err.Error(), "不允许的链接协议："); ok {
			return "", errors.New(trf(lang, "apiUrlSchemeFmt", strings.TrimSuffix(scheme, ":")))
		}
		return "", errors.New(tr(lang, "collectErrBadFormat"))
	}
	u, err := url.Parse(cleaned)
	if err != nil || u.Host == "" {
		return "", errors.New(tr(lang, "collectErrBadFormat"))
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", errors.New(tr(lang, "apiUrlScheme"))
	}
	if u.User != nil {
		return "", errors.New(tr(lang, "collectErrCred"))
	}
	host := u.Hostname()
	if submitHostIsPrivate(host) {
		return "", errors.New(tr(lang, "apiUrlPrivate"))
	}
	// A public host needs a dot (domain or IPv4); bare names and loose
	// single-number IPs are not accepted as public links.
	if !strings.Contains(host, ".") && net.ParseIP(host) == nil {
		return "", errors.New(tr(lang, "collectErrBadFormat"))
	}
	return u.String(), nil
}

// multiValue splits user input into comma-separated values (groups/platforms use this
// storage format in-app), deduplicating and capping the count; newlines also act as
// separators so multiple lines can be pasted at once.
//
// An atom over the shared cap is rejected with an error instead of silently
// truncated: the submitter must see that their text was too long.
func multiValue(raw string, maxItems int, lang string) (string, error) {
	raw = strings.ReplaceAll(raw, "，", ",")
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\n", ",")
	var out []string
	for _, part := range strings.Split(raw, ",") {
		v := strings.TrimSpace(part)
		if v == "" || containsFold(out, v) {
			continue
		}
		if utf8.RuneCountInString(v) > linkCapGroup {
			return "", errors.New(trf(lang, "apiMultiTooLongFmt", linkCapGroup))
		}
		out = append(out, v)
		if len(out) >= maxItems {
			break
		}
	}
	return strings.Join(out, ","), nil
}

// cleanTags normalizes tags: strips leading #, deduplicates, caps count and length; newlines / commas both separate.
//
// A tag over the cap is rejected with an error instead of silently truncated.
func cleanTags(raw []string, lang string) ([]string, error) {
	out := make([]string, 0, len(raw))
	for _, t := range raw {
		t = strings.ReplaceAll(t, "，", ",")
		for _, piece := range strings.FieldsFunc(t, func(r rune) bool {
			return r == ',' || r == '\n' || r == '\r' || r == ';' || r == '；'
		}) {
			v := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(piece), "#＃"))
			if v == "" || containsFold(out, v) {
				continue
			}
			if utf8.RuneCountInString(v) > submitMaxTagLen {
				return nil, errors.New(trf(lang, "apiTagTooLongFmt", submitMaxTagLen))
			}
			out = append(out, v)
			if len(out) >= submitMaxTags {
				return out, nil
			}
		}
	}
	return out, nil
}

// resolveLinkType accepts only whitelisted types; on empty or invalid values it auto-detects by domain.
func resolveLinkType(raw, linkURL string) string {
	v := strings.TrimSpace(raw)
	for _, t := range linkTypeWhitelist {
		if v == t {
			return v
		}
	}
	if u, err := url.Parse(linkURL); err == nil && isNetdiskHost(u.Hostname()) {
		return "网盘"
	}
	return "普通网址"
}

// cleanSubLinks deduplicates sub-links and auto-completes protocols, at most
// 20 items. Each entry goes through the same normalizeSubmitURL as the main
// link — exact http/https scheme, 2000-byte cap, no userinfo, no
// private/loopback host — so a sub-link cannot smuggle what the main link
// would be rejected for. Invalid entries are dropped, not fatal.
func cleanSubLinks(raw []string) []SubLinkDto {
	seen := map[string]bool{}
	out := make([]SubLinkDto, 0, len(raw))
	for _, s := range raw {
		for _, piece := range strings.FieldsFunc(s, func(r rune) bool {
			return r == '\n' || r == '\r' || r == ',' || r == ';' || r == '，' || r == '；'
		}) {
			u := strings.TrimSpace(piece)
			if u == "" {
				continue
			}
			cleaned, err := normalizeSubmitURL(u, langZhCN)
			if err != nil || cleaned == "" || seen[cleaned] {
				continue
			}
			seen[cleaned] = true
			out = append(out, SubLinkDto{URL: cleaned})
			if len(out) >= submitMaxSubLinks {
				return out
			}
		}
	}
	return out
}

// submitSkipped is a skipped entry (duplicate / invalid), returned to the frontend for display.
type submitSkipped struct {
	URL    string `json:"url"`
	Reason string `json:"reason"`
}

// handleSubmitLink POST /api/submit —— client-side submission.
// One submission carries 1-10 items and generates a submission ID (a Submissions batch);
// all items enter pending review with IsHidden=true.
func (a *App) handleSubmitLink(w http.ResponseWriter, r *http.Request) {
	lang := a.apiLang(r)
	if controls := a.loadFrontControls(); controls.MaintenanceEnabled {
		writeErr(w, http.StatusServiceUnavailable, tr(lang, "apiMaintSubmit"))
		return
	} else if !controls.SubmitEnabled {
		writeErr(w, http.StatusForbidden, tr(lang, "apiSubmitOff"))
		return
	}
	// Accept JSON only: cross-site forms can't send this Content-Type (it triggers a
	// preflight), which also blocks a batch of junk submissions.
	if ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))); !strings.HasPrefix(ct, "application/json") {
		writeErr(w, http.StatusUnsupportedMediaType, tr(lang, "apiBadFormat"))
		return
	}
	var req submitLinkRequest
	if err := decodeJSON(r, &req, submitMaxBody); err != nil {
		writeErr(w, http.StatusBadRequest, tr(lang, "apiUnparsable"))
		return
	}
	// Honeypot hit: give bots the illusion of success; nothing is written.
	if strings.TrimSpace(req.Website) != "" {
		writeOK(w, map[string]any{"id": 0, "code": "", "pending": true, "accepted": 0})
		return
	}

	items := req.Items
	if len(items) == 0 && strings.TrimSpace(req.Title) != "" {
		// Legacy single-item payload compatibility
		items = []submitItem{{
			Title: req.Title, URL: req.URL, GroupName: req.GroupName, Platform: req.Platform,
			Tags: req.Tags, Remark: req.Summary, ExtractCode: req.ExtractCode,
			Version: req.Version, SubLinks: req.SubLinks,
		}}
	}
	if len(items) == 0 {
		writeErr(w, http.StatusBadRequest, tr(lang, "apiNeedOne"))
		return
	}
	if len(items) > submitMaxItemsPerBatch {
		writeErr(w, http.StatusBadRequest, tr(lang, "apiTooMany"))
		return
	}

	ip := a.realClientIP(r)
	kind, _, err := a.ipRuleKind(ip)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if kind == IPRuleBlack {
		writeErr(w, http.StatusForbidden, tr(lang, "apiIPBlocked"))
		return
	}
	// Count limit is enforced inside the transaction; see the note after Begin below.

	// The target library must be visible on the web channel; submissions can't land in hidden libraries.
	libs, err := a.publicLibraries("web")
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if len(libs) == 0 {
		writeErr(w, http.StatusBadRequest, tr(lang, "apiNoLibrary"))
		return
	}
	libID := libs[0].ID
	libName := libs[0].Name
	if req.LibraryID != nil && *req.LibraryID > 0 {
		found := false
		for _, l := range libs {
			if l.ID == *req.LibraryID {
				found = true
				libID = l.ID
				libName = l.Name
				break
			}
		}
		if !found {
			writeErr(w, http.StatusBadRequest, tr(lang, "apiLibraryMissing"))
			return
		}
	}

	// Submissions allow user-entered new groups/platforms/tags: no category whitelist
	// filtering here, only length/count cleanup; actual category creation happens when
	// an admin approves (see reviewSubmission).
	// Per-item validation + dedup. Duplicates don't fail the whole batch; they're skipped
	// and explained in the result, which is a better user experience.
	type prepared struct {
		title    string
		url      string
		group    string
		platform string
		linkType string
		remark   string
		version  string
		extract  string
		expire   string
		tags     []string
		tagsJSON string
		subLinks []SubLinkDto
	}
	var candidates []prepared
	var skipped []submitSkipped
	inBatch := map[string]bool{}
	for i, raw := range items {
		title := strings.TrimSpace(raw.Title)
		urlText := strings.TrimSpace(raw.URL)
		if title == "" && urlText == "" {
			continue // Ignore empty rows directly; the frontend's "add one more" often leaves an empty row
		}
		if title == "" {
			title = urlText
		}
		if utf8.RuneCountInString(title) > linkCapTitle {
			writeErr(w, http.StatusBadRequest, trf(lang, "apiRowFmt", i+1, trf(lang, "apiNameTooLongFmt", linkCapTitle)))
			return
		}
		linkURL, err := normalizeSubmitURL(urlText, lang)
		if err != nil {
			writeErrCode(w, http.StatusBadRequest, submitErrInvalidURL, trf(lang, "apiRowFmt", i+1, err.Error()))
			return
		}
		if inBatch[linkURL] {
			skipped = append(skipped, submitSkipped{URL: linkURL, Reason: tr(lang, "apiDupInBatch")})
			continue
		}
		inBatch[linkURL] = true
		// Length caps read the shared linkTextCaps table (admin values) and
		// reject over-long input with 400 — the old silent truncation hid
		// from submitters that their text was cut.
		remark := strings.TrimSpace(raw.Remark)
		if utf8.RuneCountInString(remark) > linkCapRemark {
			writeErr(w, http.StatusBadRequest, trf(lang, "apiRowFmt", i+1, trf(lang, "apiRemarkTooLongFmt", linkCapRemark)))
			return
		}
		group, err := multiValue(raw.GroupName, 3, lang)
		if err != nil {
			writeErr(w, http.StatusBadRequest, trf(lang, "apiRowFmt", i+1, err.Error()))
			return
		}
		if group == "" {
			group = "未分类"
		}
		tags, err := cleanTags(raw.Tags, lang)
		if err != nil {
			writeErr(w, http.StatusBadRequest, trf(lang, "apiRowFmt", i+1, err.Error()))
			return
		}
		tagsJSON, _ := json.Marshal(tags)
		platform, err := multiValue(raw.Platform, 3, lang)
		if err != nil {
			writeErr(w, http.StatusBadRequest, trf(lang, "apiRowFmt", i+1, err.Error()))
			return
		}
		version := strings.TrimSpace(raw.Version)
		if utf8.RuneCountInString(version) > linkCapVersion {
			writeErr(w, http.StatusBadRequest, trf(lang, "apiRowFmt", i+1, trf(lang, "apiVersionTooLongFmt", linkCapVersion)))
			return
		}
		extract := strings.TrimSpace(raw.ExtractCode)
		if utf8.RuneCountInString(extract) > linkCapExtractCode {
			writeErr(w, http.StatusBadRequest, trf(lang, "apiRowFmt", i+1, trf(lang, "apiExtractTooLongFmt", linkCapExtractCode)))
			return
		}
		expire := strings.TrimSpace(raw.ExpireAt)
		if utf8.RuneCountInString(expire) > linkCapExpireAt {
			writeErr(w, http.StatusBadRequest, trf(lang, "apiRowFmt", i+1, trf(lang, "apiExpireTooLongFmt", linkCapExpireAt)))
			return
		}
		candidates = append(candidates, prepared{
			title: title, url: linkURL, group: group,
			platform: platform,
			linkType: resolveLinkType(raw.LinkType, linkURL),
			remark:   remark,
			version:  version,
			extract:  extract,
			expire:   expire,
			tags:     tags,
			tagsJSON: string(tagsJSON),
			subLinks: cleanSubLinks(raw.SubLinks),
		})
	}
	if len(candidates) == 0 {
		if len(skipped) > 0 {
			writeErr(w, http.StatusConflict, tr(lang, "apiAllExist"))
		} else {
			writeErr(w, http.StatusBadRequest, tr(lang, "apiNeedOne"))
		}
		return
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	// The library whitelist check above ran outside the transaction: a
	// library site-hidden (or taken off the web channel) between that
	// check and the insert must not receive the submission. The
	// per-IP advisory lock below is taken first so same-IP submissions
	// serialize before either holds the library row lock — taking the
	// row lock first could deadlock two same-IP requests (one holding
	// the row and waiting for the advisory lock, the other holding the
	// advisory lock and waiting for the row). The locked re-check
	// itself runs right after the count gate, before any write.
	// Whitelist is exempt from the hourly count limit (trusted users); blacklist was blocked above.
	// Counting and INSERT share one transaction: SQLite serializes transactions on a single
	// connection; PostgreSQL serializes per-IP via pg_advisory_xact_lock, preventing concurrent
	// requests from each passing the check and writing their own batch.
	if kind != IPRuleWhite {
		if a.db.pg {
			if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, advisoryLockKey(ip)); err != nil {
				writeInternalErr(w, err)
				return
			}
		}
		n, err := a.countRecentBatchesQ(tx, ip, time.Now().Add(-time.Hour))
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if n >= submitMaxBatchesPerHour {
			w.Header().Set("Retry-After", "3600")
			writeErr(w, http.StatusTooManyRequests, tr(lang, "apiRateSubmit"))
			return
		}
	}

	// Global lock order (Links, LinkTags, then the library row), then
	// the locked visibility re-check: hidden/deleted/off-web target
	// rejects the whole batch with 400 and nothing is written.
	if err := a.lockLinkWriteOrder(tx); err != nil {
		writeInternalErr(w, err)
		return
	}
	if ok, err := a.db.lockVisibleLibraryQ(tx, libID); err != nil {
		writeInternalErr(w, err)
		return
	} else if !ok {
		writeErr(w, http.StatusBadRequest, tr(lang, "apiLibraryMissing"))
		return
	}
	var visibleOnWeb any
	if err := tx.QueryRow(a.db.Rebind(`SELECT "VisibleOnWeb" FROM "PublishLibraries" WHERE "Id" = ?`), libID).Scan(&visibleOnWeb); err != nil {
		writeInternalErr(w, err)
		return
	} else if !scanBool(visibleOnWeb) {
		writeErr(w, http.StatusBadRequest, tr(lang, "apiLibraryMissing"))
		return
	}

	// Deduplicate inside the transaction: the previous check ran before Begin, so two
	// concurrent requests could both see "not present" and insert the same URL twice.
	// SQLite serializes on its single connection; PostgreSQL takes the per-IP advisory
	// lock above, so same-IP concurrent submissions cannot interleave here.
	ready := make([]prepared, 0, len(candidates))
	for _, c0 := range candidates {
		// COUNT("AutoHiddenAt") counts only the auto-hidden matches: a
		// re-submitted URL that was hidden by Phase 3 gets a distinct
		// skip reason, so the visitor knows it is not a plain duplicate
		// (the replace itself is an admin action — see the handover).
		var dup, autoHidden int
		// M3 (global logic 2026-12-10): dedup is scoped to the TARGET
		// library, like admin create (409) and import — the same URL may
		// legitimately live in two libraries. LibraryId IS NULL legacy rows
		// still match any library, per the Phase 3 convention.
		if err := tx.QueryRow(a.db.Rebind(`SELECT COUNT(*), COUNT("AutoHiddenAt") FROM "Links" WHERE "IsDeleted" = `+a.db.False()+`
			AND ("LibraryId" = ? OR "LibraryId" IS NULL)
			AND ("Url" = ? OR "Id" IN (SELECT "LinkId" FROM "LinkUrls" WHERE "Url" = ?))`), libID, c0.url, c0.url).Scan(&dup, &autoHidden); err != nil {
			writeInternalErr(w, err)
			return
		}
		if dup > 0 {
			reason := tr(lang, "apiDupExists")
			if autoHidden > 0 {
				reason = tr(lang, "apiDupAutoHidden")
			}
			skipped = append(skipped, submitSkipped{URL: c0.url, Reason: reason})
			continue
		}
		ready = append(ready, c0)
	}
	if len(ready) == 0 {
		writeErr(w, http.StatusConflict, tr(lang, "apiAllExist"))
		return
	}

	// New submissions sort first: visible on the admin's first page, and after approval the newest are still first.
	var minSort sql.NullInt64
	if err := tx.QueryRow(a.db.Rebind(`SELECT MIN("SortOrder") FROM "Links" WHERE "LibraryId" = ?`), libID).Scan(&minSort); err != nil {
		writeInternalErr(w, err)
		return
	}
	sortBase := 0
	if minSort.Valid {
		sortBase = int(minSort.Int64) - len(ready)
	}

	// Raw-content snapshot: when admins view a submission ID they can see exactly what the
	// user submitted at the time (including skipped items).
	// Truncation respects rune boundaries, avoiding splitting Chinese characters in half
	// and storing mojibake.
	snapshot, _ := json.Marshal(items)
	snapshot = truncateUTF8(snapshot, 32<<10)
	submitID, submitCode, err := a.createSubmission(tx, ip, r.UserAgent(), libID, len(ready), string(snapshot))
	if err != nil {
		writeInternalErr(w, err)
		return
	}

	createdIDs := make([]int, 0, len(ready))
	for i, r0 := range ready {
		newID, err := a.insertLink(tx, &Link{
			SortOrder: sortBase + i, LinkType: r0.linkType, GroupName: r0.group, Title: r0.title, URL: r0.url,
			ExtractCode: nzPtr(r0.extract), ExpireAt: nzPtr(r0.expire), Platform: nzPtr(r0.platform),
			Version: nzPtr(r0.version), Remark: nzPtr(r0.remark),
			ImportSource: ImportSubmission, IsHidden: true, SubmissionState: SubmissionPending,
			SubmissionID: &submitID, LibraryID: &libID, PendingTags: r0.tagsJSON,
		})
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkUrls" ("LinkId","Url","SortOrder") VALUES (?,?,?)`), newID, r0.url, 0); err != nil {
			writeInternalErr(w, err)
			return
		}
		// Tags stay in PendingTags for now; Tags rows and LinkTags links are created on approval (see reviewSubmission)
		if err := a.replaceSubLinks(tx, newID, r0.subLinks); err != nil {
			writeInternalErr(w, err)
			return
		}
		createdIDs = append(createdIDs, newID)
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}

	a.logf("收到投稿 %s：%d 条（%s）", submitCode, len(createdIDs), ip)

	// Notification content: one line per item, with group/platform, for at-a-glance triage on a phone.
	lines := make([]string, 0, len(ready))
	for i, r0 := range ready {
		line := itoa(i+1) + ". " + r0.title + " " + r0.url
		if r0.group != "" || r0.platform != "" {
			line += "\n   " + r0.group
			if r0.platform != "" {
				line += "｜" + r0.platform
			}
		}
		lines = append(lines, line)
	}
	a.notifySubmission(notifyPayload{
		Code: submitCode, IP: ip, Count: len(ready),
		Library: libName, Items: lines, At: time.Now(),
	})

	// G2: variant hint only — the submission entered review as
	// usual. PublicOnly: visitors only ever see already-public rows.
	// Batch lookup groups by host, so the whole submission costs two
	// LIKE scans per distinct host instead of two per item.
	readyURLs := make([]string, len(ready))
	for i, r0 := range ready {
		readyURLs[i] = r0.url
	}
	batchHints, batchTotals := a.findSuspectedDuplicatesBatch(readyURLs, suspectedScope{
		LibraryID: &libID, IncludeNull: true, PublicOnly: true, VariantOnly: true,
	})
	var suspected []SuspectedDuplicate
	suspectedTotal := 0
	for i, r0 := range ready {
		suspectedTotal += batchTotals[i]
		for _, h := range batchHints[i] {
			if len(suspected) >= maxSuspectedReport {
				break
			}
			h.Title = r0.title
			h.URL = r0.url
			suspected = append(suspected, h)
		}
	}
	resp := map[string]any{
		"id": submitID, "code": submitCode, "pending": true,
		"accepted": len(ready), "skipped": skipped, "ids": createdIDs,
	}
	if suspectedTotal > 0 {
		resp["suspectedDuplicates"] = suspected
		resp["suspectedDuplicateCount"] = suspectedTotal
	}
	writeOK(w, resp)
}

// nzPtr converts an empty string to nil, avoiding storing piles of empty strings.
func nzPtr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}
