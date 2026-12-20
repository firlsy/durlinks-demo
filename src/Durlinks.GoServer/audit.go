package main

// Audit log (B round, path 2): who did what, when, from where.
//
// Design choice: synchronous write with errors swallowed (logged only).
// An audit row is one small INSERT on the request path; a bounded async
// queue would add a worker, drop policy and shutdown draining, and could
// silently lose exactly the rows that matter (process crash after a
// destructive action). Swallowing the error keeps auditing from ever
// breaking the business operation it records — e.g. while the AuditLog
// table does not exist yet (migration lands separately), every call is a
// logged no-op instead of a 500.
//
// Detail must only carry non-sensitive summaries (titles, names, counts).
// Callers must never pass passwords, API keys, webhook URLs or tokens;
// auditSanitize additionally redacts common secret shapes as a backstop
// and truncates to 500 runes.

import (
	"context"
	"database/sql"
	"encoding/csv"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Action names: "<area>.<verb>", stable strings the admin UI filters on.
const (
	auditAuthLogin            = "auth.login"
	auditAuthLoginFailed      = "auth.login_failed"
	auditAuthLoginRateLimited = "auth.login_rate_limited"
	auditAuthLogout           = "auth.logout"
	auditAuthMfaEnable        = "auth.mfa_enable"
	auditAuthMfaDisable       = "auth.mfa_disable"
	auditAuthPassword         = "auth.password_change"

	auditUserCreate        = "user.create"
	auditUserDelete        = "user.delete"
	auditUserResetPassword = "user.reset_password"
	auditUserRole          = "user.role_change"
	auditUserDisable       = "user.disable"
	auditUserEnable        = "user.enable"
	auditUserMfaDisable    = "user.mfa_disable"

	auditLinkCreate         = "link.create"
	auditLinkUpdate         = "link.update"
	auditLinkDelete         = "link.delete"
	auditLinkBatchDelete    = "link.batch_delete"
	auditLinkBatchEdit      = "link.batch_edit"
	auditLinkMove           = "link.move"
	auditLinkCopy           = "link.copy"
	auditLinkHide           = "link.hide"
	auditLinkStar           = "link.star"
	auditLinkManualOk       = "link.manual_ok"
	auditLinkManualOkClr    = "link.manual_ok_clear"
	auditLinkFeaturedOrd    = "link.featured_order"
	auditLinkDedupe         = "link.dedupe"
	auditLinkUndo           = "link.undo"
	auditLinkContentConfirm = "link.content_confirm"

	auditCategoryCreate    = "category.create"
	auditCategoryRename    = "category.rename"
	auditCategoryDelete    = "category.delete"
	auditCategoryMerge     = "category.merge"
	auditCategoryNormalize = "category.normalize"

	auditLibraryCreate  = "library.create"
	auditLibraryUpdate  = "library.update"
	auditLibraryDelete  = "library.delete"
	auditLibraryHide    = "library.hide"
	auditLibraryChannel = "library.channel"
	auditLibraryReorder = "library.reorder"

	auditImportExcel         = "import.excel"
	auditImportExcelCancel   = "import.excel_cancel"
	auditImportBookmarks     = "import.bookmarks"
	auditImportOPML          = "import.opml"
	auditImportPackage       = "import.package"
	auditImportPackageFailed = "import.package_failed"
	auditImportLinks         = "import.links"
	auditImportReplace       = "import.replace_hidden"

	auditExportExcel         = "export.excel"
	auditExportOPML          = "export.opml"
	auditExportPackage       = "export.package"
	auditExportPackageFailed = "export.package_failed"
	auditExportAudit         = "export.audit_log"

	auditSubmissionApprove   = "submission.approve"
	auditSubmissionRecognize = "submission.recognize"
	auditSubmissionReject    = "submission.reject"
	auditSubmissionIPRule    = "submission.ip_rule"

	auditFeedbackHandle = "feedback.handle"
	auditFeedbackDelete = "feedback.delete"

	auditSettingsUpdate     = "settings.update"
	auditNotifyTest         = "notify.test"
	auditNotifyDigestTest   = "notify.digest_test"
	auditEnrichBatchStart   = "enrich.batch_start"
	auditEnrichBatchCancel  = "enrich.batch_cancel"
	auditIconBackfillStart  = "icon.backfill_start"
	auditIconBackfillCancel = "icon.backfill_cancel"

	auditLlmCreate       = "llm.config_create"
	auditLlmUpdate       = "llm.config_update"
	auditLlmDelete       = "llm.config_delete"
	auditLlmSetDefault   = "llm.config_default"
	auditLlmSetModel     = "llm.config_model"
	auditCheckTaskCreate = "check_task.create"
	auditCheckTaskCancel = "check_task.cancel"
	auditCheckTaskPause  = "check_task.pause"
	auditCheckTaskResume = "check_task.resume"
	auditCheckTaskStop   = "check_task.stop"
	auditCheckAnalyze    = "check_task.analyze"

	auditRecognizeCreate              = "recognize_task.create"
	auditRecognizeUpdate              = "recognize_task.update"
	auditRecognizeDelete              = "recognize_task.delete"
	auditRecognizeImport              = "recognize_task.import"
	auditRecognizeCancel              = "recognize_task.cancel"
	auditRecognizeRetry               = "recognize_task.retry"
	auditRecognizeApplyDefaultLibrary = "recognize_task.apply_default_library"

	auditTokenCreate = "token.create"
	auditTokenRevoke = "token.revoke"

	auditBackupCreate   = "backup.create"
	auditBackupDownload = "backup.download"
	auditBackupDelete   = "backup.delete"
	auditBackupRestore  = "backup.restore"
)

// auditTimeLayout is a fixed-width UTC timestamp: lexicographic order in
// the TEXT column equals chronological order (RFC3339Nano's trimmed
// trailing zeros would not), so range filters and ORDER BY work as plain
// string comparisons on both SQLite and PostgreSQL.
const auditTimeLayout = "2006-01-02T15:04:05.000000000Z"

const auditDetailMaxRunes = 500

// auditWriteTimeout bounds one audit INSERT (see auditLogAs).
const auditWriteTimeout = 2 * time.Second

var (
	auditSecretAssignRe = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|refresh[_-]?token|password|passwd|secret|token|authorization|cookie)\b(\s*[:=]\s*)\S+`)
	auditBearerRe       = regexp.MustCompile(`(?i)\bBearer\s+\S+`)
	auditSkKeyRe        = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}`)
	auditURLCredRe      = regexp.MustCompile(`(://)[^/@\s:]+:[^/@\s]+@`)
)

