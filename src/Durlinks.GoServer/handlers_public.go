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
	lang := a.apiLang(r)
	controls := a.loadFrontControls()
	if controls.MaintenanceEnabled {
		writeErr(w, http.StatusServiceUnavailable, tr(lang, "apiMaintGeneric"))
		return
	}
	q, err := parseLinkQuery(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Same tab semantics as the SSR page: featured and hot are cross-library
	// and mutually exclusive (featured wins), so the API cannot produce a
	// single-library hot list or a featured∩hot intersection the UI never
	// shows. parseLinkQuery itself stays shared with the admin list.
	// Tab switches gate the parameters here too, same as SSR.
	if !controls.FeaturedTabEnabled {
		q.StarredOnly = false
		// parseLinkQuery suppresses ?hot= whenever ?featured=1 is
		// present (featured wins); a disabled featured tab must not
		// block an enabled hot tab, matching the SSR page where the
		// two parameters are gated independently.
		if controls.HotTabEnabled && !q.HotOnly && !q.HotWeek {
			switch r.URL.Query().Get("hot") {
			case "1":
				q.HotOnly = true
			case "week":
				q.HotWeek = true
			}
		}
	}
	if !controls.HotTabEnabled {
		q.HotOnly = false
		q.HotWeek = false
	}
	if q.StarredOnly {
		q.LibraryID = nil
		q.HotOnly = false
		q.HotWeek = false
	} else if q.HotOnly || q.HotWeek {
		q.LibraryID = nil
	}
	if !q.StarredOnly && !q.HotOnly && !q.HotWeek {
		q.Sort = controls.DefaultSort
		// An explicit ?sort=hot|featured recreates the tab ranking
		// without the tab filter, so it is gated by the same tab
		// switch: with the tab off the parameter is ignored and the
		// configured default sort applies. (The default sort itself
		// is the admin's own setting and is not gated here.)
		if s := r.URL.Query().Get("sort"); validFrontSort(s) &&
			(s != frontSortHot || controls.HotTabEnabled) &&
			(s != frontSortFeatured || controls.FeaturedTabEnabled) {
			q.Sort = s
		}
	}
	// Clamped like the SSR pages: an out-of-range page reports the last valid
	// page instead of "page 5000/3, 0 items".
	items, total, page, size, err := a.db.queryLinksClamped(q, true, publicMaxPageSize)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	for i := range items {
		items[i].CheckStatusLabel = checkStatusLabelLang(lang, items[i].CheckStatus)
	}
	totalPages := 0
	if size > 0 {
		totalPages = (total + size - 1) / size
	}
	writeOK(w, PagedResult{Items: items, Total: total, Page: page, PageSize: size, TotalPages: totalPages})
}

// handleLinkClick POST /api/links/{id}/click — the public page's click
// beacon (navigator.sendBeacon on main-URL clicks). The native client
// sends the same beacon with ?channel=client (the channel parameter
// style of the public reads); visibility is then judged on the client
// channel, so links in client-only libraries count too. Any other
// channel value keeps the web behaviour. Counts one click and
// stamps LastClickedAt, but only for a link a visitor could actually see:
// the UPDATE carries the public visibility conditions, so guessing ids
// cannot pre-inflate hidden / pending / library-invisible rows and drop
// them into the hot list the moment they are unhidden. Always 204 for a
// well-formed id — the beacon never reads the response, and a uniform
// answer leaks nothing about which ids exist. No anti-inflation throttling
// of the count itself (personal directory; the hot list is a ranking aid,
// not a metric anyone is paid on), but write caps keep a POST flood from
// monopolizing the database writer (see clickLimiter).
//
// Quota is charged AFTER the UPDATE, by its outcome: RowsAffected > 0
// charges the per-IP counted-click quota, RowsAffected == 0 (missing /
// hidden / pending / library-invisible id) charges a separate, lower
// invalid-id quota instead. A stale page or an id-guessing burst therefore
// cannot burn the quota real clicks need. The pre-UPDATE gate below only
// peeks at both buckets (plus a global invalid cap and an in-flight cap)
// so a flood that has exhausted either bucket stops reaching the database
// at all; it charges nothing itself.
func (a *App) handleLinkClick(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok || id <= 0 {
		writeErr(w, http.StatusBadRequest, "链接 id 不合法")
		return
	}
	// Maintenance mode: the public site is closed, so a beacon (stale
	// page, script) must not move the hot ranking. Silent 204 like
	// every other non-counted beacon, and no limiter quota charged.
	if a.loadFrontControls().MaintenanceEnabled {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	ip := a.realClientIP(r)
	if !clickWrites.begin(ip) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	counted := false
	now := time.Now()
	// Channel visibility column: a fixed literal chosen by the
	// channel parameter, never request text spliced into SQL.
	visCol := `"VisibleOnWeb"`
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("channel")), "client") {
		visCol = `"VisibleOnClient"`
	}
	// The cumulative ClickCount and the ClickDaily row land in one
	// transaction: either both count or neither does, so the
	// cumulative and last-7-days rankings can never drift apart by a
	// half-written click. Any failure rolls back, counts nothing, and
	// still answers the uniform 204; the quota charge below then
	// treats it as a database error (invalid bucket), exactly like a
	// failed UPDATE before.
	tx, err := a.db.sql.Begin()
	if err != nil {
		a.logf("记录点击失败 #%d：%v", id, err)
	} else {
		defer tx.Rollback()
		res, uerr := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "ClickCount" = "ClickCount" + 1, "LastClickedAt" = ?
			WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()+` AND "IsHidden" = `+a.db.False()+
			` AND "SubmissionState" <> 1 AND EXISTS (SELECT 1 FROM "PublishLibraries" lib
				WHERE lib."Id" = "Links"."LibraryId" AND lib."IsDeleted" = `+a.db.False()+
			` AND lib."IsSiteHidden" = `+a.db.False()+` AND lib.`+visCol+` = `+a.db.True()+`)`),
			isoTime(now), id)
		switch {
		case uerr != nil:
			a.logf("记录点击失败 #%d：%v", id, uerr)
		default:
			if n, rerr := res.RowsAffected(); rerr == nil && n > 0 {
				if derr := a.recordClickDailyQ(tx, id, now); derr != nil {
					a.logf("记录每日点击失败，点击未计数 #%d：%v", id, derr)
				} else if cerr := tx.Commit(); cerr != nil {
					a.logf("记录点击提交失败，点击未计数 #%d：%v", id, cerr)
				} else {
					counted = true
				}
			}
			// RowsAffected == 0 (missing/hidden/pending/invisible id):
			// nothing written; the deferred rollback ends the tx.
		}
	}
	// A database error charges the invalid bucket too: a failing writer
	// must not turn the beacon into an unbounded retry amplifier.
	clickWrites.finish(ip, counted)
	w.WriteHeader(http.StatusNoContent)
}

