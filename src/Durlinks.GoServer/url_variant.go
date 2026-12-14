package main

import (
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// URL variant keys (G2): a coarser identity than normalizeURLKey, used
// ONLY to hint "疑似重复" — never to skip, block or merge. Exact
// duplicates keep the historical rule (normalizeURLKey: whole-string
// lowercase + trailing-slash trim); a row whose variant key matches an
// existing row while the exact keys differ is imported/created as
// usual and reported as a suspected duplicate for the admin to judge.
//
// The variant key erases the spellings that almost never identify a
// different page: http vs https, a leading www., default ports
// (80/443 either way, since the scheme is erased), host/path/query
// case (path/query lowercasing is inherited from the exact key,
// which lowercases the whole URL — a case-sensitive short link may
// therefore hint against its case twin; hint-only, never blocked),
// trailing slashes, the fragment, embedded credentials, and
// well-known click-tracking query parameters (utm_*, fbclid,
// gclid, ...). The one fragment kept is a hash route ("#/page"):
// SPA routes ARE the page identity, so #/page1 vs #/page2 must not
// hint. Everything else — path, remaining query keys/values
// (order-insensitive) — still distinguishes pages, so ?id=1 vs
// ?id=2 never hint.

// SuspectedDuplicate is one variant-match hint: the incoming row
// (Title/URL, import surfaces) and the existing row it resembles.
// Exact marks a true exact-key match (collect page only; import
// surfaces skip exact duplicates before hinting, so theirs are
// always variant-only). ExistingURL never carries credentials.
type SuspectedDuplicate struct {
	Title         string `json:"title,omitempty"`
	URL           string `json:"url,omitempty"`
	ExistingID    int    `json:"existingId,omitempty"`
	ExistingTitle string `json:"existingTitle"`
	ExistingURL   string `json:"existingUrl"`
	LibraryName   string `json:"libraryName,omitempty"`
	Exact         bool   `json:"exact,omitempty"`
}

// maxSuspectedReport caps how many suspected-duplicate hints ride
// along in a response; the count itself is always exact.
const maxSuspectedReport = 20

// trackingParams are click-id / campaign parameters that never
// identify content. Prefix utm_ is handled separately.
var trackingParams = map[string]bool{
	"fbclid": true, "gclid": true, "gbraid": true, "wbraid": true,
	"dclid": true, "msclkid": true, "twclid": true, "yclid": true,
	"igshid": true, "mc_cid": true, "mc_eid": true, "_ga": true,
	"_gl": true, "spm": true, "scm": true, "rb_clickid": true,
	"s_kwcid": true, "mkt_tok": true, "trk": true, "trkcampaign": true,
}

func isTrackingParam(key string) bool {
	k := strings.ToLower(key)
	return strings.HasPrefix(k, "utm_") || trackingParams[k]
}

// variantURLKey returns the G2 variant key for an http/https URL, or
// "" for anything else (magnet/ed2k/ftp/custom schemes have no
// variant spellings worth hinting on).
func variantURLKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return ""
	}
	host = strings.TrimPrefix(host, "www.")
	if port := u.Port(); port != "" && port != "80" && port != "443" {
		host += ":" + port
	}
	// EscapedPath keeps %2F distinct from /; lowercasing aligns with
	// the exact key, which lowercases the whole URL.
	path := strings.ToLower(u.EscapedPath())
	for len(path) > 1 && strings.HasSuffix(path, "/") {
		path = path[:len(path)-1]
	}
	if path == "/" {
		path = ""
	}
	var query string
	if u.RawQuery != "" {
		vals, qerr := url.ParseQuery(u.RawQuery)
		if qerr != nil {
			// Unparseable query (bad % escape): fall back to the raw
			// lowercased string so identical spellings still match.
			query = strings.ToLower(u.RawQuery)
		} else {
			kept := url.Values{}
			for k, vs := range vals {
				if isTrackingParam(k) {
					continue
				}
				kept[k] = vs
			}
			if len(kept) > 0 {
				// Values.Encode sorts by key; lowercasing the whole
				// encoding aligns key/value case with the exact key.
				query = strings.ToLower(kept.Encode())
			}
		}
	}
	key := host + path
	if query != "" {
		key += "?" + query
	}
	// Hash routes identify the page in an SPA; plain anchor
	// fragments (#section) do not and stay erased. Lowercasing
	// aligns with the exact key, same as path/query above.
	if strings.HasPrefix(u.Fragment, "/") {
		key += "#" + strings.ToLower(u.Fragment)
	}
	return key
}