// auditSanitize strips control characters, redacts secret-shaped values
// and truncates to maxRunes runes.
func auditSanitize(s string, maxRunes int) string {
	s = auditSecretAssignRe.ReplaceAllString(s, "$1$2***")
	s = auditBearerRe.ReplaceAllString(s, "Bearer ***")
	s = auditSkKeyRe.ReplaceAllString(s, "***")
	s = auditURLCredRe.ReplaceAllString(s, "$1***@")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > maxRunes {
		s = string(r[:maxRunes])
	}
	return s
}

func auditID(id int) string { return strconv.Itoa(id) }

// auditDetailf formats a Detail summary; callers pass only non-sensitive
// values (names, titles, counts) — never credentials or endpoints.
func auditDetailf(format string, args ...any) string { return fmt.Sprintf(format, args...) }

// auditTruncateRunes caps s at maxRunes runes, marking the cut with an
// ellipsis so a truncated value never reads as the complete one.
func auditTruncateRunes(s string, maxRunes int) string {
	if r := []rune(s); len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return s
}

// auditIDListDetail renders a batch operation's id list for Detail: the
// first 20 ids plus the total, so a 1000-row batch stays one short row
// while small batches remain fully traceable.
func auditIDListDetail(ids []int) string {
	const maxListed = 20
	parts := make([]string, 0, maxListed)
	for i, id := range ids {
		if i >= maxListed {
			break
		}
		parts = append(parts, strconv.Itoa(id))
	}
	listed := strings.Join(parts, ",")
	if len(ids) > maxListed {
		listed += ",…"
	}
	return fmt.Sprintf("ids=%s（共 %d 条）", listed, len(ids))
}

