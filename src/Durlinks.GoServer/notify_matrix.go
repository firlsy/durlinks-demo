package main

// Notification matrix （通知维度矩阵）: event × channel cross switches
// plus a per-event content template, configured in 系统设置 → 通知.
// Events: 新投稿 (submission), 链接监测 (check — the immediate
// check-failure notification, NOT the weekly digest, which keeps its
// own switch/cron), 问题反馈 (feedback). Channels: 钉钉 / 邮件， the
// existing two; the channel master switches in NotifyConfigs still
// gate everything (matrix on + channel off = no send).
//
// Defaults reproduce the pre-matrix behaviour: every cell on, so
// submissions/checks/feedback go to every enabled channel exactly as
// before. Templates: submission reuses the existing
// NotifyConfigs.Template; check/feedback templates live on the
// SiteSettings row next to the matrix switches, empty = built-in
// default text. Unknown placeholders are kept verbatim.

import (
	"database/sql"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	notifyEventSubmission = "submission"
	notifyEventCheck      = "check"
	notifyEventFeedback   = "feedback"

	notifyTemplateMax = 1000
)

type notifyMatrix struct {
	SubmissionDing bool `json:"submissionDing"`
	SubmissionMail bool `json:"submissionMail"`
	CheckDing      bool `json:"checkDing"`
	CheckMail      bool `json:"checkMail"`
	FeedbackDing   bool `json:"feedbackDing"`
	FeedbackMail   bool `json:"feedbackMail"`
}

func defaultNotifyMatrix() notifyMatrix {
	return notifyMatrix{
		SubmissionDing: true, SubmissionMail: true,
		CheckDing: true, CheckMail: true,
		FeedbackDing: true, FeedbackMail: true,
	}
}

// allows reports whether event may go to the channel ("ding"/"mail").
// Unknown events/channels are denied.
func (m notifyMatrix) allows(event, channel string) bool {
	switch event {
	case notifyEventSubmission:
		return (channel == "ding" && m.SubmissionDing) || (channel == "mail" && m.SubmissionMail)
	case notifyEventCheck:
		return (channel == "ding" && m.CheckDing) || (channel == "mail" && m.CheckMail)
	case notifyEventFeedback:
		return (channel == "ding" && m.FeedbackDing) || (channel == "mail" && m.FeedbackMail)
	}
	return false
}

type notifyEventTemplates struct {
	Check    string `json:"checkTemplate"`
	Feedback string `json:"feedbackTemplate"`
}

// loadNotifyMatrix reads the matrix + check/feedback templates from
// the SiteSettings row. Missing table/row/columns degrade to the
// defaults (all cells on, empty templates = built-in text).
func (a *App) loadNotifyMatrix() (notifyMatrix, notifyEventTemplates) {
	m := defaultNotifyMatrix()
	var tpl notifyEventTemplates
	if a == nil || a.db == nil || a.db.sql == nil {
		return m, tpl
	}
	var sd, sm, cd, cm, fd, fm sql.NullInt64
	var checkTpl, fbTpl sql.NullString
	err := a.db.sql.QueryRow(`SELECT "NotifySubmissionDing","NotifySubmissionMail",
		"NotifyCheckDing","NotifyCheckMail","NotifyFeedbackDing","NotifyFeedbackMail",
		"NotifyTemplateCheck","NotifyTemplateFeedback" FROM "SiteSettings" WHERE "Id" = 1`).
		Scan(&sd, &sm, &cd, &cm, &fd, &fm, &checkTpl, &fbTpl)
	if err != nil {
		return m, tpl
	}
	set := func(dst *bool, v sql.NullInt64) {
		if v.Valid {
			*dst = v.Int64 != 0
		}
	}
	set(&m.SubmissionDing, sd)
	set(&m.SubmissionMail, sm)
	set(&m.CheckDing, cd)
	set(&m.CheckMail, cm)
	set(&m.FeedbackDing, fd)
	set(&m.FeedbackMail, fm)
	tpl.Check = checkTpl.String
	tpl.Feedback = fbTpl.String
	return m, tpl
}

