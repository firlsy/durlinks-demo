package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// handleStats GET /api/admin/stats
func (a *App) handleStats(w http.ResponseWriter, r *http.Request) {
	type kv struct {
		sql string
		dst *int
	}
	var total, hidden, aiCount, netdisk, download int
	queries := []kv{
		{`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = ` + a.db.False(), &total},
		{`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = ` + a.db.False() + ` AND "IsHidden" = ` + a.db.True(), &hidden},
		{`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = ` + a.db.False() + ` AND "ImportSource" = 1`, &aiCount},
		{`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = ` + a.db.False() + ` AND "LinkType" = '网盘'`, &netdisk},
		{`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = ` + a.db.False() + ` AND "LinkType" = '下载直链'`, &download},
	}
	for _, q := range queries {
		if err := a.db.sql.QueryRow(q.sql).Scan(q.dst); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	// 分组数按逗号拆分后去重统计（与筛选页口径一致），不能用 COUNT(DISTINCT GroupName)
	groups := 0
	groupSet := map[string]bool{}
	rows, err := a.db.sql.Query(`SELECT "GroupName" FROM "Links" WHERE "IsDeleted" = ` + a.db.False())
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	for rows.Next() {
		var g sql.NullString
		if err := rows.Scan(&g); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		if g.Valid {
			for _, atom := range strings.Split(g.String, ",") {
				if s := strings.TrimSpace(atom); s != "" {
					groupSet[s] = true
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeInternalErr(w, err)
		return
	}
	rows.Close()
	groups = len(groupSet)
	// 标签数只统计在用的（有 LinkTags 关联），排除孤立标签
	tags := 0
	if err := a.db.sql.QueryRow(`SELECT COUNT(DISTINCT tg."Id") FROM "Tags" tg WHERE EXISTS (SELECT 1 FROM "LinkTags" lt WHERE lt."TagId" = tg."Id")`).Scan(&tags); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]int{
		"total": total, "hidden": hidden, "aiCount": aiCount,
		"groups": groups, "tags": tags, "netdisk": netdisk, "download": download,
	})
}

// handleAdminLinks GET /api/admin/links
func (a *App) handleAdminLinks(w http.ResponseWriter, r *http.Request) {
	q := parseLinkQuery(r)
	items, total, err := a.db.queryLinks(q, false)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	page := max(1, q.Page)
	size := clamp(q.PageSize, 1, adminMaxPageSize)
	totalPages := 0
	if size > 0 {
		totalPages = (total + size - 1) / size
	}
	writeOK(w, PagedResult{Items: items, Total: total, Page: page, PageSize: size, TotalPages: totalPages})
}

// handleSetHidden PATCH /api/admin/links/{id}/hidden
func (a *App) handleSetHidden(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	var dto HiddenDto
	if err := decodeJSON(r, &dto, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = ? WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()), a.db.BoolValue(dto.Hidden), id)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	writeOK(w, map[string]any{"id": id, "isHidden": dto.Hidden})
}

// handleSoftDelete DELETE /api/admin/links/{id}
func (a *App) handleSoftDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ? WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()), a.db.BoolValue(true), id)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	writeOK(w, map[string]any{"id": id, "isDeleted": true})
}

func (a *App) handleBatchHidden(w http.ResponseWriter, r *http.Request) {
	var dto BatchIdsDto
	if err := decodeJSON(r, &dto, 8<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	affected, err := a.execOnIDs(dto.IDs, `UPDATE "Links" SET "IsHidden" = ? WHERE "IsDeleted" = `+a.db.False()+` AND "Id" IN (%s)`, a.db.BoolValue(dto.Hidden))
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"affected": affected, "hidden": dto.Hidden})
}

func (a *App) handleBatchDelete(w http.ResponseWriter, r *http.Request) {
	var dto BatchIdsDto
	if err := decodeJSON(r, &dto, 8<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	affected, err := a.execOnIDs(dto.IDs, `UPDATE "Links" SET "IsDeleted" = ? WHERE "IsDeleted" = `+a.db.False()+` AND "Id" IN (%s)`, a.db.BoolValue(true))
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"affected": affected, "deleted": true})
}

