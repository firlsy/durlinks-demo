package main

// Site information (系统设置 → 站点信息): site name / short name /
// subtitle / contact / ICP filing number / copyright, persisted on the
// SiteSettings single row (columns added in migrate()). Empty fields
// fall back to the built-in DurLinks-demo branding, so an untouched
// install renders exactly as before. Custom Logo/favicon upload
// lives in site_brand_icon.go (same SiteSettings row).

import (
	"database/sql"
	"html"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	defaultSiteName     = "DurLinks-demo"
	defaultSiteSubtitle = "链接仓库"
)

type siteInfo struct {
	Name      string `json:"name"`
	ShortName string `json:"shortName"`
	Subtitle  string `json:"subtitle"`
	Contact   string `json:"contact"`
	Icp       string `json:"icp"`
	Copyright string `json:"copyright"`
}

// withDefaults fills empty name/subtitle with the built-in branding for
// rendering; the stored/API form keeps "" so the settings form can show
// placeholders instead of pretending the default was typed in.
func (s siteInfo) withDefaults() siteInfo {
	if strings.TrimSpace(s.Name) == "" {
		s.Name = defaultSiteName
	}
	if strings.TrimSpace(s.Subtitle) == "" {
		s.Subtitle = defaultSiteSubtitle
	}
	return s
}

// loadSiteInfo never fails the page: a missing table/row/column
// (pre-migration database) degrades to empty = built-in branding.
func (a *App) loadSiteInfo() siteInfo {
	var out siteInfo
	if a == nil || a.db == nil || a.db.sql == nil {
		return out
	}
	var name, short, sub, contact, icp, copyright sql.NullString
	err := a.db.sql.QueryRow(`SELECT "SiteName","SiteShortName","SiteSubtitle","SiteContact","SiteIcp","SiteCopyright" FROM "SiteSettings" WHERE "Id" = 1`).
		Scan(&name, &short, &sub, &contact, &icp, &copyright)
	if err != nil {
		return out
	}
	out.Name = strings.TrimSpace(name.String)
	out.ShortName = strings.TrimSpace(short.String)
	out.Subtitle = strings.TrimSpace(sub.String)
	out.Contact = strings.TrimSpace(contact.String)
	out.Icp = strings.TrimSpace(icp.String)
	out.Copyright = strings.TrimSpace(copyright.String)
	return out
}

