package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// likeOp PostgreSQL's LIKE is case-sensitive; ILIKE keeps the loose matching consistent with SQLite.
func (d *DB) likeOp() string {
	if d.pg {
		return "ILIKE"
	}
	return "LIKE"
}

// escapeLike escapes % and _, otherwise wildcards inside category names become match patterns.
// Every comma-wrapped atomic match must add ESCAPE '\' and use this function.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func (d *DB) concat(parts ...string) string {
	return strings.Join(parts, " || ")
}

// ensureHotWeekWindow pins the ?hot=week window on q exactly once, so
// every query built from this copy (COUNT, page, RSS) uses identical
// dates even across midnight.
func (q *LinkQuery) ensureHotWeekWindow() {
	if q.HotWeek && q.hotWeekStart == "" {
		q.hotWeekStart, q.hotWeekEnd = clickWeekRange(time.Now())
	}
}

// buildLinkWhere generates filter conditions. With public=true it appends the
// "library visible + not hidden" constraints. It also returns an extra
// JOIN clause ("" normally; the ?hot=week ClickDaily aggregate) that the
// caller must splice into the FROM clause after the PublishLibraries
// join and before the WHERE. args are in textual placeholder order:
// JOIN placeholders first, then WHERE placeholders.
func (d *DB) buildLinkWhere(q LinkQuery, public bool) (join, where string, args []any) {
	var conds []string
	var joinArgs []any

	if public {
		conds = append(conds, `l."IsHidden" = `+d.False(), `l."IsDeleted" = `+d.False())
		// M2 (global logic 2026-12-10): defense in depth — a pending
		// submission must never appear on the public page, even if its
		// IsHidden flag was flipped by mistake (it shares the flag with
		// manual hides).
		conds = append(conds, `l."SubmissionState" <> 1`)
		conds = append(conds, `lib."Id" IS NOT NULL`, `lib."IsDeleted" = `+d.False(), `lib."IsSiteHidden" = `+d.False())
		if q.Channel == "client" {
			conds = append(conds, `lib."VisibleOnClient" = `+d.True())
		} else {
			conds = append(conds, `lib."VisibleOnWeb" = `+d.True())
		}
	} else {
		conds = append(conds, `l."IsDeleted" = `+d.False())
		// Site-hidden libraries are invisible in the admin list too (only
		// the manage-libraries dialog shows them); NULL-library legacy
		// rows keep their current visibility. The one exception is loading
		// a single pending submission for review editing (q.ID > 0): the
		// review queue stays visible even when its library is hidden.
		if q.ID > 0 {
			conds = append(conds, `(`+d.siteVisibleJoinCond("lib")+` OR l."SubmissionState" = 1)`)
		} else {
			conds = append(conds, d.siteVisibleJoinCond("lib"))
		}
	}

	if q.ID > 0 {
		conds = append(conds, `l."Id" = ?`)
		args = append(args, q.ID)
	}

	if len(q.IDs) > 0 {
		conds = append(conds, `l."Id" IN (`+placeholders(len(q.IDs))+`)`)
		args = append(args, intsToArgs(q.IDs)...)
	}

	if q.LibraryID != nil && *q.LibraryID > 0 {
		conds = append(conds, `l."LibraryId" = ?`)
		args = append(args, *q.LibraryID)
	}

	// Featured channel: only starred links. With public=true the visibility
	// conditions above already apply, so this is purely an additional AND.
	if q.StarredOnly {
		conds = append(conds, `l."IsStarred" = `+d.True())
	}

	// Hot list: only links somebody actually clicked — a zero-click row in
	// a "hot" ranking is noise, and an all-zero library shows the empty
	// state instead of the whole catalogue in arbitrary order.
	if q.HotOnly {
		conds = append(conds, `l."ClickCount" > 0`)
	}

	// Last-7-days hot list: only links clicked in the window (today
	// included, Asia/Shanghai dates). One derived-table aggregate
	// joined once serves both the s > 0 filter here and the ORDER BY
	// in featuredOrderBy — no per-row correlated subquery, and the
	// window is computed once per request (ensureHotWeekWindow), so
	// filter and ranking can never disagree across midnight. A link
	// whose clicks are all older than the window drops out however
	// large its cumulative ClickCount is.
	if q.HotWeek {
		q.ensureHotWeekWindow()
		join = ` JOIN (SELECT "LinkId", SUM("Count") AS s FROM "ClickDaily"
			WHERE "Day" BETWEEN ? AND ? GROUP BY "LinkId") cd7 ON cd7."LinkId" = l."Id"`
		joinArgs = append(joinArgs, q.hotWeekStart, q.hotWeekEnd)
		conds = append(conds, `cd7.s > 0`)
		if !public {
			// The admin hot-week list matches the public one: hidden
			// and pending-review links are excluded even though the
			// general admin list shows them — a ranking of what
			// visitors clicked must not surface rows visitors cannot
			// see (their clicks predate the hide / review).
			conds = append(conds, `l."IsHidden" = `+d.False(), `l."SubmissionState" <> 1`)
		}
	}

	if q.Q != "" {
		// Multi-keyword search (2026-12-19): whitespace splits the
		// query into terms; every term must hit somewhere (AND across
		// terms, OR across fields), in any order — "麒麟 桌面" finds
		// "银河麒麟 V10 Desktop" even though no field contains the
		// whole phrase. A single term behaves exactly as before.
		// The term count is capped so a pasted paragraph cannot blow
		// up the SQL; extra terms are ignored.
		terms := strings.Fields(q.Q)
		if len(terms) > 16 {
			terms = terms[:16]
		}
		like := d.likeOp()
		// Keyword search also covers the multi-URL field (LinkUrls) and the
		// sub-links (LinkSubLinks Url + Title): a visitor searching for a
		// command or address that only appears in a sub-link must find the
		// link (e.g. "irm" inside "irm https://get.activated.win | iex").
		parts := []string{
			fmt.Sprintf(`l."Title" %s ? ESCAPE '\'`, like),
			fmt.Sprintf(`l."Url" %s ? ESCAPE '\'`, like),
			fmt.Sprintf(`l."GroupName" %s ? ESCAPE '\'`, like),
			fmt.Sprintf(`COALESCE(l."Summary",'') %s ? ESCAPE '\'`, like),
			fmt.Sprintf(`COALESCE(l."Platform",'') %s ? ESCAPE '\'`, like),
			fmt.Sprintf(`EXISTS (SELECT 1 FROM "LinkUrls" lu WHERE lu."LinkId" = l."Id" AND lu."Url" %s ? ESCAPE '\')`, like),
			fmt.Sprintf(`EXISTS (SELECT 1 FROM "LinkSubLinks" sl WHERE sl."LinkId" = l."Id" AND (sl."Url" %s ? ESCAPE '\' OR COALESCE(sl."Title",'') %s ? ESCAPE '\'))`, like, like),
		}
		if !public {
			// MemoryPoint is the admin-only internal note (E round):
			// the admin keyword search matches it, the public search
			// must never hit it — otherwise a visitor could probe the
			// note's contents word by word through result counts.
			parts = append(parts, fmt.Sprintf(`COALESCE(l."MemoryPoint",'') %s ? ESCAPE '\'`, like))
		}
		cond := "(" + strings.Join(parts, " OR ") + ")"
		for _, term := range terms {
			conds = append(conds, cond)
			// P2-2 (global review 2026-12-10): escape LIKE wildcards
			// in each term, like the group/platform branches below
			// do — searching "100%" must not match every row
			// containing "100". One kw per placeholder in the
			// fragment just built (the sub-link EXISTS carries two),
			// so the admin-only extra fragment above can never
			// desync the argument count.
			kw := "%" + escapeLike(term) + "%"
			for range strings.Count(cond, "?") {
				args = append(args, kw)
			}
		}
	}

	// Groups: prefer multi-values, fall back to single; comma-wrapped for atomic matching
	if len(q.Groups) > 0 {
		var ors []string
		for _, g := range q.Groups {
			ors = append(ors, d.concat(`','`, `l."GroupName"`, `','`)+` `+d.likeOp()+` ? ESCAPE '\'`)
			args = append(args, "%,"+escapeLike(g)+",%")
		}
		conds = append(conds, "("+strings.Join(ors, " OR ")+")")
	} else if q.Group != "" {
		conds = append(conds, d.concat(`','`, `l."GroupName"`, `','`)+` `+d.likeOp()+` ? ESCAPE '\'`)
		args = append(args, "%,"+escapeLike(q.Group)+",%")
	}

	if len(q.Platforms) > 0 {
		var ors []string
		for _, p := range q.Platforms {
			ors = append(ors, d.concat(`','`, `COALESCE(l."Platform",'')`, `','`)+` `+d.likeOp()+` ? ESCAPE '\'`)
			args = append(args, "%,"+escapeLike(p)+",%")
		}
		conds = append(conds, "("+strings.Join(ors, " OR ")+")")
	} else if q.Platform != "" {
		conds = append(conds, d.concat(`','`, `COALESCE(l."Platform",'')`, `','`)+` `+d.likeOp()+` ? ESCAPE '\'`)
		args = append(args, "%,"+escapeLike(q.Platform)+",%")
	}

	if len(q.ImportSources) > 0 {
		for _, s := range q.ImportSources {
			args = append(args, int(s))
		}
		conds = append(conds, `l."ImportSource" IN (`+placeholders(len(q.ImportSources))+`)`)
	} else if q.ImportSource != nil {
		conds = append(conds, `l."ImportSource" = ?`)
		args = append(args, int(*q.ImportSource))
	}

	if len(q.Tags) > 0 {
		for _, t := range q.Tags {
			args = append(args, t)
		}
		conds = append(conds, `EXISTS (SELECT 1 FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id"=lt."TagId" WHERE lt."LinkId"=l."Id" AND tg."Name" IN (`+placeholders(len(q.Tags))+`))`)
	} else if q.Tag != "" {
		conds = append(conds, `EXISTS (SELECT 1 FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id"=lt."TagId" WHERE lt."LinkId"=l."Id" AND tg."Name" = ?)`)
		args = append(args, q.Tag)
	}

	// Link type (single-value column, direct equality match)
	if q.LinkType != "" {
		conds = append(conds, `l."LinkType" = ?`)
		args = append(args, q.LinkType)
	}

	// Probe status: exact value, or the "failed" (broken set) / "unprobed" sentinels
	if q.CheckStatus != "" {
		switch q.CheckStatus {
		case "failed":
			failed := checkFailedStatuses()
			// Manual-ok rows are ok by construction; the explicit
			// guard keeps an inconsistent marked-but-failed row out
			// of the 已失效 filter, matching checkCounts.
			conds = append(conds, `l."CheckStatus" IN (`+placeholders(len(failed))+`) AND l."ManualOkAt" IS NULL`)
			for _, s := range failed {
				args = append(args, s)
			}
		case "unprobed":
			conds = append(conds, `COALESCE(l."CheckStatus",'') = ''`)
		default:
			conds = append(conds, `l."CheckStatus" = ?`)
			args = append(args, q.CheckStatus)
		}
	}

	if q.ContentChanged && !public {
		conds = append(conds, `l."ContentChangedAt" IS NOT NULL`)
	}

	return join, " WHERE " + strings.Join(conds, " AND "), append(joinArgs, args...)
}