// auditChangedDetail renders a changed-field-name list for Detail. Only
// names are recorded, never values (a webhook URL, an API key or a link
// URL must not land in the audit table through an edit summary).
func auditChangedDetail(names []string) string {
	if len(names) == 0 {
		return "无字段变更"
	}
	return "变更：" + strings.Join(names, "、")
}

// auditTagsChanged reports whether replacing link id's tags with tags
// would change the stored set (trimmed, case-insensitive, order-free —
// matching replaceTags' dedup and dictionary-spelling reuse). Read
// errors report "changed": the audit detail is best-effort and must
// never fail the edit it describes.
func (a *App) auditTagsChanged(tx *sql.Tx, id int, tags []string) bool {
	rows, err := tx.Query(a.db.Rebind(
		`SELECT t."Name" FROM "LinkTags" lt JOIN "Tags" t ON t."Id" = lt."TagId" WHERE lt."LinkId" = ?`), id)
	if err != nil {
		return true
	}
	defer rows.Close()
	stored := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return true
		}
		stored[strings.ToLower(strings.TrimSpace(name))] = true
	}
	if rows.Err() != nil {
		return true
	}
	next := map[string]bool{}
	for _, raw := range tags {
		if name := strings.TrimSpace(raw); name != "" {
			next[strings.ToLower(name)] = true
		}
	}
	if len(stored) != len(next) {
		return true
	}
	for k := range next {
		if !stored[k] {
			return true
		}
	}
	return false
}

// auditSubLinksChanged is auditTagsChanged for sub-links: the submitted
// list is normalized the way replaceSubLinks stores it (protocol added,
// sanitized, deduped, capped at 20) and compared in order.
func (a *App) auditSubLinksChanged(tx *sql.Tx, id int, subs []SubLinkDto) bool {
	rows, err := tx.Query(a.db.Rebind(
		`SELECT "Url", COALESCE("Title", '') FROM "LinkSubLinks" WHERE "LinkId" = ? ORDER BY "SortOrder"`), id)
	if err != nil {
		return true
	}
	defer rows.Close()
	var stored []string
	for rows.Next() {
		var u, title string
		if err := rows.Scan(&u, &title); err != nil {
			return true
		}
		stored = append(stored, u+"\x00"+title)
	}
	if rows.Err() != nil {
		return true
	}
	var next []string
	seen := map[string]bool{}
	for _, s := range subs {
		raw := strings.TrimSpace(s.URL)
		if raw == "" {
			continue
		}
		if !strings.Contains(raw, "://") {
			raw = "https://" + strings.TrimLeft(raw, "/")
		}
		u, err := sanitizeLinkURL(raw)
		if err != nil || strings.TrimSpace(u) == "" || seen[u] {
			continue
		}
		seen[u] = true
		title := ""
		if s.Title != nil {
			title = strings.TrimSpace(*s.Title)
		}
		next = append(next, u+"\x00"+title)
		if len(next) >= 20 {
			break
		}
	}
	if len(stored) != len(next) {
		return true
	}
	for i := range next {
		if stored[i] != next[i] {
			return true
		}
	}
	return false
}

// auditLog records one successful (or login-failed) action. The actor is
// taken from the JWT claims authMiddleware put in the request context;
// without claims (login paths, where no session exists yet) the actor is
// "anonymous" — use auditLogAs there to name the account involved.
// Write failures are logged and swallowed, never returned.
//
// API-token callers keep the owner as actor (so actor filters stay
// per-account) but the detail is prefixed with the token name/id, so a
// leaked token's actions can be told apart from the owner's own
// session actions after the fact.
func (a *App) auditLog(r *http.Request, action, targetType, targetID, detail string) {
	actor, actorID := "anonymous", 0
	if r != nil {
		if claims := claimsFrom(r); claims != nil && strings.TrimSpace(claims.UniqueName) != "" {
			actor = claims.UniqueName
			actorID, _ = strconv.Atoi(claims.NameID)
			if claims.ViaApiToken {
				detail = "［API Token「" + claims.ApiTokenName + "」#" +
					strconv.Itoa(claims.ApiTokenID) + "］" + detail
			}
		}
	}
	a.auditLogAs(r, actor, actorID, action, targetType, targetID, detail)
}