// maxBatchIDs 单次批量操作的 ID 上限，防止生成超长 IN 子句导致数据库报错或内存问题。
const maxBatchIDs = 1000

func (a *App) execOnIDs(ids []int, sqlFmt string, head ...any) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	// SQLite 变量上限通常为 999，PostgreSQL 为 65535；统一截断到安全范围。
	if len(ids) > maxBatchIDs {
		ids = ids[:maxBatchIDs]
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := append([]any{}, head...)
	for _, id := range ids {
		args = append(args, id)
	}
	res, err := a.db.sql.Exec(a.db.Rebind(strings.Replace(sqlFmt, "%s", ph, 1)), args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// handleCreateLink POST /api/admin/links
func (a *App) handleCreateLink(w http.ResponseWriter, r *http.Request) {
	var dto LinkCreateRequest
	if err := decodeJSON(r, &dto, 2<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(dto.Title) == "" && strings.TrimSpace(dto.URL) == "" {
		writeErr(w, http.StatusBadRequest, "标题和链接至少填一项")
		return
	}
	if len(dto.URL) > 2000 {
		writeErr(w, http.StatusBadRequest, "链接过长")
		return
	}
	libID, err := a.db.resolveLibraryID(dto.LibraryID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if libID == nil {
		writeErr(w, http.StatusBadRequest, "发布库不存在")
		return
	}
	maxSort, err := a.db.maxSortOrder(*libID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}

	urlText, err := sanitizeMultilineURL(dto.URL)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	firstURL := urlText
	if lines := splitLines(urlText); len(lines) > 0 {
		firstURL = lines[0]
	}
	title := dto.Title
	if strings.TrimSpace(title) == "" {
		if d := extractDomain(firstURL); d != "" {
			title = d
		} else {
			title = firstURL
		}
	}
	linkType := nz(ptrStr(dto.LinkType), "官网/普通网址")
	groupName := nz(ptrStr(dto.GroupName), "未分类")

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	newID, err := a.insertLink(tx, &Link{
		SortOrder: maxSort + 1, LinkType: linkType, GroupName: groupName, Title: title, URL: urlText,
		ExtractCode: dto.ExtractCode, ExpireAt: dto.ExpireAt, Platform: dto.Platform, Version: dto.Version,
		Remark: dto.Remark, Summary: dto.Summary, ImportSource: ImportManual, LibraryID: libID,
	})
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	for i, u := range splitLines(urlText) {
		if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkUrls" ("LinkId","Url","SortOrder") VALUES (?,?,?)`), newID, u, i); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := a.replaceTags(tx, newID, dto.Tags); err != nil {
		writeInternalErr(w, err)
		return
	}
	if err := a.replaceSubLinks(tx, newID, dto.SubLinks); err != nil {
		writeInternalErr(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]int{"id": newID})
}

func (a *App) insertLink(tx *sql.Tx, l *Link) (int, error) {
	created := a.db.now()
	if !l.CreatedAt.IsZero() {
		if a.db.pg {
			created = l.CreatedAt.UTC()
		} else {
			created = l.CreatedAt.UTC().Format(time.RFC3339Nano)
		}
	}
	if a.db.pg {
		var id int
		err := tx.QueryRow(a.db.Rebind(`INSERT INTO "Links"
			("SortOrder","LinkType","GroupName","Title","Url","ExtractCode","ExpireAt","Platform","Version","Remark","Summary","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","SubmissionId","LibraryId")
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING "Id"`),
			l.SortOrder, l.LinkType, l.GroupName, l.Title, l.URL, nptr(l.ExtractCode), nptr(l.ExpireAt), nptr(l.Platform),
			nptr(l.Version), nptr(l.Remark), nptr(l.Summary), created, int(l.ImportSource), a.db.BoolValue(l.IsHidden),
			a.db.BoolValue(l.IsDeleted), l.SubmissionState, l.SubmissionID, l.LibraryID).Scan(&id)
		return id, err
	}
	res, err := tx.Exec(a.db.Rebind(`INSERT INTO "Links"
		("SortOrder","LinkType","GroupName","Title","Url","ExtractCode","ExpireAt","Platform","Version","Remark","Summary","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","SubmissionId","LibraryId")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`),
		l.SortOrder, l.LinkType, l.GroupName, l.Title, l.URL, nptr(l.ExtractCode), nptr(l.ExpireAt), nptr(l.Platform),
		nptr(l.Version), nptr(l.Remark), nptr(l.Summary), created, int(l.ImportSource),
		a.db.BoolValue(l.IsHidden), a.db.BoolValue(l.IsDeleted), l.SubmissionState, l.SubmissionID, l.LibraryID)
	if err != nil {
		return 0, err
	}
	last, err := res.LastInsertId()
	return int(last), err
}

// replaceSubLinks 覆盖式写入附属链接（对应导入模板的「附属链接」列）。
// 空值、非法协议、重复地址都会被丢弃，最多保留 20 条，避免一行塞进整本通讯录。
func (a *App) replaceSubLinks(tx *sql.Tx, linkID int, subs []SubLinkDto) error {
	if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "LinkSubLinks" WHERE "LinkId" = ?`), linkID); err != nil {
		return err
	}
	seen := map[string]bool{}
	n := 0
	for _, s := range subs {
		raw := strings.TrimSpace(s.URL)
		if raw == "" {
			continue
		}
		// 用户常直接粘 "pan.baidu.com/s/xxx"，补协议比报错友好
		if !strings.Contains(raw, "://") {
			raw = "https://" + strings.TrimLeft(raw, "/")
		}
		u, err := sanitizeLinkURL(raw)
		if err != nil || strings.TrimSpace(u) == "" {
			continue
		}
		if seen[u] {
			continue
		}
		seen[u] = true
		var title any
		if s.Title != nil {
			if t := strings.TrimSpace(*s.Title); t != "" {
				title = t
			}
		}
		if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkSubLinks" ("LinkId","Url","Title","SortOrder") VALUES (?,?,?,?)`), linkID, u, title, n); err != nil {
			return err
		}
		n++
		if n >= 20 {
			break
		}
	}
	return nil
}

// replaceTags 覆盖式写入链接标签（去重、自动建标签）。
func (a *App) replaceTags(tx *sql.Tx, linkID int, tags []string) error {
	if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "LinkTags" WHERE "LinkId" = ?`), linkID); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, raw := range tags {
		name := strings.TrimSpace(raw)
		if name == "" || seen[strings.ToLower(name)] {
			continue
		}
		seen[strings.ToLower(name)] = true
		var tagID int
		err := tx.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Tags" WHERE "Name" = ?`), name).Scan(&tagID)
		if err == sql.ErrNoRows {
			// 并发下同名标签可能已被别的请求插入：UPSERT 吞掉唯一索引冲突再回查。
			// 不能靠"插入失败后重查"——PostgreSQL 会把报错语句所在的事务直接标记为 aborted。
			if _, insErr := tx.Exec(a.db.Rebind(`INSERT INTO "Tags" ("Name") VALUES (?) ON CONFLICT ("Name") DO NOTHING`), name); insErr != nil {
				return insErr
			}
			if err := tx.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Tags" WHERE "Name" = ?`), name).Scan(&tagID); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkTags" ("LinkId","TagId") VALUES (?,?)`), linkID, tagID); err != nil {
			return err
		}
	}
	return nil
}

// handleUpdateLink PUT /api/admin/links/{id}
func (a *App) handleUpdateLink(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	var dto LinkUpdateRequest
	if err := decodeJSON(r, &dto, 2<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if dto.URL != nil && len(strings.TrimSpace(*dto.URL)) > 2000 {
		writeErr(w, http.StatusBadRequest, "链接过长")
		return
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	var exists int
	if err := tx.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()), id).Scan(&exists); err != nil {
		writeInternalErr(w, err)
		return
	}
	if exists == 0 {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}

	sets := []string{}
	args := []any{}
	add := func(col string, v any) {
		sets = append(sets, `"`+col+`" = ?`)
		args = append(args, v)
	}
	if dto.LibraryID != nil {
		// 必须在事务内查：SQLite 单连接，tx 之外的查询会等不到连接而永久阻塞
		libID, err := a.db.resolveLibraryIDQ(tx, dto.LibraryID)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if libID == nil {
			writeErr(w, http.StatusBadRequest, "发布库不存在")
			return
		}
		add("LibraryId", *libID)
	}
	if dto.Title != nil {
		add("Title", strings.TrimSpace(*dto.Title))
	}
	if dto.LinkType != nil {
		add("LinkType", *dto.LinkType)
	}
	if dto.GroupName != nil {
		add("GroupName", *dto.GroupName)
	}
	if dto.Platform != nil {
		add("Platform", *dto.Platform)
	}
	if dto.Version != nil {
		add("Version", *dto.Version)
	}
	if dto.ExtractCode != nil {
		add("ExtractCode", *dto.ExtractCode)
	}
	if dto.ExpireAt != nil {
		add("ExpireAt", *dto.ExpireAt)
	}
	if dto.Remark != nil {
		add("Remark", *dto.Remark)
	}
	if dto.Summary != nil {
		add("Summary", *dto.Summary)
	}
	if dto.IsHidden != nil {
		add("IsHidden", a.db.BoolValue(*dto.IsHidden))
	}
	if dto.URL != nil {
		u, err := sanitizeMultilineURL(*dto.URL)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		add("Url", u)
		if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "LinkUrls" WHERE "LinkId" = ?`), id); err != nil {
			writeInternalErr(w, err)
			return
		}
		for i, one := range splitLines(u) {
			if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkUrls" ("LinkId","Url","SortOrder") VALUES (?,?,?)`), id, one, i); err != nil {
				writeInternalErr(w, err)
				return
			}
		}
	}
	if len(sets) > 0 {
		args = append(args, id)
		if _, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET `+strings.Join(sets, ", ")+` WHERE "Id" = ?`), args...); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if dto.Tags != nil {
		if err := a.replaceTags(tx, id, dto.Tags); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if dto.SubLinks != nil {
		if err := a.replaceSubLinks(tx, id, *dto.SubLinks); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]string{"message": "已保存"})
}

// handleMoveLinks POST /api/admin/links/move
func (a *App) handleMoveLinks(w http.ResponseWriter, r *http.Request) {
	var req MoveCopyLinksRequest
	if err := decodeJSON(r, &req, 8<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.IDs) == 0 {
		writeErr(w, http.StatusBadRequest, "请先选择链接")
		return
	}
	if len(req.IDs) > 500 {
		writeErr(w, http.StatusBadRequest, "单次最多 500 条")
		return
	}
	// 移动/复制必须显式指定目标库，不能静默回退到默认库
	if req.TargetLibraryID <= 0 {
		writeErr(w, http.StatusBadRequest, "请选择目标发布库")
		return
	}
	target, err := a.db.resolveLibraryID(&req.TargetLibraryID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if target == nil {
		writeErr(w, http.StatusBadRequest, "目标发布库不存在")
		return
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	ph := strings.TrimSuffix(strings.Repeat("?,", len(req.IDs)), ",")
	args := make([]any, 0, len(req.IDs))
	allInTarget := true
	rows, err := tx.Query(a.db.Rebind(`SELECT "Id","LibraryId" FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "Id" IN (`+ph+`)`), intsToArgs(req.IDs)...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	var ids []int
	for rows.Next() {
		var (
			id  int
			lib sql.NullInt64
		)
		if err := rows.Scan(&id, &lib); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		ids = append(ids, id)
		if !lib.Valid || int(lib.Int64) != *target {
			allInTarget = false
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeInternalErr(w, err)
		return
	}
	rows.Close()
	if len(ids) == 0 {
		writeErr(w, http.StatusBadRequest, "没有可移动的链接")
		return
	}
	if allInTarget {
		writeOK(w, map[string]any{"moved": 0, "message": "已全部在目标库中"})
		return
	}

	var maxSort sql.NullInt64
	_ = tx.QueryRow(a.db.Rebind(`SELECT MAX("SortOrder") FROM "Links" WHERE "LibraryId" = ? AND "IsDeleted" = `+a.db.False()), *target).Scan(&maxSort)
	next := int(maxSort.Int64)
	for _, id := range ids {
		next++
		args = args[:0]
		args = append(args, *target, next, id)
		if _, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ?, "SortOrder" = ? WHERE "Id" = ?`), args...); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]int{"moved": len(ids)})
}

