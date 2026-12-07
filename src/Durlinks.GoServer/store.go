package main

import (
	"database/sql"
	"fmt"
	"strings"
)

// likeOp PostgreSQL's LIKE is case-sensitive; ILIKE keeps the loose matching consistent with SQLite.
func (d *DB) likeOp() string {
	if d.pg {
		return "ILIKE"
	}
	return "LIKE"
}

// escapeLike escapes % and _, otherwise wildcards inside category names become match patterns.
// Every comma-wrapped atomic match must add ESCAPE '\' and use this function.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func (d *DB) concat(parts ...string) string {
	return strings.Join(parts, " || ")
}

// buildLinkWhere generates filter conditions. With public=true it appends the
// "library visible + not hidden" constraints.
func (d *DB) buildLinkWhere(q LinkQuery, public bool) (string, []any) {
	var conds []string
	var args []any

	if public {
		conds = append(conds, `l."IsHidden" = `+d.False(), `l."IsDeleted" = `+d.False())
		conds = append(conds, `lib."Id" IS NOT NULL`, `lib."IsDeleted" = `+d.False())
		if q.Channel == "client" {
			conds = append(conds, `lib."VisibleOnClient" = `+d.True())
		} else {
			conds = append(conds, `lib."VisibleOnWeb" = `+d.True())
		}
	} else {
		conds = append(conds, `l."IsDeleted" = `+d.False())
	}

	if q.ID > 0 {
		conds = append(conds, `l."Id" = ?`)
		args = append(args, q.ID)
	}

	if q.LibraryID != nil && *q.LibraryID > 0 {
		conds = append(conds, `l."LibraryId" = ?`)
		args = append(args, *q.LibraryID)
	}

	if q.Q != "" {
		kw := "%" + q.Q + "%"
		like := d.likeOp()
		conds = append(conds, fmt.Sprintf(`(l."Title" %s ? OR l."Url" %s ? OR l."GroupName" %s ? OR COALESCE(l."Summary",'') %s ? OR COALESCE(l."Platform",'') %s ?)`,
			like, like, like, like, like))
		args = append(args, kw, kw, kw, kw, kw)
	}

	// Groups: prefer multi-values, fall back to single; comma-wrapped for atomic matching
	if len(q.Groups) > 0 {
		var ors []string
		for _, g := range q.Groups {
			ors = append(ors, d.concat(`','`, `l."GroupName"`, `','`)+` `+d.likeOp()+` ? ESCAPE '\'`)
			args = append(args, "%,"+escapeLike(g)+",%")
		}
		conds = append(conds, "("+strings.Join(ors, " OR ")+")")
	} else if q.Group != "" {
		conds = append(conds, d.concat(`','`, `l."GroupName"`, `','`)+` `+d.likeOp()+` ? ESCAPE '\'`)
		args = append(args, "%,"+escapeLike(q.Group)+",%")
	}

	if len(q.Platforms) > 0 {
		var ors []string
		for _, p := range q.Platforms {
			ors = append(ors, d.concat(`','`, `COALESCE(l."Platform",'')`, `','`)+` `+d.likeOp()+` ? ESCAPE '\'`)
			args = append(args, "%,"+escapeLike(p)+",%")
		}
		conds = append(conds, "("+strings.Join(ors, " OR ")+")")
	} else if q.Platform != "" {
		conds = append(conds, d.concat(`','`, `COALESCE(l."Platform",'')`, `','`)+` `+d.likeOp()+` ? ESCAPE '\'`)
		args = append(args, "%,"+escapeLike(q.Platform)+",%")
	}

	if len(q.ImportSources) > 0 {
		ph := make([]string, len(q.ImportSources))
		for i, s := range q.ImportSources {
			ph[i] = "?"
			args = append(args, int(s))
		}
		conds = append(conds, `l."ImportSource" IN (`+strings.Join(ph, ",")+`)`)
	} else if q.ImportSource != nil {
		conds = append(conds, `l."ImportSource" = ?`)
		args = append(args, int(*q.ImportSource))
	}

	if len(q.Tags) > 0 {
		ph := make([]string, len(q.Tags))
		for i, t := range q.Tags {
			ph[i] = "?"
			args = append(args, t)
		}
		conds = append(conds, `EXISTS (SELECT 1 FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id"=lt."TagId" WHERE lt."LinkId"=l."Id" AND tg."Name" IN (`+strings.Join(ph, ",")+`))`)
	} else if q.Tag != "" {
		conds = append(conds, `EXISTS (SELECT 1 FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id"=lt."TagId" WHERE lt."LinkId"=l."Id" AND tg."Name" = ?)`)
		args = append(args, q.Tag)
	}

	// Link type (single-value column, direct equality match)
	if q.LinkType != "" {
		conds = append(conds, `l."LinkType" = ?`)
		args = append(args, q.LinkType)
	}

	return " WHERE " + strings.Join(conds, " AND "), args
}

