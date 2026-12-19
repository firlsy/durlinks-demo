package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// Bookmark import + RSS + OPML (user decisions 1A/2A/3A/4A):
//   - Netscape bookmark HTML / OPML folder paths become the group name
//     (开发/前端/框架), root-level entries keep an empty group.
//   - Duplicate URLs are skipped with a report (the shared
//     importParsedLinks pipeline, ImportManual like the Excel import —
//     no new ImportSource value, so check-list filters keep their
//     existing 0/1/2 semantics).
//   - RSS serves three public feeds (latest / featured / hot, featured
//     wins when both are asked, like the SSR tabs).
//   - OPML export/import round-trips title/URL/group path.

const (
	maxBookmarkFileBytes = 20 << 20 // upload cap for bookmark HTML / OPML
	// Synchronous import cap: 1万条 keeps one request (and the global
	// import lock) bounded; larger files must be split (or exported
	// per library — the OPML export truncates at the same number).
	maxBookmarkEntries = 10000
	maxFolderDepth     = 64     // folder nesting kept for the group path
	maxParseTokens     = 400000 // tokenizer/decoder tokens per file
	rssItemLimit       = 50
)

// bookmarkParseSem bounds concurrent bookmark/OPML parses to one: each
// parse holds the upload plus up to maxBookmarkEntries parsedLinks in
// memory, and imports serialize on importMu anyway.
var bookmarkParseSem = make(chan struct{}, 1)

// bookmarkRootFolders are the browser-owned top-level folders (Chrome /
// Edge / Firefox / Safari, zh + en). User decision 1A: strip this first
// level on bookmark import so groups read 开发/前端, not 书签栏/开发/前端.
// OPML import does not strip — there the folders are the user's own.
var bookmarkRootFolders = map[string]bool{
	"书签栏": true, "书签工具栏": true, "书签菜单": true, "其他书签": true,
	"移动设备书签": true, "移动书签": true, "收藏夹栏": true, "其他收藏夹": true,
	"移动收藏夹": true, "收藏夹": true,
	"bookmarks bar": true, "bookmarks toolbar": true, "bookmarks menu": true,
	"other bookmarks": true, "mobile bookmarks": true,
	"favorites bar": true, "favourites bar": true, "other favorites": true,
	"other favourites": true, "mobile favorites": true, "mobile favourites": true,
	"favorites": true, "favourites": true,
}

// stripBookmarkRoot drops the first non-empty folder when it is a known
// browser root folder; only that one level, only on an exact (trimmed,
// case-insensitive) name match.
func stripBookmarkRoot(folders []string) []string {
	for i, f := range folders {
		name := strings.Join(strings.Fields(f), " ")
		if name == "" {
			continue
		}
		if bookmarkRootFolders[strings.ToLower(name)] {
			return folders[i+1:]
		}
		return folders
	}
	return folders
}

// stripUserinfo removes embedded credentials from a URL about to leave
// the server (RSS / OPML export): legacy rows imported by other paths
// may still carry https://user:pass@host/.
func stripUserinfo(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}

// strictLibraryIDParam parses ?libraryId= for the new endpoints: absent
// (or empty) means "default library", anything non-numeric or <= 0 is a
// 400 instead of silently importing into the first visible library.
func strictLibraryIDParam(r *http.Request) (*int, error) {
	vals, ok := r.URL.Query()["libraryId"]
	if !ok || len(vals) == 0 || strings.TrimSpace(vals[0]) == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(vals[0]))
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("libraryId 不合法")
	}
	return &n, nil
}

// importParseResult is what the bookmark/OPML parsers hand to the shared
// import pipeline, plus the parse-level skip counters for the report.
type importParseResult struct {
	links          []*parsedLink
	total          int  // entries seen (accepted + skipped)
	skippedNonHTTP int  // javascript:/place:/data:/file:/magnet: etc.
	skippedInvalid int  // unparseable, hostless or over-long URLs
	degraded       int  // entries kept after a lossy fix (see addEntry)
	feedURLs       int  // OPML: accepted entries that used xmlUrl (no htmlUrl)
	truncated      bool // malformed/truncated tail: only part of the file parsed
	stripRoot      bool // bookmark import: strip browser root folders (1A)
}