// handleCopyLinks POST /api/admin/links/copy（含 URL/附属链接/标签深拷贝）
func (a *App) handleCopyLinks(w http.ResponseWriter, r *http.Request) {
	var req MoveCopyLinksRequest
	if err := decodeJSON(r, &req, 8<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.IDs) == 0 {
		writeErr(w, http.StatusBadRequest, "请先选择链接")
		return
	}
	if len(req.IDs) > 200 {
		writeErr(w, http.StatusBadRequest, "单次最多复制 200 条")
		return
	}
	// 移动/复制必须显式指定目标库，不能静默回退到默认库
	if req.TargetLibraryID <= 0 {
		writeErr(w, http.StatusBadRequest, "请选择目标发布库")
		return
	}
	target, err := a.db.resolveLibraryID(&req.TargetLibraryID)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if target == nil {
		writeErr(w, http.StatusBadRequest, "目标发布库不存在")
		return
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	ph := strings.TrimSuffix(strings.Repeat("?,", len(req.IDs)), ",")
	rows, err := tx.Query(a.db.Rebind(`SELECT "Id","SortOrder","LinkType","GroupName","Title","Url","ExtractCode","ExpireAt","Platform","Version","Remark","Summary","ImportSource","IsHidden","IsDeleted"
		FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "Id" IN (`+ph+`)`), intsToArgs(req.IDs)...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	var srcs []*Link
	for rows.Next() {
		var (
			l                                  Link
			importSource                       int
			extract, expire, platform, version sql.NullString
			remark, summary                    sql.NullString
			isHidden, isDeleted                any
		)
		if err := rows.Scan(&l.ID, &l.SortOrder, &l.LinkType, &l.GroupName, &l.Title, &l.URL,
			&extract, &expire, &platform, &version, &remark, &summary, &importSource, &isHidden, &isDeleted); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		l.ExtractCode = nullableString(extract)
		l.ExpireAt = nullableString(expire)
		l.Platform = nullableString(platform)
		l.Version = nullableString(version)
		l.Remark = nullableString(remark)
		l.Summary = nullableString(summary)
		l.ImportSource = ImportSource(importSource)
		l.IsHidden = scanBool(isHidden)
		srcs = append(srcs, &l)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeInternalErr(w, err)
		return
	}
	rows.Close()
	if len(srcs) == 0 {
		writeErr(w, http.StatusBadRequest, "没有可复制的链接")
		return
	}

	var maxSort sql.NullInt64
	_ = tx.QueryRow(a.db.Rebind(`SELECT MAX("SortOrder") FROM "Links" WHERE "LibraryId" = ? AND "IsDeleted" = `+a.db.False()), *target).Scan(&maxSort)
	next := int(maxSort.Int64)

	for _, src := range srcs {
		next++
		cp := *src
		cp.SortOrder = next
		cp.LibraryID = target
		newID, err := a.insertLink(tx, &cp)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		// 深拷贝 URL / 附属链接 / 标签
		if err := copyChildren(tx, src.ID, newID, a); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]int{"copied": len(srcs)})
}

func copyChildren(tx *sql.Tx, fromID, toID int, a *App) error {
	rows, err := tx.Query(a.db.Rebind(`SELECT "Url","SortOrder" FROM "LinkUrls" WHERE "LinkId" = ?`), fromID)
	if err != nil {
		return err
	}
	type u struct {
		url string
		ord int
	}
	var urls []u
	for rows.Next() {
		var x u
		if err := rows.Scan(&x.url, &x.ord); err != nil {
			rows.Close()
			return err
		}
		urls = append(urls, x)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, x := range urls {
		if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkUrls" ("LinkId","Url","SortOrder") VALUES (?,?,?)`), toID, x.url, x.ord); err != nil {
			return err
		}
	}

	subRows, err := tx.Query(a.db.Rebind(`SELECT "Url","Title","SortOrder" FROM "LinkSubLinks" WHERE "LinkId" = ?`), fromID)
	if err != nil {
		return err
	}
	type s struct {
		url   string
		title sql.NullString
		ord   int
	}
	var subs []s
	for subRows.Next() {
		var x s
		if err := subRows.Scan(&x.url, &x.title, &x.ord); err != nil {
			subRows.Close()
			return err
		}
		subs = append(subs, x)
	}
	if err := subRows.Err(); err != nil {
		subRows.Close()
		return err
	}
	subRows.Close()
	for _, x := range subs {
		if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkSubLinks" ("LinkId","Url","Title","SortOrder") VALUES (?,?,?,?)`), toID, x.url, nptr(nullableString(x.title)), x.ord); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkTags" ("LinkId","TagId") SELECT ?, "TagId" FROM "LinkTags" WHERE "LinkId" = ?`), toID, fromID); err != nil {
		return err
	}
	return nil
}

// handleImportLinks POST /api/admin/import/links?libraryId=
func (a *App) handleImportLinks(w http.ResponseWriter, r *http.Request) {
	var items []LinkInfoDto
	if err := decodeJSON(r, &items, 16<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(items) == 0 {
		writeErr(w, http.StatusBadRequest, "没有可导入的链接")
		return
	}
	if len(items) > 500 {
		writeErr(w, http.StatusBadRequest, "单次最多导入 500 条")
		return
	}
	libID, err := a.db.resolveLibraryID(queryIntPtr(r, "libraryId"))
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if libID == nil {
		writeErr(w, http.StatusBadRequest, "发布库不存在")
		return
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	count := 0
	for _, item := range items {
		urlText := ""
		if strings.TrimSpace(item.RawText) != "" {
			// RawText 也可能一行一个链接；逐行提取，不能只拿第一行丢掉后面几条。
			var found []string
			for _, line := range splitLines(item.RawText) {
				if u := extractURL(line); u != "" {
					found = append(found, u)
				}
			}
			if len(found) > 0 {
				urlText = strings.Join(found, "\n")
			} else {
				urlText = strings.TrimSpace(item.RawText)
			}
		}
		if urlText == "" {
			urlText = strings.TrimSpace(item.URL)
		}
		if safe, err := sanitizeMultilineURL(urlText); err != nil {
			// 单条危险协议直接跳过，不影响同批其它链接
			a.logf("导入跳过危险链接：%v", err)
			continue
		} else {
			urlText = safe
		}
		firstURL := urlText
		if lines := splitLines(urlText); len(lines) > 0 {
			firstURL = lines[0]
		}
		title := item.Title
		if strings.TrimSpace(title) == "" {
			if d := extractDomain(firstURL); d != "" {
				title = d
			} else {
				title = firstURL
			}
		}
		count++
		id, err := a.insertLink(tx, &Link{
			SortOrder: count, LinkType: nz(item.LinkType, "官网/普通网址"), GroupName: nz(item.GroupName, "未分类"),
			Title: title, URL: urlText, Platform: strPtrOrNil(item.Platform), Summary: strPtrOrNil(item.Summary),
			ImportSource: ImportAI, LibraryID: libID,
		})
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		for i, u := range splitLines(urlText) {
			if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkUrls" ("LinkId","Url","SortOrder") VALUES (?,?,?)`), id, u, i); err != nil {
				writeInternalErr(w, err)
				return
			}
		}
		if err := a.replaceTags(tx, id, item.Tags); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"imported": count, "source": "AI接入"})
}

