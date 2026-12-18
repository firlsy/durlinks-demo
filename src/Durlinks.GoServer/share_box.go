package main

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// 收纳箱分享 (share box): a visitor collects links on the public page
// (localStorage, front-end only), then mints a share code here so the
// collection can be forwarded as /s/{code}. The row stores only the
// link ids that were publicly visible at mint time; the share page
// re-checks visibility on every view, so a link hidden/deleted after
// sharing drops off the page instead of leaking through the code.
//
// Abuse bounds (this is an unauthenticated write endpoint):
//   - per-real-IP rate limit (shareBoxGuard: 20 mints / 10 minutes)
//     plus a daily cap (successful mints per IP per
//     Asia/Shanghai calendar day, in-memory — a restart resets it),
//   - at most shareBoxMaxLinks ids per box, request body capped,
//   - only publicly visible ids are stored (hidden / pending /
//     site-hidden / web-invisible / deleted / unknown ids filtered),
//   - codes are 12 base62 chars from crypto/rand (~71 bits), so
//     enumeration is not practical,
//   - boxes expire after the configured 分享有效期天数; expired rows are swept
//     opportunistically on mint.
const (
	shareBoxMaxLinks = 200
	shareBoxCodeLen  = 12
	// shareBoxDailyDefault is the default daily cap on successful
	// mints per real IP per Asia/Shanghai calendar day; the super
	// admin can change it in 系统设置 → 站点信息 (SiteSettings.
	// ShareDailyLimit, 0 = unlimited, max shareBoxDailyLimitMax).
	shareBoxDailyDefault  = 10
	shareBoxDailyLimitMax = 1000
)

// shareBoxDailyLimiter counts successful mints per IP per calendar
// day (Asia/Shanghai, same bucket as ClickDaily). In-memory only:
// a restart resets today's counts, which is acceptable for an abuse
// bound (the burst guard and code entropy still apply) and avoids
// storing visitor IPs in the database. The map is swept of stale
// days on each record so it cannot grow without bound.
type shareBoxDailyLimiter struct {
	mu     sync.Mutex
	counts map[string]int // "2006-01-02|ip" -> successful mints
}

func newShareBoxDailyLimiter() *shareBoxDailyLimiter {
	return &shareBoxDailyLimiter{counts: map[string]int{}}
}

// loadShareDailyLimit reads the configured daily cap (SiteSettings
// single row). A missing table/row/column (pre-migration database)
// or an out-of-range stored value degrades to the default; 0 means
// unlimited (only reachable when the super admin set it explicitly,
// the column default is shareBoxDailyDefault).
func (a *App) loadShareDailyLimit() int {
	if a == nil || a.db == nil || a.db.sql == nil {
		return shareBoxDailyDefault
	}
	var n sql.NullInt64
	err := a.db.sql.QueryRow(`SELECT "ShareDailyLimit" FROM "SiteSettings" WHERE "Id" = 1`).Scan(&n)
	if err != nil || !n.Valid || n.Int64 < 0 {
		return shareBoxDailyDefault
	}
	if n.Int64 > shareBoxDailyLimitMax {
		return shareBoxDailyLimitMax
	}
	return int(n.Int64)
}

// loadShareBoxEnabled reads the 收纳箱 master switch (SiteSettings
// single row, super-admin configurable, default on). A missing
// table/row/column degrades to enabled. When off, the front page
// hides the box UI and minting is refused; already-minted share
// links keep working until they expire (turning the feature off
// must not break links visitors already sent to friends).
func (a *App) loadShareBoxEnabled() bool {
	if a == nil || a.db == nil || a.db.sql == nil {
		return true
	}
	var n sql.NullInt64
	err := a.db.sql.QueryRow(`SELECT "ShareBoxEnabled" FROM "SiteSettings" WHERE "Id" = 1`).Scan(&n)
	if err != nil || !n.Valid {
		return true
	}
	return n.Int64 != 0
}

func (a *App) saveShareBoxEnabled(enabled bool) error {
	v := 0
	if enabled {
		v = 1
	}
	res, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "SiteSettings" SET "ShareBoxEnabled" = ?, "UpdatedAt" = ? WHERE "Id" = 1`),
		v, a.db.now())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = a.db.sql.Exec(a.db.Rebind(
		`INSERT INTO "SiteSettings" ("Id","ShareBoxEnabled","UpdatedAt") VALUES (1, ?, ?)`),
		v, a.db.now())
	return err
}

func (a *App) saveShareDailyLimit(limit int) error {
	res, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "SiteSettings" SET "ShareDailyLimit" = ?, "UpdatedAt" = ? WHERE "Id" = 1`),
		limit, a.db.now())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = a.db.sql.Exec(a.db.Rebind(
		`INSERT INTO "SiteSettings" ("Id","ShareDailyLimit","UpdatedAt") VALUES (1, ?, ?)`),
		limit, a.db.now())
	return err
}

