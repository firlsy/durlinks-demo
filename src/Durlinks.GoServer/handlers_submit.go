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

// submitItem 是一次投稿里的一条链接（投稿界面一行草稿）。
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

// submitLinkRequest 是用户端「投稿」弹窗提交的载荷。
// 新版一次可带 1-10 条（items）；旧版单条字段仍兼容，避免缓存页面提交失败。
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

	// 蜜罐字段：CSS 隐藏，正常用户看不见；机器人无脑填满，直接静默丢弃。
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

	// 一次投稿最多 10 条，每个 IP 每小时最多 10 次（白名单豁免次数限制）。
	submitMaxItemsPerBatch  = 10
	submitMaxBatchesPerHour = 10
	// 附属链接每条最多 20 个
	submitMaxSubLinks = 20
)

// 常见网盘域名：命中就自动标成「网盘」，省得管理员每条手动改。
var netdiskHosts = []string{
	"pan.baidu.com", "yun.baidu.com", "eyun.baidu.com",
	"aliyundrive.com", "alipan.com", "pan.quark.cn",
	"pan.xunlei.com", "cloud.189.cn", "caiyun.139.com",
	"115.com", "115cdn.com", "123pan.com", "123684.com",
	"weiyun.com", "mypikpak.com", "lanzou.com", "lanzoui.com",
	"lanzoux.com", "lanzouw.com", "jianguoyun.com", "ctfile.com",
}

var linkTypeWhitelist = []string{"下载直链", "官网/普通网址", "网盘", "磁力"}

func isNetdiskHost(host string) bool {
	h := strings.ToLower(strings.TrimPrefix(host, "www."))
	for _, d := range netdiskHosts {
		if h == d || strings.HasSuffix(h, "."+d) {
			return true
		}
	}
	return false
}

// trustedProxy 判断 RemoteAddr 是否是允许改写代理头的来源。
// 默认只有 BehindProxy=true 且来源为回环才信任；其它代理需显式列在 TrustedProxies。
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

// realClientIP 取真实客户端 IP。只有可信代理才会读取 X-Real-IP / X-Forwarded-For；
// 直连或未知代理一律用 RemoteAddr，避免 LAN 客户端伪造头绕过限流与 IP 规则。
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

// normalizeSubmitURL 补全协议并只放行 http/https。
// 用户习惯直接粘 "pan.baidu.com/s/xxx"，这里补 https:// 而不是报错。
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

// multiValue 把用户输入拆成逗号分隔的多个值（应用内分组/平台就是这种存储格式），
// 去重、限个数；换行也当分隔符，方便一次粘多行。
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

// cleanTags 规范化标签：去掉开头的 #，去重，限个数与长度；换行 / 逗号都算分隔。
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

// resolveLinkType 只接受白名单里的形式；空值或非法值时按域名自动判定。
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
	return "官网/普通网址"
}

// cleanSubLinks 附属链接去重 + 自动补协议，最多 20 条。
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

// submitSkipped 被跳过的条目（重复 / 非法），返回给前端展示。
type submitSkipped struct {
	URL    string `json:"url"`
	Reason string `json:"reason"`
}