// handleDedupe POST /api/admin/links/dedupe
func (a *App) handleDedupe(w http.ResponseWriter, r *http.Request) {
	var req DedupeRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	all := req.Scope == "all"
	cond := `"IsDeleted" = ` + a.db.False()
	args := []any{}
	if !all {
		// 当前库去重必须指定库；否则无库过滤会跨库合并同 URL 并误删其它库的链接。
		if req.LibraryID == nil || *req.LibraryID <= 0 {
			writeErr(w, http.StatusBadRequest, "请指定要去的发布库")
			return
		}
		cond += ` AND "LibraryId" = ?`
		args = append(args, *req.LibraryID)
	}
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id","Url","Title","LibraryId" FROM "Links" WHERE `+cond), args...)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	type row struct {
		id    int
		url   string
		title string
		lib   sql.NullInt64
	}
	var all_rows []row
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.id, &x.url, &x.title, &x.lib); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		all_rows = append(all_rows, x)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeInternalErr(w, err)
		return
	}
	rows.Close()

	groups := map[string][]row{}
	for _, x := range all_rows {
		key := normalizeURLKey(x.url)
		if key == "" {
			continue
		}
		if all {
			libKey := "0"
			if x.lib.Valid {
				libKey = itoa(int(x.lib.Int64))
			}
			key = libKey + "|" + key
		}
		groups[key] = append(groups[key], x)
	}

	// 字段语义：
	//   Groups     = 有重复的组数（不是总分组数）
	//   Duplicates = 可清理的条数（每组 count-1 之和）
	//   Kept       = 保留的组数（每组留一条）
	result := DedupeResult{Scanned: len(all_rows)}
	var dupGroups [][]row
	for _, g := range groups {
		if len(g) > 1 {
			dupGroups = append(dupGroups, g)
		}
	}
	sort.Slice(dupGroups, func(i, j int) bool { return len(dupGroups[i]) > len(dupGroups[j]) })
	result.Groups = len(dupGroups)
	cleanable := 0
	for _, g := range dupGroups {
		cleanable += len(g) - 1
	}
	result.Duplicates = cleanable

	samples := make([]DedupeSampleDto, 0, min(8, len(dupGroups)))
	for i, g := range dupGroups {
		if i >= 8 {
			break
		}
		s := DedupeSampleDto{URL: g[0].url, Count: len(g)}
		for j, x := range g {
			if j >= 4 {
				break
			}
			s.Titles = append(s.Titles, x.title)
		}
		samples = append(samples, s)
	}
	result.Samples = samples

	toRemove := []int{}
	for _, g := range dupGroups {
		sort.Slice(g, func(i, j int) bool { return g[i].id < g[j].id })
		result.Kept++
		for _, x := range g[1:] {
			toRemove = append(toRemove, x.id)
		}
	}
	if req.DryRun {
		// Kept 语义与实际执行保持一致：都是「保留的组数」
		result.Message = fmt.Sprintf("预览：扫描 %d 条，发现 %d 组重复，可清理 %d 条（保留 %d 条）", result.Scanned, result.Groups, result.Duplicates, result.Kept)
		writeOK(w, result)
		return
	}
	if len(toRemove) > 0 {
		removed, err := a.softDeleteInChunks(toRemove, maxBatchIDs)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		result.Removed = removed
	}
	if result.Removed > 0 {
		result.Message = fmt.Sprintf("去重完成：保留 %d 条，删除重复 %d 条", result.Kept, result.Removed)
	} else {
		result.Message = "没有发现重复链接"
	}
	writeOK(w, result)
}

