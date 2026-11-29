package main

import (
	"database/sql"
	"fmt"
	"hash/crc32"
	"net"
	"strings"
	"time"
)

// ---------- 投稿批次 / IP 名单 / 通知配置的数据访问 ----------

// ipRuleKind 返回该 IP 的规则类型（0 无 / 1 白 / 2 黑）。
// 裁决顺序：精确条目优先于网段；同为精确或同为网段时黑名单优先；
// 同级同色取前缀更长（更精确）的一条。以前精确白名单直接 return，
// 会让 CIDR 黑名单完全没机会参与，注释承诺的「黑名单优先」并不成立。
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

// matchIPRules 在已加载的规则集上裁决，不查库：ipRuleKind 与 listIPStats 共用同一套规则。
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

// countRecentBatchesQ 统计该 IP 在 since 之后成功提交的批次数（用于每小时 10 次限制）。
// 传 tx 时与批次 INSERT 处于同一事务，避免并发请求同时通过检查后各写一批。
func (a *App) countRecentBatchesQ(q dbQuerier, ip string, since time.Time) (int, error) {
	var param any = since.UTC().Format(time.RFC3339Nano)
	if a.db.pg {
		param = since.UTC()
	}
	var n int
	err := q.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Submissions" WHERE "Ip" = ? AND "CreatedAt" >= ?`), ip, param).Scan(&n)
	return n, err
}

func (a *App) countRecentBatches(ip string, since time.Time) (int, error) {
	return a.countRecentBatchesQ(a.db.sql, ip, since)
}

// advisoryLockKey 给 Postgres 的 pg_advisory_xact_lock 生成稳定的 int4 key。
// 冲突只会让两个 IP 短暂串行，不影响正确性。
func advisoryLockKey(ip string) int64 {
	return int64(crc32.ChecksumIEEE([]byte(ip)))
}

// createSubmission 写入一条投稿批次记录，返回批次号（投稿ID）。
func (a *App) createSubmission(tx *sql.Tx, ip, ua string, libID, count int, content string) (int, error) {
	created := a.db.now()
	if a.db.pg {
		var id int
		err := tx.QueryRow(a.db.Rebind(`INSERT INTO "Submissions"
			("Ip","UserAgent","LibraryId","ItemCount","Status","Content","CreatedAt")
			VALUES (?,?,?,?,?,?,?) RETURNING "Id"`),
			ip, ua, libID, count, BatchPending, content, created).Scan(&id)
		return id, err
	}
	res, err := tx.Exec(a.db.Rebind(`INSERT INTO "Submissions"
		("Ip","UserAgent","LibraryId","ItemCount","Status","Content","CreatedAt")
		VALUES (?,?,?,?,?,?,?)`),
		ip, ua, libID, count, BatchPending, content, created)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	return int(id), err
}

