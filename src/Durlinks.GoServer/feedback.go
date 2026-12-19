package main

// 问题反馈 (visitor feedback): the public page carries a feedback
// button next to 投稿； submissions land in the Feedbacks table and
// are handled in 管理端 → 前端管理 → 问题反馈 (same page as 投稿管理）.
// The master switch and the per-IP hourly cap live on the
// SiteSettings single row (columns added in migrate() only),
// super-admin configurable in 系统设置 → 站点信息， next to the
// 收纳箱 switch/cap. New feedback also pushes through the existing
// notify channels （钉钉/邮件） when configured.

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	feedbackHourlyDefault  = 5
	feedbackHourlyLimitMax = 1000
	feedbackContentMax     = 2000
	feedbackContactMax     = 200
	feedbackMaxBody        = 64 << 10

	feedbackStatusUnread  = 0
	feedbackStatusHandled = 1
)

// feedbackTypes is the closed enum accepted by POST /api/feedback;
// the label is what the admin list and the notification show.
var feedbackTypes = map[string]string{
	"link_broken":   "链接失效",
	"content_error": "内容错误",
	"suggestion":    "功能建议",
	"other":         "其他",
}

func feedbackTypeLabel(t string) string {
	if label, ok := feedbackTypes[t]; ok {
		return label
	}
	return t
}

// loadFeedbackEnabled reads the feedback master switch (default on).
// A missing table/row/column degrades to enabled, like the 收纳箱
// switch; when off the front page hides the button and the public
// endpoint refuses, but already-received feedback stays manageable.
func (a *App) loadFeedbackEnabled() bool {
	if a == nil || a.db == nil || a.db.sql == nil {
		return true
	}
	var n sql.NullInt64
	err := a.db.sql.QueryRow(`SELECT "FeedbackEnabled" FROM "SiteSettings" WHERE "Id" = 1`).Scan(&n)
	if err != nil || !n.Valid {
		return true
	}
	return n.Int64 != 0
}

// loadFeedbackHourlyLimit reads the per-IP hourly cap (0 = unlimited,
// only reachable when the super admin set it explicitly; the column
// default is feedbackHourlyDefault).
func (a *App) loadFeedbackHourlyLimit() int {
	if a == nil || a.db == nil || a.db.sql == nil {
		return feedbackHourlyDefault
	}
	var n sql.NullInt64
	err := a.db.sql.QueryRow(`SELECT "FeedbackHourlyLimit" FROM "SiteSettings" WHERE "Id" = 1`).Scan(&n)
	if err != nil || !n.Valid || n.Int64 < 0 {
		return feedbackHourlyDefault
	}
	if n.Int64 > feedbackHourlyLimitMax {
		return feedbackHourlyLimitMax
	}
	return int(n.Int64)
}

func (a *App) saveFeedbackEnabled(enabled bool) error {
	res, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "SiteSettings" SET "FeedbackEnabled" =?, "UpdatedAt" =? WHERE "Id" = 1`),
		boolInt(enabled), a.db.now())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = a.db.sql.Exec(a.db.Rebind(
		`INSERT INTO "SiteSettings" ("Id","FeedbackEnabled","UpdatedAt") VALUES (1,?,?)`),
		boolInt(enabled), a.db.now())
	return err
}

func (a *App) saveFeedbackHourlyLimit(limit int) error {
	res, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "SiteSettings" SET "FeedbackHourlyLimit" =?, "UpdatedAt" =? WHERE "Id" = 1`),
		limit, a.db.now())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = a.db.sql.Exec(a.db.Rebind(
		`INSERT INTO "SiteSettings" ("Id","FeedbackHourlyLimit","UpdatedAt") VALUES (1,?,?)`),
		limit, a.db.now())
	return err
}

// feedbackUnreadCount drives the 前端管理 sidebar badge and the
// 问题反馈 sub-tab badge. Errors degrade to 0 (badge hidden) so a
// pre-migration database never breaks page rendering.
func (a *App) feedbackUnreadCount() int {
	if a == nil || a.db == nil || a.db.sql == nil {
		return 0
	}
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Feedbacks" WHERE "Status" =?`,
		feedbackStatusUnread).Scan(&n); err != nil {
		return 0
	}
	return n
}

type feedbackRequest struct {
	Type    string `json:"type"`
	Content string `json:"content"`
	Contact string `json:"contact"`
	// Honeypot, same trick as the submission dialog: bots fill it
	// blindly and are silently dropped with a fake success.
	Website string `json:"website"`
}

