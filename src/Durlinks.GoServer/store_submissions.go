package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"net"
	"strings"
	"time"
)

// ---------- Data access: submission batches / IP lists / notification config ----------

// ipRuleKind returns the rule kind for the IP (0 none / 1 white / 2 black).
// Decision order: exact entries beat CIDR ranges; between two exacts or two CIDRs,
// blacklist wins; on ties, the longer (more specific) prefix wins. Previously an exact
// whitelist match returned immediately, so CIDR blacklists never got a say and the
// documented "blacklist first" was not actually true.
func (a *App) ipRuleKind(ip string) (int, string, error) {
	rules, err := a.listIPRules()
	if err != nil {
		return IPRuleNone, "", err
	}
	kind, note := matchIPRules(ip, rules)
	return kind, note, nil
}

type ipRuleMatch struct {
	kind  int
	note  string
	exact bool
	bits  int
}

// matchIPRules decides on an already-loaded rule set without touching the database:
// ipRuleKind and listIPStats share the same rules.
func matchIPRules(ip string, rules []SubmitIpRule) (int, string) {
	target := strings.TrimSpace(ip)
	parsed := net.ParseIP(target)
	best := ipRuleMatch{}
	for _, r := range rules {
		if r.Kind != IPRuleWhite && r.Kind != IPRuleBlack {
			continue
		}
		ruleIP := strings.TrimSpace(r.IP)
		var m ipRuleMatch
		if ruleIP == target {
			m = ipRuleMatch{kind: r.Kind, note: r.Note, exact: true, bits: 129}
		} else {
			if parsed == nil || !strings.Contains(ruleIP, "/") {
				continue
			}
			_, network, err := net.ParseCIDR(ruleIP)
			if err != nil || !network.Contains(parsed) {
				continue
			}
			bits, _ := network.Mask.Size()
			m = ipRuleMatch{kind: r.Kind, note: r.Note, bits: bits}
		}
		if betterIPRule(m, best) {
			best = m
		}
	}
	return best.kind, best.note
}

func betterIPRule(a, b ipRuleMatch) bool {
	if b.kind == IPRuleNone {
		return true
	}
	if a.exact != b.exact {
		return a.exact
	}
	if (a.kind == IPRuleBlack) != (b.kind == IPRuleBlack) {
		return a.kind == IPRuleBlack
	}
	return a.bits > b.bits
}

// countRecentBatchesQ counts batches this IP submitted successfully after `since`
// (for the 10-per-hour limit). Passing tx puts the count in the same transaction as the
// batch INSERT, so concurrent requests cannot both pass the check and each write a batch.
func (a *App) countRecentBatchesQ(q dbQuerier, ip string, since time.Time) (int, error) {
	var param any = since.UTC().Format(time.RFC3339Nano)
	if a.db.pg {
		param = since.UTC()
	}
	var n int
	err := q.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Submissions" WHERE "Ip" = ? AND "CreatedAt" >= ?`), ip, param).Scan(&n)
	return n, err
}

// advisoryLockKey generates a stable int4 key for Postgres's pg_advisory_xact_lock.
// A collision just briefly serializes two IPs and never affects correctness.
func advisoryLockKey(ip string) int64 {
	return int64(crc32.ChecksumIEEE([]byte(ip)))
}

// createSubmission writes one submission batch record and returns the batch number and the
// UI-facing code (S{YYYYMMDD}+4 random digits) that was stored with it.
func (a *App) createSubmission(tx *sql.Tx, ip, ua string, libID, count int, content string) (int, string, error) {
	created := a.db.now()
	at := scanTime(created)
	if at.IsZero() {
		at = time.Now()
	}
	// The 4-digit tail has only 10000 values per day, so a code can already be taken. Check
	// inside the transaction and pick another instead of letting the unique index reject the
	// insert: a rejected INSERT would abort the surrounding transaction on PostgreSQL.
	for attempt := 0; attempt < 8; attempt++ {
		code, err := newSubmissionCode(at)
		if err != nil {
			return 0, "", err
		}
		var taken int
		if err := tx.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Submissions" WHERE "Code" = ?`), code).Scan(&taken); err != nil {
			return 0, "", err
		}
		if taken > 0 {
			continue
		}
		id, err := a.insertSubmissionQ(tx, ip, ua, libID, count, content, created, code)
		if err != nil {
			return 0, "", err
		}
		return id, code, nil
	}
	return 0, "", fmt.Errorf("投稿编号生成失败：当日可用的随机编号已用尽")
}