// sanitizeGroupSegment makes one folder name safe as one level of a group
// path: commas are the multi-value separator in GroupName and a literal
// slash would read as another level on OPML export, so both are folded to
// their full-width forms. Whitespace collapses to single spaces.
func sanitizeGroupSegment(s string) (string, bool) {
	orig := s
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, ",", "，")
	s = strings.ReplaceAll(s, "/", "／")
	if utf8.RuneCountInString(s) > 100 {
		s = string([]rune(s)[:100])
	}
	return s, s != strings.Join(strings.Fields(orig), " ")
}

// groupPathFromFolders joins folder names into one group atom within the
// linkCapGroup rune cap: over-long paths drop leading levels first (the
// deepest folder is the most specific), and a single over-long level is
// truncated. degraded reports any lossy step.
func groupPathFromFolders(folders []string) (string, bool) {
	degraded := false
	var segs []string
	for _, f := range folders {
		seg, changed := sanitizeGroupSegment(f)
		if changed {
			degraded = true
		}
		if seg != "" {
			segs = append(segs, seg)
		}
	}
	for len(segs) > 1 && utf8.RuneCountInString(strings.Join(segs, "/")) > linkCapGroup {
		segs = segs[1:]
		degraded = true
	}
	path := strings.Join(segs, "/")
	if utf8.RuneCountInString(path) > linkCapGroup {
		path = string([]rune(path)[:linkCapGroup])
		degraded = true
	}
	return path, degraded
}

// addEntry validates one bookmark/OPML entry and appends it as a
// parsedLink. Only http/https with a host is accepted; userinfo is
// stripped (it would otherwise be republished by RSS/OPML export),
// over-long titles truncate to the title cap, and an empty title falls
// back to the host. Every lossy fix counts as degraded.
func (res *importParseResult) addEntry(title, rawURL string, folders []string, created time.Time) (bool, error) {
	res.total++
	if res.total > maxBookmarkEntries {
		return false, fmt.Errorf("条目超过 %d，请拆分后再导入（可按文件夹/发布库分批）", maxBookmarkEntries)
	}
	raw := strings.TrimSpace(rawURL)
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		res.skippedNonHTTP++
		return false, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		res.skippedInvalid++
		return false, nil
	}
	degraded := false
	if u.User != nil {
		u.User = nil
		degraded = true
	}
	cleanURL := u.String()
	if len(cleanURL) > linkCapURLBytes {
		res.skippedInvalid++
		return false, nil
	}
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		title = u.Host
	}
	if utf8.RuneCountInString(title) > linkCapTitle {
		title = string([]rune(title)[:linkCapTitle])
		degraded = true
	}
	if res.stripRoot {
		folders = stripBookmarkRoot(folders)
	}
	group, groupDegraded := groupPathFromFolders(folders)
	if groupDegraded {
		degraded = true
	}
	if degraded {
		res.degraded++
	}
	pl := &parsedLink{
		SortOrder: len(res.links) + 1,
		LinkType:  "普通网址",
		GroupName: group,
		Title:     title,
		URL:       cleanURL,
		URLs:      []string{cleanURL},
	}
	if !created.IsZero() {
		pl.CreatedAt = created
	}
	res.links = append(res.links, pl)
	return true, nil
}

// folderStack tracks open folder nesting with a hard memory bound: only
// the first maxFolderDepth names are kept (deeper levels count toward
// depth for pop balancing but store nothing), so a file with millions of
// nested <DL>/outline elements cannot grow the slice or make addEntry
// walk an unbounded path per entry.
type folderStack struct {
	depth int
	names []string // first maxFolderDepth levels, "" for anonymous/root
}

func (f *folderStack) push(name string) {
	f.depth++
	if f.depth <= maxFolderDepth {
		f.names = append(f.names, name)
	}
}

func (f *folderStack) pop() {
	if f.depth == 0 {
		return
	}
	if f.depth <= maxFolderDepth && len(f.names) > 0 {
		f.names = f.names[:len(f.names)-1]
	}
	f.depth--
}