// handleCreateFeedback POST /api/feedback — public visitor feedback.
// Maintenance mode and the master switch refuse exactly like
// submissions (503 / 403); JSON-only blocks cross-site form spam.
func (a *App) handleCreateFeedback(w http.ResponseWriter, r *http.Request) {
	lang := a.apiLang(r)
	if a.loadFrontControls().MaintenanceEnabled {
		writeErr(w, http.StatusServiceUnavailable, tr(lang, "apiMaintFeedback"))
		return
	}
	if !a.loadFeedbackEnabled() {
		writeErr(w, http.StatusForbidden, tr(lang, "apiFeedbackOff"))
		return
	}
	if ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))); !strings.HasPrefix(ct, "application/json") {
		writeErr(w, http.StatusUnsupportedMediaType, tr(lang, "apiBadFormat"))
		return
	}
	var req feedbackRequest
	if err := decodeJSON(r, &req, feedbackMaxBody); err != nil {
		writeErr(w, http.StatusBadRequest, tr(lang, "apiUnparsable"))
		return
	}
	if strings.TrimSpace(req.Website) != "" {
		writeOK(w, map[string]any{"ok": true})
		return
	}
	typ := strings.TrimSpace(req.Type)
	if _, ok := feedbackTypes[typ]; !ok {
		writeErr(w, http.StatusBadRequest, tr(lang, "apiFbType"))
		return
	}
	content := strings.TrimSpace(req.Content)
	if content == "" {
		writeErr(w, http.StatusBadRequest, tr(lang, "fbErrEmpty"))
		return
	}
	if utf8.RuneCountInString(content) > feedbackContentMax {
		writeErr(w, http.StatusBadRequest, trf(lang, "apiFbContentLongFmt", feedbackContentMax))
		return
	}
	contact := strings.TrimSpace(req.Contact)
	if utf8.RuneCountInString(contact) > feedbackContactMax {
		writeErr(w, http.StatusBadRequest, trf(lang, "apiFbContactLongFmt", feedbackContactMax))
		return
	}
	for _, s := range []string{content, contact} {
		for _, ch := range s {
			if (ch < 0x20 && ch != '\n' && ch != '\t') || ch == 0x7f {
				writeErr(w, http.StatusBadRequest, tr(lang, "apiControlChars"))
				return
			}
		}
	}

	ip := a.realClientIP(r)
	limit := a.loadFeedbackHourlyLimit()
	now := time.Now().UTC()

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	// Count + insert share one transaction; PostgreSQL serializes
	// per-IP via the same advisory lock submissions use, so
	// concurrent requests cannot each peek under the cap.
	if limit > 0 {
		if a.db.pg {
			if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, advisoryLockKey("feedback:"+ip)); err != nil {
				writeInternalErr(w, err)
				return
			}
		}
		var n int
		if err := tx.QueryRow(a.db.Rebind(
			`SELECT COUNT(*) FROM "Feedbacks" WHERE "IP" =? AND "CreatedAt" >=?`),
			ip, isoTime(now.Add(-time.Hour))).Scan(&n); err != nil {
			writeInternalErr(w, err)
			return
		}
		if n >= limit {
			w.Header().Set("Retry-After", "3600")
			writeErr(w, http.StatusTooManyRequests,
				trf(lang, "apiFbRateFmt", limit))
			return
		}
	}
	if _, err := tx.Exec(a.db.Rebind(
		`INSERT INTO "Feedbacks" ("Type","Content","Contact","IP","Status","CreatedAt") VALUES (?,?,?,?,?,?)`),
		typ, content, contact, ip, feedbackStatusUnread, isoTime(now)); err != nil {
		writeInternalErr(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}

	a.logf("收到问题反馈（%s）：%s", feedbackTypeLabel(typ), ip)
	a.notifyFeedback(typ, content, contact, ip, now)
	writeOK(w, map[string]any{"ok": true})
}

// notifyFeedback pushes asynchronously through the configured
// channels （钉钉/邮件）; failures only log, never affect the
// visitor's success response. Unconfigured channels stay silent.
func (a *App) notifyFeedback(typ, content, contact, ip string, at time.Time) {
	go func() {
		cfg, err := a.loadNotifyConfig()
		if err != nil {
			a.logf("反馈通知配置读取失败：%v", err)
			return
		}
		if !cfg.DingEnabled && !cfg.MailEnabled {
			return
		}
		summary := content
		if utf8.RuneCountInString(summary) > 300 {
			summary = string([]rune(summary)[:300]) + "…"
		}
		fallback := "【问题反馈】" + feedbackTypeLabel(typ) + "\n" + summary +
			"\nIP：" + ip + "\n时间：" + notifyTimeVar(at)
		if contact != "" {
			fallback += "\n联系方式：" + contact
		}
		text := a.eventTemplateText(notifyEventFeedback, map[string]string{
			"type": feedbackTypeLabel(typ), "content": summary,
			"contact": contact, "ip": ip, "time": notifyTimeVar(at),
		}, fallback)
		for _, e := range a.dispatchEventNotify(cfg, notifyEventFeedback, text) {
			a.logf("反馈通知发送失败：%s", e)
		}
	}()
}

