package main

// Site themes: admin console and public front pick independently from a
// fixed set, persisted server-side (SiteSettings single row, created in
// migrate()). Rendering is CSS-variable driven: templates stamp
// data-theme="<name>" on <html> and the stylesheets override variables
// per theme — no duplicated style sheets. Login/MFA/collect follow the
// admin theme.

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"
)

const (
	themeCream = "cream" // 品牌奶油 (default, current look)
	themeBlue  = "blue"  // 经典蓝白
	themeDark  = "dark"  // 深色
	themeMint  = "mint"  // 薄荷清新
)

var themeNames = map[string]string{
	themeCream: "品牌奶油",
	themeBlue:  "经典蓝白",
	themeDark:  "深色",
	themeMint:  "薄荷清新",
}

func validTheme(v string) bool {
	_, ok := themeNames[strings.TrimSpace(v)]
	return ok
}

func normalizeTheme(v string) string {
	v = strings.TrimSpace(v)
	if validTheme(v) {
		return v
	}
	return themeCream
}

type siteThemes struct {
	AdminTheme  string `json:"adminTheme"`
	PublicTheme string `json:"publicTheme"`
}

// loadThemes never fails the page: a missing table/row (pre-migration
// database) degrades to the default cream theme on both sides.
func (a *App) loadThemes() siteThemes {
	out := siteThemes{AdminTheme: themeCream, PublicTheme: themeCream}
	if a == nil || a.db == nil || a.db.sql == nil {
		return out
	}
	var admin, public sql.NullString
	err := a.db.sql.QueryRow(`SELECT "AdminTheme","PublicTheme" FROM "SiteSettings" WHERE "Id" = 1`).Scan(&admin, &public)
	if err != nil {
		return out
	}
	out.AdminTheme = normalizeTheme(admin.String)
	out.PublicTheme = normalizeTheme(public.String)
	return out
}

func (a *App) saveThemes(t siteThemes) error {
	res, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "SiteSettings" SET "AdminTheme" = ?, "PublicTheme" = ?, "UpdatedAt" = ? WHERE "Id" = 1`),
		t.AdminTheme, t.PublicTheme, a.db.now())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = a.db.sql.Exec(a.db.Rebind(
		`INSERT INTO "SiteSettings" ("Id","AdminTheme","PublicTheme","UpdatedAt") VALUES (1, ?, ?, ?)`),
		t.AdminTheme, t.PublicTheme, a.db.now())
	return err
}

// personalTheme reads one account's theme override ("" = follow site).
// Any failure (pre-migration DB) degrades to follow-site.
func (a *App) personalTheme(userID int) string {
	if a == nil || a.db == nil || a.db.sql == nil || userID <= 0 {
		return ""
	}
	var v sql.NullString
	if err := a.db.sql.QueryRow(a.db.Rebind(
		`SELECT "PersonalTheme" FROM "Users" WHERE "Id" = ?`), userID).Scan(&v); err != nil {
		return ""
	}
	if validTheme(v.String) {
		return strings.TrimSpace(v.String)
	}
	return ""
}

// effectiveAdminTheme: personal override wins over the site default.
func (a *App) effectiveAdminTheme(userID int) string {
	if p := a.personalTheme(userID); p != "" {
		return p
	}
	return a.loadThemes().AdminTheme
}

type themeState struct {
	siteThemes
	MyTheme        string `json:"myTheme"`        // "" = follow site
	EffectiveTheme string `json:"effectiveTheme"` // what this account renders
	IsSuperAdmin   bool   `json:"isSuperAdmin"`
}

func (a *App) themeStateFor(r *http.Request) themeState {
	claims := claimsFrom(r)
	uid, role := 0, ""
	if claims != nil {
		uid, _ = strconv.Atoi(claims.NameID)
		role = claims.Role
	}
	site := a.loadThemes()
	my := a.personalTheme(uid)
	eff := site.AdminTheme
	if my != "" {
		eff = my
	}
	return themeState{siteThemes: site, MyTheme: my, EffectiveTheme: eff, IsSuperAdmin: role == "SuperAdmin"}
}

// handleGetThemes GET /api/admin/theme — any admin: site themes (read),
// own personal theme, and the effective admin theme for this account.
func (a *App) handleGetThemes(w http.ResponseWriter, r *http.Request) {
	writeOK(w, a.themeStateFor(r))
}

// handleSaveMyTheme PUT /api/admin/theme/me {theme} — any admin sets
// only their own account theme; "" clears back to follow-site.
func (a *App) handleSaveMyTheme(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Theme string `json:"theme"`
	}
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Theme = strings.TrimSpace(req.Theme)
	if req.Theme != "" && !validTheme(req.Theme) {
		writeErr(w, http.StatusBadRequest, "主题不合法，可选：cream/blue/dark/mint 或空（跟随全站）")
		return
	}
	claims := claimsFrom(r)
	uid := 0
	if claims != nil {
		uid, _ = strconv.Atoi(claims.NameID)
	}
	if uid <= 0 {
		writeErr(w, http.StatusUnauthorized, "未登录")
		return
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "Users" SET "PersonalTheme" = ? WHERE "Id" = ?`), req.Theme, uid); err != nil {
		writeInternalErr(w, err)
		return
	}
	label := "跟随全站"
	if req.Theme != "" {
		label = themeNames[req.Theme]
	}
	a.auditLog(r, auditSettingsUpdate, "settings", "theme_me", auditDetailf("个人主题变更：%s", label))
	writeOK(w, a.themeStateFor(r))
}

// handleSaveThemes PUT /api/admin/theme {adminTheme, publicTheme} —
// SITE themes, super-admin only (route gate); ordinary admins get 403
// here and use /theme/me for their own account.
func (a *App) handleSaveThemes(w http.ResponseWriter, r *http.Request) {
	var req siteThemes
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !validTheme(req.AdminTheme) || !validTheme(req.PublicTheme) {
		writeErr(w, http.StatusBadRequest, "主题不合法，可选：cream/blue/dark/mint")
		return
	}
	if err := a.saveThemes(req); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditSettingsUpdate, "settings", "theme",
		auditDetailf("主题变更：管理端=%s 前台=%s", themeNames[req.AdminTheme], themeNames[req.PublicTheme]))
	writeOK(w, a.themeStateFor(r))
}

// stampTheme injects data-theme into a static template's <html> tag
// (login/MFA pages are served as files, not templates).
func stampTheme(data []byte, theme string) []byte {
	return []byte(strings.Replace(string(data), `<html lang="zh-CN">`,
		`<html lang="zh-CN" data-theme="`+normalizeTheme(theme)+`">`, 1))
}