func normalizeURLKey(u string) string {
	s := strings.ToLower(strings.TrimSpace(u))
	for len(s) > 1 && strings.HasSuffix(s, "/") {
		s = s[:len(s)-1]
	}
	return s
}

func intsToArgs(ids []int) []any {
	out := make([]any, len(ids))
	for i, v := range ids {
		out[i] = v
	}
	return out
}

func ptrStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func strPtrOrNil(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// extractDomain 取 host，去掉 www.
func extractDomain(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		if !strings.Contains(raw, "://") {
			if u2, err2 := url.Parse("http://" + raw); err2 == nil {
				u = u2
			}
		}
	}
	if u == nil || u.Host == "" {
		return ""
	}
	return strings.TrimPrefix(u.Host, "www.")
}

var urlPattern = regexp.MustCompile(`(?i)(?:https?|ftp)://[^\s"'<>）】\]]+`)

func extractURL(text string) string {
	m := urlPattern.FindString(text)
	return m
}

// dangerousSchemes 是浏览器会当脚本/数据执行的协议，落库后一旦渲染成 href 就是存储型 XSS。
// 只拦黑名单不拦白名单：库里合法存在 magnet:、ed2k:、thunder: 等自定义协议。
var dangerousSchemes = map[string]bool{
	"javascript": true, "vbscript": true, "data": true,
	"file": true, "about": true, "blob": true, "jar": true,
}

