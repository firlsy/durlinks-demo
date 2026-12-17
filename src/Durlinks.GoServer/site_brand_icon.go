package main

// Custom site Logo / favicon (系统设置 → 站点信息, 1A): super-admin
// uploads replace the built-in brand icon everywhere — public header,
// admin sidebar, login/MFA/collect, browser favicon, apple-touch-icon
// and the PWA manifest icons.
//
// Storage: DB blob columns on the SiteSettings single row
// (LogoData/FaviconData + mime + version, added in migrate()). The
// whole-site backup is a full-database dump (pg_dump / VACUUM INTO),
// so the icons travel with the backup and restore; a data-directory
// file would need its own backup plumbing and could drift from the
// DB on restore. The data-package (zip) export is link data only and
// does not carry branding — same as site name/theme today.
//
// Serving: the embedded asset paths stay the same URLs; when a custom
// icon exists those paths answer with the uploaded bytes instead.
// Rendered pages stamp ?v=<version> onto the icon URLs so browsers
// drop the old cached icon immediately after an upload; the
// unversioned root /favicon.ico answers no-cache for the same reason.

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const (
	brandIconMaxBytes  = 512 << 10 // 512KB
	brandLogoMaxDim    = 1024
	brandFaviconMaxDim = 512
)

type brandIconMeta struct {
	LogoMime       string
	LogoVersion    int64
	FaviconMime    string
	FaviconVersion int64
}

func (m brandIconMeta) hasLogo() bool    { return m.LogoMime != "" && m.LogoVersion > 0 }
func (m brandIconMeta) hasFavicon() bool { return m.FaviconMime != "" && m.FaviconVersion > 0 }
func (m brandIconMeta) any() bool        { return m.hasLogo() || m.hasFavicon() }

// loadBrandIconMeta never fails the page: missing table/columns/row
// (pre-migration database) degrade to no custom icon.
func (a *App) loadBrandIconMeta() brandIconMeta {
	var m brandIconMeta
	if a == nil || a.db == nil || a.db.sql == nil {
		return m
	}
	var lm, fm sql.NullString
	var lv, fv sql.NullInt64
	err := a.db.sql.QueryRow(`SELECT "LogoMime","LogoVersion","FaviconMime","FaviconVersion" FROM "SiteSettings" WHERE "Id" = 1`).
		Scan(&lm, &lv, &fm, &fv)
	if err != nil {
		return m
	}
	m.LogoMime, m.LogoVersion = lm.String, lv.Int64
	m.FaviconMime, m.FaviconVersion = fm.String, fv.Int64
	return m
}

func (a *App) loadBrandIconData(kind string) ([]byte, string, int64, bool) {
	col, mimeCol, verCol := "LogoData", "LogoMime", "LogoVersion"
	if kind == "favicon" {
		col, mimeCol, verCol = "FaviconData", "FaviconMime", "FaviconVersion"
	}
	var data []byte
	var mime sql.NullString
	var ver sql.NullInt64
	err := a.db.sql.QueryRow(`SELECT "`+col+`","`+mimeCol+`","`+verCol+`" FROM "SiteSettings" WHERE "Id" = 1`).
		Scan(&data, &mime, &ver)
	if err != nil || len(data) == 0 || mime.String == "" {
		return nil, "", 0, false
	}
	return data, mime.String, ver.Int64, true
}

// validateBrandIcon sniffs the real format from the bytes (the file
// name / declared content type are not trusted): PNG must decode its
// header within dimension caps; ICO must parse as a well-formed icon
// directory whose entries stay inside the file.
func validateBrandIcon(data []byte, kind string) (string, string) {
	if len(data) == 0 {
		return "", "文件为空"
	}
	if len(data) > brandIconMaxBytes {
		return "", "图片过大（上限 512KB）"
	}
	maxDim := brandLogoMaxDim
	if kind == "favicon" {
		maxDim = brandFaviconMaxDim
	}
	if bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		cfg, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return "", "PNG 文件损坏或不是有效的 PNG 图片"
		}
		if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxDim || cfg.Height > maxDim {
			return "", fmt.Sprintf("图片尺寸需在 %d×%d 以内（当前 %d×%d）", maxDim, maxDim, cfg.Width, cfg.Height)
		}
		return "image/png", ""
	}
	if len(data) >= 6 && data[0] == 0 && data[1] == 0 && data[2] == 1 && data[3] == 0 {
		count := int(binary.LittleEndian.Uint16(data[4:6]))
		if count <= 0 || count > 64 || len(data) < 6+16*count {
			return "", "ICO 文件损坏或不是有效的 ICO 图标"
		}
		for i := 0; i < count; i++ {
			e := data[6+16*i : 6+16*(i+1)]
			size := int(binary.LittleEndian.Uint32(e[8:12]))
			off := int(binary.LittleEndian.Uint32(e[12:16]))
			if size <= 0 || off < 6+16*count || off+size > len(data) {
				return "", "ICO 文件损坏或不是有效的 ICO 图标"
			}
			// Entry payload is either a PNG or a BMP/DIB; anything else
			// is a disguised file.
			payload := data[off : off+size]
			isPNG := bytes.HasPrefix(payload, []byte("\x89PNG\r\n\x1a\n"))
			isDIB := len(payload) >= 4 && binary.LittleEndian.Uint32(payload[:4]) >= 40
			if !isPNG && !isDIB {
				return "", "ICO 文件损坏或不是有效的 ICO 图标"
			}
		}
		return "image/x-icon", ""
	}
	return "", "只支持 PNG 或 ICO 图片"
}

