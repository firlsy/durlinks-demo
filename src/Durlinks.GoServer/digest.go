package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Weekly failed-links digest (Phase 2, decided 2026-12-10 ~00:28-00:29):
// - switch lives in the system-settings notify channel (1B), schedule is a
// cron expression there, default Monday 9:00 (3A is the content rule, 4B
// the empty-week rule — see buildWeeklyDigest).
// - "新增失效" is precise, not a vibe: a link counts when its current
// failure streak started after the last digest was sent (CheckFailedAt,
// maintained by storeCheckResultSource). A link that failed weeks ago and
// keeps failing does NOT re-appear every week; a link that failed, then
// recovered, then failed again starts a new streak and counts again.
// - The window is capped at the last 7 days, so a server that was down for
// weeks never produces a huge backlog digest.
// - The window ends at the cron fire time, not at the tick time: a tick that
// runs hours late (server restarted after the fire time) still covers
// exactly (previous fire, this fire], so no failure is skipped or pushed
// twice at the boundary.
// - When no DingTalk / mail channel is enabled, nothing is sent (the tick
// just skips); a failed send is logged, never retried — the same
// fire-and-forget rule as the other notifications. The admin console shows
// the last SUCCESSFUL delivery time (DigestLastDeliveredAt), not the last
// attempt: a failed week must not look delivered.

const (
	digestDefaultCron   = "0 9 * * 1"
	digestWindowDays    = 7
	digestMaxWindowDays = 31
	digestMaxItems      = 20
)

type digestItem struct {
	Title  string
	Domain string
	Reason string
}

func digestCronOrDefault(expr string) string {
	if strings.TrimSpace(expr) == "" {
		return digestDefaultCron
	}
	return strings.TrimSpace(expr)
}

// buildWeeklyDigest renders the digest text for failure streaks that started
// in (since, end], capped to the last digestWindowDays days. It returns the
// text and the total number of newly failed links (the text lists at most
// digestMaxItems, newest first). end is the window's closing instant: the
// cron fire time for a scheduled digest, or now for an instant preview.
func (a *App) buildWeeklyDigest(end time.Time, since time.Time) (string, int, error) {
	return a.buildWeeklyDigestWindow(end, since, digestWindowDays*24*time.Hour)
}

