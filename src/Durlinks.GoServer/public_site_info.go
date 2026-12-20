package main

// Public site information + version (native client, 7A): the two
// anonymous public-port endpoints a client calls at startup before
// it knows anything about the deployment — GET /api/site-info for
// branding / announcement / feature switches, GET /api/version for
// compatibility checks. Both stay available in maintenance mode
// (unlike the public data reads, which answer 503): the client
// needs site-info precisely to render the maintenance notice, and
// version to tell a down-for-maintenance server from a wrong URL.
//
// site-info exposes display fields only. Management values that
// happen to live on the same SiteSettings row (share/feedback rate
// limits, notification config, secrets) never leave through here;
// the admin form of this data stays GET /api/admin/site-info.

import (
	"net/http"
	"strconv"
)

// apiContractVersion is the client-facing API contract version,
// bumped only on breaking changes to the public/client surface.
// It is independent of AppVersion (the release number).
const apiContractVersion = 1

type publicSiteInfo struct {
	Name            string `json:"name"`
	ShortName       string `json:"shortName"`
	Subtitle        string `json:"subtitle"`
	Contact         string `json:"contact"`
	Icp             string `json:"icp"`
	Copyright       string `json:"copyright"`
	LogoURL         string `json:"logoUrl"`
	FaviconURL      string `json:"faviconUrl"`
	DefaultLanguage string `json:"defaultLanguage"`
	Announcement    struct {
		Enabled bool   `json:"enabled"`
		Text    string `json:"text"`
	} `json:"announcement"`
	Features struct {
		SubmitEnabled      bool `json:"submitEnabled"`
		FeedbackEnabled    bool `json:"feedbackEnabled"`
		FeaturedTabEnabled bool `json:"featuredTabEnabled"`
		HotTabEnabled      bool `json:"hotTabEnabled"`
		RssEnabled         bool `json:"rssEnabled"`
		ShareBoxEnabled    bool `json:"shareBoxEnabled"`
	} `json:"features"`
	PageSize        int    `json:"pageSize"`
	DefaultSort     string `json:"defaultSort"`
	ShareExpireDays int    `json:"shareExpireDays"`
	Maintenance     struct {
		Enabled bool   `json:"enabled"`
		Text    string `json:"text"`
	} `json:"maintenance"`
}

// handlePublicSiteInfo GET /api/site-info — public port, anonymous,
// maintenance-proof. Name/subtitle fall back to the built-in
// branding (unlike the admin form, which keeps "" for placeholders):
// a client renders these verbatim. Logo/favicon URLs are relative
// to the public base URL and always present — the /assets paths
// serve the custom upload when one exists, the built-in icon
// otherwise; the ?v= stamp appears only for custom icons so
// clients can cache-bust after an upload.
func (a *App) handlePublicSiteInfo(w http.ResponseWriter, r *http.Request) {
	info := a.loadSiteInfo().withDefaults()
	fc := a.loadFrontControls()
	icons := a.loadBrandIconMeta()

	var out publicSiteInfo
	out.Name = info.Name
	out.ShortName = info.ShortName
	if out.ShortName == "" {
		// Same fallback as the web manifest: clients render
		// shortName unconditionally (app title / splash).
		out.ShortName = out.Name
	}
	out.Subtitle = info.Subtitle
	out.Contact = info.Contact
	out.Icp = info.Icp
	out.Copyright = info.Copyright
	out.LogoURL = "/assets/logo.png"
	if icons.hasLogo() {
		out.LogoURL += "?v=" + strconv.FormatInt(icons.LogoVersion, 10)
	}
	out.FaviconURL = "/assets/favicon.ico"
	if icons.hasFavicon() {
		out.FaviconURL += "?v=" + strconv.FormatInt(icons.FaviconVersion, 10)
	}
	out.DefaultLanguage = a.loadDefaultLanguage()
	out.Announcement.Enabled = fc.AnnouncementEnabled
	if fc.AnnouncementEnabled {
		// The stored text is display data only while the bar is on;
		// a disabled announcement must not leak its draft wording.
		out.Announcement.Text = fc.Announcement
	}
	out.Features.SubmitEnabled = fc.SubmitEnabled
	out.Features.FeedbackEnabled = a.loadFeedbackEnabled()
	out.Features.FeaturedTabEnabled = fc.FeaturedTabEnabled
	out.Features.HotTabEnabled = fc.HotTabEnabled
	out.Features.RssEnabled = fc.RssEnabled
	out.Features.ShareBoxEnabled = a.loadShareBoxEnabled()
	out.PageSize = fc.PageSize
	out.DefaultSort = fc.DefaultSort
	out.ShareExpireDays = fc.ShareExpireDays
	out.Maintenance.Enabled = fc.MaintenanceEnabled
	if fc.MaintenanceEnabled {
		out.Maintenance.Text = fc.MaintenanceText
	}
	writeOK(w, out)
}

// handlePublicVersion GET /api/version — public port, anonymous,
// maintenance-proof. name is the product brand (not the configured
// site name): clients use it to confirm they reached a DurLinks-demo
// server at all.
func (a *App) handlePublicVersion(w http.ResponseWriter, r *http.Request) {
	writeOK(w, map[string]any{
		"name":       defaultSiteName,
		"version":    AppVersion,
		"apiVersion": apiContractVersion,
	})
}
