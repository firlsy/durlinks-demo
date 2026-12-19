package main

// Front-end controls （前台管控， 系统设置 → 站点信息 → 前台管控）:
// super-admin switches/values governing the public site — submission
// on/off, announcement bar, featured/hot tabs, RSS, default page
// size, default sort, maintenance mode and share-link expiry days.
// Persisted on the SiteSettings single row (columns added in
// migrate() only); a missing table/row/column degrades to the
// defaults below, which reproduce the pre-feature behaviour except
// the default sort: "latest" (newest first) is the documented
// default of the new setting.

import (
	"database/sql"
	"html"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	frontPageSizeDefault   = 20
	frontPageSizeMin       = 10
	frontPageSizeMax       = 100
	shareExpireDaysDefault = 90
	shareExpireDaysMin     = 1
	shareExpireDaysMax     = 3650

	frontSortLatest   = "latest"
	frontSortHot      = "hot"
	frontSortFeatured = "featured"
)

type frontControls struct {
	SubmitEnabled       bool   `json:"submitEnabled"`
	AnnouncementEnabled bool   `json:"announcementEnabled"`
	Announcement        string `json:"announcement"`
	FeaturedTabEnabled  bool   `json:"featuredTabEnabled"`
	HotTabEnabled       bool   `json:"hotTabEnabled"`
	RssEnabled          bool   `json:"rssEnabled"`
	PageSize            int    `json:"pageSize"`
	DefaultSort         string `json:"defaultSort"`
	MaintenanceEnabled  bool   `json:"maintenanceEnabled"`
	MaintenanceText     string `json:"maintenanceText"`
	ShareExpireDays     int    `json:"shareExpireDays"`
}

func defaultFrontControls() frontControls {
	return frontControls{
		SubmitEnabled:      true,
		FeaturedTabEnabled: true,
		HotTabEnabled:      true,
		RssEnabled:         true,
		PageSize:           frontPageSizeDefault,
		DefaultSort:        frontSortLatest,
		ShareExpireDays:    shareExpireDaysDefault,
	}
}

func validFrontSort(s string) bool {
	return s == frontSortLatest || s == frontSortHot || s == frontSortFeatured
}

// loadFrontControls never fails the page: pre-migration databases and
// out-of-range stored values degrade to defaults/clamps.
func (a *App) loadFrontControls() frontControls {
	fc := defaultFrontControls()
	if a == nil || a.db == nil || a.db.sql == nil {
		return fc
	}
	var submit, annOn, feat, hot, rss, maint sql.NullInt64
	var ann, sort, maintText sql.NullString
	var pageSize, expireDays sql.NullInt64
	err := a.db.sql.QueryRow(`SELECT "SubmitEnabled","AnnouncementEnabled","AnnouncementText","FeaturedTabEnabled","HotTabEnabled","RssEnabled","FrontPageSize","FrontDefaultSort","MaintenanceEnabled","MaintenanceText","ShareExpireDays" FROM "SiteSettings" WHERE "Id" = 1`).
		Scan(&submit, &annOn, &ann, &feat, &hot, &rss, &pageSize, &sort, &maint, &maintText, &expireDays)
	if err != nil {
		return fc
	}
	if submit.Valid {
		fc.SubmitEnabled = submit.Int64 != 0
	}
	if annOn.Valid {
		fc.AnnouncementEnabled = annOn.Int64 != 0
	}
	fc.Announcement = strings.TrimSpace(ann.String)
	if feat.Valid {
		fc.FeaturedTabEnabled = feat.Int64 != 0
	}
	if hot.Valid {
		fc.HotTabEnabled = hot.Int64 != 0
	}
	if rss.Valid {
		fc.RssEnabled = rss.Int64 != 0
	}
	if pageSize.Valid && pageSize.Int64 >= frontPageSizeMin && pageSize.Int64 <= frontPageSizeMax {
		fc.PageSize = int(pageSize.Int64)
	}
	if validFrontSort(sort.String) {
		fc.DefaultSort = sort.String
	}
	if maint.Valid {
		fc.MaintenanceEnabled = maint.Int64 != 0
	}
	fc.MaintenanceText = strings.TrimSpace(maintText.String)
	if expireDays.Valid && expireDays.Int64 >= shareExpireDaysMin && expireDays.Int64 <= shareExpireDaysMax {
		fc.ShareExpireDays = int(expireDays.Int64)
	}
	return fc
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (a *App) saveFrontControls(fc frontControls) error {
	args := []any{
		boolInt(fc.SubmitEnabled), boolInt(fc.AnnouncementEnabled), fc.Announcement,
		boolInt(fc.FeaturedTabEnabled), boolInt(fc.HotTabEnabled), boolInt(fc.RssEnabled),
		fc.PageSize, fc.DefaultSort, boolInt(fc.MaintenanceEnabled), fc.MaintenanceText,
		fc.ShareExpireDays, a.db.now(),
	}
	res, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "SiteSettings" SET "SubmitEnabled" = ?, "AnnouncementEnabled" = ?, "AnnouncementText" = ?, "FeaturedTabEnabled" = ?, "HotTabEnabled" = ?, "RssEnabled" = ?, "FrontPageSize" = ?, "FrontDefaultSort" = ?, "MaintenanceEnabled" = ?, "MaintenanceText" = ?, "ShareExpireDays" = ?, "UpdatedAt" = ? WHERE "Id" = 1`),
		args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = a.db.sql.Exec(a.db.Rebind(
		`INSERT INTO "SiteSettings" ("Id","SubmitEnabled","AnnouncementEnabled","AnnouncementText","FeaturedTabEnabled","HotTabEnabled","RssEnabled","FrontPageSize","FrontDefaultSort","MaintenanceEnabled","MaintenanceText","ShareExpireDays","UpdatedAt") VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		args...)
	return err
}