func (a *App) saveBrandIcon(kind string, data []byte, mime string) (int64, error) {
	col, mimeCol, verCol := "LogoData", "LogoMime", "LogoVersion"
	if kind == "favicon" {
		col, mimeCol, verCol = "FaviconData", "FaviconMime", "FaviconVersion"
	}
	// Version is a monotonic counter (not a timestamp) so two uploads
	// in the same second still bust the cache.
	var cur sql.NullInt64
	_ = a.db.sql.QueryRow(`SELECT "` + verCol + `" FROM "SiteSettings" WHERE "Id" = 1`).Scan(&cur)
	ver := cur.Int64 + 1
	res, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "SiteSettings" SET "`+col+`" = ?, "`+mimeCol+`" = ?, "`+verCol+`" = ?, "UpdatedAt" = ? WHERE "Id" = 1`),
		data, mime, ver, a.db.now())
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return ver, nil
	}
	_, err = a.db.sql.Exec(a.db.Rebind(
		`INSERT INTO "SiteSettings" ("Id","`+col+`","`+mimeCol+`","`+verCol+`","UpdatedAt") VALUES (1, ?, ?, ?, ?)`),
		data, mime, ver, a.db.now())
	return ver, err
}

func (a *App) clearBrandIcon(kind string) error {
	col, mimeCol, verCol := "LogoData", "LogoMime", "LogoVersion"
	if kind == "favicon" {
		col, mimeCol, verCol = "FaviconData", "FaviconMime", "FaviconVersion"
	}
	// Bump the version on clear too: pages stamp ?v=<version>, and a
	// version that goes backwards could resurrect a cached custom icon.
	_, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "SiteSettings" SET "`+col+`" = NULL, "`+mimeCol+`" = '', "`+verCol+`" = COALESCE("`+verCol+`",0) + 1, "UpdatedAt" = ? WHERE "Id" = 1`),
		a.db.now())
	return err
}

// brandIconState is the settings-page view: preview URLs (versioned)
// or "" when the built-in icon is in use.
func (a *App) brandIconState() map[string]any {
	m := a.loadBrandIconMeta()
	out := map[string]any{"logoUrl": "", "faviconUrl": ""}
	if m.hasLogo() {
		out["logoUrl"] = "/console/assets/logo.png?v=" + strconv.FormatInt(m.LogoVersion, 10)
	}
	if m.hasFavicon() {
		out["faviconUrl"] = "/console/assets/favicon.ico?v=" + strconv.FormatInt(m.FaviconVersion, 10)
	}
	return out
}

func brandIconLabel(kind string) string {
	if kind == "favicon" {
		return "favicon"
	}
	return "Logo"
}

// handleUploadBrandIcon POST /api/admin/site-info/{logo|favicon} —
// multipart field "file", super-admin only (route gate).
func (a *App) handleUploadBrandIcon(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, brandIconMaxBytes+(64<<10))
		if err := r.ParseMultipartForm(brandIconMaxBytes); err != nil {
			writeErr(w, http.StatusBadRequest, "上传失败：文件过大（上限 512KB）或格式不正确")
			return
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			writeErr(w, http.StatusBadRequest, "请选择要上传的图片文件")
			return
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, brandIconMaxBytes+1))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "读取上传文件失败")
			return
		}
		mime, msg := validateBrandIcon(data, kind)
		if msg != "" {
			writeErr(w, http.StatusBadRequest, msg)
			return
		}
		if _, err := a.saveBrandIcon(kind, data, mime); err != nil {
			writeInternalErr(w, err)
			return
		}
		a.auditLog(r, auditSettingsUpdate, "settings", "site_"+kind,
			auditDetailf("站点%s变更：上传自定义图标（%s，%d 字节）", brandIconLabel(kind), mime, len(data)))
		writeOK(w, a.brandIconState())
	}
}