// insertSubmissionQ inserts the batch row; split out so createSubmission can retry code
// generation without duplicating the dialect-specific INSERT.
func (a *App) insertSubmissionQ(tx *sql.Tx, ip, ua string, libID, count int, content string, created any, code string) (int, error) {
	if a.db.pg {
		var id int
		err := tx.QueryRow(a.db.Rebind(`INSERT INTO "Submissions"
			("Code","Ip","UserAgent","LibraryId","ItemCount","Status","Content","CreatedAt")
			VALUES (?,?,?,?,?,?,?,?) RETURNING "Id"`),
			code, ip, ua, libID, count, BatchPending, content, created).Scan(&id)
		return id, err
	}
	res, err := tx.Exec(a.db.Rebind(`INSERT INTO "Submissions"
		("Code","Ip","UserAgent","LibraryId","ItemCount","Status","Content","CreatedAt")
		VALUES (?,?,?,?,?,?,?,?)`),
		code, ip, ua, libID, count, BatchPending, content, created)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	return int(id), err
}

// newSubmissionCode mints the UI-facing submission ID: S + submission date + 4 random digits,
// e.g. S202612031842. Random rather than sequential so the ID no longer leaks how many
// submissions the site receives. The date part uses local time (the admin console's day).
func newSubmissionCode(at time.Time) (string, error) {
	var buf [2]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	n := (int(buf[0])<<8 | int(buf[1])) % 10000
	return fmt.Sprintf("S%s%04d", at.Local().Format("20060102"), n), nil
}

// legacySubmissionCode is the pre-v1.8.33 sequential format, kept only as a fallback for
// batches stored before the "Code" column existed.
func legacySubmissionCode(id int) string {
	if id <= 0 {
		return ""
	}
	return fmt.Sprintf("S%06d", id)
}

// batchCode prefers the stored code; the legacy format only applies to rows the startup
// backfill could not reach.
func batchCode(id int, code string) string {
	if code = strings.TrimSpace(code); code != "" {
		return code
	}
	return legacySubmissionCode(id)
}

func batchStatusLabel(s int) string {
	switch s {
	case BatchApproved:
		return "已通过"
	case BatchRejected:
		return "已拒绝"
	case BatchPartial:
		return "部分通过"
	default:
		return "待审核"
	}
}

func itemStateLabel(s int) string {
	switch s {
	case SubmissionApproved:
		return "已通过"
	case SubmissionRejected:
		return "已拒绝"
	default:
		return "待审核"
	}
}

func ipKindLabel(k int) string {
	switch k {
	case IPRuleWhite:
		return "白名单"
	case IPRuleBlack:
		return "黑名单"
	default:
		return ""
	}
}

// countSubmissionBatches returns per-status batch counts, used for tab badges.
func (a *App) countSubmissionBatches() (map[int]int, error) {
	out := map[int]int{}
	rows, err := a.db.sql.Query(`SELECT "Status", COUNT(*) FROM "Submissions" GROUP BY "Status"`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var st, n int
		if rows.Scan(&st, &n) == nil {
			out[st] = n
		}
	}
	return out, rows.Err()
}