// parseBookmarks streams a Netscape bookmark file (Chrome/Edge/Firefox
// export) with the x/net/html tokenizer: tolerant of the unclosed
// DT/DD/P tags these files are full of, and memory stays bounded by the
// upload cap, the token cap, the folder-stack cap and one capped text
// buffer — ICON data URIs are read as attributes and dropped, never
// stored. Browser root folders are stripped (user decision 1A).
func parseBookmarks(r io.Reader) (*importParseResult, error) {
	res := &importParseResult{stripRoot: true}
	z := html.NewTokenizer(io.LimitReader(r, maxBookmarkFileBytes+1))
	var frames folderStack
	var pendingFolder *string
	capture := "" // "h3" or "a" while collecting element text
	var buf strings.Builder
	var curHref string
	var curCreated time.Time
	writeText := func(s string) {
		if room := 8192 - buf.Len(); room > 0 {
			if len(s) > room {
				s = strings.ToValidUTF8(s[:room], "")
			}
			buf.WriteString(s)
		}
	}
	anchorAttrs := func(hasAttr bool) (string, time.Time) {
		href, created := "", time.Time{}
		if hasAttr {
			for {
				k, v, more := z.TagAttr()
				switch strings.ToLower(string(k)) {
				case "href":
					href = string(v)
				case "add_date":
					if n, err := strconv.ParseInt(strings.TrimSpace(string(v)), 10, 64); err == nil && n > 946684800 && n < time.Now().Add(24*time.Hour).Unix() {
						created = time.Unix(n, 0).UTC()
					}
				}
				if !more {
					break
				}
			}
		}
		return href, created
	}
	tokens := 0
	for {
		tt := z.Next()
		tokens++
		if tokens > maxParseTokens {
			return nil, fmt.Errorf("书签文件节点过多，请拆分后再导入")
		}
		switch tt {
		case html.ErrorToken:
			// EOF or a malformed tail: keep what parsed cleanly, including
			// a final unclosed <A> some exporters leave behind. Anything
			// but a clean EOF (or an element still open at EOF) marks the
			// report truncated so the admin knows it was partial.
			if z.Err() != io.EOF || capture != "" {
				res.truncated = true
			}
			if capture == "a" {
				if _, err := res.addEntry(buf.String(), curHref, frames.names, curCreated); err != nil {
					return nil, err
				}
			}
			return res, nil
		case html.TextToken:
			if capture != "" {
				writeText(string(z.Text()))
			}
		case html.StartTagToken:
			name, hasAttr := z.TagName()
			switch string(name) {
			case "dl":
				folder := ""
				if pendingFolder != nil {
					folder = *pendingFolder
					pendingFolder = nil
				}
				frames.push(folder)
			case "h3":
				capture = "h3"
				buf.Reset()
			case "a":
				// An anchor between <H3> and its <DL> means the pending
				// folder does not own the next list — drop it rather
				// than misfile everything under it.
				pendingFolder = nil
				curHref, curCreated = anchorAttrs(hasAttr)
				capture = "a"
				buf.Reset()
			case "dt", "dd", "p":
				// Structural noise between <H3> and <DL>; keep pending.
			default:
				pendingFolder = nil
			}
		case html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			if string(name) == "a" {
				pendingFolder = nil
				href, created := anchorAttrs(hasAttr)
				if _, err := res.addEntry("", href, frames.names, created); err != nil {
					return nil, err
				}
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "dl":
				frames.pop()
				pendingFolder = nil
			case "h3":
				if capture == "h3" {
					folder := strings.TrimSpace(buf.String())
					pendingFolder = &folder
					capture = ""
				}
			case "a":
				if capture == "a" {
					capture = ""
					if _, err := res.addEntry(buf.String(), curHref, frames.names, curCreated); err != nil {
						return nil, err
					}
				}
			}
		}
	}
}