// handleClearBrandIcon DELETE /api/admin/site-info/{logo|favicon} —
// restore the built-in icon, super-admin only (route gate).
func (a *App) handleClearBrandIcon(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := a.clearBrandIcon(kind); err != nil {
			writeInternalErr(w, err)
			return
		}
		a.auditLog(r, auditSettingsUpdate, "settings", "site_"+kind,
			auditDetailf("站点%s变更：恢复内置图标", brandIconLabel(kind)))
		writeOK(w, a.brandIconState())
	}
}

// brandIconForAsset maps an embedded icon asset name to the custom
// icon that replaces it. Logo and favicon cross-fall-back: uploading
// only one still rebrands every spot (the other slot serves the same
// image) instead of leaving half the site on the built-in mark.
func brandIconKindForAsset(name string) string {
	switch name {
	case "logo.png", "apple-touch-icon.png", "icon-192x192.png", "icon-512x512.png":
		return "logo"
	case "favicon.ico", "favicon.png", "favicon-16x16.png", "favicon-32x32.png":
		return "favicon"
	}
	return ""
}

// serveBrandAsset answers an icon asset request with the custom icon
// when one is set; returns false to fall through to the embedded file.
func (a *App) serveBrandAsset(w http.ResponseWriter, r *http.Request, name string) bool {
	if name == "site.webmanifest" {
		return a.serveBrandManifest(w, r)
	}
	kind := brandIconKindForAsset(name)
	if kind == "" {
		return false
	}
	data, mime, ver, ok := a.loadBrandIconData(kind)
	if !ok {
		other := "favicon"
		if kind == "favicon" {
			other = "logo"
		}
		data, mime, ver, ok = a.loadBrandIconData(other)
		if !ok {
			return false
		}
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("ETag", `"brand-`+kind+`-`+strconv.FormatInt(ver, 10)+`"`)
	if r.URL.Query().Get("v") != "" {
		// Versioned URL: the version changes on every upload/clear.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		// Root /favicon.ico and other unversioned fetches must pick up
		// a new icon promptly.
		w.Header().Set("Cache-Control", "no-cache")
	}
	if r.Method == http.MethodHead {
		return true
	}
	_, _ = w.Write(data)
	return true
}

// serveBrandManifest renders the PWA manifest with the configured
// site name and versioned custom icons; false = embedded manifest.
func (a *App) serveBrandManifest(w http.ResponseWriter, r *http.Request) bool {
	m := a.loadBrandIconMeta()
	info := a.loadSiteInfo()
	if !m.any() && strings.TrimSpace(info.Name) == "" {
		return false
	}
	admin := strings.HasPrefix(r.URL.Path, "/console/")
	name := info.withDefaults().Name
	short := strings.TrimSpace(info.ShortName)
	if short == "" {
		short = name
	}
	if admin {
		name += " 管理控制台"
	}
	iconSrc, iconType := "icon-512x512.png", "image/png"
	if m.hasLogo() {
		iconSrc = "logo.png?v=" + strconv.FormatInt(m.LogoVersion, 10)
		iconType = m.LogoMime
	} else if m.hasFavicon() {
		iconSrc = "favicon.ico?v=" + strconv.FormatInt(m.FaviconVersion, 10)
		iconType = m.FaviconMime
	}
	manifest := map[string]any{
		"name": name, "short_name": short,
		"start_url": "/", "scope": "/",
		"icons": []map[string]string{
			{"src": iconSrc, "sizes": "any", "type": iconType},
		},
		"theme_color": "#fdf5de", "background_color": "#fdf5de",
		"display": "standalone",
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		return false
	}
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
	return true
}

// stampBrandIcons adds ?v=<version> to the icon URLs in a rendered
// page so a fresh upload is not masked by the browser's icon cache.
// prefix is "/assets/" (public) or "/console/assets/" (admin).
func (a *App) stampBrandIcons(data []byte, prefix string) []byte {
	m := a.loadBrandIconMeta()
	if !m.any() {
		return data
	}
	s := string(data)
	stamp := func(name string, ver int64) {
		if ver <= 0 {
			return
		}
		s = strings.ReplaceAll(s, prefix+name+`"`, prefix+name+"?v="+strconv.FormatInt(ver, 10)+`"`)
	}
	logoVer, favVer := m.LogoVersion, m.FaviconVersion
	if !m.hasLogo() {
		logoVer = favVer
	}
	if !m.hasFavicon() {
		favVer = logoVer
	}
	for _, n := range []string{"logo.png", "apple-touch-icon.png"} {
		stamp(n, logoVer)
	}
	for _, n := range []string{"favicon.ico", "favicon-16x16.png", "favicon-32x32.png", "favicon.png"} {
		stamp(n, favVer)
	}
	stamp("site.webmanifest", max(logoVer, favVer))
	return []byte(s)
}