// querySubmissionBatches fetches a paginated batch list by status. Status: 0=pending, 1=approved, 2=rejected, 3=partial.
// q matches the batch code, the submitter IP, or the title/URL of any item in the batch.
// It returns the effective page: the page is clamped into [1, ceil(total/size)]
// (same rule as queryLinksClamped) so the UI never shows "page 5000 / 3, 0 rows".
func (a *App) querySubmissionBatches(state, page, size int, q string) ([]SubmissionBatchDto, int, int, error) {
	where := ``
	args := []any{}
	if state >= 0 {
		where = ` WHERE s."Status" = ?`
		args = append(args, state)
	}
	if q = strings.TrimSpace(q); q != "" {
		like := "%" + escapeLike(q) + "%"
		op := a.db.likeOp()
		cond := `(s."Code" ` + op + ` ? ESCAPE '\' OR s."Ip" ` + op + ` ? ESCAPE '\' OR EXISTS ` +
			`(SELECT 1 FROM "Links" fl WHERE fl."SubmissionId" = s."Id" AND (fl."Title" ` + op + ` ? ESCAPE '\' OR fl."Url" ` + op + ` ? ESCAPE '\')))`
		if where == "" {
			where = ` WHERE ` + cond
		} else {
			where += ` AND ` + cond
		}
		args = append(args, like, like, like, like)
	}
	var total int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Submissions" s`+where), args...).Scan(&total); err != nil {
		return nil, 0, page, err
	}
	if page < 1 {
		page = 1
	}
	maxPage := 1
	if total > 0 {
		maxPage = (total + size - 1) / size
	}
	if page > maxPage {
		page = maxPage
	}
	out := []SubmissionBatchDto{}
	if total == 0 {
		return out, 0, page, nil
	}
	offset := (page - 1) * size
	// The title preview uses one correlated subquery: the previous version queried Links
	// once per paged row — 83k links and 20 rows per page meant 20 extra queries (N+1).
	// IX_Links_SubmissionId already exists; the subquery fetches one row via the index.
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT s."Id",COALESCE(s."Code",''),s."Ip",s."ItemCount",s."Status",COALESCE(s."LibraryId",0),s."CreatedAt",
		COALESCE(lib."Name",''),
		(SELECT fl."Title" FROM "Links" fl WHERE fl."SubmissionId" = s."Id" AND fl."IsDeleted" = `+a.db.False()+`
		 ORDER BY fl."Id" LIMIT 1)
		FROM "Submissions" s LEFT JOIN "PublishLibraries" lib ON lib."Id" = s."LibraryId"`+where+`
		ORDER BY s."CreatedAt" DESC, s."Id" DESC LIMIT ? OFFSET ?`), append(args, size, offset)...)
	if err != nil {
		return nil, 0, page, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			b       SubmissionBatchDto
			code    string
			libID   int
			created any
		)
		var preview sql.NullString
		if err := rows.Scan(&b.ID, &code, &b.IP, &b.ItemCount, &b.Status, &libID, &created, &b.LibraryName, &preview); err != nil {
			return nil, 0, page, err
		}
		b.Preview = preview.String
		b.Code = batchCode(b.ID, code)
		b.StatusLabel = batchStatusLabel(b.Status)
		b.CreatedAt = shortTime(created)
		if t := scanTime(created); !t.IsZero() {
			b.CreatedFull = t.Local().Format("2006-01-02 15:04")
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, page, err
	}
	return out, total, page, nil
}

// getSubmissionDetail fetches all items of a batch (including tags and sub-links).
func (a *App) getSubmissionDetail(id int) (*SubmissionBatchDetail, error) {
	var (
		b       SubmissionBatchDto
		code    string
		libID   int
		created any
	)
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT s."Id",COALESCE(s."Code",''),s."Ip",s."ItemCount",s."Status",COALESCE(s."LibraryId",0),s."CreatedAt",
		COALESCE(lib."Name",'')
		FROM "Submissions" s LEFT JOIN "PublishLibraries" lib ON lib."Id" = s."LibraryId"
		WHERE s."Id" = ?`), id).Scan(&b.ID, &code, &b.IP, &b.ItemCount, &b.Status, &libID, &created, &b.LibraryName)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	b.Code = batchCode(b.ID, code)
	b.StatusLabel = batchStatusLabel(b.Status)
	b.CreatedAt = shortTime(created)

	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id","LinkType","Title","Url","GroupName",COALESCE("Platform",''),
		COALESCE("Version",''),COALESCE("Remark",''),COALESCE("ExtractCode",''),"SubmissionState",COALESCE("PendingTags",''),
		COALESCE("AiRecogJson",''),"AiRecogAt"
		FROM "Links" WHERE "SubmissionId" = ? ORDER BY "Id"`), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []SubmissionItemDto{}
	pending := []string{}
	for rows.Next() {
		var it SubmissionItemDto
		var pendingTags, aiRecogJSON string
		var aiRecogAt any
		if err := rows.Scan(&it.ID, &it.LinkType, &it.Title, &it.URL, &it.GroupName, &it.Platform,
			&it.Version, &it.Remark, &it.ExtractCode, &it.State, &pendingTags, &aiRecogJSON, &aiRecogAt); err != nil {
			return nil, err
		}
		it.StateLabel = itemStateLabel(it.State)
		// Restore the archived recognition preview. A corrupt archive
		// is dropped silently (the dialog just shows no preview, as
		// before archiving existed); a URL mismatch marks it stale.
		if strings.TrimSpace(aiRecogJSON) != "" {
			var ai submissionRecognizeItem
			if json.Unmarshal([]byte(aiRecogJSON), &ai) == nil && ai.HasInfo {
				ai.LinkID = it.ID
				ai.State = it.State
				it.AiRecog = &ai
				if t := scanTime(aiRecogAt); !t.IsZero() {
					it.AiRecogAt = isoTime(t)
					if ai.RecognizedAt == "" {
						ai.RecognizedAt = it.AiRecogAt
					}
				}
				it.AiRecogStale = extractFirstURL(it.URL) != extractFirstURL(ai.URL)
			}
		}
		items = append(items, it)
		pending = append(pending, pendingTags)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range items {
		// Pending/rejected: tags are still in PendingTags; approved: they became real
		// LinkTags rows at approval time.
		if strings.TrimSpace(pending[i]) != "" {
			var tags []string
			if json.Unmarshal([]byte(pending[i]), &tags) == nil {
				items[i].Tags = tags
			}
		} else {
			tagRows, err := a.db.sql.Query(a.db.Rebind(`SELECT t."Name" FROM "LinkTags" lt JOIN "Tags" t ON t."Id" = lt."TagId"
				WHERE lt."LinkId" = ? ORDER BY t."Name"`), items[i].ID)
			if err == nil {
				for tagRows.Next() {
					var name string
					if tagRows.Scan(&name) == nil {
						items[i].Tags = append(items[i].Tags, name)
					}
				}
				tagRows.Close()
			}
		}
		subRows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Url" FROM "LinkSubLinks" WHERE "LinkId" = ? ORDER BY "SortOrder","Id"`), items[i].ID)
		if err == nil {
			for subRows.Next() {
				var u string
				if subRows.Scan(&u) == nil {
					items[i].SubLinks = append(items[i].SubLinks, u)
				}
			}
			subRows.Close()
		}
	}
	return &SubmissionBatchDetail{Batch: b, Items: items}, nil
}