func (a *App) saveNotifyMatrix(m notifyMatrix, tpl notifyEventTemplates) error {
	args := []any{
		boolInt(m.SubmissionDing), boolInt(m.SubmissionMail),
		boolInt(m.CheckDing), boolInt(m.CheckMail),
		boolInt(m.FeedbackDing), boolInt(m.FeedbackMail),
		tpl.Check, tpl.Feedback, a.db.now(),
	}
	res, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "SiteSettings" SET "NotifySubmissionDing" = ?, "NotifySubmissionMail" = ?,
		 "NotifyCheckDing" = ?, "NotifyCheckMail" = ?, "NotifyFeedbackDing" = ?, "NotifyFeedbackMail" = ?,
		 "NotifyTemplateCheck" = ?, "NotifyTemplateFeedback" = ?, "UpdatedAt" = ? WHERE "Id" = 1`),
		args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = a.db.sql.Exec(a.db.Rebind(
		`INSERT INTO "SiteSettings" ("Id","NotifySubmissionDing","NotifySubmissionMail",
		 "NotifyCheckDing","NotifyCheckMail","NotifyFeedbackDing","NotifyFeedbackMail",
		 "NotifyTemplateCheck","NotifyTemplateFeedback","UpdatedAt")
		 VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		args...)
	return err
}

func validNotifyTemplate(s string) bool {
	return utf8.RuneCountInString(s) <= notifyTemplateMax
}

// renderEventTemplate replaces {key} placeholders from vars. Unknown
// placeholders are kept verbatim so a typo is visible in the sent
// text instead of silently vanishing. Longer keys replace first so
// e.g. {count} never eats part of {countTotal}.
func renderEventTemplate(tpl string, vars map[string]string) string {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	pairs := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		pairs = append(pairs, "{"+k+"}", vars[k])
	}
	return strings.NewReplacer(pairs...).Replace(tpl)
}

// Sender seams for tests: the matrix dispatch goes through these so
// tests can assert which channels fired without real DingTalk/SMTP.
var (
	notifySendDing = sendDing
	notifySendMail = sendMail
)

// dispatchEventNotify sends text for one event through the channels
// that are both matrix-enabled for the event and master-enabled in
// cfg. Returns collected errors. The weekly digest and the test
// button deliberately bypass the matrix (dispatchNotifyWith).
func (a *App) dispatchEventNotify(cfg *NotifyConfig, event, text string) []string {
	matrix, _ := a.loadNotifyMatrix()
	return dispatchEventNotifyWith(cfg, matrix, event, text)
}

func dispatchEventNotifyWith(cfg *NotifyConfig, matrix notifyMatrix, event, text string) []string {
	var errs []string
	if cfg.DingEnabled && matrix.allows(event, "ding") {
		if err := notifySendDing(cfg, text); err != nil {
			errs = append(errs, "钉钉："+err.Error())
		}
	}
	if cfg.MailEnabled && matrix.allows(event, "mail") {
		fallback := map[string]string{
			notifyEventSubmission: "新投稿",
			notifyEventCheck:      "链接检测",
			notifyEventFeedback:   "问题反馈",
		}[event]
		if err := notifySendMail(cfg, notifyTitle(text, fallback), text); err != nil {
			errs = append(errs, "邮件："+err.Error())
		}
	}
	return errs
}

// eventTemplateText renders the configured template for check/feedback
// events, or returns fallback (the built-in text) when unset.
func (a *App) eventTemplateText(event string, vars map[string]string, fallback string) string {
	_, tpl := a.loadNotifyMatrix()
	raw := ""
	switch event {
	case notifyEventCheck:
		raw = tpl.Check
	case notifyEventFeedback:
		raw = tpl.Feedback
	}
	if strings.TrimSpace(raw) == "" {
		return fallback
	}
	return renderEventTemplate(raw, vars)
}

func notifyTimeVar(t time.Time) string {
	return t.Local().Format("2006-01-02 15:04:05")
}