// auditLogAs is auditLog with an explicit actor, for login success/failure
// where the account is known but no session claims exist yet.
func (a *App) auditLogAs(r *http.Request, actor string, actorID int, action, targetType, targetID, detail string) {
	if a == nil || a.db == nil || a.db.sql == nil {
		return
	}
	actor = auditSanitize(actor, 100)
	if actor == "" {
		actor = "anonymous"
		actorID = 0
	}
	ip := ""
	if r != nil {
		ip = a.realClientIP(r)
	}
	// Short timeout on a background context (not the request's: a client
	// disconnect must not lose the row): a wedged database may delay the
	// business response by at most auditWriteTimeout, then the failure is
	// logged and swallowed like any other audit write error.
	ctx, cancel := context.WithTimeout(context.Background(), auditWriteTimeout)
	defer cancel()
	_, err := a.db.sql.ExecContext(ctx, a.db.Rebind(
		`INSERT INTO "AuditLog" ("Actor","ActorId","Action","TargetType","TargetId","Detail","Ip","CreatedAt") VALUES (?,?,?,?,?,?,?,?)`),
		actor, actorID, action,
		auditSanitize(targetType, 50), auditSanitize(targetID, 100),
		auditSanitize(detail, auditDetailMaxRunes), ip,
		time.Now().UTC().Format(auditTimeLayout))
	if err != nil {
		log.Printf("[audit] 写入审计日志失败 action=%s actor=%s: %v", action, actor, err)
	}
}

// ---------- Login-failure coalescing (anti table-flooding) ----------
//
// Login failures and login rate-limit hits are attacker-controlled in
// volume: one row per attempt lets a script fill AuditLog (and, with
// rotated usernames, the actor filter dropdown) at request speed. They
// are therefore coalesced per IP+username over a fixed window: the first
// event writes its row immediately, repeats inside the window only bump
// a counter, and the suppressed count is flushed as one summary row when
// the window rolls over (or every auditFailFlushCount repeats, so a long
// attack stays visible). The window map is bounded: once it holds
// auditFailWindowMaxKeys live keys, new keys are dropped silently — the
// table is already recording an attack in progress, and unbounded memory
// or rows would be the worse failure.

const (
	auditFailWindow        = 10 * time.Minute
	auditFailWindowMaxKeys = 1024
	auditFailFlushCount    = 100
	// auditAttemptNameMaxRunes caps the attempted username kept in Detail
	// for unknown accounts: a password pasted into the username box must
	// not be stored whole.
	auditAttemptNameMaxRunes = 32
)

type auditFailEntry struct {
	start      time.Time
	suppressed int
	actor      string
	actorID    int
	action     string
	targetType string
	targetID   string
	detail     string
}