// syncBatchStatusQ recomputes the batch status: all approved=1, all rejected=2, mixed=3,
// still pending=0. A transaction is mandatory:
// the review update and the status recompute must be in the same transaction, or a crash
// in between could leave "all items reviewed but the batch still pending".
// Also, under SQLite's single connection a transaction holds it exclusively, so this
// function must never touch a.db.sql.
func (a *App) syncBatchStatusQ(q dbQuerier, submissionID int) error {
	if submissionID <= 0 {
		return nil
	}
	var total, pendingCnt, approved, rejected int
	err := q.QueryRow(a.db.Rebind(`SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN "SubmissionState" = 1 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN "SubmissionState" = 2 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN "SubmissionState" = 3 THEN 1 ELSE 0 END),0)
		FROM "Links" WHERE "SubmissionId" = ?`), submissionID).Scan(&total, &pendingCnt, &approved, &rejected)
	if err != nil || total == 0 {
		return err
	}
	status := BatchPending
	switch {
	case pendingCnt > 0:
		status = BatchPending
	case rejected == total:
		status = BatchRejected
	case approved == total:
		status = BatchApproved
	default:
		status = BatchPartial
	}
	_, err = q.Exec(a.db.Rebind(`UPDATE "Submissions" SET "Status" = ? WHERE "Id" = ?`), status, submissionID)
	return err
}

