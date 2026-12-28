package main

import (
	"bytes"
	"crypto/sha1"
	"embed"
	"encoding/hex"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

//go:embed webadmin/templates/*.html webadmin/static
var adminAssets embed.FS

// assetVersion derives short content hashes for the embedded CSS/JS so cache busting
// is automatic: editing admin.css / admin.v2.css / admin.js changes the URL query on
// the next build. admin.v2.css carries the v2 console layer, so it must be part of
// the CSS hash — otherwise a style change ships but browsers keep the cached file.
var assetVersion = func() (css, js string) {
	return shortHash("webadmin/static/admin.css") + shortHash("webadmin/static/admin.v2.css"), shortHash("webadmin/static/admin.js")
}

func shortHash(name string) string {
	b, err := adminAssets.ReadFile(name)
	if err != nil {
		return "0"
	}
	sum := sha1.Sum(b)
	return hex.EncodeToString(sum[:])[:10]
}

// linkRowsData drives the shared link table. The publish page shows the check column
// (status badge + per-row 检测 button), the grouped page does not; everything else is the
// same markup, so one define serves both and the two lists cannot drift apart.
// WithSelect adds the checkbox column feeding each page's bulk bar
// (publish/featured/categories all multi-select since the manual-ok
// batch buttons landed on all three). WithRowAI keeps the per-row
// AI 补料 menu item (featured/categories; publish dropped it for the
// batch enrich bar).
type linkRowsData struct {
	Links      []LinkDto
	WithCheck  bool
	WithSelect bool
	// WithStarSort adds the featured manual-order up/down buttons
	// (featured view only, F round).
	WithStarSort bool
	WithRowAI    bool
}

func linkRowsOf(links []LinkDto, withCheck, withSelect, withStarSort, withRowAI bool) linkRowsData {
	return linkRowsData{Links: links, WithCheck: withCheck, WithSelect: withSelect,
		WithStarSort: withStarSort, WithRowAI: withRowAI}
}

var adminTemplate = template.Must(template.New("admin.html").Funcs(template.FuncMap{
	"ptr":   func(p *string) string { return ptrStr(p) },
	"isAI":  func(s ImportSource) bool { return s == ImportAI },
	"isSub": func(s ImportSource) bool { return s == ImportSubmission },
	// dead marks rows whose link check failed (404 / unreachable / timeout ...), so
	// the list can grey them out without the template knowing the status vocabulary.
	"dead": checkFailed,
	// rows builds the shared link-table context; head and rows must receive the same
	// value so the column count cannot drift apart.
	"rows": linkRowsOf,
	"join": strings.Join,
	"sub":  func(a, b int) int { return a - b },
	// ver renders the console footer version from the single AppVersion constant, so the
	// badge cannot drift away from what `durlinks-server --version` reports.
	"ver": func() string { return AppVersion },
	// yyyy-MM-dd
	"date": func(v string) string {
		if len(v) >= 10 {
			return v[:10]
		}
		return v
	},
	// yyyy-MM-dd HH:mm (UTC, from the ISO timestamp); used where the time of
	// day matters, e.g. user creation time. Falls back to the raw value when
	// the string is too short to hold a time.
	"datetime": func(v string) string {
		if len(v) >= 16 {
			return v[:10] + " " + v[11:16]
		}
		return v
	},
}).ParseFS(adminAssets, "webadmin/templates/admin.html"))

var navTitles = map[string]string{
	"dashboard":   "数据看板",
	"publish":     "发布管理",
	"featured":    "精选频道",
	"tasks":       "任务中心",
	"submissions": "前端管理",
	"categories":  "分组管理",
	"users":       "用户管理",
	"llm":         "LLM 设置",
	"account":     "系统设置",
	"audit":       "审计日志",
}

var adminPageSizes = []int{20, 50, 100, 200, 500, 1000}

// adminData is the rendering context of the admin console.
type adminData struct {
	View      string
	Title     string
	User      string
	Role      string
	Initial   string
	NavFolded bool

	Stats map[string]int
	// BarManual..BarDownload are bar HEIGHTS, relative within their own chart
	// (minimum 6 so a rare bar stays visible) — never percentage labels. The
	// labels next to them come from Bar*Pct (real share of all links) and
	// Bar*N (real counts).
	BarManual, BarAI, BarSub, BarNetdisk, BarDownload                int
	BarManualN, BarAIN, BarSubN, BarNetdiskN, BarDownloadN           int
	BarManualPct, BarAIPct, BarSubPct, BarNetdiskPct, BarDownloadPct int
	// Dashboard "AI providers": usable=fully configured (endpoint+key+model), failed=incomplete
	LlmTotal  int
	LlmUsable int
	LlmFailed int

	Libs []LibraryDto
	// ManageLibs includes site-hidden libraries; only the manage dialog uses it.
	ManageLibs          []LibraryDto
	ManageAllCount      int
	UnassignedCount     int
	SiteHiddenLibCount  int
	SiteHiddenLinkCount int
	CurLib              int
	AllCount            int
	CurLibName          string
	// Import target: with lib=0 (all-libraries view) imports land in the default
	// (first) library, so the import modal shows the real destination name.
	ImportLibID   int
	ImportLibName string

	Links   []LinkDto
	Editing *LinkDto
	Cats    CategoryOptionsDto

	// Submission management
	PendingCount int
	SubState     int
	SubCounts    map[int]int
	// Batch counts for the submissions tabs (0 pending / 1 approved / 2 rejected /
	// 3 partial). The SSR tab numbers must use batches, not items: the JS list
	// renders batches, and item counts would visibly flip after the first load.
	SubBatchCounts map[int]int
	// Dashboard "submission overview": the four figures are flattened so templates
	// don't have to dig through a map
	SubPending  int
	SubApproved int
	SubRejected int
	SubAll      int
	SubRate     int
	Submissions []SubmissionRow
	SubTotal    int
	SubPage     int
	SubMax      int
	SubPrev     int
	SubNext     int
	SubSize     int
	SubPageNums []int

	// Recognition task center: the sidebar badge counts tasks still waiting to be
	// imported (running/ready), so a submitted task is not forgotten.
	TaskCount int
	TaskOpen  int
	// FeaturedCount drives the 精选频道 sidebar badge (admin featured
	// scope: hidden/pending starred included, site-hidden excluded).
	FeaturedCount int
	// DefaultLibID is where tasks dispatched from the task center land
	// (the same "default library" the import dialog falls back to).
	DefaultLibID int

	Q              string
	Src            string
	ContentChanged bool
	Group          string
	Tag            string
	Platform       string
	Page           int
	PageSize       int
	Total          int
	MaxPage        int
	PrevPage       int
	NextPage       int
	PageSizes      []int

	BackQuery string

	CatKind     string
	CatTitle    string
	CatValues   []string
	CatCount    int
	CatSections []catSection
	CatFolded   bool
	CatFoldNext string

	// Category management right-side link panel: show all when no category is selected,
	// filter by the selected item otherwise
	CatTerm      string
	CatLinks     []LinkDto
	CatLinkTotal int
	CatLinkPage  int
	CatLinkMax   int
	CatLinkPrev  int
	CatLinkNext  int
	CatLinkSize  int

	// Right-panel search + filters (q: keyword; fgroup/ftag/fplatform/ftype:
	// the other dimensions; src: import source 0/1/2; check: probe status)
	CatQ         string
	CatFGroup    string
	CatFTag      string
	CatFPlatform string
	CatFType     string
	CatSrc       string
	CatCheck     string

	LibFolded bool
	// Cache-busting versions for the embedded assets (content hashes)
	AssetCSS string
	AssetJS  string
	// Theme is the admin console theme (data-theme on <html>).
	Theme string
	// Site is the configured site information with defaults filled in
	// (sidebar brand + browser title).
	Site siteInfo
	// SettingsTab is the active 系统设置 tab (site/theme/notify/data/profile).
	SettingsTab string
	// FrontTab is the active 前端管理 sub-tab (submissions/feedback);
	// view stays "submissions" so old bookmarks keep working.
	FrontTab string
	// FeedbackUnread drives the 前端管理 sidebar badge (combined with
	// PendingCount) and the 问题反馈 sub-tab badge.
	FeedbackUnread  int
	FrontBadgeTotal int
	FoldNext        string
	PageNums        []int
	Users           []UserDto
	MyMfa           bool
	// MyCreatedAt is the current account's creation date (yyyy-MM-dd), shown
	// on the system-settings page next to the username/role.
	MyCreatedAt  string
	LlmConfigs   []LlmConfigDto
	IsSuperAdmin bool

	// In-place library create/edit (edit expands the original card, create sits below the list)
	LibEditing bool
	LibEditID  int
	LibNew     bool

	base url.Values
}

// WebState / ClientState give the aggregate state of a channel across all libraries,
// for rendering the left-side "all libraries" toggle:
// on = all visible, off = all hidden, mixed = partially visible.
func (d adminData) WebState() string    { return channelState(d.Libs, true) }
func (d adminData) ClientState() string { return channelState(d.Libs, false) }

// WebOnCount / ClientOnCount drive the button's "enabled / total libraries" hint.
func (d adminData) WebOnCount() int    { return channelOnCount(d.Libs, true) }
func (d adminData) ClientOnCount() int { return channelOnCount(d.Libs, false) }

func channelOnCount(libs []LibraryDto, isWeb bool) int {
	on := 0
	for _, l := range libs {
		if (isWeb && l.VisibleOnWeb) || (!isWeb && l.VisibleOnClient) {
			on++
		}
	}
	return on
}

func channelState(libs []LibraryDto, isWeb bool) string {
	if len(libs) == 0 {
		return "off"
	}
	on := channelOnCount(libs, isWeb)
	switch on {
	case 0:
		return "off"
	case len(libs):
		return "on"
	default:
		return "mixed"
	}
}

// catSection is a "category" card on the left of category management.
type catSection struct {
	Kind     string
	Title    string
	Count    int
	Selected int
}

// Num reads a stat value (avoids nil-map errors in templates).
func (d adminData) Num(key string) int {
	if d.Stats == nil {
		return 0
	}
	return d.Stats[key]
}

// Link same as the public site: keeps current query params with optional overrides
// (a value of 0/empty removes the parameter).
func (d adminData) Link(kv ...any) string {
	v := queryLink(d.base, nil, kv...)
	if len(v) == 0 {
		v.Set("view", "publish")
	}
	return "/console?" + v.Encode()
}

// barHeight converts a category's link count into a bar HEIGHT relative to the
// largest bar in the same chart (minimum 6 so a zero/rare bar stays visible).
// It is a height only: never render its return value as a "%" label — a 0-count
// bar would otherwise read "6%", and the largest bar would always read "100%".
func barHeight(v, max int) int {
	if max <= 0 || v <= 0 {
		return 6
	}
	h := v * 100 / max
	if h < 6 {
		h = 6
	}
	return h
}

// pctOf returns n as a whole-number percentage of total; 0 when total is 0.
func pctOf(n, total int) int {
	if total <= 0 || n <= 0 {
		return 0
	}
	return n * 100 / total
}

// authFromRequest validates the JWT in the cookie (page navigation has no Authorization
// header and relies on the cookie issued at login).
func (a *App) authFromRequest(r *http.Request) (*User, *JWTClaims) {
	ck, err := r.Cookie(authCookieName)
	if err == nil && strings.TrimSpace(ck.Value) != "" {
		if claims, err := a.auth.ParseToken(ck.Value); err == nil {
			if u, err := a.findUserByUsername(claims.UniqueName); err == nil && u != nil && !u.Disabled && u.TokenVersion == claims.TokenVersion && claims.NameID == itoa(u.ID) {
				claims.Role = u.Role.String()
				return u, claims
			}
		}
	}
	// Also accept requests carrying Authorization directly (e.g. script debugging)
	header := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(header), "bearer ") {
		if claims, err := a.auth.ParseToken(strings.TrimSpace(header[7:])); err == nil {
			if u, err := a.findUserByUsername(claims.UniqueName); err == nil && u != nil && !u.Disabled && u.TokenVersion == claims.TokenVersion && claims.NameID == itoa(u.ID) {
				claims.Role = u.Role.String()
				return u, claims
			}
		}
	}
	return nil, nil
}

