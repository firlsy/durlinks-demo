package main

import (
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// handlePublicLinks GET /api/links
func (a *App) handlePublicLinks(w http.ResponseWriter, r *http.Request) {
	q, err := parseLinkQuery(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Same tab semantics as the SSR page: featured and hot are cross-library
	// and mutually exclusive (featured wins), so the API cannot produce a
	// single-library hot list or a featured∩hot intersection the UI never
	// shows. parseLinkQuery itself stays shared with the admin list.
	if q.StarredOnly {
		q.LibraryID = nil
		q.HotOnly = false
	} else if q.HotOnly {
		q.LibraryID = nil
	}
	// Clamped like the SSR pages: an out-of-range page reports the last valid
	// page instead of "page 5000/3, 0 items".
	items, total, page, size, err := a.db.queryLinksClamped(q, true, publicMaxPageSize)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	totalPages := 0
	if size > 0 {
		totalPages = (total + size - 1) / size
	}
	writeOK(w, PagedResult{Items: items, Total: total, Page: page, PageSize: size, TotalPages: totalPages})
}

// handleLinkClick POST /api/links/{id}/click — the public page's click
// beacon (navigator.sendBeacon on main-URL clicks). Counts one click and
// stamps LastClickedAt, but only for a link a visitor could actually see:
// the UPDATE carries the public visibility conditions, so guessing ids
// cannot pre-inflate hidden / pending / library-invisible rows and drop
// them into the hot list the moment they are unhidden. Always 204 for a
// well-formed id — the beacon never reads the response, and a uniform
// answer leaks nothing about which ids exist. No anti-inflation throttling
// of the count itself (personal directory; the hot list is a ranking aid,
// not a metric anyone is paid on), but a per-IP write cap keeps a POST
// flood from monopolizing the database writer.
func (a *App) handleLinkClick(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok || id <= 0 {
		writeErr(w, http.StatusBadRequest, "链接 id 不合法")
		return
	}
	if clickWriteAllowed(a.realClientIP(r)) {
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "ClickCount" = "ClickCount" + 1, "LastClickedAt" = ?
			WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()+` AND "IsHidden" = `+a.db.False()+
			` AND "SubmissionState" <> 1 AND EXISTS (SELECT 1 FROM "PublishLibraries" lib
				WHERE lib."Id" = "Links"."LibraryId" AND lib."IsDeleted" = `+a.db.False()+
			` AND lib."IsSiteHidden" = `+a.db.False()+` AND lib."VisibleOnWeb" = `+a.db.True()+`)`),
			isoTime(time.Now()), id); err != nil {
			a.logf("记录点击失败 #%d：%v", id, err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// clickWriteAllowed caps beacon writes per client IP (fixed one-minute
// window). The cap is far above human clicking; it exists so the one
// unauthenticated write endpoint cannot be used to flood the DB writer
// (SQLite serializes writes, which would stall the admin console and
// check-result writes). Over-cap clicks still get their 204, uncounted.
const clickWritesPerMinute = 120

var clickWriteMu sync.Mutex
var clickWrites = map[string]*clickWindow{}

type clickWindow struct {
	start time.Time
	count int
}

func clickWriteAllowed(ip string) bool {
	now := time.Now()
	clickWriteMu.Lock()
	defer clickWriteMu.Unlock()
	if len(clickWrites) > 4096 {
		for k, v := range clickWrites {
			if now.Sub(v.start) >= time.Minute {
				delete(clickWrites, k)
			}
		}
	}
	win := clickWrites[ip]
	if win == nil || now.Sub(win.start) >= time.Minute {
		clickWrites[ip] = &clickWindow{start: now, count: 1}
		return true
	}
	win.count++
	return win.count <= clickWritesPerMinute
}

// publicFilterOptions aggregates groups/tags/platforms of visible links (shared by API and server-side rendering).
func (a *App) publicFilterOptions(channel string) (FilterOptionsDto, error) {
	visCond := `l."IsHidden" = ` + a.db.False() + ` AND l."IsDeleted" = ` + a.db.False() +
		` AND l."SubmissionState" <> 1 AND lib."Id" IS NOT NULL AND lib."IsDeleted" = ` + a.db.False() +
		` AND lib."IsSiteHidden" = ` + a.db.False()
	if strings.EqualFold(channel, "client") {
		visCond += ` AND lib."VisibleOnClient" = ` + a.db.True()
	} else {
		visCond += ` AND lib."VisibleOnWeb" = ` + a.db.True()
	}

	groupSet := map[string]bool{}
	platformSet := map[string]bool{}
	rows, err := a.db.sql.Query(`SELECT l."GroupName", COALESCE(l."Platform",'') FROM "Links" l
		JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId" WHERE ` + visCond)
	if err != nil {
		return FilterOptionsDto{}, err
	}
	for rows.Next() {
		var g, p string
		if err := rows.Scan(&g, &p); err != nil {
			continue
		}
		for _, part := range strings.Split(g, ",") {
			if s := strings.TrimSpace(part); s != "" {
				groupSet[s] = true
			}
		}
		for _, part := range strings.Split(p, ",") {
			if s := strings.TrimSpace(part); s != "" {
				platformSet[s] = true
			}
		}
	}
	rows.Close()

	tagSet := map[string]bool{}
	tagRows, err := a.db.sql.Query(`SELECT DISTINCT tg."Name" FROM "LinkTags" lt
		JOIN "Tags" tg ON tg."Id" = lt."TagId"
		JOIN "Links" l ON l."Id" = lt."LinkId"
		JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId" WHERE ` + visCond)
	if err == nil {
		for tagRows.Next() {
			var n string
			if err := tagRows.Scan(&n); err == nil && strings.TrimSpace(n) != "" {
				tagSet[n] = true
			}
		}
		tagRows.Close()
	}

	return FilterOptionsDto{
		Groups:    sortedKeys(groupSet),
		Tags:      sortedKeys(tagSet),
		Platforms: sortedKeys(platformSet),
	}, nil
}

// handleFilters GET /api/filters?channel=web|client
func (a *App) handleFilters(w http.ResponseWriter, r *http.Request) {
	channel := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("channel")))
	out, err := a.publicFilterOptions(channel)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, out)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
