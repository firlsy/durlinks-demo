package main

import (
	"database/sql"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ---------- Submission batch (submission ID) management endpoints ----------

// handleAdminSubmissionBatches GET /api/admin/submissions/batches?state=0&page=1&size=20
// state: 0 pending / 1 approved / 2 rejected / 3 partially approved, -1 means all.
func (a *App) handleAdminSubmissionBatches(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	state := -1
	if v := strings.TrimSpace(qs.Get("state")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 3 {
			state = n
		}
	}
	page, _ := strconv.Atoi(qs.Get("page"))
	if page < 1 {
		page = 1
	}
	size, _ := strconv.Atoi(qs.Get("size"))
	if size <= 0 || size > 200 {
		size = 20
	}
	items, total, err := a.querySubmissionBatches(state, page, size)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	counts, _ := a.countSubmissionBatches()
	writeOK(w, map[string]any{"items": items, "total": total, "page": page, "pageSize": size, "counts": counts})
}

// handleAdminSubmissionBatchDetail GET /api/admin/submissions/batches/{id}
func (a *App) handleAdminSubmissionBatchDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "投稿不存在")
		return
	}
	detail, err := a.getSubmissionDetail(id)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if detail == nil {
		writeErr(w, http.StatusNotFound, "投稿不存在")
		return
	}
	writeOK(w, detail)
}