// auditCoalesced records an attacker-paced event (login failure / login
// rate limit) under the window rule above. keySuffix distinguishes the
// event class and account; the client IP is prepended here.
func (a *App) auditCoalesced(r *http.Request, keySuffix, actor string, actorID int, action, targetType, targetID, detail string) {
	if a == nil {
		return
	}
	ip := ""
	if r != nil {
		ip = a.realClientIP(r)
	}
	key := ip + "|" + keySuffix
	now := time.Now()

	var summary *auditFailEntry
	var summaryCount int
	writeFirst := false

	a.auditFailMu.Lock()
	if a.auditFailWindows == nil {
		a.auditFailWindows = map[string]*auditFailEntry{}
	}
	if e, ok := a.auditFailWindows[key]; ok {
		if now.Sub(e.start) < auditFailWindow {
			e.suppressed++
			if e.suppressed >= auditFailFlushCount {
				cp := *e
				summary, summaryCount = &cp, e.suppressed
				e.suppressed = 0
			}
			a.auditFailMu.Unlock()
			if summary != nil {
				a.auditWriteSummary(r, summary, summaryCount)
			}
			return
		}
		// Window rolled over: flush the old count, then this event is the
		// first row of a fresh window.
		if e.suppressed > 0 {
			cp := *e
			summary, summaryCount = &cp, e.suppressed
		}
		a.auditFailWindows[key] = &auditFailEntry{
			start: now, actor: actor, actorID: actorID, action: action,
			targetType: targetType, targetID: targetID, detail: detail,
		}
		writeFirst = true
	} else {
		if len(a.auditFailWindows) >= auditFailWindowMaxKeys {
			// Reclaim expired windows before refusing new keys.
			for k, e := range a.auditFailWindows {
				if now.Sub(e.start) >= auditFailWindow {
					delete(a.auditFailWindows, k)
				}
			}
		}
		if len(a.auditFailWindows) >= auditFailWindowMaxKeys {
			a.auditFailMu.Unlock()
			return
		}
		a.auditFailWindows[key] = &auditFailEntry{
			start: now, actor: actor, actorID: actorID, action: action,
			targetType: targetType, targetID: targetID, detail: detail,
		}
		writeFirst = true
	}
	a.auditFailMu.Unlock()

	// Database writes happen outside the lock: holding it across an INSERT
	// (bounded by auditWriteTimeout) would serialize every login attempt
	// behind a slow database.
	if summary != nil {
		a.auditWriteSummary(r, summary, summaryCount)
	}
	if writeFirst {
		a.auditLogAs(r, actor, actorID, action, targetType, targetID, detail)
	}
}

func (a *App) auditWriteSummary(r *http.Request, e *auditFailEntry, count int) {
	a.auditLogAs(r, e.actor, e.actorID, e.action, e.targetType, e.targetID,
		auditDetailf("%s（%d 分钟窗口内另合并 %d 次同类事件）", e.detail, int(auditFailWindow/time.Minute), count))
}

// auditLoginFailed records a rejected credential/MFA attempt, coalesced
// per IP+username (see auditCoalesced). For a known account the caller
// passes the canonical username and its id, and that name is the actor.
// For an unknown account (userID 0) the actor is "anonymous" and Detail
// carries only the attempted name truncated to 32 runes — the submitted
// string is attacker-controlled (and may be a password typed into the
// wrong box), so it must never become an actor or be stored whole. The
// reason is a fixed category string — never the submitted password/code.
func (a *App) auditLoginFailed(r *http.Request, username string, userID int, reason string) {
	attempted := strings.TrimSpace(username)
	actor, actorID, targetID, detail := "anonymous", 0, "", reason
	if userID > 0 {
		actor, actorID, targetID = attempted, userID, auditID(userID)
	} else if attempted != "" {
		detail = reason + "，尝试账号：" + auditTruncateRunes(attempted, auditAttemptNameMaxRunes)
	}
	keyName := strings.ToLower(auditTruncateRunes(attempted, 64))
	a.auditCoalesced(r, auditAuthLoginFailed+"|"+keyName, actor, actorID,
		auditAuthLoginFailed, "user", targetID, detail)
}

// auditLoginRateLimited records a login 429 (IP / account / captcha
// limiter) as one coalesced summary row per IP+attempted-username. The
// account's existence is not verified on this path (the limiter fires
// before any user lookup, by design), so the actor stays "anonymous"
// and the attempted name is truncated exactly like auditLoginFailed.
func (a *App) auditLoginRateLimited(r *http.Request, attemptedUsername, reason string) {
	attempted := strings.TrimSpace(attemptedUsername)
	detail := reason
	if attempted != "" {
		detail = reason + "，尝试账号：" + auditTruncateRunes(attempted, auditAttemptNameMaxRunes)
	}
	keyName := strings.ToLower(auditTruncateRunes(attempted, 64))
	a.auditCoalesced(r, auditAuthLoginRateLimited+"|"+keyName, "anonymous", 0,
		auditAuthLoginRateLimited, "user", "", detail)
}