type feedbackRow struct {
	ID        int    `json:"id"`
	Type      string `json:"type"`
	TypeLabel string `json:"typeLabel"`
	Content   string `json:"content"`
	Contact   string `json:"contact"`
	IP        string `json:"ip"`
	Status    int    `json:"status"`
	CreatedAt string `json:"createdAt"`
	HandledAt string `json:"handledAt"`
	HandledBy string `json:"handledBy"`
}

// handleListFeedback GET /api/admin/feedback?status=&page=&pageSize=
// Ordinary admins included, same permission as 投稿管理.
func (a *App) handleListFeedback(w http.ResponseWriter, r *http.Request) {
	page := queryInt(r, "page", 1)
	if page < 1 {
		page = 1
	}
	size := queryInt(r, "pageSize", 20)
	if size < 1 || size > 200 {
		size = 20
	}
	where := ""
	args := []any{}
	switch strings.TrimSpace(r.URL.Query().Get("status")) {
	case "unread":
		where = ` WHERE "Status" =?`
		args = append(args, feedbackStatusUnread)
	case "handled":
		where = ` WHERE "Status" =?`
		args = append(args, feedbackStatusHandled)
	case "", "all":
	default:
		writeErr(w, http.StatusBadRequest, "状态筛选不合法")
		return
	}
	var total int
	if err := a.db.sql.QueryRow(a.db.Rebind(
		`SELECT COUNT(*) FROM "Feedbacks"`+where), args...).Scan(&total); err != nil {
		writeInternalErr(w, err)
		return
	}
	rows, err := a.db.sql.Query(a.db.Rebind(
		`SELECT "Id","Type","Content","Contact","IP","Status","CreatedAt","HandledAt","HandledBy"
FROM "Feedbacks"`+where+` ORDER BY "Status" ASC, "Id" DESC LIMIT? OFFSET?`),
		append(args, size, (page-1)*size)...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer rows.Close()
	items := []feedbackRow{}
	for rows.Next() {
		var it feedbackRow
		var handledAt, handledBy sql.NullString
		if err := rows.Scan(&it.ID, &it.Type, &it.Content, &it.Contact, &it.IP,
			&it.Status, &it.CreatedAt, &handledAt, &handledBy); err != nil {
			writeInternalErr(w, err)
			return
		}
		it.TypeLabel = feedbackTypeLabel(it.Type)
		it.HandledAt = handledAt.String
		it.HandledBy = handledBy.String
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{
		"items": items, "total": total, "page": page, "pageSize": size,
		"unread": a.feedbackUnreadCount(),
	})
}

// handleMarkFeedbackHandled POST /api/admin/feedback/{id}/handled
func (a *App) handleMarkFeedbackHandled(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "反馈不存在")
		return
	}
	actor := ""
	if claims := claimsFrom(r); claims != nil {
		actor = claims.UniqueName
	}
	res, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "Feedbacks" SET "Status" =?, "HandledAt" =?, "HandledBy" =? WHERE "Id" =?`),
		feedbackStatusHandled, isoTime(time.Now().UTC()), actor, id)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusNotFound, "反馈不存在")
		return
	}
	a.auditLog(r, auditFeedbackHandle, "feedback", itoa(id), "标记问题反馈已处理 #"+itoa(id))
	writeOK(w, map[string]any{"ok": true, "unread": a.feedbackUnreadCount()})
}

// handleDeleteFeedback DELETE /api/admin/feedback/{id}
func (a *App) handleDeleteFeedback(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "反馈不存在")
		return
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`DELETE FROM "Feedbacks" WHERE "Id" =?`), id)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusNotFound, "反馈不存在")
		return
	}
	a.auditLog(r, auditFeedbackDelete, "feedback", itoa(id), "删除问题反馈 #"+itoa(id))
	writeOK(w, map[string]any{"ok": true, "unread": a.feedbackUnreadCount()})
}