// parseOPML streams an OPML document with encoding/xml. Go's decoder never
// fetches external entities, the upload cap bounds entity-expansion
// payloads, and folder depth/token counts are capped below. Outlines
// with htmlUrl are links; an outline with only xmlUrl (a feed
// subscription from a reader export) imports the feed URL itself and is
// counted in feedURLs when accepted; outlines with neither are folders.
// Folder names are the user's own structure — no root stripping here.
func parseOPML(r io.Reader) (*importParseResult, error) {
	res := &importParseResult{}
	dec := xml.NewDecoder(io.LimitReader(r, maxBookmarkFileBytes+1))
	dec.Strict = false
	dec.CharsetReader = func(charset string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(charset) {
		case "utf-8", "utf8", "us-ascii", "ascii", "":
			return input, nil
		default:
			return nil, fmt.Errorf("不支持的 OPML 编码 %s，请转成 UTF-8 后再导入", charset)
		}
	}
	var frames folderStack
	sawOutline := false
	tokens := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			if frames.depth > 0 {
				res.truncated = true // unclosed outlines at EOF
			}
			break
		}
		if err != nil {
			if !sawOutline {
				return nil, fmt.Errorf("无法解析 OPML：%w", err)
			}
			res.truncated = true // keep what parsed cleanly, but say so
			break
		}
		tokens++
		if tokens > maxParseTokens {
			return nil, fmt.Errorf("OPML 节点过多，请拆分后再导入")
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if !strings.EqualFold(t.Name.Local, "outline") {
				continue
			}
			sawOutline = true
			attr := map[string]string{}
			for _, a := range t.Attr {
				attr[strings.ToLower(a.Name.Local)] = a.Value
			}
			name := strings.TrimSpace(attr["text"])
			if name == "" {
				name = strings.TrimSpace(attr["title"])
			}
			linkURL := strings.TrimSpace(attr["htmlurl"])
			feed := false
			if linkURL == "" && strings.TrimSpace(attr["xmlurl"]) != "" {
				linkURL = strings.TrimSpace(attr["xmlurl"])
				feed = true
			}
			if linkURL == "" {
				frames.push(name)
				continue
			}
			var created time.Time
			createdInvalid := false
			if raw := strings.TrimSpace(attr["created"]); raw != "" {
				for _, layout := range []string{time.RFC1123Z, time.RFC1123, time.RFC3339, "Mon, 02 Jan 2006 15:04:05 MST"} {
					if parsed, perr := time.Parse(layout, raw); perr == nil {
						created = parsed.UTC()
						break
					}
				}
				// Same window as bookmark ADD_DATE: a future created
				// would pin the row atop the latest RSS feed forever.
				if !created.IsZero() && (created.Year() < 2000 || created.After(time.Now().Add(24*time.Hour))) {
					created = time.Time{}
					createdInvalid = true
				}
			}
			accepted, err := res.addEntry(name, linkURL, frames.names, created)
			if err != nil {
				return nil, err
			}
			if accepted && feed {
				res.feedURLs++
			}
			if accepted && createdInvalid {
				res.degraded++
			}
			frames.push("") // balance the end tag
		case xml.EndElement:
			if strings.EqualFold(t.Name.Local, "outline") {
				frames.pop()
			}
		}
	}
	if !sawOutline {
		return nil, fmt.Errorf("未找到 OPML outline，请确认文件是 OPML 导出")
	}
	return res, nil
}

// handleImportBookmarks / handleImportOPML share the upload shape of the
// Excel sync import: multipart file + ?libraryId=, site-hidden libraries
// rejected by resolveLibraryID, synchronous report. 20MB / 1万条 caps
// keep a single request bounded; the pipeline itself batches commits.
func (a *App) handleImportBookmarks(w http.ResponseWriter, r *http.Request) {
	a.handleImportBookmarkFile(w, r, "书签", parseBookmarks)
}

func (a *App) handleImportOPML(w http.ResponseWriter, r *http.Request) {
	a.handleImportBookmarkFile(w, r, "OPML", parseOPML)
}