// ---------- Query API ----------

type auditLogDto struct {
	ID         int64  `json:"id"`
	Actor      string `json:"actor"`
	ActorID    int    `json:"actorId"`
	Action     string `json:"action"`
	TargetType string `json:"targetType"`
	TargetID   string `json:"targetId"`
	Detail     string `json:"detail"`
	IP         string `json:"ip"`
	CreatedAt  string `json:"createdAt"`
}

type auditPagedResult struct {
	Items      []auditLogDto `json:"items"`
	Total      int           `json:"total"`
	Page       int           `json:"page"`
	PageSize   int           `json:"pageSize"`
	TotalPages int           `json:"totalPages"`
}

// auditCST is the zone date-only / naive-datetime filter values are read
// in, matching the import path's convention for naive timestamps.
var auditCST = time.FixedZone("CST", 8*3600)

// parseAuditBound parses a from/to filter value. A date-only value means
// the whole local day: for `to` the returned bound is the next midnight
// with exclusive=true, so both endpoints are inclusive for the caller.
// Naive datetimes are read as CST; RFC3339 values keep their own zone.
func parseAuditBound(raw string, isTo bool) (bound string, exclusive bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false, nil
	}
	if t, e := time.ParseInLocation("2006-01-02", raw, auditCST); e == nil {
		if isTo {
			return t.AddDate(0, 0, 1).UTC().Format(auditTimeLayout), true, nil
		}
		return t.UTC().Format(auditTimeLayout), false, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, e := time.Parse(layout, raw); e == nil {
			return t.UTC().Format(auditTimeLayout), false, nil
		}
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02 15:04"} {
		if t, e := time.ParseInLocation(layout, raw, auditCST); e == nil {
			return t.UTC().Format(auditTimeLayout), false, nil
		}
	}
	return "", false, fmt.Errorf("日期格式不合法: %s", raw)
}

// auditWhere builds the shared filter for list + export so both always
// agree on what a given actor/action/from/to selection means.
func auditWhere(r *http.Request) (string, []any, error) {
	q := r.URL.Query()
	where := []string{"1=1"}
	args := []any{}
	if actor := strings.TrimSpace(q.Get("actor")); actor != "" {
		where = append(where, `"Actor" = ?`)
		args = append(args, actor)
	}
	if action := strings.TrimSpace(q.Get("action")); action != "" {
		where = append(where, `"Action" = ?`)
		args = append(args, action)
	}
	from, _, err := parseAuditBound(q.Get("from"), false)
	if err != nil {
		return "", nil, err
	}
	if from != "" {
		where = append(where, `"CreatedAt" >= ?`)
		args = append(args, from)
	}
	to, exclusive, err := parseAuditBound(q.Get("to"), true)
	if err != nil {
		return "", nil, err
	}
	if to != "" {
		if exclusive {
			where = append(where, `"CreatedAt" < ?`)
		} else {
			where = append(where, `"CreatedAt" <= ?`)
		}
		args = append(args, to)
	}
	return strings.Join(where, " AND "), args, nil
}