// sanitizeLinkURL 拒绝危险协议；空串与相对路径放行。
func sanitizeLinkURL(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return "", nil
	}
	// 去掉协议前可能存在的所有空白/控制字符（C0/C1），防止 "\x01javascript:"、"java\tscript:" 之类变形绕过协议检测
	probe := strings.Map(func(r rune) rune {
		if r == ' ' || r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return -1
		}
		return r
	}, u)
	if i := strings.Index(probe, ":"); i > 0 {
		scheme := strings.ToLower(probe[:i])
		valid := true
		for _, c := range scheme {
			if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '+' && c != '-' && c != '.' {
				valid = false
				break
			}
		}
		if valid && dangerousSchemes[scheme] {
			return "", fmt.Errorf("不允许的链接协议：%s:", scheme)
		}
	}
	return u, nil
}

// sanitizeMultilineURL 逐行消毒多行「链接」单元格。
// 只检查整串第一个冒号会漏掉第二行的 javascript:/data:，所以必须按行过一遍。
func sanitizeMultilineURL(raw string) (string, error) {
	lines := splitLines(raw)
	if len(lines) == 0 {
		return "", nil
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		safe, err := sanitizeLinkURL(line)
		if err != nil {
			return "", err
		}
		if safe != "" {
			out = append(out, safe)
		}
	}
	return strings.Join(out, "\n"), nil
}

// softDeleteInChunks 分块软删除。
//
// SQL 的 IN (...) 有变量个数上限（SQLite 999 / PostgreSQL 65535），
// 一次塞上万个 id 会直接报错；而且 execOnIDs 会静默截断到 maxBatchIDs，
// 结果是"去重只删掉前 1000 条"却回报已完成。分块循环把这件事做对。
func (a *App) softDeleteInChunks(ids []int, chunk int) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	if chunk <= 0 || chunk > maxBatchIDs {
		chunk = maxBatchIDs
	}
	total := 0
	for start := 0; start < len(ids); start += chunk {
		end := min(start+chunk, len(ids))
		n, err := a.execOnIDs(ids[start:end],
			`UPDATE "Links" SET "IsDeleted" = ? WHERE "IsDeleted" = `+a.db.False()+` AND "Id" IN (%s)`,
			a.db.BoolValue(true))
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}
