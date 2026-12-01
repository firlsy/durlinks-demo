package main

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

//go:embed web/templates/*.html web/static
var webAssets embed.FS

var indexTemplate = template.Must(template.New("index.html").Funcs(template.FuncMap{
	"short": shortURL,
	"head":  headStrings,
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
	Title             string
	LinkType          string
	GroupName         string
	Platform          string
	Version           string
	Summary           string
	ExtractCode       string
	ExpireAt          string
	AllURLs           []string
	SubLinks          []SubLinkDto
	Tags              []string
	IsAI              bool
	IsSub             bool
	ImportSourceLabel string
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
	// Dropdown candidates for the submission dialog: same source as the admin "new link"
	// form; users can only pick, not create.
	Cats CategoryOptionsDto

	base url.Values
}

// Link builds a URL with the current query conditions; ("libraryId", 0) removes that
// parameter, and page is always cleared then reset as needed.
func (d webData) Link(kv ...any) string {
	v := url.Values{}
	for k, vals := range d.base {
		for _, x := range vals {
			v.Add(k, x)
		}
	}
	v.Del("page")
	for i := 0; i+1 < len(kv); i += 2 {
		k := fmt.Sprint(kv[i])
		val := fmt.Sprint(kv[i+1])
		if val == "" || val == "0" {
			v.Del(k)
			continue
		}
		v.Set(k, val)
	}
	if len(v) == 0 {
		return "/"
	}
	return "/?" + v.Encode()
}

func toLinkView(it LinkDto) linkView {
	v := linkView{
		Title: it.Title, LinkType: it.LinkType, GroupName: it.GroupName,
		Platform: ptrStr(it.Platform), Version: ptrStr(it.Version),
		Summary: ptrStr(it.Summary), ExtractCode: ptrStr(it.ExtractCode), ExpireAt: ptrStr(it.ExpireAt),
		SubLinks: it.SubLinks, Tags: it.Tags,
		IsAI:              it.ImportSource == ImportAI,
		IsSub:             it.ImportSource == ImportSubmission,
		ImportSourceLabel: it.ImportSourceLabel,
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
	return v
}

// handleWebIndex GET / — server-renders the search page; interactions use plain forms and
// links, with no frontend framework.
func (a *App) handleWebIndex(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	page := queryInt(r, "page", 1)
	if page < 1 {
		page = 1
	}
	source := strings.TrimSpace(qs.Get("source"))

	// Page size: only whitelist values accepted; anything else (including junk or negative)
	// falls back to 20
	size := queryInt(r, "size", webPageSizes[0])
	if !webPageSizeAllowed(size) {
		size = webPageSizes[0]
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
	}
	if source == "0" || source == "1" || source == "2" {
		if n, err := strconv.Atoi(source); err == nil {
			s := ImportSource(n)
			lq.ImportSource = &s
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

	libs, _ := a.publicLibraries("web")
	filters, _ := a.publicFilterOptions("web")
	cats, _ := a.categoryOptions()
	// Submissions only allow link types from the backend whitelist, so a custom type shown
	// in the dropdown is not silently reverted when saving
	cats.LinkTypes = append([]string{}, linkTypeWhitelist...)

	data := webData{
		Q: lq.Q, Group: lq.Group, Tag: lq.Tag, Platform: lq.Platform, Source: source,
		Page: page, Total: total, TotalPages: totalPages, MaxPage: maxPage,
		PrevPage: page - 1, NextPage: page + 1,
		PageSize: size, PageSizes: webPageSizes,
		Filters: filters, Libraries: libs, Cats: cats,
		base: qs,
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
	for _, it := range items {
		data.Items = append(data.Items, toLinkView(it))
	}

	var buf bytes.Buffer
	if err := indexTemplate.Execute(&buf, data); err != nil {
		a.logf("渲染用户端首页失败：%v", err)
		writeErr(w, http.StatusInternalServerError, "页面渲染失败")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(buf.Bytes())
}

// handleWebAssets serves embedded static assets under /assets/ (css / favicon).
func (a *App) handleWebAssets(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/assets/")
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" || strings.Contains(rel, "..") {
		http.NotFound(w, r)
		return
	}
	data, err := webAssets.ReadFile("web/static/" + rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentTypeFor(rel))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("Content-Length", itoa(len(data)))
	_, _ = w.Write(data)
}