// handleListAuditLogs GET /api/admin/audit-logs?actor=&action=&from=&to=&page=&pageSize=
func (a *App) handleListAuditLogs(w http.ResponseWriter, r *http.Request) {
	whereSQL, args, err := auditWhere(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	var total int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "AuditLog" WHERE `+whereSQL), args...).Scan(&total); err != nil {
		writeInternalErr(w, err)
		return
	}
	page := queryInt(r, "page", 1)
	if page < 1 {
		page = 1
	}
	size := queryInt(r, "pageSize", 20)
	if size < 1 {
		size = 20
	}
	if size > 200 {
		size = 200
	}
	totalPages := 0
	if total > 0 {
		totalPages = (total + size - 1) / size
		if page > totalPages {
			page = totalPages
		}
	} else {
		page = 1
	}

	rows, err := a.db.sql.Query(a.db.Rebind(
		`SELECT "Id","Actor","ActorId","Action","TargetType","TargetId","Detail","Ip","CreatedAt" FROM "AuditLog" WHERE `+whereSQL+
			` ORDER BY "CreatedAt" DESC, "Id" DESC LIMIT ? OFFSET ?`),
		append(append([]any{}, args...), size, (page-1)*size)...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer rows.Close()
	items := []auditLogDto{}
	for rows.Next() {
		var it auditLogDto
		var actorID, createdAt any
		var actor, action, targetType, targetID, detail, ip sql.NullString
		if err := rows.Scan(&it.ID, &actor, &actorID, &action, &targetType, &targetID, &detail, &ip, &createdAt); err != nil {
			writeInternalErr(w, err)
			return
		}
		it.Actor, it.Action = actor.String, action.String
		it.TargetType, it.TargetID = targetType.String, targetID.String
		it.Detail, it.IP = detail.String, ip.String
		switch v := actorID.(type) {
		case int64:
			it.ActorID = int(v)
		case int:
			it.ActorID = v
		}
		if t := scanTime(createdAt); !t.IsZero() {
			it.CreatedAt = isoTime(t)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, auditPagedResult{Items: items, Total: total, Page: page, PageSize: size, TotalPages: totalPages})
}

const auditExportMaxRows = 50000

// csvSafeCell neutralizes spreadsheet formula injection: a cell starting
// with = + - @ (or tab/CR before them) is prefixed with a quote so Excel
// shows it as text. Audit details carry user-influenced titles/names.
func csvSafeCell(v string) string {
	if v == "" {
		return v
	}
	switch v[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + v
	}
	return v
}

// handleExportAuditLogs GET /api/admin/audit-logs/export?actor=&action=&from=&to=
// streams the filtered audit trail as CSV (super-admin only, same gate as
// the list). The export itself is audited. Over the row cap the request is
// rejected up front (count first) instead of silently truncating.
//
// Snapshot rule: the current max Id is taken before counting, and both
// the count and the export query are bounded by Id <= snapshot. The
// export's own audit row (written after the snapshot, before streaming)
// therefore never lands in the file it describes, and a result sitting
// exactly at the cap keeps its oldest row instead of the export row
// pushing it past the LIMIT. Rows written concurrently after the
// snapshot are likewise excluded — the file is the trail as of the
// snapshot, and the audit detail records that bound.
func (a *App) handleExportAuditLogs(w http.ResponseWriter, r *http.Request) {
	whereSQL, args, err := auditWhere(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var snapshot int64
	if err := a.db.sql.QueryRow(`SELECT COALESCE(MAX("Id"), 0) FROM "AuditLog"`).Scan(&snapshot); err != nil {
		writeInternalErr(w, err)
		return
	}
	whereSQL += ` AND "Id" <= ?`
	args = append(args, snapshot)
	var total int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "AuditLog" WHERE `+whereSQL), args...).Scan(&total); err != nil {
		writeInternalErr(w, err)
		return
	}
	if total > auditExportMaxRows {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("符合条件的审计记录共 %d 条，超过单次导出上限 %d 条，请缩小时间范围后重试", total, auditExportMaxRows))
		return
	}
	// Audit before opening the row stream: the INSERT would contend
	// with the open SELECT on SQLite. Its Id exceeds the snapshot, so
	// it cannot appear in this export.
	a.auditLog(r, auditExportAudit, "audit_log", "", auditDetailf("导出审计日志 %d 条（快照 Id<=%d，筛选 actor=%s action=%s from=%s to=%s）",
		total, snapshot, r.URL.Query().Get("actor"), r.URL.Query().Get("action"), r.URL.Query().Get("from"), r.URL.Query().Get("to")))
	rows, err := a.db.sql.Query(a.db.Rebind(
		`SELECT "Actor","Action","TargetType","TargetId","Detail","Ip","CreatedAt" FROM "AuditLog" WHERE `+whereSQL+
			` ORDER BY "CreatedAt" DESC, "Id" DESC LIMIT ?`),
		append(append([]any{}, args...), auditExportMaxRows)...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer rows.Close()
	fname := "audit-log-" + time.Now().In(auditCST).Format("20060102-150405") + ".csv"
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+fname+`"`)
	w.Header().Set("Cache-Control", "no-store")
	// UTF-8 BOM so Excel renders the Chinese header correctly.
	if _, err := w.Write([]byte{0xEF, 0xBB, 0xBF}); err != nil {
		a.logf("导出审计日志写入失败（快照 Id<=%d，应导出 %d 条）：%v", snapshot, total, err)
		return
	}
	cw := csv.NewWriter(w)
	// Streaming failures (row scan, iteration, CSV flush — e.g. the
	// client disconnecting mid-download) can no longer change the
	// status code once bytes are out, but they must leave a trace:
	// log them instead of silently delivering a truncated file that
	// looks complete.
	if err := cw.Write([]string{"时间", "操作者", "动作", "对象", "详情", "IP"}); err != nil {
		a.logf("导出审计日志写入表头失败（快照 Id<=%d，应导出 %d 条）：%v", snapshot, total, err)
	}
	exported := 0
	for rows.Next() {
		var actor, action, targetType, targetID, detail, ip sql.NullString
		var createdAt any
		if err := rows.Scan(&actor, &action, &targetType, &targetID, &detail, &ip, &createdAt); err != nil {
			a.logf("导出审计日志扫描行失败（快照 Id<=%d，已写 %d/%d 条）：%v", snapshot, exported, total, err)
			break
		}
		target := targetType.String
		if targetID.String != "" {
			target += " #" + targetID.String
		}
		when := ""
		if t := scanTime(createdAt); !t.IsZero() {
			when = t.In(auditCST).Format("2006-01-02 15:04:05")
		}
		if err := cw.Write([]string{when, csvSafeCell(actor.String), csvSafeCell(action.String),
			csvSafeCell(target), csvSafeCell(detail.String), csvSafeCell(ip.String)}); err != nil {
			a.logf("导出审计日志写入行失败（快照 Id<=%d，已写 %d/%d 条）：%v", snapshot, exported, total, err)
			break
		}
		exported++
	}
	if err := rows.Err(); err != nil {
		a.logf("导出审计日志遍历失败（快照 Id<=%d，已写 %d/%d 条）：%v", snapshot, exported, total, err)
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		a.logf("导出审计日志刷新失败（快照 Id<=%d，已写 %d/%d 条）：%v", snapshot, exported, total, err)
	} else if exported != total {
		a.logf("导出审计日志条数不一致（快照 Id<=%d，实际写出 %d 条，应导出 %d 条）", snapshot, exported, total)
	}
}

// handleAuditLogFilters GET /api/admin/audit-logs/filters — distinct
// actor/action values for the filter dropdowns, each capped at 200.
// Actors are restricted to known accounts (ActorId > 0: successful
// logins, known-account failures and every claim-backed admin write):
// "anonymous" and attacker-typed names from failed logins (including
// legacy rows written before those were recorded as anonymous) must not
// flood the dropdown.
func (a *App) handleAuditLogFilters(w http.ResponseWriter, r *http.Request) {
	distinct := func(col, extraWhere string) ([]string, error) {
		rows, err := a.db.sql.Query(`SELECT DISTINCT "` + col + `" FROM "AuditLog" WHERE "` + col + `" <> ''` + extraWhere + ` ORDER BY "` + col + `" LIMIT 200`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []string{}
		for rows.Next() {
			var v sql.NullString
			if err := rows.Scan(&v); err != nil {
				return nil, err
			}
			if v.String != "" {
				out = append(out, v.String)
			}
		}
		return out, rows.Err()
	}
	actors, err := distinct("Actor", ` AND "Actor" <> 'anonymous' AND "ActorId" > 0`)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	actions, err := distinct("Action", "")
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"actors": actors, "actions": actions})
}
