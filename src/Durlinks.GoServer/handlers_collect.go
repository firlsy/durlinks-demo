package main

import (
	"bytes"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
)

// Bookmarklet collect page (G1): the zero-install one-click save.
// The bookmarklet (generated in the task center, admin.js
// initBookmarklet) opens /collect?url=...&title=... on the admin
// origin in a popup/new tab. The page pre-fills URL/title, lets the
// admin pick the target library, warns about exact/variant
// duplicates already in the repo, and creates a recognition task —
// AI fills the fields, the admin confirms the import in the task
// center. Nothing is written until that confirm.

var collectTemplate = template.Must(template.ParseFS(adminAssets, "webadmin/templates/collect.html"))

// safeNextPath validates a post-login return path: only the collect
// page (with its query) may be returned to, so ?next= can never
// become an open redirect.
func safeNextPath(next string) string {
	next = strings.TrimSpace(next)
	if next == "/collect" || strings.HasPrefix(next, "/collect?") {
		return next
	}
	return ""
}

// validateCollectURL is the admin-side URL rule for the bookmarklet:
// http/https/ftp with a host, no embedded credentials, no dangerous
// schemes. Unlike public submission it does NOT reject private /
// loopback hosts — collecting an intranet page is a legitimate
// admin act; the recognition fetch itself stays SSRF-hardened and
// simply falls back to the page title when it cannot fetch.
func validateCollectURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("请填写链接地址")
	}
	if len(s) > linkCapURLBytes {
		return "", errors.New("链接过长")
	}
	cleaned, err := sanitizeLinkURL(s)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(cleaned)
	if err != nil || u.Host == "" {
		return "", errors.New("链接格式不正确，请检查一下")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "ftp":
	default:
		return "", errors.New("只支持 http / https / ftp 链接")
	}
	if u.User != nil {
		return "", errors.New("链接不能包含用户名或密码")
	}
	return u.String(), nil
}

type collectData struct {
	URL        string
	Title      string
	URLError   string
	Libs       []LibraryDto
	Duplicates []SuspectedDuplicate
	User       string
	Theme      string
	SiteName   string
}

// handleCollectPage GET /collect?url=&title= — bookmarklet landing.
// Unauthenticated visits bounce to the login page with ?next=
// carrying the full collect URL, so login (and the MFA step) return
// here with the parameters intact.
func (a *App) handleCollectPage(w http.ResponseWriter, r *http.Request) {
	user, claims := a.authFromRequest(r)
	if user == nil {
		next := "/collect"
		if q := r.URL.RawQuery; q != "" {
			next += "?" + q
		}
		http.Redirect(w, r, "/?next="+url.QueryEscape(next), http.StatusFound)
		return
	}
	qs := r.URL.Query()
	rawURL := strings.TrimSpace(qs.Get("url"))
	urlTooLong := len(rawURL) > linkCapURLBytes
	if urlTooLong {
		// Display-truncate on a rune boundary only (a byte cut could
		// split a multi-byte character); the page reports 链接过长
		// below instead of silently prefilling a different link.
		rawURL = string(truncateUTF8([]byte(rawURL), linkCapURLBytes))
	}
	title := strings.TrimSpace(qs.Get("title"))
	if runes := []rune(title); len(runes) > linkCapTitle {
		title = string(runes[:linkCapTitle])
	}
	data := collectData{URL: rawURL, Title: title, User: claims.UniqueName, Theme: a.effectiveAdminTheme(user.ID), SiteName: a.loadSiteInfo().withDefaults().Name}
	if libs, err := a.queryLibraries(false); err == nil {
		data.Libs = libs
	}
	if urlTooLong {
		data.URLError = "链接过长"
	} else if rawURL != "" {
		if cleaned, err := validateCollectURL(rawURL); err != nil {
			data.URLError = err.Error()
		} else {
			data.URL = cleaned
			// Exact + variant duplicates across every site-visible
			// library (the admin may be collecting into any of them);
			// hint only — creating the task stays allowed.
			data.Duplicates, _ = a.findSuspectedDuplicates(cleaned, suspectedScope{IncludeNull: true})
		}
	}
	var buf bytes.Buffer
	if err := collectTemplate.ExecuteTemplate(&buf, "collect.html", data); err != nil {
		a.logf("渲染收藏页失败：%v", err)
		writeErr(w, http.StatusInternalServerError, "页面渲染失败")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(a.stampBrandIcons(buf.Bytes(), "/console/assets/"))
}