// submissionCode 把批次号格式化成界面展示的投稿ID：S000123。
func submissionCode(id int) string {
	if id <= 0 {
		return ""
	}
	return fmt.Sprintf("S%06d", id)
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

// countSubmissionBatches 返回各状态批次数，供页签数字使用。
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

// querySubmissionBatches 按状态分页取批次列表。状态 0=待审核 1=已通过 2=已拒绝 3=部分通过。
func (a *App) querySubmissionBatches(state, page, size int) ([]SubmissionBatchDto, int, error) {
	where := ``
	args := []any{}
	if state >= 0 {
		where = ` WHERE s."Status" = ?`
		args = append(args, state)
	}
	var total int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Submissions" s`+where), args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	out := []SubmissionBatchDto{}
	if total == 0 {
		return out, 0, nil
	}
	if page < 1 {
		page = 1
	}
	offset := (page - 1) * size
	// 标题预览用相关子查询一次取回：原来对分页后的每一行再查一次 Links，
	// 8.3 万条链接、每页 20 条就是 20 次额外查询（N+1）。
	// IX_Links_SubmissionId 已存在，子查询只走索引取一条。
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT s."Id",s."Ip",s."ItemCount",s."Status",COALESCE(s."LibraryId",0),s."CreatedAt",
		COALESCE(lib."Name",''),
		(SELECT fl."Title" FROM "Links" fl WHERE fl."SubmissionId" = s."Id" AND fl."IsDeleted" = `+a.db.False()+`
		 ORDER BY fl."Id" LIMIT 1)
		FROM "Submissions" s LEFT JOIN "PublishLibraries" lib ON lib."Id" = s."LibraryId"`+where+`
		ORDER BY s."CreatedAt" DESC, s."Id" DESC LIMIT ? OFFSET ?`), append(args, size, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			b       SubmissionBatchDto
			libID   int
			created any
		)
		var preview sql.NullString
		if err := rows.Scan(&b.ID, &b.IP, &b.ItemCount, &b.Status, &libID, &created, &b.LibraryName, &preview); err != nil {
			return nil, 0, err
		}
		b.Preview = preview.String
		b.Code = submissionCode(b.ID)
		b.StatusLabel = batchStatusLabel(b.Status)
		b.CreatedAt = shortTime(created)
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// getSubmissionDetail 取一个批次的全部条目（含标签、附属链接）。
func (a *App) getSubmissionDetail(id int) (*SubmissionBatchDetail, error) {
	var (
		b       SubmissionBatchDto
		libID   int
		created any
	)
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT s."Id",s."Ip",s."ItemCount",s."Status",COALESCE(s."LibraryId",0),s."CreatedAt",
		COALESCE(lib."Name",'')
		FROM "Submissions" s LEFT JOIN "PublishLibraries" lib ON lib."Id" = s."LibraryId"
		WHERE s."Id" = ?`), id).Scan(&b.ID, &b.IP, &b.ItemCount, &b.Status, &libID, &created, &b.LibraryName)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	b.Code = submissionCode(b.ID)
	b.StatusLabel = batchStatusLabel(b.Status)
	b.CreatedAt = shortTime(created)

	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id","LinkType","Title","Url","GroupName",COALESCE("Platform",''),
		COALESCE("Version",''),COALESCE("Remark",''),COALESCE("ExtractCode",''),"SubmissionState"
		FROM "Links" WHERE "SubmissionId" = ? ORDER BY "Id"`), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []SubmissionItemDto{}
	for rows.Next() {
		var it SubmissionItemDto
		if err := rows.Scan(&it.ID, &it.LinkType, &it.Title, &it.URL, &it.GroupName, &it.Platform,
			&it.Version, &it.Remark, &it.ExtractCode, &it.State); err != nil {
			return nil, err
		}
		it.StateLabel = itemStateLabel(it.State)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range items {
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

// syncBatchStatusQ 重算批次状态：全通过=1，全拒绝=2，混合=3，仍有待审=0。
// 必须传事务：
// 审核更新与状态重算要在同一事务里，中间崩溃才不会留下「条目全审完、批次仍待审」。
// 另外 SQLite 单连接下事务独占连接，函数内绝不能再走 a.db.sql。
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

// listIPStats 取 IP 提交次数排行。onlyWhite=true 只看命中白名单的 IP（含 CIDR）。
func (a *App) listIPStats(onlyWhite bool, limit int) ([]IPStat, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	// CIDR 规则没法在 SQL 里做等值 join，一次加载全部规则后在内存匹配。
	rules, err := a.listIPRules()
	if err != nil {
		return nil, err
	}
	// 只看白名单时多取一些候选再过滤，否则精确规则会把分页占满，CIDR 命中的 IP 永远排不上。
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

// setIPRule 写入或更新一个 IP 规则；kind=0 表示删除。
// 用单条 upsert 取代 check-then-insert：并发提交同一 IP 时不再撞唯一约束报 500。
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

// listIPRules 取全部白 / 黑名单，白名单在前。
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

// ---------- 通知配置 ----------

const defaultNotifyTemplate = `【新投稿】{code}
时间：{time}
IP：{ip}
条数：{count}
发布库：{library}
{items}`

// loadNotifyConfig 读取通知配置；没有记录时返回带默认模板的空配置。
func (a *App) loadNotifyConfig() (*NotifyConfig, error) {
	cfg := &NotifyConfig{Template: defaultNotifyTemplate}
	var (
		// 布尔列必须按 any 接：SQLite 返回 1/0，PostgreSQL 返回 bool，
		// 直接扫进 int 会在 PG 上报 "converting driver.Value type bool to a int"
		ding, mail, tls any
		updated         any
	)
	err := a.db.sql.QueryRow(`SELECT "DingEnabled","DingWebhook","DingSecret","MailEnabled","SmtpHost","SmtpPort",
		"SmtpUser","SmtpPassword","MailFrom","MailTo","UseTLS","Template","UpdatedAt" FROM "NotifyConfigs" WHERE "Id" = 1`).
		Scan(&ding, &cfg.DingWebhook, &cfg.DingSecret, &mail, &cfg.SmtpHost, &cfg.SmtpPort,
			&cfg.SmtpUser, &cfg.SmtpPassword, &cfg.MailFrom, &cfg.MailTo, &tls, &cfg.Template, &updated)
	if err == sql.ErrNoRows {
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}
	cfg.DingEnabled = scanBool(ding)
	cfg.MailEnabled = scanBool(mail)
	cfg.UseTLS = scanBool(tls)
	if strings.TrimSpace(cfg.Template) == "" {
		cfg.Template = defaultNotifyTemplate
	}
	return cfg, nil
}

// saveNotifyConfig 覆盖写入单行配置。
// 同样用 upsert：两个管理员同时保存配置时不会一个 UPDATE 影响 0 行、另一个 INSERT 撞主键。
func (a *App) saveNotifyConfig(cfg *NotifyConfig) error {
	args := []any{
		1, a.db.BoolValue(cfg.DingEnabled), cfg.DingWebhook, cfg.DingSecret,
		a.db.BoolValue(cfg.MailEnabled), cfg.SmtpHost, cfg.SmtpPort, cfg.SmtpUser, cfg.SmtpPassword,
		cfg.MailFrom, cfg.MailTo, a.db.BoolValue(cfg.UseTLS), cfg.Template, a.db.now(),
	}
	_, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "NotifyConfigs"
		("Id","DingEnabled","DingWebhook","DingSecret","MailEnabled","SmtpHost","SmtpPort","SmtpUser","SmtpPassword",
		 "MailFrom","MailTo","UseTLS","Template","UpdatedAt")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT ("Id") DO UPDATE SET
		 "DingEnabled" = excluded."DingEnabled", "DingWebhook" = excluded."DingWebhook",
		 "DingSecret" = excluded."DingSecret", "MailEnabled" = excluded."MailEnabled",
		 "SmtpHost" = excluded."SmtpHost", "SmtpPort" = excluded."SmtpPort",
		 "SmtpUser" = excluded."SmtpUser", "SmtpPassword" = excluded."SmtpPassword",
		 "MailFrom" = excluded."MailFrom", "MailTo" = excluded."MailTo",
		 "UseTLS" = excluded."UseTLS", "Template" = excluded."Template", "UpdatedAt" = excluded."UpdatedAt"`), args...)
	return err
}