// normalizeFrontControls trims and validates; returns "" when valid.
// Announcement/maintenance text may contain newlines (rendered
// pre-wrap, always escaped) but no other control characters.
func normalizeFrontControls(fc *frontControls) string {
	fc.Announcement = strings.TrimSpace(fc.Announcement)
	fc.MaintenanceText = strings.TrimSpace(fc.MaintenanceText)
	for _, f := range []struct {
		label string
		val   string
		max   int
	}{
		{"公告文字", fc.Announcement, 300},
		{"维护文案", fc.MaintenanceText, 500},
	} {
		for _, r := range f.val {
			if (r < 0x20 && r != '\n') || r == 0x7f {
				return f.label + "不能包含控制字符"
			}
		}
		if utf8.RuneCountInString(f.val) > f.max {
			return f.label + "过长（最多 " + strconv.Itoa(f.max) + " 字）"
		}
	}
	if fc.PageSize < frontPageSizeMin || fc.PageSize > frontPageSizeMax {
		return "前台每页条数须在 " + strconv.Itoa(frontPageSizeMin) + "–" + strconv.Itoa(frontPageSizeMax) + " 之间"
	}
	if !validFrontSort(fc.DefaultSort) {
		return "默认排序不合法"
	}
	if fc.ShareExpireDays < shareExpireDaysMin || fc.ShareExpireDays > shareExpireDaysMax {
		return "分享链接有效期须在 " + strconv.Itoa(shareExpireDaysMin) + "–" + strconv.Itoa(shareExpireDaysMax) + " 天之间"
	}
	return ""
}

// frontControlsAuditDetail is a compact one-line summary for the
// audit log (announcement/maintenance bodies are not copied in).
func frontControlsAuditDetail(fc frontControls) string {
	onOff := func(b bool) string {
		if b {
			return "开"
		}
		return "关"
	}
	return " 前台管控[投稿=" + onOff(fc.SubmitEnabled) +
		" 公告=" + onOff(fc.AnnouncementEnabled) +
		" 精选Tab=" + onOff(fc.FeaturedTabEnabled) +
		" 热门Tab=" + onOff(fc.HotTabEnabled) +
		" RSS=" + onOff(fc.RssEnabled) +
		" 每页=" + strconv.Itoa(fc.PageSize) +
		" 排序=" + fc.DefaultSort +
		" 维护=" + onOff(fc.MaintenanceEnabled) +
		" 分享有效期=" + strconv.Itoa(fc.ShareExpireDays) + "天]"
}

// renderMaintenance serves the maintenance page (503) for public
// HTML surfaces. Returns true when maintenance is on and the
// response has been written. The admin console never calls this.
func (a *App) renderMaintenance(w http.ResponseWriter, r *http.Request, fc frontControls) bool {
	if !fc.MaintenanceEnabled {
		return false
	}
	lang := a.pageLang(r)
	text := fc.MaintenanceText
	if text == "" {
		text = tr(lang, "maintDefaultText")
	}
	site := a.loadSiteInfo().withDefaults()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "3600")
	w.WriteHeader(http.StatusServiceUnavailable)
	if r.Method == http.MethodHead {
		return true
	}
	body := "<!doctype html><html lang=\"" + lang + "\"><head><meta charset=\"utf-8\">" +
		"<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">" +
		"<title>" + html.EscapeString(site.Name) + " · " + html.EscapeString(tr(lang, "maintTitleSuffix")) + "</title>" +
		"<style>body{margin:0;font-family:system-ui,-apple-system,'PingFang SC','Microsoft YaHei',sans-serif;background:#fbf8f1;color:#102542;display:flex;min-height:100vh;align-items:center;justify-content:center}" +
		".box{max-width:520px;margin:24px;padding:40px 36px;background:#fff;border:1px solid #e7dfc9;border-radius:16px;text-align:center;box-shadow:0 8px 30px rgba(16,37,66,.08)}" +
		"h1{font-size:22px;margin:0 0 14px}p{margin:0;line-height:1.7;white-space:pre-wrap;color:#475569}</style></head>" +
		"<body><main class=\"box\"><h1>" + html.EscapeString(trf(lang, "maintHeadingFmt", site.Name)) + "</h1><p>" +
		html.EscapeString(text) + "</p></main></body></html>"
	_, _ = w.Write([]byte(body))
	return true
}