func (l *shareBoxDailyLimiter) key(ip string, now time.Time) string {
	return clickDay(now) + "|" + ip
}

// allowed peeks without consuming: validation failures must not burn
// the daily quota, only a minted box counts (see record).
// allowed peeks against the current configured limit (read fresh
// per mint, so a settings change takes effect immediately);
// limit <= 0 means unlimited.
func (l *shareBoxDailyLimiter) allowed(ip string, now time.Time, limit int) bool {
	if limit <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counts[l.key(ip, now)] < limit
}

func (l *shareBoxDailyLimiter) record(ip string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	today := clickDay(now)
	for k := range l.counts {
		if !strings.HasPrefix(k, today+"|") {
			delete(l.counts, k)
		}
	}
	l.counts[l.key(ip, now)]++
}

const shareBoxAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

func newShareBoxCode() (string, error) {
	var b strings.Builder
	b.Grow(shareBoxCodeLen)
	max := big.NewInt(int64(len(shareBoxAlphabet)))
	for i := 0; i < shareBoxCodeLen; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b.WriteByte(shareBoxAlphabet[n.Int64()])
	}
	return b.String(), nil
}

type shareBoxCreateRequest struct {
	LinkIDs []int `json:"linkIds"`
}

type shareBoxCreateResponse struct {
	Code      string `json:"code"`
	URL       string `json:"url"`
	Count     int    `json:"count"`
	Requested int    `json:"requested"`
	ExpiresAt string `json:"expiresAt"`
}

