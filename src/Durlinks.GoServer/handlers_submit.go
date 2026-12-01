package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// submitItem is one link within a submission (one draft row in the submission UI).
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
	submitMaxBody    = 256 << 10
	submitMaxTitle   = 200
	submitMaxURL     = 2000
	submitMaxSummary = 500
	submitMaxGroup   = 64
	submitMaxTags    = 10
	submitMaxTagLen  = 24
	submitMaxCode    = 64
	submitMaxRemark  = 500
	submitMaxVersion = 64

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

// normalizeSubmitURL completes the protocol and allows only http/https.
// Users habitually paste "pan.baidu.com/s/xxx"; add https:// here instead of erroring.
func normalizeSubmitURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("请填写链接地址")
	}
	if len(s) > submitMaxURL {
		return "", errors.New("链接过长")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + strings.TrimLeft(s, "/")
	}
	cleaned, err := sanitizeLinkURL(s)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(cleaned)
	if err != nil || u.Host == "" || !strings.Contains(u.Host, ".") {
		return "", errors.New("链接格式不正确，请检查一下")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", errors.New("只支持 http / https 链接")
	}
	return u.String(), nil
}

// multiValue splits user input into comma-separated values (groups/platforms use this
// storage format in-app), deduplicating and capping the count; newlines also act as
// separators so multiple lines can be pasted at once.
func multiValue(raw string, maxItems int) string {
	raw = strings.ReplaceAll(raw, "，", ",")
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\n", ",")
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		v := strings.TrimSpace(part)
		if v == "" || seen[strings.ToLower(v)] {
			continue
		}
		if utf8.RuneCountInString(v) > submitMaxGroup {
			v = string([]rune(v)[:submitMaxGroup])
		}
		seen[strings.ToLower(v)] = true
		out = append(out, v)
		if len(out) >= maxItems {
			break
		}
	}
	return strings.Join(out, ",")
}

// cleanTags normalizes tags: strips leading #, deduplicates, caps count and length; newlines / commas both separate.
func cleanTags(raw []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, t := range raw {
		t = strings.ReplaceAll(t, "，", ",")
		for _, piece := range strings.FieldsFunc(t, func(r rune) bool {
			return r == ',' || r == '\n' || r == '\r' || r == ';' || r == '；'
		}) {
			v := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(piece), "#＃"))
			if v == "" || seen[strings.ToLower(v)] {
				continue
			}
			if utf8.RuneCountInString(v) > submitMaxTagLen {
				v = string([]rune(v)[:submitMaxTagLen])
			}
			seen[strings.ToLower(v)] = true
			out = append(out, v)
			if len(out) >= submitMaxTags {
				return out
			}
		}
	}
	return out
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