// listIPStats returns the per-IP submission leaderboard. With onlyWhite=true, only IPs
// matching whitelist rules (including CIDR) are shown.
func (a *App) listIPStats(onlyWhite bool, limit int) ([]IPStat, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	// CIDR rules cannot be equality-joined in SQL; load all rules once and match in memory.
	rules, err := a.listIPRules()
	if err != nil {
		return nil, err
	}
	// When filtering to whitelisted IPs, fetch extra candidates before filtering; otherwise
	// exact rules would fill the page and CIDR-matched IPs would never rank.
	fetchLimit := limit
	if onlyWhite {
		fetchLimit = limit * 5
		if fetchLimit > 2000 {
			fetchLimit = 2000
		}
	}
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT s."Ip", COUNT(*) AS batches, SUM(s."ItemCount") AS items,
		MAX(s."CreatedAt") AS lastAt
		FROM "Submissions" s
		GROUP BY s."Ip"
		ORDER BY batches DESC, items DESC, lastAt DESC LIMIT ?`), fetchLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []IPStat{}
	for rows.Next() {
		var (
			st    IPStat
			last  any
			items sql.NullInt64
		)
		if err := rows.Scan(&st.IP, &st.Batches, &items, &last); err != nil {
			return nil, err
		}
		st.Kind, st.Note = matchIPRules(st.IP, rules)
		if onlyWhite && st.Kind != IPRuleWhite {
			continue
		}
		st.Items = int(items.Int64)
		st.LastAt = shortTime(last)
		st.KindLabel = ipKindLabel(st.Kind)
		out = append(out, st)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// setIPRule writes or updates one IP rule; kind=0 deletes.
// A single upsert replaces check-then-insert: concurrent submissions for the same IP no
// longer hit the unique constraint and return a 500.
func (a *App) setIPRule(ip string, kind int, note string) error {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return fmt.Errorf("IP 不能为空")
	}
	if kind == IPRuleNone {
		_, err := a.db.sql.Exec(a.db.Rebind(`DELETE FROM "SubmitIpRules" WHERE "Ip" = ?`), ip)
		return err
	}
	_, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "SubmitIpRules" ("Ip","Kind","Note","CreatedAt") VALUES (?,?,?,?)
		ON CONFLICT ("Ip") DO UPDATE SET "Kind" = excluded."Kind", "Note" = excluded."Note"`),
		ip, kind, note, a.db.now())
	return err
}