// variantHostCore is the LIKE needle that narrows single-URL
// suspected-duplicate lookups to rows mentioning the same host
// (www.-stripped), so a create/submit/collect check never scans the
// whole table in Go. The SQL LIKE still scans, but only matching
// rows come back for exact/variant comparison.
func variantHostCore(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	return host
}

// likeEscape escapes a literal for a LIKE pattern with ESCAPE '\'.
func likeEscape(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// suspectedScope narrows findSuspectedDuplicates.
type suspectedScope struct {
	// LibraryID restricts to one library (plus NULL-library rows when
	// IncludeNull); nil means every site-visible library.
	LibraryID   *int
	IncludeNull bool
	// PublicOnly restricts to publicly visible rows — the exact
	// public conditions of buildLinkWhere(public=true): not hidden,
	// not deleted, not pending, in a real (non-NULL) library that is
	// not deleted, not site-hidden and web-visible. The submission
	// surface must not leak hidden/pending/NULL-library rows (the
	// public list never shows NULL-library legacy rows) to visitors.
	PublicOnly bool
	// VariantOnly drops exact matches from both the hint list and
	// the total (surfaces that already skip exact duplicates).
	VariantOnly bool
	// ExcludeID drops one row (the row being edited/replaced).
	ExcludeID int
	Limit     int
}

// findSuspectedDuplicates returns existing rows whose first URL (or
// any LinkUrls entry) shares the incoming URL's variant key, plus
// the exact total number of matching rows (the list itself is
// capped at scope.Limit). Exact matches are included and flagged
// unless scope.VariantOnly. Best-effort: any error yields no
// hints, never a failed write.
func (a *App) findSuspectedDuplicates(rawURL string, scope suspectedScope) ([]SuspectedDuplicate, int) {
	hints, totals := a.findSuspectedDuplicatesBatch([]string{rawURL}, scope)
	return hints[0], totals[0]
}

// findSuspectedDuplicatesBatch is findSuspectedDuplicates for a
// whole submission/import batch: inputs are grouped by host core
// and each distinct host costs exactly two LIKE scans (Links +
// LinkUrls) no matter how many inputs share it, so an unauthenticated
// 10-item submission can no longer amplify into 20 full-table scans.
// Results align by input index; totals are exact per input.
func (a *App) findSuspectedDuplicatesBatch(rawURLs []string, scope suspectedScope) ([][]SuspectedDuplicate, []int) {
	hints := make([][]SuspectedDuplicate, len(rawURLs))
	totals := make([]int, len(rawURLs))
	limit := scope.Limit
	if limit <= 0 || limit > maxSuspectedReport {
		limit = maxSuspectedReport
	}

	type query struct {
		variant string
		exact   string
	}
	queries := make([]query, len(rawURLs))
	byHost := map[string][]int{}
	for i, raw := range rawURLs {
		variant := variantURLKey(raw)
		host := variantHostCore(raw)
		if variant == "" || host == "" {
			continue
		}
		queries[i] = query{variant: variant, exact: normalizeURLKey(extractFirstURL(raw))}
		byHost[host] = append(byHost[host], i)
	}
	if len(byHost) == 0 {
		return hints, totals
	}

	where := []string{`l."IsDeleted" = ` + a.db.False()}
	args := []any{}
	if scope.LibraryID != nil {
		if scope.IncludeNull {
			where = append(where, `(l."LibraryId" = ? OR l."LibraryId" IS NULL)`)
		} else {
			where = append(where, `l."LibraryId" = ?`)
		}
		args = append(args, *scope.LibraryID)
	}
	if scope.ExcludeID > 0 {
		where = append(where, `l."Id" <> ?`)
		args = append(args, scope.ExcludeID)
	}
	if scope.PublicOnly {
		// Verbatim the public conditions of buildLinkWhere
		// (store.go, Channel="web" branch) — keep in lockstep.
		where = append(where,
			`l."IsHidden" = `+a.db.False(),
			`l."SubmissionState" <> 1`,
			`lib."Id" IS NOT NULL`,
			`lib."IsDeleted" = `+a.db.False(),
			`lib."IsSiteHidden" = `+a.db.False(),
			`lib."VisibleOnWeb" = `+a.db.True())
	} else if scope.LibraryID == nil {
		// Cross-library admin lookup still respects site-wide hiding.
		where = append(where, a.db.siteVisibleJoinCond("lib"))
	}
	cond := strings.Join(where, " AND ")

	type entry struct {
		id      int
		title   string
		url     string
		library string
		variant string
		exact   string
	}
	// scanHost runs the two LIKE scans for one host and returns the
	// candidate entries (main URL first lines + LinkUrls entries)
	// whose variant key matches at least one input in the group.
	scanHost := func(host string, wanted map[string]bool) ([]entry, bool) {
		needle := "%" + likeEscape(host) + "%"
		var entries []entry
		seen := map[string]bool{}
		consider := func(id int, title, rowURL, library string) {
			first := extractFirstURL(rowURL)
			variant := variantURLKey(first)
			if variant == "" || !wanted[variant] {
				return
			}
			key := strconv.Itoa(id) + "\x00" + first
			if seen[key] {
				return
			}
			seen[key] = true
			entries = append(entries, entry{
				id: id, title: title, url: first, library: library,
				variant: variant, exact: normalizeURLKey(first),
			})
		}
		for _, from := range []string{
			`"Links" l LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"`,
			`"LinkUrls" lu JOIN "Links" l ON l."Id" = lu."LinkId" LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"`,
		} {
			urlCol := `l."Url"`
			if strings.HasPrefix(from, `"LinkUrls"`) {
				urlCol = `lu."Url"`
			}
			rows, err := a.db.sql.Query(a.db.Rebind(
				`SELECT l."Id", l."Title", `+urlCol+`, COALESCE(lib."Name",'') FROM `+from+
					` WHERE `+cond+` AND LOWER(`+urlCol+`) LIKE ? ESCAPE '\' ORDER BY l."Id"`),
				append(append([]any{}, args...), needle)...)
			if err != nil {
				return nil, false
			}
			for rows.Next() {
				var id int
				var title, u, library string
				if err := rows.Scan(&id, &title, &u, &library); err == nil {
					consider(id, title, u, library)
				}
			}
			rows.Close()
			if rows.Err() != nil {
				return nil, false
			}
		}
		return entries, true
	}

	for host, idxs := range byHost {
		wanted := map[string]bool{}
		for _, i := range idxs {
			wanted[queries[i].variant] = true
		}
		entries, ok := scanHost(host, wanted)
		if !ok {
			continue // best-effort: this host simply gets no hints
		}
		for _, i := range idxs {
			q := queries[i]
			type candidate struct {
				title, url, library string
				exactHit            bool
			}
			byID := map[int]*candidate{}
			var order []int
			for _, e := range entries {
				if e.variant != q.variant {
					continue
				}
				c, exists := byID[e.id]
				if !exists {
					c = &candidate{title: e.title, url: e.url, library: e.library}
					byID[e.id] = c
					order = append(order, e.id)
				}
				if e.exact == q.exact {
					c.exactHit = true
					c.url = e.url
				}
			}
			sort.Ints(order)
			for _, id := range order {
				c := byID[id]
				if scope.VariantOnly && c.exactHit {
					continue
				}
				totals[i]++
				if len(hints[i]) < limit {
					hints[i] = append(hints[i], SuspectedDuplicate{
						ExistingID:    id,
						ExistingTitle: c.title,
						ExistingURL:   stripUserinfo(c.url),
						LibraryName:   c.library,
						Exact:         c.exactHit,
					})
				}
			}
		}
	}
	return hints, totals
}

// suspectedNote is the shared message fragment for import/create
// reports: suspected duplicates were still imported/created.
func suspectedNote(count int) string {
	if count <= 0 {
		return ""
	}
	return "；疑似重复 " + strconv.Itoa(count) + " 条（URL 变体，已照常处理，详见 suspectedDuplicates）"
}
