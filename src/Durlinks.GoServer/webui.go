package main

import (
	"bytes"
	"crypto/sha1"
	"embed"
	"encoding/hex"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

//go:embed web/templates/*.html web/static
var webAssets embed.FS

// webAssetVersion derives a short content hash of the public CSS, the same
// cache-busting approach as the admin console's assetVersion: editing app.css
// changes the ?v= query on the next build, so visitors never keep a stale
// stylesheet after a UI change ships.
func webAssetVersion() string {
	data, err := webAssets.ReadFile("web/static/css/app.css")
	if err != nil {
		return "0"
	}
	sum := sha1.Sum(data)
	return hex.EncodeToString(sum[:])[:10]
}

var indexTemplate = template.Must(template.New("index.html").Funcs(template.FuncMap{
	"short":  shortURL,
	"domain": domainOrShort,
	"head":   headStrings,
}).ParseFS(webAssets, "web/templates/index.html"))

// Public page-size options; the first is the default. Sync with publicMaxPageSize
// when changing this.
var webPageSizes = []int{20, 50, 100, 200, 500, 1000}

func webPageSizeAllowed(n int) bool {
	for _, s := range webPageSizes {
		if s == n {
			return true
		}
	}
	return false
}

// shortURL truncates for display; the full address remains in href.
func shortURL(u string) string {
	r := []rune(u)
	if len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return u
}

// domainOrShort shows only the host of a link in the URL chip (the full address
// stays in href and in the title attribute); non-web schemes have no host, so
// they fall back to the truncated full address instead of rendering empty.
func domainOrShort(u string) string {
	if d := extractDomain(u); d != "" {
		return d
	}
	return shortURL(u)
}

// headStrings truncates the candidate list: groups/platforms can hold thousands of
// entries, and stuffing them all into a datalist would bloat the first-screen HTML.
func headStrings(items []string, n int) []string {
	if n > 0 && len(items) > n {
		return items[:n]
	}
	return items
}

// linkView is the flattened structure for templates: LinkDto contains many *string
// fields, and feeding them into a template outputs pointer addresses.
type linkView struct {
	// ID is carried only for the click beacon (data-click-id on main-URL
	// anchors); nothing else on the card needs it.
	ID    int
	Title string
	// TitleShort is the first 50 runes of Title plus "…" when the
	// title is longer (TitleLong); the card shows it with an
	// expand/collapse toggle so a very long name cannot stretch
	// the card. Copy-name still copies the full Title.
	TitleShort  string
	TitleLong   bool
	LinkType    string
	GroupName   string
	Platform    string
	Version     string
	Summary     string
	ExtractCode string
	ExpireAt    string
	PrimaryURL  string
	AllURLs     []string
	SubLinks    []SubLinkDto
	Tags        []string
	// IconURL is the site favicon resolved when the link was saved (site_icon.go);
	// empty when no usable icon was found, and the template then shows no icon.
	IconURL string
	// CheckStatus / CheckStatusLabel carry the latest link check into the public
	// list (populated for public queries in store.go); empty means never checked.
	CheckStatus      string
	CheckStatusLabel string
	// IsDead marks a link whose last check failed (broken / blocked / warn /
	// unreachable / timeout — the same 5-state set as checkFailedStatuses),
	// so the public card greys out. The pill text keeps the per-status label
	// for blocked ("受限"); the other dead statuses share the "已失效" pill.
	// A browser-source failure never greys the card: the browser probe
	// cannot read cross-origin status, so its failure is not evidence
	// the link is dead — the status pill still shows neutrally.
	IsDead bool
	// IsStarred marks a featured link so ordinary lists and search
	// results can carry the ⭐ 精选 badge (F round); the featured tab
	// itself does not repeat it.
	IsStarred bool
}

// webData is the rendering context of the public home page. Link() builds URLs while
// keeping the current filters.
type webData struct {
	Q        string
	Group    string
	Tag      string
	Platform string
	Source   string

	Page       int
	Total      int
	TotalPages int
	MaxPage    int
	PrevPage   int
	NextPage   int
	PageSize   int
	PageSizes  []int

	Items      []linkView
	Filters    FilterOptionsDto
	Libraries  []LibraryDto
	SelLibrary int
	LibName    string
	// Featured is the "精选" tab: only starred links, across all libraries.
	// It clears the library filter — a featured link is featured wherever
	// it lives — but composes with the search filters (q/group/tag/platform).
	Featured bool
	// FeaturedCount is the public featured total for the tab badge
	// (countFeatured public scope — same visibility as the tab list,
	// independent of the current search filters).
	FeaturedCount int
	// Hot is the "热门" tab: clicked links ranked by click total, across
	// all libraries, same composition rules as Featured. The two tabs are
	// mutually exclusive; featured wins a hand-made ?featured=1&hot=1.
	Hot bool
	// HotMode is the hot tab's current ranking: "1" cumulative,
	// "week" last 7 days, "" when the hot tab is off. SSR renders it
	// directly (hidden search input, switch on-state, count label) so
	// the page is correct with JavaScript disabled; the inline script
	// only re-syncs the same state.
	HotMode string
	// DefaultLibrary is the ID of the default publish library: the first entry
	// of Libraries, which publicLibraries returns ordered by SortOrder, Id
	// (the seeded "默认发布库" has SortOrder 0). The submission dialog defaults
	// to it instead of following the library currently being browsed.
	DefaultLibrary int
	// Dropdown candidates for the submission dialog: same source as the admin "new link"
	// form; users can only pick, not create.
	Cats CategoryOptionsDto
	// AssetCSS is the content hash of the public stylesheet (?v= cache busting).
	AssetCSS string
	// Theme is the public front theme (data-theme on <html>).
	Theme string
	// Site is the configured site information (name/subtitle/contact/
	// ICP/copyright) with built-in defaults filled in.
	Site siteInfo
	// ShareDailyLimit is the per-IP daily cap on minting 收纳箱 share
	// links (0 = unlimited), shown in the box dialog subtitle.
	ShareDailyLimit int
	// ShareBoxEnabled is the 收纳箱 master switch; off hides the card
	// buttons, floating box and dialog entirely.
	ShareBoxEnabled bool
	// FeedbackEnabled is the 问题反馈 master switch; off hides the
	// feedback button and dialog entirely.
	FeedbackEnabled bool
	// Controls is the super-admin front-end control set （投稿/公告/
	// Tab/RSS 开关、每页条数、默认排序、维护模式、分享有效期）.
	Controls frontControls
	// Lang is the resolved page language (cookie > site default);
	// I18N is the same message table as a JS object for inline
	// scripts, so JS wording never drifts from the template's.
	Lang string
	I18N template.JS

	base url.Values
}

// T looks up a front-site message in the page language.
func (d webData) T(key string) string { return tr(d.Lang, key) }

// Tf is T with fmt arguments, returned as HTML for the few lines
// that embed markup (the result count's <b>). The message text is
// trusted (it carries that markup), but arguments are not: string
// arguments are HTML-escaped first, since call sites pass the raw
// search keyword and the admin-set site name. Numeric arguments
// pass through untouched.
func (d webData) Tf(key string, args ...any) template.HTML {
	escaped := make([]any, len(args))
	for i, arg := range args {
		if s, ok := arg.(string); ok {
			escaped[i] = html.EscapeString(s)
		} else {
			escaped[i] = arg
		}
	}
	return template.HTML(trf(d.Lang, key, escaped...))
}

// Link builds a URL with the current query conditions; ("libraryId", 0) removes that
// parameter, and page is always cleared then reset as needed.
func (d webData) Link(kv ...any) string {
	v := queryLink(d.base, []string{"page"}, kv...)
	if len(v) == 0 {
		return "/"
	}
	return "/?" + v.Encode()
}

func toLinkView(it LinkDto, lang string) linkView {
	v := linkView{
		ID:    it.ID,
		Title: it.Title, LinkType: it.LinkType, GroupName: it.GroupName,
		Platform: ptrStr(it.Platform), Version: ptrStr(it.Version),
		Summary: ptrStr(it.Summary), ExtractCode: ptrStr(it.ExtractCode), ExpireAt: ptrStr(it.ExpireAt),
		SubLinks: it.SubLinks, Tags: it.Tags,
		IconURL: it.IconURL,
		// The import source is deliberately not carried to the public list: it is
		// an internal field, and the card's top-right slot now shows the link's
		// check status instead.
		CheckStatus:      it.CheckStatus,
		CheckStatusLabel: checkStatusLabelLang(lang, it.CheckStatus),
		IsDead:           checkFailed(it.CheckStatus) && it.CheckSource != "browser",
		IsStarred:        it.IsStarred,
	}
	if r := []rune(v.Title); len(r) > 50 {
		v.TitleShort = string(r[:50]) + "…"
		v.TitleLong = true
	} else {
		v.TitleShort = v.Title
	}
	// Show the primary URL and LinkUrls together, deduplicated
	seen := map[string]bool{}
	if strings.TrimSpace(it.URL) != "" {
		v.AllURLs = append(v.AllURLs, it.URL)
		seen[it.URL] = true
	}
	for _, u := range it.Urls {
		if u != "" && !seen[u] {
			v.AllURLs = append(v.AllURLs, u)
			seen[u] = true
		}
	}
	if len(v.AllURLs) > 0 {
		v.PrimaryURL = v.AllURLs[0]
	}
	return v
}

// fillCheckSources loads CheckSource for one page of public items so
// toLinkView can exclude browser-source failures from IsDead. A query
// failure leaves sources empty (the pre-existing grey-out behaviour).
func (a *App) fillCheckSources(items []LinkDto) {
	if len(items) == 0 {
		return
	}
	ids := make([]int, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	sources := map[int]string{}
	for _, chunk := range chunkInts(ids, maxINChunk) {
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id", COALESCE("CheckSource",'') FROM "Links" WHERE "Id" IN (`+placeholders(len(chunk))+`)`), intsToArgs(chunk)...)
		if err != nil {
			a.logf("读取检测来源失败，前台置灰按服务端口径：%v", err)
			return
		}
		for rows.Next() {
			var id int
			var source string
			if err := rows.Scan(&id, &source); err == nil {
				sources[id] = source
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			a.logf("读取检测来源失败，前台置灰按服务端口径：%v", err)
			return
		}
	}
	for i := range items {
		items[i].CheckSource = sources[items[i].ID]
	}
}

// sortParamAllowed gates an explicit ?sort= value on the tab
// switches: with the 热门/精选 tab off, ?sort=hot|featured must not
// reproduce that tab's ranking on the normal list (the ?hot=1 /
// ?featured=1 parameters are gated the same way in handleWebIndex).
// The configured DefaultSort is the super admin's own choice and is
// not gated here.
func sortParamAllowed(sort string, controls frontControls) bool {
	switch sort {
	case frontSortHot:
		return controls.HotTabEnabled
	case frontSortFeatured:
		return controls.FeaturedTabEnabled
	default:
		return validFrontSort(sort)
	}
}

// hotModeOf names the hot ranking a query is in, for SSR (see
// webData.HotMode). Featured wins over hot, so a featured query is "".
func hotModeOf(lq LinkQuery) string {
	switch {
	case lq.HotWeek:
		return "week"
	case lq.HotOnly:
		return "1"
	default:
		return ""
	}
}

// handleWebIndex GET / — server-renders the search page; interactions use plain forms and
// links, with no frontend framework.
func (a *App) handleWebIndex(w http.ResponseWriter, r *http.Request) {
	lang := a.pageLang(r)
	controls := a.loadFrontControls()
	if a.renderMaintenance(w, r, controls) {
		return
	}
	qs := r.URL.Query()
	page := queryInt(r, "page", 1)
	if page < 1 {
		page = 1
	}
	source := strings.TrimSpace(qs.Get("source"))

	// Page size: explicit ?size= accepts the whitelist plus the
	// configured default; no parameter uses the configured default
	// （前台管控 每页条数）.
	size := controls.PageSize
	if qs.Has("size") {
		if n := queryInt(r, "size", 0); webPageSizeAllowed(n) || n == controls.PageSize {
			size = n
		}
	}

	lq := LinkQuery{
		Q:         strings.TrimSpace(qs.Get("q")),
		Group:     strings.TrimSpace(qs.Get("group")),
		Tag:       strings.TrimSpace(qs.Get("tag")),
		Platform:  strings.TrimSpace(qs.Get("platform")),
		Channel:   "web",
		Page:      page,
		PageSize:  size,
		LibraryID: queryIntPtr(r, "libraryId"),
		// Tab switches: a disabled tab's parameter is ignored, so a
		// hand-made ?featured=1 / ?hot=1 lands on the normal list.
		StarredOnly: controls.FeaturedTabEnabled && qs.Get("featured") == "1",
		HotOnly:     controls.HotTabEnabled && qs.Get("hot") == "1",
		HotWeek:     controls.HotTabEnabled && qs.Get("hot") == "week",
	}
	// Default sort applies when no tab is selected; an explicit
	// ?sort=latest|hot|featured wins over the configured default,
	// except a sort naming a disabled tab is ignored (falls back
	// to the configured default) so it cannot bypass the switch.
	if !lq.StarredOnly && !lq.HotOnly && !lq.HotWeek {
		lq.Sort = controls.DefaultSort
		if s := qs.Get("sort"); sortParamAllowed(s, controls) {
			lq.Sort = s
		}
	}
	// Featured is cross-library: a library filter would only narrow the
	// featured set, so it is dropped when the tab is on. Same for hot
	// (cumulative and weekly alike; featured wins over both).
	if lq.StarredOnly {
		lq.LibraryID = nil
		lq.HotOnly = false
		lq.HotWeek = false
	} else if lq.HotOnly || lq.HotWeek {
		lq.LibraryID = nil
	}
	if source == "0" || source == "1" || source == "2" {
		if n, err := strconv.Atoi(source); err == nil {
			s := ImportSource(n)
			lq.ImportSource = &s
		}
	}

	// A stale ?libraryId= naming a site-hidden (or deleted / web-hidden)
	// library normalizes to the unfiltered view instead of an empty page
	// with a blank library name.
	libs, _ := a.publicLibraries("web")
	if lq.LibraryID != nil {
		found := false
		for _, l := range libs {
			if l.ID == *lq.LibraryID {
				found = true
				break
			}
		}
		if !found {
			lq.LibraryID = nil
		}
	}

	// Count → clamp page → fetch: out-of-range pages land on the last page instead of
	// querying an empty page then fixing the display
	items, total, page, size, err := a.db.queryLinksClamped(lq, true, publicMaxPageSize)
	if err != nil {
		// Externally return only a fixed message: SQL fragments, table names, driver info
		// must not appear on a public page
		writeInternalErr(w, err)
		return
	}
	lq.Page = page

	totalPages := 0
	if size > 0 {
		totalPages = (total + size - 1) / size
	}
	maxPage := totalPages
	if maxPage < 1 {
		maxPage = 1
	}

	filters, _ := a.publicFilterOptions("web")
	cats, _ := a.categoryOptions()
	// Submissions only allow link types from the backend whitelist, so a custom type shown
	// in the dropdown is not silently reverted when saving
	cats.LinkTypes = append([]string{}, linkTypeWhitelist...)

	pageSizes := webPageSizes
	if !webPageSizeAllowed(controls.PageSize) {
		pageSizes = append([]int{}, webPageSizes...)
		pageSizes = append(pageSizes, controls.PageSize)
		for i := 1; i < len(pageSizes); i++ {
			for j := i; j > 0 && pageSizes[j] < pageSizes[j-1]; j-- {
				pageSizes[j], pageSizes[j-1] = pageSizes[j-1], pageSizes[j]
			}
		}
	}
	data := webData{
		Q: lq.Q, Group: lq.Group, Tag: lq.Tag, Platform: lq.Platform, Source: source,
		Page: page, Total: total, TotalPages: totalPages, MaxPage: maxPage,
		PrevPage: page - 1, NextPage: page + 1,
		PageSize: size, PageSizes: pageSizes,
		Controls: controls,
		Filters:  filters, Libraries: libs, Cats: cats,
		AssetCSS:        webAssetVersion(),
		Theme:           a.loadThemes().PublicTheme,
		Site:            localizeSiteSubtitle(lang, a.loadSiteInfo().withDefaults()),
		Lang:            lang,
		I18N:            i18nJSON(lang),
		ShareDailyLimit: a.loadShareDailyLimit(),
		ShareBoxEnabled: a.loadShareBoxEnabled(),
		FeedbackEnabled: a.loadFeedbackEnabled(),
		Featured:        lq.StarredOnly,
		Hot:             lq.HotOnly || lq.HotWeek,
		HotMode:         hotModeOf(lq),
		base:            qs,
	}
	if len(libs) > 0 {
		data.DefaultLibrary = libs[0].ID
	}
	if lq.LibraryID != nil {
		data.SelLibrary = *lq.LibraryID
		for _, l := range libs {
			if l.ID == *lq.LibraryID {
				data.LibName = l.Name
				break
			}
		}
	}
	// The public query strips CheckSource (admin-only in the DTO), but
	// IsDead needs it: a browser-source failure must not grey the
	// card. Fill it server-side for this page only — it never reaches
	// the template or any public JSON.
	if n, err := a.db.countFeatured(true); err == nil {
		data.FeaturedCount = n
	}
	a.fillCheckSources(items)
	for _, it := range items {
		data.Items = append(data.Items, toLinkView(it, lang))
	}

	var buf bytes.Buffer
	if err := indexTemplate.Execute(&buf, data); err != nil {
		a.logf("渲染用户端首页失败：%v", err)
		writeErr(w, http.StatusInternalServerError, tr(lang, "pageRenderFail"))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(a.stampBrandIcons(buf.Bytes(), "/assets/"))
}

// handleWebAssets serves embedded static assets under /assets/ (css / favicon).
func (a *App) handleWebAssets(w http.ResponseWriter, r *http.Request) {
	if a.serveBrandAsset(w, r, strings.TrimPrefix(r.URL.Path, "/assets/")) {
		return
	}
	serveEmbedded(w, r, webAssets, "web/static", "/assets/")
}