// listIPRules returns all white/blacklist entries, whitelist first.
func (a *App) listIPRules() ([]SubmitIpRule, error) {
	rows, err := a.db.sql.Query(`SELECT "Id","Ip","Kind","Note","CreatedAt" FROM "SubmitIpRules" ORDER BY "Kind","Ip"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SubmitIpRule{}
	for rows.Next() {
		var (
			r       SubmitIpRule
			created any
		)
		if err := rows.Scan(&r.ID, &r.IP, &r.Kind, &r.Note, &created); err != nil {
			return nil, err
		}
		r.CreatedAt = scanTime(created)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---------- Notification config ----------

const defaultNotifyTemplate = `【新投稿】{code}
时间：{time}
IP：{ip}
条数：{count}
发布库：{library}
{items}`

// loadNotifyConfig reads the notification config; with no record it returns an empty
// config carrying the default template.
func (a *App) loadNotifyConfig() (*NotifyConfig, error) {
	cfg := &NotifyConfig{Template: defaultNotifyTemplate, DigestCron: digestDefaultCron}
	var (
		// Boolean columns must be scanned into any: SQLite returns 1/0 while PostgreSQL
		// returns bool; scanning directly into int fails on PG with
		// "converting driver.Value type bool to a int"
		ding, mail, tls, digest any
		lastSent, lastDelivered any
		updated                 any
	)
	err := a.db.sql.QueryRow(`SELECT "DingEnabled","DingWebhook","DingSecret","MailEnabled","SmtpHost","SmtpPort",
		"SmtpUser","SmtpPassword","MailFrom","MailTo","UseTLS","Template","DigestEnabled","DigestCron","DigestLastSentAt","DigestLastDeliveredAt","UpdatedAt" FROM "NotifyConfigs" WHERE "Id" = 1`).
		Scan(&ding, &cfg.DingWebhook, &cfg.DingSecret, &mail, &cfg.SmtpHost, &cfg.SmtpPort,
			&cfg.SmtpUser, &cfg.SmtpPassword, &cfg.MailFrom, &cfg.MailTo, &tls, &cfg.Template,
			&digest, &cfg.DigestCron, &lastSent, &lastDelivered, &updated)
	if err == sql.ErrNoRows {
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}
	cfg.DingEnabled = scanBool(ding)
	cfg.MailEnabled = scanBool(mail)
	cfg.UseTLS = scanBool(tls)
	cfg.DigestEnabled = scanBool(digest)
	if strings.TrimSpace(cfg.Template) == "" {
		cfg.Template = defaultNotifyTemplate
	}
	cfg.DigestCron = digestCronOrDefault(cfg.DigestCron)
	if t := scanTime(lastSent); !t.IsZero() {
		cfg.DigestLastSentAt = &t
	}
	if t := scanTime(lastDelivered); !t.IsZero() {
		cfg.DigestLastDeliveredAt = &t
	}
	return cfg, nil
}

// saveNotifyConfig overwrites the single-row config.
// Also uses upsert: two admins saving simultaneously no longer produce one UPDATE
// hitting 0 rows and the other INSERT colliding on the primary key.
func (a *App) saveNotifyConfig(cfg *NotifyConfig) error {
	var lastSent, lastDelivered any
	if cfg.DigestLastSentAt != nil {
		lastSent = isoTime(*cfg.DigestLastSentAt)
	}
	if cfg.DigestLastDeliveredAt != nil {
		lastDelivered = isoTime(*cfg.DigestLastDeliveredAt)
	}
	args := []any{
		1, a.db.BoolValue(cfg.DingEnabled), cfg.DingWebhook, cfg.DingSecret,
		a.db.BoolValue(cfg.MailEnabled), cfg.SmtpHost, cfg.SmtpPort, cfg.SmtpUser, cfg.SmtpPassword,
		cfg.MailFrom, cfg.MailTo, a.db.BoolValue(cfg.UseTLS), cfg.Template,
		a.db.BoolValue(cfg.DigestEnabled), digestCronOrDefault(cfg.DigestCron), lastSent, lastDelivered, a.db.now(),
	}
	_, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "NotifyConfigs"
		("Id","DingEnabled","DingWebhook","DingSecret","MailEnabled","SmtpHost","SmtpPort","SmtpUser","SmtpPassword",
		 "MailFrom","MailTo","UseTLS","Template","DigestEnabled","DigestCron","DigestLastSentAt","DigestLastDeliveredAt","UpdatedAt")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT ("Id") DO UPDATE SET
		 "DingEnabled" = excluded."DingEnabled", "DingWebhook" = excluded."DingWebhook",
		 "DingSecret" = excluded."DingSecret", "MailEnabled" = excluded."MailEnabled",
		 "SmtpHost" = excluded."SmtpHost", "SmtpPort" = excluded."SmtpPort",
		 "SmtpUser" = excluded."SmtpUser", "SmtpPassword" = excluded."SmtpPassword",
		 "MailFrom" = excluded."MailFrom", "MailTo" = excluded."MailTo",
		 "UseTLS" = excluded."UseTLS", "Template" = excluded."Template",
		 "DigestEnabled" = excluded."DigestEnabled", "DigestCron" = excluded."DigestCron",
		 "DigestLastSentAt" = excluded."DigestLastSentAt", "DigestLastDeliveredAt" = excluded."DigestLastDeliveredAt", "UpdatedAt" = excluded."UpdatedAt"`), args...)
	return err
}