// Page-size cap: aligned with the frontend dropdown options (20/50/100/200/500/1000);
// otherwise a user picking 500 would only get 200 rows and the UI would not match the data.
const (
	publicMaxPageSize = 1000
	adminMaxPageSize  = 1000
)

// countLinks only counts (uses the same WHERE as queryLinks, so the numbers always agree).
func (d *DB) countLinks(q LinkQuery, public bool) (int, error) {
	where, args := d.buildLinkWhere(q, public)
	base := ` FROM "Links" l LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"` + where
	var total int
	err := d.sql.QueryRow(d.Rebind(`SELECT COUNT(*)`+base), args...).Scan(&total)
	return total, err
}

// queryLinksClamped counts first, clamps the page number into the valid range, then
// fetches the page.
//
// If the page were queried directly with the user's page value and only "corrected" to a
// valid value after hitting an empty page, the UI would show contradictory text like
// "Page 5/5 · no matching links". Counting first removes that window.
func (d *DB) queryLinksClamped(q LinkQuery, public bool, maxSize int) (items []LinkDto, total, page, pageSize int, err error) {
	q.Page = max(1, q.Page)
	pageSize = clamp(q.PageSize, 1, maxSize)
	q.PageSize = pageSize

	total, err = d.countLinks(q, public)
	if err != nil {
		return nil, 0, q.Page, pageSize, err
	}
	maxPage := 1
	if total > 0 {
		maxPage = (total + pageSize - 1) / pageSize
	}
	if q.Page > maxPage {
		q.Page = maxPage
	}
	page = q.Page
	if total == 0 {
		return []LinkDto{}, 0, page, pageSize, nil
	}
	items, _, err = d.queryLinks(q, public)
	return items, total, page, pageSize, err
}