func (a *App) handleImportBookmarkFile(w http.ResponseWriter, r *http.Request, kind string, parse func(io.Reader) (*importParseResult, error)) {
	// One parse at a time: a second concurrent upload gets a clear 409
	// instead of stacking another 20MB + 1万条 in memory.
	select {
	case bookmarkParseSem <- struct{}{}:
		defer func() { <-bookmarkParseSem }()
	default:
		writeErr(w, http.StatusConflict, "已有书签/OPML 导入正在进行，请稍后再试")
		return
	}
	file, header, err := readUpload(w, r, maxBookmarkFileBytes+(1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "未上传文件")
		return
	}
	defer file.Close()
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	if header.Size > maxBookmarkFileBytes {
		writeErr(w, http.StatusBadRequest, "文件不能超过 20MB")
		return
	}
	libParam, err := strictLibraryIDParam(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "libraryId 不合法")
		return
	}
	libID, err := a.db.resolveLibraryID(libParam)
	if err != nil || libID == nil {
		writeErr(w, http.StatusBadRequest, "发布库不存在")
		return
	}
	res, err := parse(file)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if res.total == 0 {
		writeErr(w, http.StatusBadRequest, "文件中没有可导入的条目，请确认是浏览器导出的"+kind+"文件")
		return
	}
	// SortOrder continues after the library's current maximum instead of
	// restarting at 1 and interleaving with existing rows. Computed
	// under importMu (the pipeline's own lock) so a concurrent import
	// cannot claim the same range; the Excel path is untouched.
	dryRun := dryRunRequested(r)
	importMu.Lock()
	if !dryRun {
		base, berr := a.db.maxSortOrder(*libID)
		if berr == nil {
			for _, pl := range res.links {
				pl.SortOrder += base
			}
		}
	}
	// Client disconnect stops later batches; batches already committed
	// stay imported (the report says so when it can still be delivered).
	// 预演 runs the same classification with simulated writes.
	report := a.importParsedLinksLockedReportMode(res.links, *libID, ImportManual, nil,
		func() bool { return r.Context().Err() != nil }, dryRun)
	imported, skipped, failed, replaceable := report.Imported, report.Skipped, report.Failed, report.Replaceable
	importMu.Unlock()
	cancelled := r.Context().Err() != nil
	msg := fmt.Sprintf("已导入 %d 条，跳过重复 %d 条，跳过非 http 链接 %d 条，无效 %d 条，失败 %d 条",
		imported, skipped, res.skippedNonHTTP, res.skippedInvalid, failed) + suspectedNote(report.SuspectedDuplicateCount)
	if dryRun {
		// Main counts first (they sum to the total); replaceable is a
		// subset of skipped and suspected a subset of imported, so
		// both are reported as subordinate 其中 items, never as
		// parallel counts that would add up past the total.
		msg = fmt.Sprintf("预演：将新增 %d 条，重复跳过 %d 条，非 http/无效跳过 %d 条，失败 %d 条（尚未写入）；其中可替换自动隐藏 %d 条（导入后另行确认），疑似变体 %d 条（包含在将新增中）",
			imported, skipped, res.skippedNonHTTP+res.skippedInvalid, failed, report.ReplaceableCount, report.SuspectedDuplicateCount)
	}
	if res.degraded > 0 {
		msg += fmt.Sprintf("；其中 %d 条做了降级处理（标题/分组截断、去除 URL 凭据或忽略异常时间）", res.degraded)
	}
	if res.feedURLs > 0 {
		msg += fmt.Sprintf("；其中 %d 条含订阅源地址（无 htmlUrl，使用 xmlUrl）", res.feedURLs)
	}
	if res.truncated {
		msg += "；文件尾部损坏或截断，仅导入了可解析部分"
	}
	if cancelled {
		msg += "；连接已断开，后续批次已停止，已导入部分保留"
	}
	importAction := auditImportBookmarks
	if kind == "OPML" {
		importAction = auditImportOPML
	}
	if !dryRun {
		a.auditLog(r, importAction, "library", auditID(*libID), auditDetailf("%s 导入 %d 条，跳过重复 %d 条，失败 %d 条", kind, imported, skipped, failed))
	}
	writeOK(w, map[string]any{
		"dryRun": dryRun, "replaceableCount": report.ReplaceableCount,
		"imported": imported, "skipped": skipped, "failed": failed,
		"skippedNonHTTP": res.skippedNonHTTP, "skippedInvalid": res.skippedInvalid,
		"degraded": res.degraded, "feedURLs": res.feedURLs, "total": res.total,
		"truncated": res.truncated, "cancelled": cancelled,
		"message": msg, "replaceable": replaceable,
		"suspectedDuplicates": report.SuspectedDuplicates, "suspectedDuplicateCount": report.SuspectedDuplicateCount,
		"failures": report.Failures,
	})
}