// handleAdminBatchDecision POST /api/admin/submissions/batches/{id}/approve|reject
// Approve/reject the whole batch; only processes entries still in pending state.
func (a *App) handleAdminBatchDecision(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "投稿不存在")
		return
	}
	approve := strings.HasSuffix(r.URL.Path, "/approve")
	// The review update and batch status recalculation must happen in the same
	// transaction: a crash between the two steps would leave dirty state where
	// "all entries reviewed but the batch still pending", with no self-healing logic.
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	// Batch approval must also apply user-entered categories: first fetch the
	// original fields of pending entries, then apply categories/tags uniformly
	// after the update and clear PendingTags (same logic as single-entry review).
	var pendings []pendingMeta
	if approve {
		rows, err := tx.Query(a.db.Rebind(`SELECT "Id","GroupName",COALESCE("Platform",''),COALESCE("PendingTags",'')
			FROM "Links" WHERE "SubmissionId" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()), id, SubmissionPending)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		for rows.Next() {
			var m pendingMeta
			if err := rows.Scan(&m.id, &m.group, &m.platform, &m.tags); err != nil {
				rows.Close()
				writeInternalErr(w, err)
				return
			}
			pendings = append(pendings, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			writeInternalErr(w, err)
			return
		}
	}

	var res sql.Result
	if approve {
		res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = `+a.db.False()+`, "SubmissionState" = ?
			WHERE "SubmissionId" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()),
			SubmissionApproved, id, SubmissionPending)
	} else {
		res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = `+a.db.True()+`, "IsHidden" = `+a.db.True()+`,
			"SubmissionState" = ? WHERE "SubmissionId" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()),
			SubmissionRejected, id, SubmissionPending)
	}
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	n, _ := res.RowsAffected()
	if approve && len(pendings) > 0 {
		if err := a.applyPendingMetaQ(tx, pendings); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := a.syncBatchStatusQ(tx, id); err != nil {
		writeInternalErr(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"id": id, "affected": n, "approved": approve})
}

// ---------- IP allow/deny lists and submission count ranking ----------

// handleAdminIPStats GET /api/admin/submissions/ips?onlyWhite=1&limit=100
func (a *App) handleAdminIPStats(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	onlyWhite := qs.Get("onlyWhite") == "1" || qs.Get("onlyWhite") == "true"
	limit, _ := strconv.Atoi(qs.Get("limit"))
	stats, err := a.listIPStats(onlyWhite, limit)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	rules, err := a.listIPRules()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"stats": stats, "rules": rules})
}

// handleAdminSetIPRule POST /api/admin/submissions/ips  body: {ip, kind, note}
// kind: 1 allowlist / 2 denylist / 0 remove rule.
func (a *App) handleAdminSetIPRule(w http.ResponseWriter, r *http.Request) {
	var req SubmitIpRuleRequest
	if err := decodeJSON(r, &req, 8<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "参数不正确")
		return
	}
	ip := strings.TrimSpace(req.IP)
	if ip == "" {
		writeErr(w, http.StatusBadRequest, "请填写 IP")
		return
	}
	// Accept a single IP or a CIDR block; reject invalid input outright to keep the allowlist from becoming a dead comment.
	if strings.Contains(ip, "/") {
		if _, _, err := net.ParseCIDR(ip); err != nil {
			writeErr(w, http.StatusBadRequest, "IP 段格式不正确，应形如 192.168.1.0/24")
			return
		}
	} else if net.ParseIP(ip) == nil {
		writeErr(w, http.StatusBadRequest, "IP 格式不正确")
		return
	}
	if req.Kind != IPRuleWhite && req.Kind != IPRuleBlack && req.Kind != IPRuleNone {
		writeErr(w, http.StatusBadRequest, "规则类型不正确")
		return
	}
	if err := a.setIPRule(ip, req.Kind, strings.TrimSpace(req.Note)); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"ip": ip, "kind": req.Kind})
}

// handleAdminDeleteIPRule DELETE /api/admin/submissions/ips/{ip}
func (a *App) handleAdminDeleteIPRule(w http.ResponseWriter, r *http.Request) {
	ip := strings.TrimSpace(r.PathValue("ip"))
	if ip == "" {
		writeErr(w, http.StatusBadRequest, "IP 不能为空")
		return
	}
	if err := a.setIPRule(ip, IPRuleNone, ""); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"ip": ip})
}

// ---------- Notification channel configuration ----------

func notifyToDto(cfg *NotifyConfig) NotifyConfigDto {
	mask := func(s string) string {
		if strings.TrimSpace(s) == "" {
			return ""
		}
		return "********"
	}
	return NotifyConfigDto{
		DingEnabled: cfg.DingEnabled, DingWebhook: cfg.DingWebhook, DingSecret: mask(cfg.DingSecret),
		MailEnabled: cfg.MailEnabled, SmtpHost: cfg.SmtpHost, SmtpPort: cfg.SmtpPort,
		SmtpUser: cfg.SmtpUser, SmtpPassword: mask(cfg.SmtpPassword),
		MailFrom: cfg.MailFrom, MailTo: cfg.MailTo, UseTLS: cfg.UseTLS, Template: cfg.Template,
		HasPassword: strings.TrimSpace(cfg.SmtpPassword) != "",
	}
}

// handleGetNotifyConfig GET /api/admin/notify
func (a *App) handleGetNotifyConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := a.loadNotifyConfig()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, notifyToDto(cfg))
}

// handleSaveNotifyConfig PUT /api/admin/notify
// Returning ******** or leaving password/signing-secret fields empty means "keep
// the original value", so they are not wiped when editing other fields.
func (a *App) handleSaveNotifyConfig(w http.ResponseWriter, r *http.Request) {
	var req NotifyConfigRequest
	if err := decodeJSON(r, &req, 32<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "参数不正确")
		return
	}
	old, err := a.loadNotifyConfig()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	cfg := &NotifyConfig{
		DingEnabled: req.DingEnabled, DingWebhook: strings.TrimSpace(req.DingWebhook),
		MailEnabled: req.MailEnabled, SmtpHost: strings.TrimSpace(req.SmtpHost),
		SmtpPort: req.SmtpPort, SmtpUser: strings.TrimSpace(req.SmtpUser),
		MailFrom: strings.TrimSpace(req.MailFrom), MailTo: strings.TrimSpace(req.MailTo),
		UseTLS: req.UseTLS, Template: strings.TrimSpace(req.Template),
	}
	if d := strings.TrimSpace(req.DingSecret); d != "" && d != "********" {
		cfg.DingSecret = d
	} else {
		cfg.DingSecret = old.DingSecret
	}
	if p := strings.TrimSpace(req.SmtpPassword); p != "" && p != "********" {
		cfg.SmtpPassword = p
	} else {
		cfg.SmtpPassword = old.SmtpPassword
	}
	if cfg.Template == "" {
		cfg.Template = defaultNotifyTemplate
	}
	if cfg.DingEnabled && cfg.DingWebhook == "" {
		writeErr(w, http.StatusBadRequest, "启用钉钉通知时请填写 webhook 地址")
		return
	}
	if cfg.DingWebhook != "" {
		if _, err := validatePublicHTTPURL(cfg.DingWebhook); err != nil {
			writeErr(w, http.StatusBadRequest, "钉钉 webhook 地址不安全："+err.Error())
			return
		}
	}
	if cfg.MailEnabled && (cfg.SmtpHost == "" || cfg.MailTo == "") {
		writeErr(w, http.StatusBadRequest, "启用邮件通知时请填写 SMTP 主机与收件人")
		return
	}
	if err := a.saveNotifyConfig(cfg); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, notifyToDto(cfg))
}

// handleTestNotify POST /api/admin/notify/test —— Send a test notification using the currently saved config.
func (a *App) handleTestNotify(w http.ResponseWriter, r *http.Request) {
	cfg, err := a.loadNotifyConfig()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if !cfg.DingEnabled && !cfg.MailEnabled {
		writeErr(w, http.StatusBadRequest, "请先启用至少一个通知渠道")
		return
	}
	text := renderNotify(cfg.Template, notifyPayload{
		Code: "S202612030042", IP: "127.0.0.1", Count: 1, Library: "测试发布库",
		Items: []string{"1. 这是一条测试投稿 https://example.com/test"}, At: time.Now(),
	})
	if errs := a.dispatchNotify(text); len(errs) > 0 {
		// The response body may contain intranet info; log it server-side only and return fixed text to the client.
		for _, e := range errs {
			a.logf("通知测试失败：%s", e)
		}
		writeErr(w, http.StatusBadGateway, "通知发送失败，请检查服务端日志")
		return
	}
	writeOK(w, map[string]any{"ok": true})
}