// Page-size cap: aligned with the frontend dropdown options (20/50/100/200/500/1000);
// otherwise a user picking 500 would only get 200 rows and the UI would not match the data.
const (
	publicMaxPageSize = 1000
	adminMaxPageSize  = 1000
)

// countLinks only counts (uses the same WHERE as queryLinks, so the numbers always agree).
func (d *DB) countLinks(q LinkQuery, public bool) (int, error) {
	join, where, args := d.buildLinkWhere(q, public)
	base := ` FROM "Links" l LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"` + join + where
	var total int
	err := d.sql.QueryRow(d.Rebind(`SELECT COUNT(*)`+base), args...).Scan(&total)
	return total, err
}

// queryLinksClamped counts first, clamps the page number into the valid range, then
// fetches the page.
//
// If the page were queried directly with the user's page value and only "corrected" to a
// valid value after hitting an empty page, the UI would show contradictory text like
// "Page 5/5 · no matching links". Counting first removes that window.
// The COUNT runs exactly once: queryLinkPage takes the already-counted total
// instead of counting again like queryLinks does.
func (d *DB) queryLinksClamped(q LinkQuery, public bool, maxSize int) (items []LinkDto, total, page, pageSize int, err error) {
	q.ensureHotWeekWindow() // COUNT and page share one window
	q.Page = max(1, q.Page)
	pageSize = clamp(q.PageSize, 1, maxSize)
	q.PageSize = pageSize

	total, err = d.countLinks(q, public)
	if err != nil {
		return nil, 0, q.Page, pageSize, err
	}
	maxPage := 1
	if total > 0 {
		maxPage = (total + pageSize - 1) / pageSize
	}
	if q.Page > maxPage {
		q.Page = maxPage
	}
	page = q.Page
	if total == 0 {
		return []LinkDto{}, 0, page, pageSize, nil
	}
	items, err = d.queryLinkPage(q, public, total)
	return items, total, page, pageSize, err
}