// ---------- OPML export ----------

type opmlOutline struct {
	Text     string         `xml:"text,attr"`
	Title    string         `xml:"title,attr,omitempty"`
	Type     string         `xml:"type,attr,omitempty"`
	HTMLURL  string         `xml:"htmlUrl,attr,omitempty"`
	Created  string         `xml:"created,attr,omitempty"`
	Children []*opmlOutline `xml:"outline,omitempty"`
}

type opmlDocument struct {
	XMLName xml.Name `xml:"opml"`
	Version string   `xml:"version,attr"`
	Head    struct {
		Title       string `xml:"title"`
		DateCreated string `xml:"dateCreated"`
	} `xml:"head"`
	Body struct {
		Outlines []*opmlOutline `xml:"outline"`
	} `xml:"body"`
}

// buildOPML renders links as a folder tree: the first group atom split on
// "/" becomes nested folder outlines, each link an outline under its
// folder (root when the group is empty). Multi-group links export under
// their first group only, and a multi-line URL exports its first line —
// the same identity the dedupe key uses.
func buildOPML(items []LinkDto, now time.Time) ([]byte, error) {
	type node struct {
		outline  *opmlOutline
		children map[string]*node
	}
	root := &node{outline: &opmlOutline{}, children: map[string]*node{}}
	for _, it := range items {
		cur := root
		group := ""
		if atoms := splitMultiValue(it.GroupName); len(atoms) > 0 {
			group = atoms[0]
		}
		for _, seg := range strings.Split(group, "/") {
			seg = strings.TrimSpace(seg)
			if seg == "" {
				continue
			}
			next, ok := cur.children[seg]
			if !ok {
				next = &node{outline: &opmlOutline{Text: seg, Title: seg}, children: map[string]*node{}}
				cur.children[seg] = next
				cur.outline.Children = append(cur.outline.Children, next.outline)
			}
			cur = next
		}
		created := ""
		if t, err := time.Parse(time.RFC3339, it.CreatedAt); err == nil {
			created = t.UTC().Format(time.RFC1123Z)
		}
		cur.outline.Children = append(cur.outline.Children, &opmlOutline{
			Text: it.Title, Title: it.Title, Type: "link",
			HTMLURL: stripUserinfo(extractFirstURL(it.URL)), Created: created,
		})
	}
	var doc opmlDocument
	doc.Version = "2.0"
	doc.Head.Title = "DurLinks-demo 链接导出"
	doc.Head.DateCreated = now.UTC().Format(time.RFC1123Z)
	doc.Body.Outlines = root.outline.Children
	body, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), body...), nil
}