// handleSubmitLink POST /api/submit —— 用户端投稿。
// 一次提交 1-10 条，生成一个投稿ID（Submissions 批次），所有条目 IsHidden=true 进入待审核。
func (a *App) handleSubmitLink(w http.ResponseWriter, r *http.Request) {
	// 只吃 JSON：跨站表单发不出这个 Content-Type（会触发预检），顺带挡掉一批垃圾提交。
	if ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))); !strings.HasPrefix(ct, "application/json") {
		writeErr(w, http.StatusUnsupportedMediaType, "请求格式不正确")
		return
	}
	var req submitLinkRequest
	if err := decodeJSON(r, &req, submitMaxBody); err != nil {
		writeErr(w, http.StatusBadRequest, "提交内容无法解析")
		return
	}
	// 蜜罐命中：给机器人一个成功的假象，不写库。
	if strings.TrimSpace(req.Website) != "" {
		writeOK(w, map[string]any{"id": 0, "code": "", "pending": true, "accepted": 0})
		return
	}

	items := req.Items
	if len(items) == 0 && strings.TrimSpace(req.Title) != "" {
		// 兼容旧版单条载荷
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
	// 次数限制放到事务内做，见下方 Begin 后的说明。

	// 发布库必须是网页端可见的库，不能让投稿落进隐藏库。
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

	// 逐条校验 + 去重。重复不整批失败，跳过并在结果里说明，用户体验更好。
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
		subLinks []SubLinkDto
	}
	var ready []prepared
	var skipped []submitSkipped
	inBatch := map[string]bool{}
	for i, raw := range items {
		title := strings.TrimSpace(raw.Title)
		urlText := strings.TrimSpace(raw.URL)
		if title == "" && urlText == "" {
			continue // 空行直接忽略，前端「再加一条」常留空行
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
		var dup int
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = `+a.db.False()+`
			AND ("Url" = ? OR "Id" IN (SELECT "LinkId" FROM "LinkUrls" WHERE "Url" = ?))`), linkURL, linkURL).Scan(&dup); err != nil {
			writeInternalErr(w, err)
			return
		}
		if dup > 0 {
			skipped = append(skipped, submitSkipped{URL: linkURL, Reason: "仓库里已经有了"})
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
		ready = append(ready, prepared{
			title: title, url: linkURL, group: group,
			platform: multiValue(raw.Platform, 3),
			linkType: resolveLinkType(raw.LinkType, linkURL),
			remark:   remark,
			version:  strings.TrimSpace(raw.Version),
			extract:  strings.TrimSpace(raw.ExtractCode),
			expire:   strings.TrimSpace(raw.ExpireAt),
			tags:     cleanTags(raw.Tags),
			subLinks: cleanSubLinks(raw.SubLinks),
		})
	}
	if len(ready) == 0 {
		if len(skipped) > 0 {
			writeErr(w, http.StatusConflict, "这些链接都已经在仓库里了")
		} else {
			writeErr(w, http.StatusBadRequest, "请至少填写一条链接")
		}
		return
	}

	// 新投稿排在最前：管理端第一页就能看到，审核通过后也是最新在前。
	var minSort sql.NullInt64
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT MIN("SortOrder") FROM "Links" WHERE "LibraryId" = ?`), libID).Scan(&minSort); err != nil {
		writeInternalErr(w, err)
		return
	}
	sortBase := 0
	if minSort.Valid {
		sortBase = int(minSort.Int64) - len(ready)
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	// 白名单豁免每小时次数限制（信任用户），黑名单上面已拦掉。
	// 计数与 INSERT 放在同一事务：SQLite 单连接串行化事务，Postgres 用
	// pg_advisory_xact_lock 按 IP 串行化，避免并发请求同时通过检查后各写一批。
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

	// 原始内容快照，管理端看「投稿ID」时可以还原用户当时提交了什么（含已跳过的）。
	// 截断按 rune 边界，避免把中文字符劈成半个、落库后变乱码。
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
			ImportSource: ImportManual, IsHidden: true, SubmissionState: SubmissionPending,
			SubmissionID: &submitID, LibraryID: &libID,
		})
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkUrls" ("LinkId","Url","SortOrder") VALUES (?,?,?)`), newID, r0.url, 0); err != nil {
			writeInternalErr(w, err)
			return
		}
		if err := a.replaceTags(tx, newID, r0.tags); err != nil {
			writeInternalErr(w, err)
			return
		}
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

	// 通知内容：每条一行，带分组/平台，便于手机上一眼判断要不要审。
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

// nzPtr 空串转 nil，避免往库里写一堆空字符串。
func nzPtr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}