// queryLinks queries links with pagination and fills in urls / subLinks / tags.
func (d *DB) queryLinks(q LinkQuery, public bool) ([]LinkDto, int, error) {
	q.Page = max(1, q.Page)
	limit := adminMaxPageSize
	if public {
		limit = publicMaxPageSize
	}
	q.PageSize = clamp(q.PageSize, 1, limit)
	// Cap the page number to avoid (page-1)*pageSize integer overflow producing a negative
	// offset: SQLite treats a negative offset as 0 (wrongly returning the first page),
	// while PostgreSQL errors out with a 500.
	const maxPage = 1000000
	if q.Page > maxPage {
		q.Page = maxPage
	}
	if q.Page < 1 {
		q.Page = 1
	}

	where, args := d.buildLinkWhere(q, public)
	base := ` FROM "Links" l LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"` + where

	var total int
	if err := d.sql.QueryRow(d.Rebind(`SELECT COUNT(*)`+base), args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	items := []LinkDto{}
	if total == 0 {
		return items, 0, nil
	}

	offset := (q.Page - 1) * q.PageSize
	listSQL := d.Rebind(`SELECT l."Id", l."SortOrder", l."LinkType", l."GroupName", l."Title", l."Url",
		l."ExtractCode", l."ExpireAt", l."Platform", l."Version", l."Remark", l."Summary",
		l."CreatedAt", l."ImportSource", l."IsHidden", l."IsDeleted", l."LibraryId", lib."Name",
		l."CheckStatus", l."CheckHttp", l."CheckError", l."CheckLatency", l."CheckedAt",
		COALESCE(l."IconUrl", '')` + base +
		` ORDER BY l."SortOrder", l."Id" LIMIT ? OFFSET ?`)
	rows, err := d.sql.Query(listSQL, append(args, q.PageSize, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			it                                 LinkDto
			sortOrder, importSource            int
			extract, expire, platform, version sql.NullString
			remark, summary, libraryName       sql.NullString
			createdAt                          any
			isHidden, isDeleted                any
			libraryID                          sql.NullInt64
			checkStatus, checkError            string
			checkHTTP, checkLatency            int
			checkedAt                          any
		)
		if err := rows.Scan(&it.ID, &sortOrder, &it.LinkType, &it.GroupName, &it.Title, &it.URL,
			&extract, &expire, &platform, &version, &remark, &summary,
			&createdAt, &importSource, &isHidden, &isDeleted, &libraryID, &libraryName,
			&checkStatus, &checkHTTP, &checkError, &checkLatency, &checkedAt, &it.IconURL); err != nil {
			return nil, 0, err
		}
		it.SortOrder = sortOrder
		it.ExtractCode = nullableString(extract)
		it.ExpireAt = nullableString(expire)
		it.Platform = nullableString(platform)
		it.Version = nullableString(version)
		it.Remark = nullableString(remark)
		it.Summary = nullableString(summary)
		it.CreatedAt = isoTime(scanTime(createdAt))
		it.ImportSource = ImportSource(importSource)
		switch it.ImportSource {
		case ImportAI:
			it.ImportSourceLabel = "AI接入"
		case ImportSubmission:
			it.ImportSourceLabel = "投稿"
		default:
			it.ImportSourceLabel = "人工导入"
		}
		it.IsHidden = scanBool(isHidden)
		it.IsDeleted = scanBool(isDeleted)
		it.LibraryID = nullableInt(libraryID)
		it.LibraryName = nullableString(libraryName)
		if !public {
			it.CheckStatus = checkStatus
			it.CheckStatusLabel = checkStatusLabel(checkStatus)
			it.CheckHTTP = checkHTTP
			it.CheckError = checkError
			it.CheckLatency = checkLatency
			if t := scanTime(checkedAt); !t.IsZero() {
				s := isoTime(t)
				it.CheckedAt = &s
			}
		}
		it.Urls = []string{}
		it.SubLinks = []SubLinkDto{}
		it.Tags = []string{}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	if err := d.attachDetails(items); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// attachDetails batch-loads urls / subLinks / tags (avoids N+1).
func (d *DB) attachDetails(items []LinkDto) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]any, len(items))
	index := make(map[int]*LinkDto, len(items))
	for i := range items {
		ids[i] = items[i].ID
		index[items[i].ID] = &items[i]
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")

	rows, err := d.sql.Query(d.Rebind(`SELECT "LinkId","Url" FROM "LinkUrls" WHERE "LinkId" IN (`+ph+`) ORDER BY "SortOrder","Id"`), ids...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var linkID int
		var u string
		if err := rows.Scan(&linkID, &u); err != nil {
			rows.Close()
			return err
		}
		if it, ok := index[linkID]; ok {
			it.Urls = append(it.Urls, u)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	rows2, err := d.sql.Query(d.Rebind(`SELECT "LinkId","Url","Title" FROM "LinkSubLinks" WHERE "LinkId" IN (`+ph+`) ORDER BY "SortOrder","Id"`), ids...)
	if err != nil {
		return err
	}
	for rows2.Next() {
		var (
			linkID int
			u      string
			title  sql.NullString
		)
		if err := rows2.Scan(&linkID, &u, &title); err != nil {
			rows2.Close()
			return err
		}
		if it, ok := index[linkID]; ok {
			it.SubLinks = append(it.SubLinks, SubLinkDto{URL: u, Title: nullableString(title)})
		}
	}
	if err := rows2.Err(); err != nil {
		rows2.Close()
		return err
	}
	rows2.Close()

	rows3, err := d.sql.Query(d.Rebind(`SELECT lt."LinkId", tg."Name" FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id"=lt."TagId" WHERE lt."LinkId" IN (`+ph+`) ORDER BY tg."Name"`), ids...)
	if err != nil {
		return err
	}
	for rows3.Next() {
		var (
			linkID int
			name   string
		)
		if err := rows3.Scan(&linkID, &name); err != nil {
			rows3.Close()
			return err
		}
		if it, ok := index[linkID]; ok {
			it.Tags = append(it.Tags, name)
		}
	}
	if err := rows3.Err(); err != nil {
		rows3.Close()
		return err
	}
	rows3.Close()
	return nil
}

// resolveLibraryID falls back to the first available library when unset or invalid;
// returns nil when the specified library does not exist.
func (d *DB) resolveLibraryID(libraryID *int) (*int, error) {
	return d.resolveLibraryIDQ(d.sql, libraryID)
}

// resolveLibraryIDQ is the same as resolveLibraryID but callable inside a transaction.
//
// SQLite opens a single connection (see OpenDB) and a transaction holds it exclusively:
// calling d.sql.* inside tx would wait on an idle connection that can never be freed,
// deadlocking the request and the whole service. Every query inside a transaction must
// go through tx — this function exists for exactly that scenario.
func (d *DB) resolveLibraryIDQ(q dbQuerier, libraryID *int) (*int, error) {
	if libraryID != nil && *libraryID > 0 {
		var n int
		err := q.QueryRow(d.Rebind(`SELECT COUNT(*) FROM "PublishLibraries" WHERE "Id" = ? AND "IsDeleted" = `+d.False()), *libraryID).Scan(&n)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, nil
		}
		return libraryID, nil
	}
	var id sql.NullInt64
	err := q.QueryRow(`SELECT "Id" FROM "PublishLibraries" WHERE "IsDeleted" = ` + d.False() + ` ORDER BY "SortOrder","Id" LIMIT 1`).Scan(&id)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if !id.Valid {
		return nil, nil
	}
	v := int(id.Int64)
	return &v, nil
}

func (d *DB) maxSortOrder(libraryID int) (int, error) {
	var maxSort sql.NullInt64
	err := d.sql.QueryRow(d.Rebind(`SELECT MAX("SortOrder") FROM "Links" WHERE "LibraryId" = ?`), libraryID).Scan(&maxSort)
	if err != nil {
		return 0, err
	}
	if maxSort.Valid {
		return int(maxSort.Int64), nil
	}
	return 0, nil
}

// ensureTag fetches a tag by name, creating it when missing. The caller handles concurrent
// unique-index conflicts.
func (d *DB) ensureTag(name string) (int, error) {
	var id int
	err := d.sql.QueryRow(d.Rebind(`SELECT "Id" FROM "Tags" WHERE "Name" = ?`), name).Scan(&id)
	if err == nil {
		return id, nil
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	if d.pg {
		if err := d.sql.QueryRow(d.Rebind(`INSERT INTO "Tags" ("Name") VALUES (?) RETURNING "Id"`), name).Scan(&id); err == nil {
			return id, nil
		}
	} else {
		if res, err := d.sql.Exec(d.Rebind(`INSERT INTO "Tags" ("Name") VALUES (?)`), name); err == nil {
			if last, err2 := res.LastInsertId(); err2 == nil {
				return int(last), nil
			}
		}
	}
	// Race: someone else just inserted it; re-query
	if err := d.sql.QueryRow(d.Rebind(`SELECT "Id" FROM "Tags" WHERE "Name" = ?`), name).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}