// queryLinks queries links with pagination and fills in urls / subLinks / tags.
func (d *DB) queryLinks(q LinkQuery, public bool) ([]LinkDto, int, error) {
	q.ensureHotWeekWindow() // COUNT and page share one window
	total, err := d.countLinks(q, public)
	if err != nil {
		return nil, 0, err
	}
	items, err := d.queryLinkPage(q, public, total)
	return items, total, err
}

// queryLinkPage fetches one page of links for a total that has already been
// counted. It does the pagination normalization and the row query; the COUNT
// itself lives in countLinks so callers that already counted do not pay for
// a second one.
func (d *DB) queryLinkPage(q LinkQuery, public bool, total int) ([]LinkDto, error) {
	q.Page = max(1, q.Page)
	limit := adminMaxPageSize
	if public {
		limit = publicMaxPageSize
	}
	q.PageSize = clamp(q.PageSize, 1, limit)
	// Cap the page number to avoid (page-1)*pageSize integer overflow producing a negative
	// offset: SQLite treats a negative offset as 0 (wrongly returning the first page),
	// while PostgreSQL errors out with a 500.
	const maxPage = 1000000
	if q.Page > maxPage {
		q.Page = maxPage
	}
	if q.Page < 1 {
		q.Page = 1
	}

	join, where, args := d.buildLinkWhere(q, public)
	base := ` FROM "Links" l LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"` + join + where

	items := []LinkDto{}
	if total == 0 {
		return items, nil
	}

	offset := (q.Page - 1) * q.PageSize
	orderBy, orderArgs := featuredOrderBy(q)
	listSQL := d.Rebind(`SELECT l."Id", l."SortOrder", l."LinkType", l."GroupName", l."Title", l."Url",
		l."ExtractCode", l."ExpireAt", l."Platform", l."Version", l."Remark", l."Summary",
		l."CreatedAt", l."ImportSource", l."IsHidden", l."IsDeleted", l."LibraryId", lib."Name", lib."VisibleOnWeb",
		l."CheckStatus", l."CheckHttp", l."CheckError", l."CheckLatency", l."CheckedAt", l."CheckSource",
		l."CheckFailStreak", l."AutoHiddenAt", l."SubmissionState", l."SubmissionId",
		COALESCE(l."IconUrl", ''), l."IsStarred", l."StarredAt", l."StarredSort", l."ClickCount", l."LastClickedAt",
		COALESCE(l."PendingTags", ''), COALESCE(l."MemoryPoint", ''), l."ManualOkAt", COALESCE(l."ManualOkBy", ''),
		l."ContentChangedAt", COALESCE(l."ContentChangeReason", '')` + base +
		orderBy + ` LIMIT ? OFFSET ?`)
	rows, err := d.sql.Query(listSQL, append(append(args, orderArgs...), q.PageSize, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// PendingTags snapshots, parallel to items: a pending submission's tags
	// live there until approval, not in LinkTags (see the fill after
	// attachDetails).
	var pendingTags []string
	for rows.Next() {
		var (
			it                                 LinkDto
			sortOrder, importSource            int
			extract, expire, platform, version sql.NullString
			remark, summary, libraryName       sql.NullString
			libVisible                         sql.NullBool
			createdAt                          any
			isHidden, isDeleted                any
			libraryID                          sql.NullInt64
			checkStatus, checkError            string
			checkHTTP, checkLatency            int
			checkFailStreak                    int
			checkedAt, autoHiddenAt            any
			checkSource                        string
			subState                           int
			submissionID                       sql.NullInt64
			isStarred                          any
			starredAt                          any
			starredSort                        int
			clickCount                         int
			lastClickedAt                      any
			pendingTagJSON                     string
			memoryPoint                        string
			manualOkAt                         any
			manualOkBy                         string
			contentChangedAt                   any
			contentChangeReason                string
		)
		if err := rows.Scan(&it.ID, &sortOrder, &it.LinkType, &it.GroupName, &it.Title, &it.URL,
			&extract, &expire, &platform, &version, &remark, &summary,
			&createdAt, &importSource, &isHidden, &isDeleted, &libraryID, &libraryName, &libVisible,
			&checkStatus, &checkHTTP, &checkError, &checkLatency, &checkedAt, &checkSource,
			&checkFailStreak, &autoHiddenAt, &subState, &submissionID, &it.IconURL, &isStarred, &starredAt, &starredSort,
			&clickCount, &lastClickedAt, &pendingTagJSON, &memoryPoint, &manualOkAt, &manualOkBy, &contentChangedAt, &contentChangeReason); err != nil {
			return nil, err
		}
		it.SubmissionState = subState
		it.SortOrder = sortOrder
		it.ExtractCode = nullableString(extract)
		it.ExpireAt = nullableString(expire)
		it.Platform = nullableString(platform)
		it.Version = nullableString(version)
		it.Remark = nullableString(remark)
		it.Summary = nullableString(summary)
		it.CreatedAt = isoTime(scanTime(createdAt))
		it.ImportSource = ImportSource(importSource)
		switch it.ImportSource {
		case ImportAI:
			it.ImportSourceLabel = "AI接入"
		case ImportSubmission:
			it.ImportSourceLabel = "投稿"
		default:
			it.ImportSourceLabel = "人工导入"
		}
		it.IsHidden = scanBool(isHidden)
		it.IsDeleted = scanBool(isDeleted)
		it.IsStarred = scanBool(isStarred)
		if t := scanTime(starredAt); !t.IsZero() {
			s := isoTime(t)
			it.StarredAt = &s
		}
		it.LibraryID = nullableInt(libraryID)
		it.LibraryName = nullableString(libraryName)
		if libVisible.Valid {
			v := libVisible.Bool
			it.LibraryVisible = &v
		}
		// CheckStatus / CheckStatusLabel are public-safe — link validity is the same
		// information a visitor gets by clicking the link — so the public list can
		// show "检测可用 / 已失效" instead of the internal import source. The probe
		// details (HTTP code, error text, latency, check time) stay admin-only.
		it.CheckStatus = checkStatus
		it.CheckStatusLabel = checkStatusLabel(checkStatus)
		if !public {
			// SubmissionID is admin-only: it lets the pending row's
			// 去审核 menu item jump into its batch's review dialog.
			if submissionID.Valid {
				it.SubmissionID = int(submissionID.Int64)
			}
			// CheckSource is admin-only, like the probe details below: the
			// public list only ever shows "检测可用 / 已失效".
			it.CheckSource = checkSource
			it.CheckHTTP = checkHTTP
			it.CheckError = checkError
			it.CheckLatency = checkLatency
			// The Phase 3 streak and auto-hide marker are admin-only too:
			// the public list never sees a hidden row, and the streak is
			// a probe detail like the HTTP code.
			it.CheckFailStreak = checkFailStreak
			if t := scanTime(autoHiddenAt); !t.IsZero() {
				s := isoTime(t)
				it.AutoHiddenAt = &s
			}
			if t := scanTime(checkedAt); !t.IsZero() {
				s := isoTime(t)
				it.CheckedAt = &s
			}
			// Click totals are admin-only too: the public hot tab ranks by
			// them server-side but never shows counts (3A), and
			// LastClickedAt is visitor activity timing.
			// MemoryPoint is admin-only (E round): the public DTO
			// keeps the zero value "" however the row is filled.
			it.MemoryPoint = memoryPoint
			// ManualOkAt/By are admin-only too: the public DTO keeps
			// nil/"" — visitors see only the resulting ok status.
			if t := scanTime(manualOkAt); !t.IsZero() {
				s := isoTime(t)
				it.ManualOkAt = &s
			}
			it.ManualOkBy = manualOkBy
			if t := scanTime(contentChangedAt); !t.IsZero() {
				s := isoTime(t)
				it.ContentChangedAt = &s
			}
			it.ContentChangeReason = contentChangeReason
			it.StarredSort = starredSort
			it.ClickCount = clickCount
			if t := scanTime(lastClickedAt); !t.IsZero() {
				s := isoTime(t)
				it.LastClickedAt = &s
			}
		}
		it.Urls = []string{}
		it.SubLinks = []SubLinkDto{}
		it.Tags = []string{}
		items = append(items, it)
		pendingTags = append(pendingTags, pendingTagJSON)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if err := d.attachDetails(items); err != nil {
		return nil, err
	}
	if !public {
		// clicks7d is admin-only, like clickCount above: the public
		// query leaves it 0 (stripped), the admin list shows the
		// last-7-days sum next to the cumulative count.
		if err := d.attachClicks7d(items); err != nil {
			return nil, err
		}
		// A pending submission's tags live in the PendingTags snapshot until
		// approval writes them into LinkTags. Without this fill the admin
		// edit form opened with empty tags and saving wiped the snapshot.
		// Admin-only: the public query never returns pending rows, and the
		// snapshot is review-internal state.
		for i := range items {
			if items[i].SubmissionState != SubmissionPending || len(items[i].Tags) > 0 {
				continue
			}
			if raw := strings.TrimSpace(pendingTags[i]); raw != "" {
				var tags []string
				if json.Unmarshal([]byte(raw), &tags) == nil && len(tags) > 0 {
					items[i].Tags = tags
				}
			}
		}
	}
	return items, nil
}

// featuredOrderBy: the featured channel orders by the admin's manual
// position first (StarredSort > 0, ascending — F round), then the
// not-manually-ordered rows (StarredSort = 0) by star time, newest
// first. Before any manual reorder every row is 0, so the legacy
// newest-first order is unchanged. NULLS LAST is belt-and-braces: the
// star API always writes StarredAt together with IsStarred, so a
// starred row without one cannot arise in normal flow — but if one
// ever did (a manual DB edit, a future import path), it must sort
// last, not first. Both engines accept the syntax (PostgreSQL
// natively, SQLite since 3.30). Every other list keeps the existing
// SortOrder order. The returned args belong to placeholders in the
// ORDER BY (weekly hot window) and follow the WHERE args. SSR, the
// public/admin APIs and the featured RSS feed all share this order.
func featuredOrderBy(q LinkQuery) (string, []any) {
	if q.StarredOnly {
		return ` ORDER BY CASE WHEN l."StarredSort" > 0 THEN 0 ELSE 1 END, l."StarredSort" ASC, l."StarredAt" DESC NULLS LAST, l."Id"`, nil
	}
	// Last-7-days hot list: the cd7 aggregate joined by buildLinkWhere
	// (same window, same sum as the s > 0 filter) first; ties go to
	// the most recently clicked, then Id. Callers must splice
	// buildLinkWhere's join into the FROM clause — cd7 does not exist
	// without it.
	if q.HotWeek {
		return ` ORDER BY cd7.s DESC, l."LastClickedAt" DESC NULLS LAST, l."Id"`, nil
	}
	// Hot list: click total first; ties go to the most recently clicked,
	// then Id for a stable order. Featured wins when both are set (the
	// tabs are mutually exclusive in the UI; this only settles a hand-made
	// API query).
	if q.HotOnly {
		return ` ORDER BY l."ClickCount" DESC, l."LastClickedAt" DESC NULLS LAST, l."Id"`, nil
	}
	// Public default sort (no tab selected). "hot" ranks everything
	// by cumulative clicks (zero-click rows included, unlike the
	// hot tab); "featured" floats starred rows first in their
	// featured order, then the catalogue order; "latest" is newest
	// first. Empty/unknown keeps the catalogue order (admin lists).
	switch q.Sort {
	case frontSortHot:
		return ` ORDER BY l."ClickCount" DESC, l."LastClickedAt" DESC NULLS LAST, l."CreatedAt" DESC, l."Id" DESC`, nil
	case frontSortFeatured:
		return ` ORDER BY l."IsStarred" DESC, CASE WHEN l."StarredSort" > 0 THEN 0 ELSE 1 END, l."StarredSort" ASC, l."StarredAt" DESC NULLS LAST, l."SortOrder", l."Id"`, nil
	case frontSortLatest:
		return ` ORDER BY l."CreatedAt" DESC, l."Id" DESC`, nil
	}
	return ` ORDER BY l."SortOrder", l."Id"`, nil
}

// countFeatured counts the featured channel for the tab/sidebar badges
// (F round), reusing buildLinkWhere so the badge can never disagree
// with the list it labels: public=true counts only publicly visible
// starred links (web channel, not hidden/deleted/pending, library
// web-visible and not site-hidden); public=false is the admin featured
// view's scope (hidden and pending starred rows included, deleted and
// site-hidden-library rows excluded).
func (d *DB) countFeatured(public bool) (int, error) {
	q := LinkQuery{StarredOnly: true}
	if public {
		q.Channel = "web"
	}
	join, where, args := d.buildLinkWhere(q, public)
	var n int
	err := d.sql.QueryRow(d.Rebind(`SELECT COUNT(*) FROM "Links" l LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"`+join+where), args...).Scan(&n)
	return n, err
}

// attachDetails batch-loads urls / subLinks / tags (avoids N+1).
func (d *DB) attachDetails(items []LinkDto) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]any, len(items))
	index := make(map[int]*LinkDto, len(items))
	for i := range items {
		ids[i] = items[i].ID
		index[items[i].ID] = &items[i]
	}
	ph := placeholders(len(ids))

	rows, err := d.sql.Query(d.Rebind(`SELECT "LinkId","Url" FROM "LinkUrls" WHERE "LinkId" IN (`+ph+`) ORDER BY "SortOrder","Id"`), ids...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var linkID int
		var u string
		if err := rows.Scan(&linkID, &u); err != nil {
			rows.Close()
			return err
		}
		if it, ok := index[linkID]; ok {
			it.Urls = append(it.Urls, u)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	rows2, err := d.sql.Query(d.Rebind(`SELECT "LinkId","Url","Title" FROM "LinkSubLinks" WHERE "LinkId" IN (`+ph+`) ORDER BY "SortOrder","Id"`), ids...)
	if err != nil {
		return err
	}
	for rows2.Next() {
		var (
			linkID int
			u      string
			title  sql.NullString
		)
		if err := rows2.Scan(&linkID, &u, &title); err != nil {
			rows2.Close()
			return err
		}
		if it, ok := index[linkID]; ok {
			it.SubLinks = append(it.SubLinks, SubLinkDto{URL: u, Title: nullableString(title)})
		}
	}
	if err := rows2.Err(); err != nil {
		rows2.Close()
		return err
	}
	rows2.Close()

	rows3, err := d.sql.Query(d.Rebind(`SELECT lt."LinkId", tg."Name" FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id"=lt."TagId" WHERE lt."LinkId" IN (`+ph+`) ORDER BY tg."Name"`), ids...)
	if err != nil {
		return err
	}
	for rows3.Next() {
		var (
			linkID int
			name   string
		)
		if err := rows3.Scan(&linkID, &name); err != nil {
			rows3.Close()
			return err
		}
		if it, ok := index[linkID]; ok {
			it.Tags = append(it.Tags, name)
		}
	}
	if err := rows3.Err(); err != nil {
		rows3.Close()
		return err
	}
	rows3.Close()
	return nil
}

// resolveLibraryID falls back to the first site-visible library when unset;
// a specified site-hidden (or missing) library resolves to nil so callers
// reject it — nothing new may be written into a hidden library. Submission
// approval is the one exception and does not go through here.
// returns nil when the specified library does not exist.
func (d *DB) resolveLibraryID(libraryID *int) (*int, error) {
	return d.resolveLibraryIDQ(d.sql, libraryID)
}

// resolveLibraryIDQ is the same as resolveLibraryID but callable inside a transaction.
//
// SQLite opens a single connection (see OpenDB) and a transaction holds it exclusively:
// calling d.sql.* inside tx would wait on an idle connection that can never be freed,
// deadlocking the request and the whole service. Every query inside a transaction must
// go through tx — this function exists for exactly that scenario.
func (d *DB) resolveLibraryIDQ(q dbQuerier, libraryID *int) (*int, error) {
	if libraryID != nil && *libraryID > 0 {
		var n int
		err := q.QueryRow(d.Rebind(`SELECT COUNT(*) FROM "PublishLibraries" WHERE "Id" = ? AND "IsDeleted" = `+d.False()+` AND "IsSiteHidden" = `+d.False()), *libraryID).Scan(&n)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, nil
		}
		return libraryID, nil
	}
	var id sql.NullInt64
	err := q.QueryRow(`SELECT "Id" FROM "PublishLibraries" WHERE "IsDeleted" = ` + d.False() + ` AND "IsSiteHidden" = ` + d.False() + ` ORDER BY "SortOrder","Id" LIMIT 1`).Scan(&id)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if !id.Valid {
		return nil, nil
	}
	v := int(id.Int64)
	return &v, nil
}

func (d *DB) maxSortOrder(libraryID int) (int, error) {
	var maxSort sql.NullInt64
	err := d.sql.QueryRow(d.Rebind(`SELECT MAX("SortOrder") FROM "Links" WHERE "LibraryId" = ?`), libraryID).Scan(&maxSort)
	if err != nil {
		return 0, err
	}
	if maxSort.Valid {
		return int(maxSort.Int64), nil
	}
	return 0, nil
}