// handleAdminLoginPage GET / — admin browser entry: renders the login page when not
// logged in, redirects straight into the console when logged in.
func (a *App) handleAdminLoginPage(w http.ResponseWriter, r *http.Request) {
	if u, _ := a.authFromRequest(r); u != nil {
		// Bookmarklet return: already logged in, go straight back to
		// the collect page (safeNextPath whitelists /collect only).
		if next := safeNextPath(r.URL.Query().Get("next")); next != "" {
			http.Redirect(w, r, next, http.StatusFound)
			return
		}
		http.Redirect(w, r, "/console", http.StatusFound)
		return
	}
	data, err := adminAssets.ReadFile("webadmin/templates/login.html")
	if err != nil {
		http.Error(w, "登录页缺失", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(a.stampBrandIcons(stampSiteName(stampTheme(data, a.loadThemes().AdminTheme), a.loadSiteInfo().Name), "/console/assets/"))
}

// handleMfaPage GET /mfa — second login step: enter the 6-digit code from the
// authenticator app. The challenge token lives in sessionStorage (set by the
// login page after the password step); without it there is nothing to verify,
// so go back to login. A browser that already holds a session skips to the
// console, same as the login page.
func (a *App) handleMfaPage(w http.ResponseWriter, r *http.Request) {
	if u, _ := a.authFromRequest(r); u != nil {
		http.Redirect(w, r, "/console", http.StatusFound)
		return
	}
	data, err := adminAssets.ReadFile("webadmin/templates/mfa.html")
	if err != nil {
		http.Error(w, "验证页缺失", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(a.stampBrandIcons(stampSiteName(stampTheme(data, a.loadThemes().AdminTheme), a.loadSiteInfo().Name), "/console/assets/"))
}

// queryParamAlias reads a query parameter by its canonical name, falling back
// to a legacy name: the API names (group/tag/platform/linkType/importSource/
// checkStatus) are canonical, the SSR's old f*/src/check spellings keep
// working for bookmarked URLs.
func queryParamAlias(qs url.Values, canonical, legacy string) string {
	if v := strings.TrimSpace(qs.Get(canonical)); v != "" {
		return v
	}
	return strings.TrimSpace(qs.Get(legacy))
}

// handleConsole GET /console — server-renders the admin console.
func (a *App) handleConsole(w http.ResponseWriter, r *http.Request) {
	user, claims := a.authFromRequest(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	qs := r.URL.Query()
	view := strings.ToLower(strings.TrimSpace(qs.Get("view")))
	// 个人设置 merged into 系统设置 as its profile tab; old bookmarks land there.
	if view == "profile" {
		http.Redirect(w, r, "/console?view=account&stab=profile", http.StatusFound)
		return
	}
	if _, ok := navTitles[view]; !ok {
		view = "dashboard"
	}
	// Audit log and LLM settings are super-admin only (same gate as
	// their APIs): an ordinary admin hand-typing ?view=audit or
	// ?view=llm lands on the dashboard, not a panel whose data calls
	// would all 403 — and for LLM the SSR itself must not render the
	// provider config metadata (name/endpoint/model) it loads below.
	if (view == "audit" || view == "llm") && claims.Role != "SuperAdmin" {
		view = "dashboard"
	}

	page := queryInt(r, "page", 1)
	if page < 1 {
		page = 1
	}
	size := queryInt(r, "size", 20)
	if size <= 0 || size > adminMaxPageSize {
		size = 20
	}

	data := adminData{
		View: view, Title: navTitles[view],
		User: claims.UniqueName, Role: claims.Role,
		Initial:        strings.ToUpper(substrRunes(claims.UniqueName, 0, 1)),
		Q:              strings.TrimSpace(qs.Get("q")),
		Src:            queryParamAlias(qs, "importSource", "src"),
		ContentChanged: qs.Get("contentChanged") == "1",
		Group:          strings.TrimSpace(qs.Get("group")),
		Tag:            strings.TrimSpace(qs.Get("tag")),
		Platform:       strings.TrimSpace(qs.Get("platform")),
		Page:           page, PageSize: size, PageSizes: adminPageSizes,
		NavFolded: qs.Get("nav") == "1",
		base:      qs,
	}

	// The red dot on the left "submissions" nav: one cheap count query per render
	if counts, err := a.countSubmissions(); err == nil {
		data.SubCounts = counts
		data.PendingCount = counts[SubmissionPending]
		data.SubPending = counts[SubmissionPending]
		data.SubApproved = counts[SubmissionApproved]
		data.SubRejected = counts[SubmissionRejected]
		data.SubAll = data.SubPending + data.SubApproved + data.SubRejected
		if data.SubAll > 0 {
			// The approval rate counts only "closed" items, excluding pending ones, so a burst
			// of submissions today does not dilute the rate.
			if reviewed := data.SubApproved + data.SubRejected; reviewed > 0 {
				data.SubRate = int(float64(data.SubApproved)*100/float64(reviewed) + 0.5)
			}
		}
	}

	// Open recognition tasks (running / waiting to import) drive the sidebar badge.
	// A failure here must not break page rendering, so the error is swallowed.
	_ = a.db.sql.QueryRow(`SELECT COUNT(*) FROM "ImportTasks" t WHERE t."Status" IN ('running','ready') AND ` + a.db.siteVisibleTaskCond("t")).Scan(&data.TaskOpen)

	// Featured sidebar badge, same swallow-the-error stance.
	if n, err := a.db.countFeatured(false); err == nil {
		data.FeaturedCount = n
	}

	// 问题反馈 unread count for the 前端管理 badges.
	data.FeedbackUnread = a.feedbackUnreadCount()
	data.FrontBadgeTotal = data.PendingCount + data.FeedbackUnread

	// The shared link edit dialog (新建/编辑/编辑投稿链接, draft rows) is
	// rendered on every view and its group/platform/tag/type pickers read
	// the Cats datalists. Load them once for all views: per-view loading
	// kept missing views (featured review P1-2, then submissions showed
	// 「暂无可选项」 in the review edit dialog).
	if cats, err := a.categoryOptions(); err == nil {
		data.Cats = cats
	}

	switch view {
	case "account":
		switch qs.Get("stab") {
		case "theme", "notify", "data", "profile":
			data.SettingsTab = qs.Get("stab")
		default:
			data.SettingsTab = "site"
		}
		// Ordinary admins only get the 个人设置 tab (site-wide tabs are not
		// rendered for them), so land there whatever stab was requested.
		if claims.Role != "SuperAdmin" {
			data.SettingsTab = "profile"
		}
		// The import-backup-package panel needs the library list for its
		// target selector; other account cards do not use it.
		if libs, err := a.queryLibraries(false); err == nil {
			data.Libs = libs
		}

	case "tasks":
		// Task rows are rendered by admin.js (they poll while recognition runs);
		// the page only needs the library list for the import target selector and
		// the category dictionaries for the reused 新建链接 editor.
		if libs, err := a.queryLibraries(false); err == nil {
			data.Libs = libs
		}
		if id, err := a.db.resolveLibraryID(nil); err == nil && id != nil {
			data.DefaultLibID = *id
		} else if len(data.Libs) > 0 {
			data.DefaultLibID = data.Libs[0].ID
		}
		if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "ImportTasks" t WHERE ` + a.db.siteVisibleTaskCond("t")).Scan(&data.TaskCount); err != nil {
			writeInternalErr(w, err)
			return
		}

	case "submissions":
		// 前端管理 sub-tabs: 投稿管理 (default, old links) / 问题反馈.
		if qs.Get("ftab") == "feedback" {
			data.FrontTab = "feedback"
		} else {
			data.FrontTab = "submissions"
		}
		data.SubState = submissionStateParam(qs.Get("state"))
		data.SubPage = page
		data.SubSize = size
		// The SSR tab numbers and the page clamp use batch counts (see SubBatchCounts):
		// the list renders batches, so item counts would both flash wrong numbers and
		// clamp the page against the wrong total. Item state 1/2/3 maps to batch 0/1/2.
		batchState := BatchPending
		switch data.SubState {
		case SubmissionApproved:
			batchState = BatchApproved
		case SubmissionRejected:
			batchState = BatchRejected
		}
		if batchCounts, err := a.countSubmissionBatches(); err == nil {
			data.SubBatchCounts = batchCounts
			if maxHint := max(1, (batchCounts[batchState]+size-1)/size); page > maxHint {
				page = maxHint
				data.SubPage = page
			}
		}
		if data.SubBatchCounts == nil {
			data.SubBatchCounts = map[int]int{}
		}
		items, total, err := a.querySubmissions(data.SubState, page, size)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		data.Submissions = items
		data.SubTotal = total
		data.SubMax = max(1, (total+size-1)/size)
		data.SubPrev = max(1, page-1)
		data.SubNext = min(data.SubMax, page+1)
		data.SubPageNums = make([]int, 0, data.SubMax)
		for p := 1; p <= data.SubMax; p++ {
			data.SubPageNums = append(data.SubPageNums, p)
		}

	case "categories":
		kind := strings.ToLower(strings.TrimSpace(qs.Get("kind")))
		if _, ok := categoryKinds[kind]; !ok {
			kind = "group"
		}
		data.CatKind = kind
		data.CatFolded = qs.Get("cfold") == "1"
		data.CatFoldNext = "0"
		if data.CatFolded {
			data.CatFoldNext = "0"
		} else {
			data.CatFoldNext = "1"
		}
		{
			cats := data.Cats
			switch kind {
			case "platform":
				data.CatValues = cats.Platforms
			case "tag":
				data.CatValues = cats.Tags
			case "type":
				data.CatValues = cats.LinkTypes
			default:
				data.CatValues = cats.Groups
			}
			data.CatCount = len(data.CatValues)
			data.CatSections = []catSection{
				{Kind: "group", Title: "分组", Count: len(cats.Groups)},
				{Kind: "platform", Title: "平台", Count: len(cats.Platforms)},
				{Kind: "type", Title: "链接形式", Count: len(cats.LinkTypes)},
				{Kind: "tag", Title: "标签", Count: len(cats.Tags)},
			}
			for _, cs := range data.CatSections {
				if cs.Kind == kind {
					data.CatTitle = cs.Title
				}
			}
		}

		// Right-side "dlinks" panel: lists all links by default; clicking an item filters by it.
		data.CatTerm = strings.TrimSpace(qs.Get("term"))
		data.CatLinkSize = 20
		data.CatLinkPage = 1
		if n, err := strconv.Atoi(qs.Get("lp")); err == nil && n > 1 {
			data.CatLinkPage = n
		}
		// Search + extra filters (only dimensions other than the current kind;
		// the term itself already filters its own dimension). Parameter names
		// follow the API (group/tag/platform/linkType/importSource/checkStatus);
		// the old f*/src/check spellings are accepted as aliases.
		data.CatQ = strings.TrimSpace(qs.Get("q"))
		data.CatFGroup = queryParamAlias(qs, "group", "fgroup")
		data.CatFTag = queryParamAlias(qs, "tag", "ftag")
		data.CatFPlatform = queryParamAlias(qs, "platform", "fplatform")
		data.CatFType = queryParamAlias(qs, "linkType", "ftype")
		data.CatSrc = queryParamAlias(qs, "importSource", "src")
		data.CatCheck = queryParamAlias(qs, "checkStatus", "check")
		if data.CatCheck != "" && data.CatCheck != "failed" && data.CatCheck != "unprobed" {
			if _, ok := checkStatusLabels[data.CatCheck]; !ok {
				data.CatCheck = ""
			}
		}
		lq := LinkQuery{Page: data.CatLinkPage, PageSize: data.CatLinkSize}
		lq.Q = data.CatQ
		if kind != "group" && data.CatFGroup != "" {
			lq.Group = data.CatFGroup
		}
		if kind != "tag" && data.CatFTag != "" {
			lq.Tag = data.CatFTag
		}
		if kind != "platform" && data.CatFPlatform != "" {
			lq.Platform = data.CatFPlatform
		}
		if kind != "type" && data.CatFType != "" {
			lq.LinkType = data.CatFType
		}
		if data.CatSrc != "" {
			src, ok, err := parseImportSource(data.CatSrc)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			if ok {
				lq.ImportSource = &src
			}
		}
		lq.CheckStatus = data.CatCheck
		switch kind {
		case "platform":
			lq.Platform = data.CatTerm
		case "tag":
			lq.Tag = data.CatTerm
		case "type":
			lq.LinkType = data.CatTerm
		default:
			lq.Group = data.CatTerm
		}
		if items, total, effPage, _, err := a.db.queryLinksClamped(lq, false, adminMaxPageSize); err == nil {
			data.CatLinks = items
			data.CatLinkTotal = total
			data.CatLinkPage = effPage
			data.CatLinkMax = max(1, (total+data.CatLinkSize-1)/data.CatLinkSize)
			data.CatLinkPrev = max(1, effPage-1)
			data.CatLinkNext = min(data.CatLinkMax, effPage+1)
		}

	case "users":
		users, err := a.listUsers()
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		data.Users = users

	case "llm":
		cfgs, err := a.queryLlmConfigs(` ORDER BY "IsDefault" DESC, "Id"`)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		out := make([]LlmConfigDto, 0, len(cfgs))
		for i := range cfgs {
			out = append(out, toLlmDto(&cfgs[i]))
		}
		data.LlmConfigs = out

	case "dashboard":
		// Visible libraries gate the quick-import button (all hidden =>
		// no import target, button disabled instead of a dead modal).
		libs, err := a.queryLibraries(false)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		data.Libs = libs
		stats, err := a.queryStatsMap()
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		data.Stats = stats
		manual := stats["total"] - stats["aiCount"] - stats["subCount"]
		if manual < 0 {
			manual = 0
		}
		total := stats["total"]
		// Counts and real shares (share of all links) drive the labels. The two
		// charts are different dimensions — source (manual/ai/sub) and link type
		// (netdisk/download) — so each chart scales its bar heights to its own max
		// instead of sharing one scale across both dimensions.
		data.BarManualN, data.BarAIN, data.BarSubN = manual, stats["aiCount"], stats["subCount"]
		data.BarNetdiskN, data.BarDownloadN = stats["netdisk"], stats["download"]
		data.BarManualPct = pctOf(manual, total)
		data.BarAIPct = pctOf(stats["aiCount"], total)
		data.BarSubPct = pctOf(stats["subCount"], total)
		data.BarNetdiskPct = pctOf(stats["netdisk"], total)
		data.BarDownloadPct = pctOf(stats["download"], total)
		srcMax := manual
		for _, v := range []int{stats["aiCount"], stats["subCount"]} {
			if v > srcMax {
				srcMax = v
			}
		}
		typeMax := max(stats["netdisk"], stats["download"])
		data.BarManual = barHeight(manual, srcMax)
		data.BarAI = barHeight(stats["aiCount"], srcMax)
		data.BarSub = barHeight(stats["subCount"], srcMax)
		data.BarNetdisk = barHeight(stats["netdisk"], typeMax)
		data.BarDownload = barHeight(stats["download"], typeMax)
		// Dashboard "AI providers" only counts provider availability, unrelated to model
		// count or the number of AI-imported links
		if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "LlmConfigs"`).Scan(&data.LlmTotal); err != nil {
			writeInternalErr(w, err)
			return
		}
		if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "LlmConfigs" WHERE "IsConfigured" = ` + a.db.True()).Scan(&data.LlmUsable); err != nil {
			writeInternalErr(w, err)
			return
		}
		data.LlmFailed = data.LlmTotal - data.LlmUsable

	case "publish":
		libs, err := a.queryLibraries(false)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		data.Libs = libs
		// ManageLibs is the only recovery path when every library is
		// hidden: a query failure must surface, never silently drop the
		// dialog (same for the hidden counts annotating it).
		manage, err := a.queryLibraries(true)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		data.ManageLibs = manage
		shLibs, shLinks, err := a.db.siteHiddenStats()
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		data.SiteHiddenLibCount = shLibs
		data.SiteHiddenLinkCount = shLinks
		data.LibFolded = qs.Get("fold") == "1"
		data.FoldNext = "1"
		if data.LibFolded {
			data.FoldNext = "0"
		}
		// In-place create/edit: edit expands the original card, create sits below the list
		data.LibEditID = queryInt(r, "libedit", 0)
		data.LibEditing = data.LibEditID > 0
		data.LibNew = qs.Get("libnew") == "1"
		// lib=0 (or absent) = "all libraries" view: show links from every library, no
		// fallback to the first one. The "all libraries" virtual card at the top of the
		// sidebar enters this view; it is not a real library, takes no part in
		// ordering/editing/deleting, and is not offered as a target for submissions
		// or enrichment.
		data.CurLib = queryInt(r, "lib", 0)
		if data.CurLib > 0 {
			found := false
			for _, lb := range libs {
				if lb.ID == data.CurLib {
					found = true
					break
				}
			}
			if !found {
				// Hidden (or deleted) library in a stale URL: fall back to all.
				data.CurLib = 0
			}
		}
		var libPtr *int
		if data.CurLib > 0 {
			libPtr = &data.CurLib
			for _, lb := range libs {
				if lb.ID == data.CurLib {
					data.CurLibName = lb.Name
					break
				}
			}
		} else {
			data.CurLibName = "全部发布库"
			// Imports from the all-libraries view go to the default (first) library;
			// resolve it here so the modal names the real destination.
			if id, err := a.db.resolveLibraryID(nil); err == nil && id != nil {
				data.ImportLibID = *id
				for _, lb := range libs {
					if lb.ID == *id {
						data.ImportLibName = lb.Name
						break
					}
				}
			}
			if data.ImportLibName == "" {
				data.ImportLibName = "无可用发布库"
			}
		}
		if data.CurLib > 0 {
			data.ImportLibID = data.CurLib
			data.ImportLibName = data.CurLibName
		}
		// Total link count shown on the virtual card: site-visible libraries only
		// (same basis as the per-library counts beside it).
		if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links" l WHERE l."IsDeleted" = ` + a.db.False() + ` AND ` + a.db.siteVisibleLinkCond("l")).Scan(&data.AllCount); err != nil {
			writeInternalErr(w, err)
			return
		}
		data.ManageAllCount = data.AllCount + data.SiteHiddenLinkCount
		// NULL-library legacy rows are inside AllCount but in no library
		// row; annotate the difference in the dialog.
		if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = ` + a.db.False() + ` AND "LibraryId" IS NULL`).Scan(&data.UnassignedCount); err != nil {
			writeInternalErr(w, err)
			return
		}
		lq := LinkQuery{
			Q: data.Q, Channel: "web", Page: page, PageSize: size,
			LibraryID: libPtr,
			Group:     data.Group, Tag: data.Tag, Platform: data.Platform,
			ContentChanged: data.ContentChanged,
		}
		if data.Src != "" {
			src, ok, err := parseImportSource(data.Src)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			if ok {
				lq.ImportSource = &src
			}
		}
		items, total, page, size, err := a.db.queryLinksClamped(lq, false, adminMaxPageSize)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		data.Links = items
		data.Total = total
		data.Page = page
		data.PageSize = size
		data.MaxPage = 1
		if size > 0 && total > 0 {
			data.MaxPage = (total + size - 1) / size
		}
		data.PrevPage = max(1, page-1)
		data.NextPage = min(data.MaxPage, page+1)
		data.PageNums = make([]int, 0, data.MaxPage)
		for p := 1; p <= data.MaxPage; p++ {
			data.PageNums = append(data.PageNums, p)
		}

		// Edit: with ?edit=<id>, expand the form above the list
		if editID := queryInt(r, "edit", 0); editID > 0 {
			for i := range items {
				if items[i].ID == editID {
					data.Editing = &items[i]
					break
				}
			}
			if data.Editing == nil {
				// Not on the current page: fetch directly by id
				data.Editing = a.findLinkDto(editID)
			}
		}
		// Redirect target after saving: drop the edit parameter
		back := url.Values{}
		for k, vals := range qs {
			if k == "edit" {
				continue
			}
			for _, v := range vals {
				back.Add(k, v)
			}
		}
		data.BackQuery = "/console?" + back.Encode()

	case "featured":
		// Featured channel: starred links across all libraries. The admin
		// view lists them all — hidden and pending rows included, so the
		// row state column shows why a starred link is not on the public
		// featured tab. No library sidebar, no library filter.
		lq := LinkQuery{StarredOnly: true, Q: data.Q, Page: page, PageSize: size}
		items, total, page, size, err := a.db.queryLinksClamped(lq, false, adminMaxPageSize)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		data.Links = items
		data.Total = total
		data.Page = page
		data.PageSize = size
		data.MaxPage = 1
		if size > 0 && total > 0 {
			data.MaxPage = (total + size - 1) / size
		}
		data.PrevPage = max(1, page-1)
		data.NextPage = min(data.MaxPage, page+1)
		data.PageNums = make([]int, 0, data.MaxPage)
		for p := 1; p <= data.MaxPage; p++ {
			data.PageNums = append(data.PageNums, p)
		}
	}

	data.Theme = a.effectiveAdminTheme(user.ID)
	data.Site = a.loadSiteInfo().withDefaults()
	data.IsSuperAdmin = claims.Role == "SuperAdmin"
	data.MyMfa = user.MfaEnabled
	if !user.CreatedAt.IsZero() {
		data.MyCreatedAt = user.CreatedAt.Format("2006-01-02")
	}

	var buf bytes.Buffer
	data.AssetCSS, data.AssetJS = assetVersion()
	if err := adminTemplate.Execute(&buf, data); err != nil {
		a.logf("渲染管理端失败 view=%s: %v", view, err)
		writeErr(w, http.StatusInternalServerError, "页面渲染失败")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(a.stampBrandIcons(buf.Bytes(), "/console/assets/"))
}

// handleConsoleLogout only handles the page redirect.
// Real logout goes through POST /api/auth/logout (Bearer + TokenVersion+1); GET no longer
// clears the cookie, because SameSite=Strict is not port-aware and links on the 8789 page
// would carry 8788's cookie.
func (a *App) handleConsoleLogout(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/", http.StatusFound)
}

// handleAdminAssets serves embedded static assets under /console/assets/.
func (a *App) handleAdminAssets(w http.ResponseWriter, r *http.Request) {
	if a.serveBrandAsset(w, r, strings.TrimPrefix(r.URL.Path, "/console/assets/")) {
		return
	}
	serveEmbedded(w, r, adminAssets, "webadmin/static", "/console/assets/")
}

// findLinkDto fetches a single link by id (so editing works even when the item is not
// on the current page).
func (a *App) findLinkDto(id int) *LinkDto {
	items, _, err := a.db.queryLinks(LinkQuery{Page: 1, PageSize: 1, ID: id}, false)
	if err != nil || len(items) == 0 {
		return nil
	}
	return &items[0]
}

// listUsers returns the user list (same source as /api/auth/users).
func (a *App) listUsers() ([]UserDto, error) {
	rows, err := a.db.sql.Query(`SELECT "Id","Username","Role","MfaEnabled","Disabled","CreatedAt" FROM "Users" ORDER BY "Id"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UserDto{}
	for rows.Next() {
		var (
			id, role  int
			username  string
			mfa       any
			disabled  any
			createdAt any
		)
		if err := rows.Scan(&id, &username, &role, &mfa, &disabled, &createdAt); err != nil {
			return nil, err
		}
		out = append(out, UserDto{
			ID: id, Username: username, Role: UserRole(role).String(),
			MfaEnabled: scanBool(mfa), Disabled: scanBool(disabled), CreatedAt: isoTime(scanTime(createdAt)),
		})
	}
	return out, rows.Err()
}

// categoryOptions reads the four dictionaries (same source as /api/admin/categories).
func (a *App) categoryOptions() (CategoryOptionsDto, error) {
	out := CategoryOptionsDto{Groups: []string{}, Platforms: []string{}, Tags: []string{}, LinkTypes: []string{}}
	load := func(table, orderBy string) ([]string, error) {
		rows, err := a.db.sql.Query(`SELECT "Name" FROM "` + table + `" ORDER BY ` + orderBy)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		items := []string{}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err == nil {
				items = append(items, n)
			}
		}
		return items, nil
	}
	var err error
	if out.Groups, err = load("Groups", `"Name"`); err != nil {
		return out, err
	}
	if out.Platforms, err = load("Platforms", `"Name"`); err != nil {
		return out, err
	}
	if out.Tags, err = load("Tags", `"Name"`); err != nil {
		return out, err
	}
	out.LinkTypes, err = load("LinkTypes", `"Id"`)
	return out, err
}

func substrRunes(s string, from, to int) string {
	r := []rune(s)
	if from < 0 || from >= len(r) {
		return ""
	}
	if to > len(r) {
		to = len(r)
	}
	return string(r[from:to])
}