// clickLimiter bounds the one unauthenticated write endpoint. Two fixed
// one-minute buckets per client IP, charged by UPDATE outcome (see
// handleLinkClick):
//
//   - counted clicks: clickWritesPerMinute (120) — far above human
//     clicking, it only stops scripted inflation / writer monopolization.
//   - invalid ids (UPDATE matched no publicly visible row):
//     clickInvalidPerMinute (30) per IP plus clickInvalidGlobalPerMinute
//     (300) across all IPs, so a distributed id-guessing flood is bounded
//     globally, not just per source.
//
// begin() is the flood gate: once either per-IP bucket (or the global
// invalid bucket) is exhausted, further beacons from that IP are answered
// 204 without touching the database for the rest of the window — including
// would-be-valid clicks after an invalid-id burst. That is the deliberate
// trade: only click counting is lost for up to a minute (navigation is
// unaffected), and in exchange invalid traffic can never use the valid
// path to keep reaching the writer. begin() also caps concurrent in-flight
// UPDATEs globally, so a simultaneous burst cannot overshoot the buckets
// by more than that many writes before finish() charges them.
//
// The window table itself is hard-capped (clickMaxWindows): a rotating-IP
// flood must not grow it without bound. When the table is full of live
// windows, a beacon from a NEW ip is refused counting (still a uniform
// 204, no UPDATE) rather than sharing an overflow bucket — a shared
// bucket would let whoever filled the table also exhaust the bucket
// every later visitor shares, and its charge/reset bookkeeping in
// finish() could be gamed across the begin/finish gap. Refusing keeps
// the semantics exact for every tracked IP; the only loss is click
// counting for new IPs until live windows expire (<= a minute), never
// navigation. The global/in-flight gates are checked before any per-IP
// entry is created, so a flood already stopped by those gates cannot
// allocate table entries at all.
const (
	clickWritesPerMinute        = 120
	clickInvalidPerMinute       = 30
	clickInvalidGlobalPerMinute = 300
	clickMaxInFlight            = 64
	clickMaxWindows             = 4096
)

type clickLimiter struct {
	mu            sync.Mutex
	validCap      int
	invalidCap    int
	globalInvCap  int
	maxInFlight   int
	maxWindows    int
	inFlight      int
	windows       map[string]*clickWindow
	globalInvalid clickWindow
	// order is the creation/reset queue of windows, oldest first, used
	// for amortized cleanup (see cleanupLocked). orderHead is the first
	// not-yet-consumed entry; consumed slots are zeroed and the slice
	// is compacted once half of it is consumed.
	order     []clickWindowRef
	orderHead int
}

// clickWindowRef identifies one incarnation of ip's window by its start
// time, so a queue entry left behind by a reset is recognizable as stale.
type clickWindowRef struct {
	ip    string
	start time.Time
}

type clickWindow struct {
	start   time.Time
	valid   int
	invalid int
}

var clickWrites = newClickLimiter(clickWritesPerMinute, clickInvalidPerMinute,
	clickInvalidGlobalPerMinute, clickMaxInFlight)

func newClickLimiter(validCap, invalidCap, globalInvCap, maxInFlight int) *clickLimiter {
	return &clickLimiter{
		validCap: validCap, invalidCap: invalidCap,
		globalInvCap: globalInvCap, maxInFlight: maxInFlight,
		maxWindows: clickMaxWindows,
		windows:    map[string]*clickWindow{},
	}
}