func (a *App) saveSiteInfo(s siteInfo) error {
	res, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "SiteSettings" SET "SiteName" = ?, "SiteShortName" = ?, "SiteSubtitle" = ?, "SiteContact" = ?, "SiteIcp" = ?, "SiteCopyright" = ?, "UpdatedAt" = ? WHERE "Id" = 1`),
		s.Name, s.ShortName, s.Subtitle, s.Contact, s.Icp, s.Copyright, a.db.now())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = a.db.sql.Exec(a.db.Rebind(
		`INSERT INTO "SiteSettings" ("Id","SiteName","SiteShortName","SiteSubtitle","SiteContact","SiteIcp","SiteCopyright","UpdatedAt") VALUES (1, ?, ?, ?, ?, ?, ?, ?)`),
		s.Name, s.ShortName, s.Subtitle, s.Contact, s.Icp, s.Copyright, a.db.now())
	return err
}

var siteInfoLimits = []struct {
	label string
	max   int
	get   func(*siteInfo) *string
}{
	{"站点名称", 60, func(s *siteInfo) *string { return &s.Name }},
	{"站点简称", 20, func(s *siteInfo) *string { return &s.ShortName }},
	{"副标题", 60, func(s *siteInfo) *string { return &s.Subtitle }},
	{"客服联系方式", 120, func(s *siteInfo) *string { return &s.Contact }},
	{"ICP 备案号", 60, func(s *siteInfo) *string { return &s.Icp }},
	{"版权信息", 120, func(s *siteInfo) *string { return &s.Copyright }},
}

// normalizeSiteInfo trims, rejects control characters / newlines (these
// render into titles and footers as single-line text) and enforces
// per-field rune caps. Returns "" error text when valid.
func normalizeSiteInfo(s *siteInfo) string {
	for _, f := range siteInfoLimits {
		p := f.get(s)
		*p = strings.TrimSpace(*p)
		for _, r := range *p {
			if r < 0x20 || r == 0x7f {
				return f.label + "不能包含换行或控制字符"
			}
		}
		if utf8.RuneCountInString(*p) > f.max {
			return f.label + "过长（最多 " + strconv.Itoa(f.max) + " 字）"
		}
	}
	return ""
}

// handleGetSiteInfo GET /api/admin/site-info — any admin may read (the
// values are shown publicly on the front page anyway).
func (a *App) siteInfoResponse() map[string]any {
	info := a.loadSiteInfo()
	icons := a.brandIconState()
	return map[string]any{
		"name": info.Name, "shortName": info.ShortName, "subtitle": info.Subtitle,
		"contact": info.Contact, "icp": info.Icp, "copyright": info.Copyright,
		"logoUrl": icons["logoUrl"], "faviconUrl": icons["faviconUrl"],
		"shareDailyLimit":     a.loadShareDailyLimit(),
		"shareBoxEnabled":     a.loadShareBoxEnabled(),
		"feedbackEnabled":     a.loadFeedbackEnabled(),
		"feedbackHourlyLimit": a.loadFeedbackHourlyLimit(),
		"defaultLanguage":     a.loadDefaultLanguage(),
		"frontControls":       a.loadFrontControls(),
	}
}

func (a *App) handleGetSiteInfo(w http.ResponseWriter, r *http.Request) {
	writeOK(w, a.siteInfoResponse())
}

// handleSaveSiteInfo PUT /api/admin/site-info — SITE branding,
// super-admin only (route gate).
func (a *App) handleSaveSiteInfo(w http.ResponseWriter, r *http.Request) {
	// ShareDailyLimit is a pointer: omitted (older client) keeps the
	// current value instead of silently resetting it to unlimited.
	var req struct {
		siteInfo
		ShareDailyLimit *int  `json:"shareDailyLimit"`
		ShareBoxEnabled *bool `json:"shareBoxEnabled"`
		// Feedback switch/cap: pointers like the share-box pair,
		// omitted (older client) keeps the current values.
		FeedbackEnabled     *bool `json:"feedbackEnabled"`
		FeedbackHourlyLimit *int  `json:"feedbackHourlyLimit"`
		// DefaultLanguage: pointer like the pairs above, omitted
		// (older client) keeps the current site default.
		DefaultLanguage *string `json:"defaultLanguage"`
		// FrontControls fields are pointers merged onto the current
		// values: omitted (older client) keeps, present replaces.
		FrontControls *struct {
			SubmitEnabled       *bool   `json:"submitEnabled"`
			AnnouncementEnabled *bool   `json:"announcementEnabled"`
			Announcement        *string `json:"announcement"`
			FeaturedTabEnabled  *bool   `json:"featuredTabEnabled"`
			HotTabEnabled       *bool   `json:"hotTabEnabled"`
			RssEnabled          *bool   `json:"rssEnabled"`
			PageSize            *int    `json:"pageSize"`
			DefaultSort         *string `json:"defaultSort"`
			MaintenanceEnabled  *bool   `json:"maintenanceEnabled"`
			MaintenanceText     *string `json:"maintenanceText"`
			ShareExpireDays     *int    `json:"shareExpireDays"`
		} `json:"frontControls"`
	}
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if msg := normalizeSiteInfo(&req.siteInfo); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	if req.ShareDailyLimit != nil &&
		(*req.ShareDailyLimit < 0 || *req.ShareDailyLimit > shareBoxDailyLimitMax) {
		writeErr(w, http.StatusBadRequest,
			"分享链接每日上限须在 0–"+strconv.Itoa(shareBoxDailyLimitMax)+" 之间（0 表示不限）")
		return
	}
	if req.FeedbackHourlyLimit != nil &&
		(*req.FeedbackHourlyLimit < 0 || *req.FeedbackHourlyLimit > feedbackHourlyLimitMax) {
		writeErr(w, http.StatusBadRequest,
			"问题反馈每小时上限须在 0–"+strconv.Itoa(feedbackHourlyLimitMax)+" 之间（0 表示不限）")
		return
	}
	if req.DefaultLanguage != nil && !validLang(*req.DefaultLanguage) {
		writeErr(w, http.StatusBadRequest, "全站默认语言不合法")
		return
	}
	var fc *frontControls
	if req.FrontControls != nil {
		merged := a.loadFrontControls()
		p := req.FrontControls
		if p.SubmitEnabled != nil {
			merged.SubmitEnabled = *p.SubmitEnabled
		}
		if p.AnnouncementEnabled != nil {
			merged.AnnouncementEnabled = *p.AnnouncementEnabled
		}
		if p.Announcement != nil {
			merged.Announcement = *p.Announcement
		}
		if p.FeaturedTabEnabled != nil {
			merged.FeaturedTabEnabled = *p.FeaturedTabEnabled
		}
		if p.HotTabEnabled != nil {
			merged.HotTabEnabled = *p.HotTabEnabled
		}
		if p.RssEnabled != nil {
			merged.RssEnabled = *p.RssEnabled
		}
		if p.PageSize != nil {
			merged.PageSize = *p.PageSize
		}
		if p.DefaultSort != nil {
			merged.DefaultSort = *p.DefaultSort
		}
		if p.MaintenanceEnabled != nil {
			merged.MaintenanceEnabled = *p.MaintenanceEnabled
		}
		if p.MaintenanceText != nil {
			merged.MaintenanceText = *p.MaintenanceText
		}
		if p.ShareExpireDays != nil {
			merged.ShareExpireDays = *p.ShareExpireDays
		}
		if msg := normalizeFrontControls(&merged); msg != "" {
			writeErr(w, http.StatusBadRequest, msg)
			return
		}
		fc = &merged
	}
	if err := a.saveSiteInfo(req.siteInfo); err != nil {
		writeInternalErr(w, err)
		return
	}
	detail := "站点信息变更：名称=" + req.withDefaults().Name
	if req.ShareBoxEnabled != nil {
		if err := a.saveShareBoxEnabled(*req.ShareBoxEnabled); err != nil {
			writeInternalErr(w, err)
			return
		}
		if *req.ShareBoxEnabled {
			detail += " 收纳箱=开启"
		} else {
			detail += " 收纳箱=关闭"
		}
	}
	if req.ShareDailyLimit != nil {
		if err := a.saveShareDailyLimit(*req.ShareDailyLimit); err != nil {
			writeInternalErr(w, err)
			return
		}
		detail += " 分享每日上限=" + strconv.Itoa(*req.ShareDailyLimit)
	}
	if req.FeedbackEnabled != nil {
		if err := a.saveFeedbackEnabled(*req.FeedbackEnabled); err != nil {
			writeInternalErr(w, err)
			return
		}
		if *req.FeedbackEnabled {
			detail += " 问题反馈=开启"
		} else {
			detail += " 问题反馈=关闭"
		}
	}
	if req.FeedbackHourlyLimit != nil {
		if err := a.saveFeedbackHourlyLimit(*req.FeedbackHourlyLimit); err != nil {
			writeInternalErr(w, err)
			return
		}
		detail += " 反馈每小时上限=" + strconv.Itoa(*req.FeedbackHourlyLimit)
	}
	if req.DefaultLanguage != nil {
		if err := a.saveDefaultLanguage(*req.DefaultLanguage); err != nil {
			writeInternalErr(w, err)
			return
		}
		detail += " 全站默认语言=" + *req.DefaultLanguage
	}
	if fc != nil {
		if err := a.saveFrontControls(*fc); err != nil {
			writeInternalErr(w, err)
			return
		}
		detail += frontControlsAuditDetail(*fc)
	}
	a.auditLog(r, auditSettingsUpdate, "settings", "site_info", auditDetailf("%s", detail))
	writeOK(w, a.siteInfoResponse())
}

// stampSiteName swaps the built-in brand name in a static template
// (login/MFA/collect are served as files) for the configured site
// name. Only the visible brand spots are replaced — the exact
// ">DurLinks-demo<" text and the "<title>DurLinks-demo" prefix — and
// the configured name is HTML-escaped. Default/empty name = untouched.
func stampSiteName(data []byte, name string) []byte {
	name = strings.TrimSpace(name)
	if name == "" || name == defaultSiteName {
		return data
	}
	esc := html.EscapeString(name)
	s := string(data)
	s = strings.ReplaceAll(s, ">"+defaultSiteName+"<", ">"+esc+"<")
	s = strings.ReplaceAll(s, "<title>"+defaultSiteName, "<title>"+esc)
	s = strings.ReplaceAll(s, ">"+defaultSiteName+" ·", ">"+esc+" ·")
	return []byte(s)
}