// publicVisibleLinkIDs filters ids down to the ones a visitor can see
// on the public (web) page right now, preserving input order. It runs
// the same visibility conditions as buildLinkWhere(public=true) via
// LinkQuery.IDs, so the share box can never widen what the public
// list already exposes.
func (a *App) publicVisibleLinkIDs(ids []int) ([]int, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	items, _, err := a.db.queryLinks(LinkQuery{
		IDs: ids, Channel: "web", Page: 1, PageSize: shareBoxMaxLinks,
	}, true)
	if err != nil {
		return nil, err
	}
	visible := make(map[int]bool, len(items))
	for _, it := range items {
		visible[it.ID] = true
	}
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		if visible[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// handleCreateShareBox POST /api/share-box (public port only).
func (a *App) handleCreateShareBox(w http.ResponseWriter, r *http.Request) {
	controls := a.loadFrontControls()
	if controls.MaintenanceEnabled {
		writeErr(w, http.StatusServiceUnavailable, "站点维护中，暂停生成分享链接")
		return
	}
	if !a.loadShareBoxEnabled() {
		writeErr(w, http.StatusForbidden, "收纳箱分享功能已关闭")
		return
	}
	ip := a.realClientIP(r)
	if a.shareBoxGuard != nil && !a.shareBoxGuard.allow(ip) {
		writeErr(w, http.StatusTooManyRequests, "分享链接生成过于频繁，请稍后再试")
		return
	}
	if a.shareBoxDaily != nil {
		if limit := a.loadShareDailyLimit(); !a.shareBoxDaily.allowed(ip, time.Now(), limit) {
			writeErr(w, http.StatusTooManyRequests,
				fmt.Sprintf("今天生成分享链接已达上限（每天 %d 次），明天再试", limit))
			return
		}
	}
	var req shareBoxCreateRequest
	if err := decodeJSON(r, &req, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	// Dedupe preserving order; non-positive ids are junk, drop them.
	seen := map[int]bool{}
	ids := make([]int, 0, len(req.LinkIDs))
	for _, id := range req.LinkIDs {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		writeErr(w, http.StatusBadRequest, "收纳箱是空的，先收纳几条链接")
		return
	}
	if len(ids) > shareBoxMaxLinks {
		writeErr(w, http.StatusBadRequest, "一次最多分享 200 条链接")
		return
	}
	visible, err := a.publicVisibleLinkIDs(ids)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if len(visible) == 0 {
		writeErr(w, http.StatusBadRequest, "这些链接当前都不可见，无法生成分享链接")
		return
	}
	idsJSON, err := json.Marshal(visible)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	now := time.Now().UTC()
	// Expiry is super-admin configurable （分享链接有效期天数）;
	// already-minted boxes keep the expiry stamped at mint time.
	expires := now.Add(time.Duration(controls.ShareExpireDays) * 24 * time.Hour)
	// Opportunistic sweep so expired rows cannot accumulate forever
	// without a background job.
	_, _ = a.db.sql.Exec(a.db.Rebind(
		`DELETE FROM "ShareBoxes" WHERE "ExpiresAt" IS NOT NULL AND "ExpiresAt" < ?`), isoTime(now))

	var code string
	for attempt := 0; attempt < 5; attempt++ {
		code, err = newShareBoxCode()
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		_, err = a.db.sql.Exec(a.db.Rebind(
			`INSERT INTO "ShareBoxes" ("Code", "LinkIds", "CreatedAt", "ExpiresAt") VALUES (?, ?, ?, ?)`),
			code, string(idsJSON), isoTime(now), isoTime(expires))
		if err == nil {
			break
		}
		if !isUniqueViolation(err) {
			writeInternalErr(w, err)
			return
		}
		code = "" // collision: mint another
	}
	if code == "" {
		writeInternalErr(w, errors.New("分享短码生成失败"))
		return
	}
	if a.shareBoxDaily != nil {
		a.shareBoxDaily.record(ip, time.Now())
	}
	writeOK(w, shareBoxCreateResponse{
		Code:      code,
		URL:       "/s/" + code,
		Count:     len(visible),
		Requested: len(ids),
		ExpiresAt: isoTime(expires),
	})
}

// sharePageData is the rendering context of GET /s/{code}.
type sharePageData struct {
	Site     siteInfo
	Theme    string
	AssetCSS string
	Items    []linkView
	Count    int
	// Missing renders the friendly not-found/expired page (still 404).
	Missing bool
	Expired bool
}

var shareTemplate = template.Must(template.New("share.html").Funcs(template.FuncMap{
	"short":  shortURL,
	"domain": domainOrShort,
}).ParseFS(webAssets, "web/templates/share.html"))

// handleSharePage GET /s/{code} — public share page. Only publicly
// visible links render (re-checked per view); unknown or expired
// codes get a friendly 404 page that reveals nothing about which
// codes exist.
func (a *App) handleSharePage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	// Maintenance covers share pages too (the whole public site is
	// down); the box itself is untouched and works again afterwards.
	if a.renderMaintenance(w, r, a.loadFrontControls()) {
		return
	}
	code := strings.TrimPrefix(r.URL.Path, "/s/")
	data := sharePageData{
		Site:     a.loadSiteInfo().withDefaults(),
		Theme:    a.loadThemes().PublicTheme,
		AssetCSS: webAssetVersion(),
	}
	status := http.StatusOK
	var idsJSON string
	var expiresAt sql.NullString
	err := a.db.sql.QueryRow(a.db.Rebind(
		`SELECT "LinkIds", "ExpiresAt" FROM "ShareBoxes" WHERE "Code" = ?`), code).
		Scan(&idsJSON, &expiresAt)
	switch {
	case err == sql.ErrNoRows || code == "" || strings.Contains(code, "/"):
		data.Missing = true
		status = http.StatusNotFound
	case err != nil:
		a.logf("读取分享收纳箱失败：%v", err)
		writeErr(w, http.StatusInternalServerError, "页面渲染失败")
		return
	default:
		if expiresAt.Valid && expiresAt.String != "" {
			if exp := parseTimeString(expiresAt.String); !exp.IsZero() && time.Now().UTC().After(exp) {
				data.Missing = true
				data.Expired = true
				status = http.StatusNotFound
			}
		}
	}
	if !data.Missing {
		var ids []int
		if jerr := json.Unmarshal([]byte(idsJSON), &ids); jerr != nil || len(ids) == 0 {
			data.Missing = true
			status = http.StatusNotFound
		} else {
			items, _, qerr := a.db.queryLinks(LinkQuery{
				IDs: ids, Channel: "web", Page: 1, PageSize: shareBoxMaxLinks,
			}, true)
			if qerr != nil {
				a.logf("查询分享链接失败：%v", qerr)
				writeErr(w, http.StatusInternalServerError, "页面渲染失败")
				return
			}
			// Restore the collector's order (queryLinks sorts by the
			// catalogue order); ids no longer visible simply vanish.
			byID := make(map[int]LinkDto, len(items))
			for _, it := range items {
				byID[it.ID] = it
			}
			ordered := make([]LinkDto, 0, len(items))
			for _, id := range ids {
				if it, ok := byID[id]; ok {
					ordered = append(ordered, it)
				}
			}
			a.fillCheckSources(ordered)
			for _, it := range ordered {
				data.Items = append(data.Items, toLinkView(it))
			}
			data.Count = len(data.Items)
		}
	}
	var buf bytes.Buffer
	if terr := shareTemplate.Execute(&buf, data); terr != nil {
		a.logf("渲染分享页失败：%v", terr)
		writeErr(w, http.StatusInternalServerError, "页面渲染失败")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	// Share codes are bearer links: keep them out of search indexes
	// and referrer leaks.
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(a.stampBrandIcons(buf.Bytes(), "/assets/"))
	}
}