// handleExportOPML GET /api/admin/export/opml?libraryId=
// Scope: site-hidden libraries excluded (a specified hidden / deleted /
// nonexistent library is a 400), hidden links excluded too — OPML has no
// hidden marker, so exporting them would resurrect them as visible on
// re-import — and pending submissions excluded (re-importing them would
// bypass review). Output caps at maxBookmarkEntries (the import cap) so
// an export can always be re-imported; beyond that the response carries
// X-Export-Truncated and a -partial filename instead of silently
// dropping rows — export per library to get everything.
func (a *App) handleExportOPML(w http.ResponseWriter, r *http.Request) {
	libPtr, err := strictLibraryIDParam(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "libraryId 不合法")
		return
	}
	if libPtr != nil {
		var n int
		if err := a.db.sql.QueryRow(a.db.Rebind(
			`SELECT COUNT(*) FROM "PublishLibraries" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()+` AND "IsSiteHidden" = `+a.db.False()),
			*libPtr).Scan(&n); err != nil {
			writeInternalErr(w, err)
			return
		} else if n == 0 {
			writeErr(w, http.StatusBadRequest, "发布库不存在")
			return
		}
	}
	join, where, args := a.db.buildLinkWhere(LinkQuery{LibraryID: libPtr}, false)
	where += ` AND l."IsHidden" = ` + a.db.False() + ` AND l."SubmissionState" <> 1`
	rows, err := a.db.sql.Query(a.db.Rebind(
		`SELECT l."Title", l."Url", l."GroupName", l."CreatedAt" FROM "Links" l
		 LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"`+join+where+
			` ORDER BY l."SortOrder", l."Id" LIMIT ?`),
		append(args, maxBookmarkEntries+1)...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer rows.Close()
	var items []LinkDto
	for rows.Next() {
		var it LinkDto
		var createdAt any
		if err := rows.Scan(&it.Title, &it.URL, &it.GroupName, &createdAt); err != nil {
			writeInternalErr(w, err)
			return
		}
		if t := scanTime(createdAt); !t.IsZero() {
			it.CreatedAt = t.UTC().Format(time.RFC3339)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}
	truncated := len(items) > maxBookmarkEntries
	if truncated {
		items = items[:maxBookmarkEntries]
	}
	blob, err := buildOPML(items, time.Now())
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	filename := fmt.Sprintf("durlinks-%s.opml", time.Now().Format("20060102"))
	if truncated {
		filename = fmt.Sprintf("durlinks-%s-partial.opml", time.Now().Format("20060102"))
		w.Header().Set("X-Export-Truncated", "1")
	}
	w.Header().Set("X-Export-Count", itoa(len(items)))
	w.Header().Set("Content-Type", "text/x-opml; charset=utf-8")
	a.auditLog(r, auditExportOPML, "export", "", auditDetailf("导出 OPML 链接 %d 条", len(items)))
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Content-Length", itoa(len(blob)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(blob)
}

// ---------- RSS ----------

type rssItem struct {
	Title       string   `xml:"title"`
	Link        string   `xml:"link"`
	Description string   `xml:"description,omitempty"`
	Categories  []string `xml:"category,omitempty"`
	PubDate     string   `xml:"pubDate,omitempty"`
	GUID        struct {
		IsPermaLink bool   `xml:"isPermaLink,attr"`
		Value       string `xml:",chardata"`
	} `xml:"guid"`
}

type rssDocument struct {
	XMLName xml.Name `xml:"rss"`
	Version string   `xml:"version,attr"`
	AtomNS  string   `xml:"xmlns:atom,attr"`
	Channel struct {
		Title         string `xml:"title"`
		Link          string `xml:"link"`
		Description   string `xml:"description"`
		Language      string `xml:"language"`
		LastBuildDate string `xml:"lastBuildDate"`
		AtomLink      struct {
			Href string `xml:"href,attr"`
			Rel  string `xml:"rel,attr"`
			Type string `xml:"type,attr"`
		} `xml:"atom:link"`
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
}

// requestBaseURL builds the public origin for feed self/channel links.
// The scheme trusts X-Forwarded-Proto only under the same BehindProxy +
// trusted-proxy rule as the auth cookie; the host is the request's own.
func (a *App) requestBaseURL(r *http.Request) string {
	host := strings.TrimSpace(r.Host)
	if host == "" || strings.ContainsAny(host, " /\\") {
		return ""
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	} else if a.cfg != nil && a.cfg.Security.BehindProxy && a.trustedProxy(r) &&
		strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		scheme = "https"
	}
	return scheme + "://" + host
}

// handleRSS GET /rss.xml[?featured=1|?hot=1|?hot=week] — public feeds,
// latest 50. Visibility is exactly the public list's (buildLinkWhere
// public=true: not hidden/deleted/pending, library web-visible and not
// site-hidden); only title/link/summary/group/created leave the server —
// no probe details, no click counts. Featured wins over hot, like the
// SSR tabs; ?hot=week is the last-7-days hot list, same window and order as
// the API/SSR. The tab switches gate the parameters: with the featured
// (or hot) tab off, ?featured=1 (or ?hot=) is ignored and the ordinary
// latest feed is served — unlike the RSS master switch above, which
// 404s the whole endpoint, and maintenance, which 503s it.
func (a *App) handleRSS(w http.ResponseWriter, r *http.Request) {
	controls := a.loadFrontControls()
	if a.renderMaintenance(w, r, controls) {
		return
	}
	if !controls.RssEnabled {
		http.NotFound(w, r)
		return
	}
	featured := controls.FeaturedTabEnabled && r.URL.Query().Get("featured") == "1"
	hot := controls.HotTabEnabled && !featured && r.URL.Query().Get("hot") == "1"
	hotWeek := controls.HotTabEnabled && !featured && r.URL.Query().Get("hot") == "week"
	q := LinkQuery{StarredOnly: featured, HotOnly: hot, HotWeek: hotWeek}
	join, where, args := a.db.buildLinkWhere(q, true)
	order := ` ORDER BY l."CreatedAt" DESC, l."Id" DESC`
	var orderArgs []any
	lang := a.pageLang(r)
	feedName, selfPath := tr(lang, "rssLatest"), "/rss.xml"
	if featured || hot || hotWeek {
		// Same tie-breaking as the SSR tabs (Id ASC), not a second copy.
		order, orderArgs = featuredOrderBy(q)
	}
	if featured {
		feedName, selfPath = tr(lang, "rssFeatured"), "/rss.xml?featured=1"
	} else if hot {
		feedName, selfPath = tr(lang, "rssHot"), "/rss.xml?hot=1"
	} else if hotWeek {
		feedName, selfPath = tr(lang, "rssHotWeek"), "/rss.xml?hot=week"
	}
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT l."Id", l."Title", l."Url", COALESCE(l."Summary",''), l."GroupName", l."CreatedAt"
		FROM "Links" l LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"`+join+where+order+` LIMIT ?`),
		append(append(args, orderArgs...), rssItemLimit)...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer rows.Close()
	base := a.requestBaseURL(r)
	var doc rssDocument
	doc.Version = "2.0"
	doc.AtomNS = "http://www.w3.org/2005/Atom"
	doc.Channel.Title = "DurLinks-demo · " + feedName
	doc.Channel.Link = base + "/"
	doc.Channel.Description = "DurLinks-demo " + tr(lang, "subtitleDefault") + " · " + feedName
	doc.Channel.Language = lang
	doc.Channel.AtomLink.Href = base + selfPath
	doc.Channel.AtomLink.Rel = "self"
	doc.Channel.AtomLink.Type = "application/rss+xml"
	latest := time.Time{}
	for rows.Next() {
		var (
			id                     int
			title, rawURL, summary string
			group                  string
			createdAt              any
		)
		if err := rows.Scan(&id, &title, &rawURL, &summary, &group, &createdAt); err != nil {
			writeInternalErr(w, err)
			return
		}
		created := scanTime(createdAt)
		if created.After(latest) {
			latest = created
		}
		item := rssItem{
			Title:       title,
			Link:        stripUserinfo(extractFirstURL(rawURL)),
			Description: strings.TrimSpace(summary),
			Categories:  splitMultiValue(group),
		}
		if item.Description == "" && group != "" {
			item.Description = group
		}
		if !created.IsZero() {
			item.PubDate = created.UTC().Format(time.RFC1123Z)
		}
		item.GUID.IsPermaLink = false
		item.GUID.Value = fmt.Sprintf("urn:durlinks:link:%d", id)
		doc.Channel.Items = append(doc.Channel.Items, item)
	}
	if err := rows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}
	if latest.IsZero() {
		latest = time.Now()
	}
	doc.Channel.LastBuildDate = latest.UTC().Format(time.RFC1123Z)
	body, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	body = append([]byte(xml.Header), body...)
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("ETag", etag)
	// Channel/self links embed the request Host; shared caches must not
	// serve one host's feed under another.
	w.Header().Set("Vary", "Host")
	if !featured && !hot && !hotWeek {
		// Only the latest feed's content time is the newest CreatedAt;
		// featured/hot change on star/click, which this would not show.
		w.Header().Set("Last-Modified", latest.UTC().Format(http.TimeFormat))
	}
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", itoa(len(body)))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

// etagMatches evaluates If-None-Match: a comma list, weak validators
// (W/"...") and "*" all count, per RFC 9110 weak comparison.
func etagMatches(header, etag string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		part = strings.TrimPrefix(part, "W/")
		if part == "*" || part == etag {
			return true
		}
	}
	return false
}