// cleanSubLinks deduplicates sub-links and auto-completes protocols, at most 20 items.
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
			if !strings.Contains(u, "://") {
				u = "https://" + strings.TrimLeft(u, "/")
			}
			cleaned, err := sanitizeLinkURL(u)
			if err != nil || cleaned == "" || !strings.HasPrefix(cleaned, "http") || seen[cleaned] {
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
	// Accept JSON only: cross-site forms can't send this Content-Type (it triggers a
	// preflight), which also blocks a batch of junk submissions.
	if ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))); !strings.HasPrefix(ct, "application/json") {
		writeErr(w, http.StatusUnsupportedMediaType, "请求格式不正确")
		return
	}
	var req submitLinkRequest
	if err := decodeJSON(r, &req, submitMaxBody); err != nil {
		writeErr(w, http.StatusBadRequest, "提交内容无法解析")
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
		writeErr(w, http.StatusBadRequest, "请至少填写一条链接")
		return
	}
	if len(items) > submitMaxItemsPerBatch {
		writeErr(w, http.StatusBadRequest, "一次最多提交 10 条链接")
		return
	}

	ip := a.realClientIP(r)
	kind, _, err := a.ipRuleKind(ip)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if kind == IPRuleBlack {
		writeErr(w, http.StatusForbidden, "当前 IP 已被限制投稿")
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
		writeErr(w, http.StatusBadRequest, "暂时没有可投稿的发布库")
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
			writeErr(w, http.StatusBadRequest, "发布库不存在")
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
		if utf8.RuneCountInString(title) > submitMaxTitle {
			writeErr(w, http.StatusBadRequest, "第 "+itoa(i+1)+" 条：名称太长，请控制在 200 字以内")
			return
		}
		linkURL, err := normalizeSubmitURL(urlText)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "第 "+itoa(i+1)+" 条："+err.Error())
			return
		}
		if inBatch[linkURL] {
			skipped = append(skipped, submitSkipped{URL: linkURL, Reason: "本次提交里重复"})
			continue
		}
		inBatch[linkURL] = true
		remark := strings.TrimSpace(raw.Remark)
		if utf8.RuneCountInString(remark) > submitMaxSummary {
			remark = string([]rune(remark)[:submitMaxSummary])
		}
		group := multiValue(raw.GroupName, 3)
		if group == "" {
			group = "未分类"
		}
		tags := cleanTags(raw.Tags)
		tagsJSON, _ := json.Marshal(tags)
		candidates = append(candidates, prepared{
			title: title, url: linkURL, group: group,
			platform: multiValue(raw.Platform, 3),
			linkType: resolveLinkType(raw.LinkType, linkURL),
			remark:   remark,
			version:  strings.TrimSpace(raw.Version),
			extract:  strings.TrimSpace(raw.ExtractCode),
			expire:   strings.TrimSpace(raw.ExpireAt),
			tags:     tags,
			tagsJSON: string(tagsJSON),
			subLinks: cleanSubLinks(raw.SubLinks),
		})
	}
	if len(candidates) == 0 {
		if len(skipped) > 0 {
			writeErr(w, http.StatusConflict, "这些链接都已经在仓库里了")
		} else {
			writeErr(w, http.StatusBadRequest, "请至少填写一条链接")
		}
		return
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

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
			writeErr(w, http.StatusTooManyRequests, "同一个 IP 每小时最多提交 10 次，请稍后再试")
			return
		}
	}

	// Deduplicate inside the transaction: the previous check ran before Begin, so two
	// concurrent requests could both see "not present" and insert the same URL twice.
	// SQLite serializes on its single connection; PostgreSQL takes the per-IP advisory
	// lock above, so same-IP concurrent submissions cannot interleave here.
	ready := make([]prepared, 0, len(candidates))
	for _, c0 := range candidates {
		var dup int
		if err := tx.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = `+a.db.False()+`
			AND ("Url" = ? OR "Id" IN (SELECT "LinkId" FROM "LinkUrls" WHERE "Url" = ?))`), c0.url, c0.url).Scan(&dup); err != nil {
			writeInternalErr(w, err)
			return
		}
		if dup > 0 {
			skipped = append(skipped, submitSkipped{URL: c0.url, Reason: "仓库里已经有了"})
			continue
		}
		ready = append(ready, c0)
	}
	if len(ready) == 0 {
		writeErr(w, http.StatusConflict, "这些链接都已经在仓库里了")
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
	submitID, err := a.createSubmission(tx, ip, r.UserAgent(), libID, len(ready), string(snapshot))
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

	a.logf("收到投稿 %s：%d 条（%s）", submissionCode(submitID), len(createdIDs), ip)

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
		Code: submissionCode(submitID), IP: ip, Count: len(ready),
		Library: libName, Items: lines, At: time.Now(),
	})

	writeOK(w, map[string]any{
		"id": submitID, "code": submissionCode(submitID), "pending": true,
		"accepted": len(ready), "skipped": skipped, "ids": createdIDs,
	})
}

// nzPtr converts an empty string to nil, avoiding storing piles of empty strings.
func nzPtr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}