// cleanupLocked drops expired windows from the front of the creation
// queue. It never scans the whole table: queue entries are in start-time
// order, so it stops at the first live window, and every entry it does
// consume (expired window or stale pre-reset ref) is consumed exactly
// once — total cleanup work is O(windows created), amortized across
// calls, instead of an O(table) scan under the lock on every beacon
// once the table is large. Caller holds mu.
func (l *clickLimiter) cleanupLocked(now time.Time) {
	for l.orderHead < len(l.order) {
		ref := l.order[l.orderHead]
		win := l.windows[ref.ip]
		if win != nil && win.start.Equal(ref.start) {
			if now.Sub(win.start) < time.Minute {
				break // oldest live window; everything behind it is newer
			}
			delete(l.windows, ref.ip)
		}
		// Expired window deleted above, or a stale ref whose window was
		// reset (newer start) or already removed: consume it either way.
		l.order[l.orderHead] = clickWindowRef{}
		l.orderHead++
	}
	if l.orderHead == len(l.order) {
		l.order = l.order[:0]
		l.orderHead = 0
	} else if l.orderHead > 1024 && l.orderHead*2 >= len(l.order) {
		l.order = append(l.order[:0], l.order[l.orderHead:]...)
		l.orderHead = 0
	}
}

// trackLocked records a fresh (or freshly reset) window in the cleanup
// queue. Caller holds mu.
func (l *clickLimiter) trackLocked(ip string, win *clickWindow) {
	l.order = append(l.order, clickWindowRef{ip: ip, start: win.start})
}

// liveWindowLocked returns ip's window if it exists and has not expired,
// resetting an expired window in place (same table slot, zeroed buckets).
// It returns nil for an untracked ip and never creates an entry — callers
// decide whether a new entry may be allocated. Caller holds mu.
func (l *clickLimiter) liveWindowLocked(ip string, now time.Time) *clickWindow {
	win := l.windows[ip]
	if win == nil {
		return nil
	}
	if now.Sub(win.start) >= time.Minute {
		win.start = now
		win.valid = 0
		win.invalid = 0
		l.trackLocked(ip, win)
	}
	return win
}

// createWindowLocked allocates a window for a new ip, or returns nil when
// the table is at its hard cap. Caller holds mu.
func (l *clickLimiter) createWindowLocked(ip string, now time.Time) *clickWindow {
	if len(l.windows) >= l.maxWindows {
		return nil
	}
	win := &clickWindow{start: now}
	l.windows[ip] = win
	l.trackLocked(ip, win)
	return win
}

func (l *clickLimiter) globalInvalidLocked(now time.Time) int {
	if now.Sub(l.globalInvalid.start) >= time.Minute {
		l.globalInvalid = clickWindow{start: now}
	}
	return l.globalInvalid.invalid
}

// begin reports whether this beacon may run its UPDATE. It charges no
// quota; it only reserves an in-flight slot, released by finish.
//
// Gate order matters for memory: the global-invalid and in-flight gates
// are checked BEFORE any per-IP entry is created, so beacons those gates
// already stop (the common flood shape) allocate nothing. A new ip is
// only tracked once it is actually admitted, and not at all when the
// window table is at its hard cap (refused counting, uniform 204).
func (l *clickLimiter) begin(ip string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cleanupLocked(now)
	if l.inFlight >= l.maxInFlight ||
		l.globalInvalidLocked(now) >= l.globalInvCap {
		return false
	}
	win := l.liveWindowLocked(ip, now)
	if win == nil {
		win = l.createWindowLocked(ip, now)
		if win == nil {
			return false // table full of live windows: refuse counting
		}
	} else if win.valid >= l.validCap || win.invalid >= l.invalidCap {
		return false
	}
	l.inFlight++
	return true
}

// finish releases the in-flight slot reserved by begin and charges the
// bucket matching the UPDATE outcome. The window normally still exists
// (begin created or found it); if it expired and was cleaned up during
// the UPDATE and the table has since filled, the per-IP charge is
// dropped rather than exceeding the hard cap — but an invalid outcome
// still charges the global bucket, so the distributed-flood bound
// holds even then.
func (l *clickLimiter) finish(ip string, counted bool) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inFlight > 0 {
		l.inFlight--
	}
	l.cleanupLocked(now)
	win := l.liveWindowLocked(ip, now)
	if win == nil {
		win = l.createWindowLocked(ip, now) // nil when the table is full
	}
	if counted {
		if win != nil {
			win.valid++
		}
		return
	}
	if win != nil {
		win.invalid++
	}
	l.globalInvalidLocked(now)
	l.globalInvalid.invalid++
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
	// Same maintenance refusal as /api/links: the filter vocabulary
	// is public catalogue data and closes with the site.
	if a.loadFrontControls().MaintenanceEnabled {
		writeErr(w, http.StatusServiceUnavailable, tr(a.apiLang(r), "apiMaintGeneric"))
		return
	}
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