// buildWeeklyDigestWindow is buildWeeklyDigest with an explicit window cap:
// the scheduled path passes the schedule's actual interval (capped at
// digestMaxWindowDays), so a monthly digest covers its whole month instead
// of truncating to a week and losing the rest.
func (a *App) buildWeeklyDigestWindow(end, since time.Time, window time.Duration) (string, int, error) {
	if window <= 0 || window > digestMaxWindowDays*24*time.Hour {
		window = digestMaxWindowDays * 24 * time.Hour
	}
	start := end.Add(-window)
	if since.After(start) {
		start = since
	}
	// Browser-sourced failures never count, even if a legacy row still
	// carries a CheckFailedAt from before browser verdicts became
	// display-only: only server failures start a digest streak.
	// Pending submissions (SubmissionState = 1) never count either: an
	// unreviewed row is not a published link, and approval clears its
	// probe state anyway, so a pre-review failure must not surface in
	// the digest as a newly broken published link.
	// Manual-ok rows never count either: marking cleared CheckFailedAt
	// and pinned the status to ok, and the explicit ManualOkAt guard
	// keeps even an inconsistent marked-but-failed row out of the
	// newly-failed digest — the admin vouched for it.
	where := `l."IsDeleted" = ` + a.db.False() + ` AND l."SubmissionState" <> 1 AND ` + a.db.siteVisibleLinkCond("l") + ` AND COALESCE(l."CheckSource",'') <> 'browser' AND l."ManualOkAt" IS NULL AND ` + checkFailedSQL(`l."CheckStatus"`) +
		` AND l."CheckFailedAt" IS NOT NULL AND l."CheckFailedAt" > ? AND l."CheckFailedAt" <= ?`
	args := []any{isoTime(start), isoTime(end)}
	var total int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" l WHERE `+where), args...).Scan(&total); err != nil {
		return "", 0, err
	}
	var items []digestItem
	if total > 0 {
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT l."Title",l."Url",l."CheckStatus" FROM "Links" l WHERE `+where+
			fmt.Sprintf(` ORDER BY l."CheckFailedAt" DESC, l."Id" DESC LIMIT %d`, digestMaxItems)), args...)
		if err != nil {
			return "", 0, err
		}
		defer rows.Close()
		for rows.Next() {
			var title, rawURL, status string
			if err := rows.Scan(&title, &rawURL, &status); err != nil {
				return "", 0, err
			}
			domain := digestDomain(rawURL)
			title = truncateRunes(strings.TrimSpace(title), 40)
			if title == "" {
				title = domain
			}
			items = append(items, digestItem{Title: digestSingleLine(title), Domain: digestSingleLine(domain), Reason: checkStatusLabel(status)})
		}
		if err := rows.Err(); err != nil {
			return "", 0, err
		}
	}
	// Content-change section: rows first flagged 内容已变 inside the
	// same window (ContentChangedAt keeps the first flag time, so a
	// still-unconfirmed change is reported once, not every week).
	// Manual-ok rows DO appear here — monitoring applies to them;
	// only the failure section excludes them.
	changedWhere := `l."IsDeleted" = ` + a.db.False() + ` AND l."SubmissionState" <> 1 AND ` + a.db.siteVisibleLinkCond("l") +
		` AND l."ContentChangedAt" IS NOT NULL AND l."ContentChangedAt" > ? AND l."ContentChangedAt" <= ?`
	var changedTotal int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" l WHERE `+changedWhere), args...).Scan(&changedTotal); err != nil {
		return "", 0, err
	}
	type changedItem struct{ title, reason string }
	var changedItems []changedItem
	if changedTotal > 0 {
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT l."Title", COALESCE(l."ContentChangeReason",'') FROM "Links" l WHERE `+changedWhere+
			fmt.Sprintf(` ORDER BY l."ContentChangedAt" DESC, l."Id" DESC LIMIT %d`, digestMaxItems)), args...)
		if err != nil {
			return "", 0, err
		}
		defer rows.Close()
		for rows.Next() {
			var it changedItem
			if err := rows.Scan(&it.title, &it.reason); err != nil {
				return "", 0, err
			}
			it.title = digestSingleLine(truncateRunes(strings.TrimSpace(it.title), 40))
			it.reason = digestSingleLine(truncateRunes(it.reason, 80))
			changedItems = append(changedItems, it)
		}
		if err := rows.Err(); err != nil {
			return "", 0, err
		}
	}

	var b strings.Builder
	b.WriteString("【DurLinks-demo】失效周汇总\n")
	b.WriteString("统计周期：" + start.Format("2006-01-02") + " ~ " + end.Format("2006-01-02") + "\n")
	if total == 0 && changedTotal == 0 {
		b.WriteString("无新增失效")
		return b.String(), 0, nil
	}
	if total == 0 {
		b.WriteString("无新增失效\n")
	}
	if total > digestMaxItems {
		fmt.Fprintf(&b, "新增失效 %d 条（仅列前 %d 条）：\n", total, digestMaxItems)
	} else {
		fmt.Fprintf(&b, "新增失效 %d 条：\n", total)
	}
	for _, it := range items {
		fmt.Fprintf(&b, "- %s（%s）→ %s\n", it.Title, it.Domain, it.Reason)
	}
	if changedTotal > 0 {
		if changedTotal > digestMaxItems {
			fmt.Fprintf(&b, "内容已变 %d 条（仅列前 %d 条）：\n", changedTotal, digestMaxItems)
		} else {
			fmt.Fprintf(&b, "内容已变 %d 条：\n", changedTotal)
		}
		for _, it := range changedItems {
			fmt.Fprintf(&b, "- %s：%s\n", it.title, it.reason)
		}
	}
	return strings.TrimRight(b.String(), "\n"), total, nil
}

// digestSingleLine strips embedded newlines from a rendered digest field.
// Titles are only length-checked on submission, so a crafted title could
// otherwise inject fake digest lines into the DingTalk / mail text.
func digestSingleLine(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}

// digestDomain extracts the host of a link URL; an unparsable URL falls back
// to the raw text (truncated) so the digest never drops a row for a bad URL.
func digestDomain(rawURL string) string {
	if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return truncateRunes(strings.TrimSpace(rawURL), 40)
}

// digestWindowForFire returns how far back the digest for fire may look:
// the interval since the previous fire, capped at digestMaxWindowDays. A
// weekly schedule gets 7 days, a monthly one its whole month; a schedule
// sparser than the cap (yearly, leap-day) is truncated to the cap rather
// than summarising a year of failures. No previous fire within the
// search horizon also yields the cap.
func digestWindowForFire(sched cronSchedule, fire time.Time) time.Duration {
	prev, ok := sched.prevFire(fire.Add(-time.Minute), (digestMaxWindowDays+9)*24*time.Hour)
	if !ok {
		return digestMaxWindowDays * 24 * time.Hour
	}
	window := fire.Sub(prev)
	if window > digestMaxWindowDays*24*time.Hour {
		return digestMaxWindowDays * 24 * time.Hour
	}
	if window <= 0 {
		return digestWindowDays * 24 * time.Hour
	}
	return window
}

// digestDue reports whether the digest should fire at now, and the fire time
// it is for. A fire time counts as due when the digest is on, it is the latest
// cron fire at or before now (within the last digestMaxWindowDays+1 days, so
// a monthly schedule still sends when the server comes back a couple of
// weeks after its fire, while a server down far longer does not send a
// stale digest), and no digest has been recorded for it yet.
func digestDue(cfg *NotifyConfig, now time.Time) (time.Time, bool) {
	if !cfg.DigestEnabled {
		return time.Time{}, false
	}
	sched, err := parseCronExpr(digestCronOrDefault(cfg.DigestCron))
	if err != nil {
		return time.Time{}, false
	}
	fire, ok := sched.prevFire(now, (digestMaxWindowDays+1)*24*time.Hour)
	if !ok {
		return time.Time{}, false
	}
	if cfg.DigestLastSentAt != nil && !cfg.DigestLastSentAt.Before(fire) {
		return time.Time{}, false
	}
	return fire, true
}

// prepareWeeklyDigest decides whether a digest is due at now and, if so,
// builds its text and records the watermark. It never sends anything — the
// caller dispatches the returned text with the returned cfg. The watermark
// is recorded before the send (a failed send is logged, not retried, so a
// broken channel cannot spam one error a minute). The digestMu serializes
// the decide-build-mark unit so two concurrent ticks cannot both claim the
// same fire time. The window ends at the fire time, not at now: a tick that
// runs late still covers exactly (previous fire, this fire].
func (a *App) prepareWeeklyDigest(now time.Time) (string, time.Time, *NotifyConfig, bool, error) {
	a.digestMu.Lock()
	defer a.digestMu.Unlock()
	cfg, err := a.loadNotifyConfig()
	if err != nil {
		return "", time.Time{}, nil, false, err
	}
	fire, due := digestDue(cfg, now)
	if !due {
		return "", time.Time{}, nil, false, nil
	}
	if cfg.DigestLastSentAt == nil {
		// Legacy/first-run config with no watermark: establish it at
		// this fire and send nothing. Backfilling the past interval
		// would report failures from before the digest existed (the
		// save path advances the watermark on enable for the same
		// reason); the next fire is the first real digest.
		cfg.DigestLastSentAt = &fire
		if err := a.saveNotifyConfig(cfg); err != nil {
			return "", time.Time{}, nil, false, err
		}
		return "", time.Time{}, nil, false, nil
	}
	if !cfg.DingEnabled && !cfg.MailEnabled {
		// Channels off: advance the watermark without sending, so
		// re-enabling later (or unhiding a library) never backfills
		// failures from the silent period.
		cfg.DigestLastSentAt = &fire
		if err := a.saveNotifyConfig(cfg); err != nil {
			return "", time.Time{}, nil, false, err
		}
		return "", time.Time{}, nil, false, nil
	}
	since := *cfg.DigestLastSentAt
	window := digestWindowDays * 24 * time.Hour
	if sched, err := parseCronExpr(digestCronOrDefault(cfg.DigestCron)); err == nil {
		window = digestWindowForFire(sched, fire)
	}
	text, _, err := a.buildWeeklyDigestWindow(fire, since, window)
	if err != nil {
		return "", time.Time{}, nil, false, err
	}
	cfg.DigestLastSentAt = &fire
	if err := a.saveNotifyConfig(cfg); err != nil {
		return "", time.Time{}, nil, false, err
	}
	return text, fire, cfg, true, nil
}

// markDigestDelivered records that the digest for fire time fire reached at
// least one channel. It only runs after a successful dispatch; a failed week
// leaves DigestLastDeliveredAt unchanged, so the admin console never shows a
// failed send as delivered. It takes digestMu, so it cannot clobber a
// watermark that a concurrent tick is recording.
func (a *App) markDigestDelivered(fire time.Time) error {
	a.digestMu.Lock()
	defer a.digestMu.Unlock()
	cfg, err := a.loadNotifyConfig()
	if err != nil {
		return err
	}
	// Never move backwards: a late-finishing older send (goroutine
	// scheduling, a slow SMTP server) must not rewind the delivered
	// time a newer digest already recorded.
	if cfg.DigestLastDeliveredAt != nil && !cfg.DigestLastDeliveredAt.Before(fire) {
		return nil
	}
	cfg.DigestLastDeliveredAt = &fire
	return a.saveNotifyConfig(cfg)
}

// dispatchDigestWith sends the digest per channel and reports whether at
// least one channel accepted it. dispatchNotifyWith's flat error list
// cannot distinguish "both failed" from "DingTalk ok, mail failed", and
// the delivered timestamp must be recorded for the partial success too —
// the admin did receive the digest. Done here in digest.go (per-channel
// sendDing/sendMail) instead of changing notify.go's shared contract.
// The send functions are parameters so tests can stub one channel.
func dispatchDigestWith(cfg *NotifyConfig, text string,
	ding func(*NotifyConfig, string) error,
	mail func(*NotifyConfig, string, string) error) (bool, []string) {
	delivered := false
	var errs []string
	if cfg.DingEnabled {
		if err := ding(cfg, text); err != nil {
			errs = append(errs, "钉钉："+err.Error())
		} else {
			delivered = true
		}
	}
	if cfg.MailEnabled {
		if err := mail(cfg, notifyTitle(text, "新投稿"), text); err != nil {
			errs = append(errs, "邮件："+err.Error())
		} else {
			delivered = true
		}
	}
	return delivered, errs
}

// checkDigestTick runs once a minute from the scheduler loop. It never blocks
// the tick: the send itself runs in a goroutine.
func (a *App) checkDigestTick() {
	text, fire, cfg, due, err := a.prepareWeeklyDigest(time.Now())
	if err != nil {
		a.logf("失效周汇总准备失败：%v", err)
		return
	}
	if !due {
		return
	}
	go func() {
		// Send with the config captured at prepare time: re-reading it here
		// could see the channels disabled in between and then log "已推送"
		// for a digest that was never sent.
		delivered, errs := dispatchDigestWith(cfg, text, sendDing, sendMail)
		if delivered {
			if err := a.markDigestDelivered(fire); err != nil {
				a.logf("记录失效周汇总送达时间失败：%v", err)
			}
		}
		if len(errs) > 0 {
			// Partial success still records the delivery above; the
			// failing channel is logged either way.
			a.logf("失效周汇总推送失败：%s", strings.Join(errs, "；"))
		} else {
			a.logf("失效周汇总已推送")
		}
	}()
}

// handleTestDigest POST /api/admin/notify/digest/test — builds the current
// digest and sends it using the saved channels, without touching the
// watermark: a test must not consume the week's digest. The built text is
// returned as "preview" so the admin can verify the exact content without
// waiting for the scheduled fire time.
func (a *App) handleTestDigest(w http.ResponseWriter, r *http.Request) {
	cfg, err := a.loadNotifyConfig()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if !cfg.DingEnabled && !cfg.MailEnabled {
		writeErr(w, http.StatusBadRequest, "请先启用至少一个通知渠道")
		return
	}
	now := time.Now()
	window := digestWindowDays * 24 * time.Hour
	if sched, err := parseCronExpr(digestCronOrDefault(cfg.DigestCron)); err == nil {
		if fire, ok := sched.prevFire(now, (digestMaxWindowDays+1)*24*time.Hour); ok {
			window = digestWindowForFire(sched, fire)
		}
	}
	since := now.Add(-window)
	if cfg.DigestLastSentAt != nil {
		since = *cfg.DigestLastSentAt
	}
	text, total, err := a.buildWeeklyDigestWindow(now, since, window)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	errs := a.dispatchNotify(text)
	a.auditLog(r, auditNotifyDigestTest, "settings", "notify",
		auditDetailf("发送失效周报测试（新增失效 %d 条；结果：%s）", total,
			map[bool]string{true: "成功", false: "失败"}[len(errs) == 0]))
	if len(errs) > 0 {
		for _, e := range errs {
			a.logf("汇总测试发送失败：%s", e)
		}
		// The preview is returned even on failure: the content is the admin's
		// own link data (visible in the admin list already), and seeing what
		// would have been sent tells them whether the content or the channel
		// is at fault. The error itself stays a fixed string (no intranet
		// detail leaks), like handleTestNotify.
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "通知发送失败，请检查服务端日志", "count": total, "preview": text})
		return
	}
	writeOK(w, map[string]any{"ok": true, "count": total, "preview": text})
}
