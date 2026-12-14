package main

import (
	"database/sql"
	"net/http"
	"strings"
)

// publicLibraries returns publish libraries visible to the given channel (shared by the client homepage and server-side rendering).
func (a *App) publicLibraries(channel string) ([]LibraryDto, error) {
	cond := `"IsDeleted" = ` + a.db.False() + ` AND "IsSiteHidden" = ` + a.db.False()
	if strings.EqualFold(channel, "client") {
		cond += ` AND "VisibleOnClient" = ` + a.db.True()
	} else {
		cond += ` AND "VisibleOnWeb" = ` + a.db.True()
	}
	rows, err := a.db.sql.Query(librarySelectSQL + ` WHERE ` + cond + ` ORDER BY "SortOrder","Id"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanLibraryRows(rows, nil)
}

// librarySelectSQL is the shared column list for library listings;
// scanLibraryRows is its matching scanner (counts nil => LinkCount 0).
const librarySelectSQL = `SELECT "Id","Name","Description","VisibleOnWeb","VisibleOnClient","IsSiteHidden","SortOrder","CreatedAt" FROM "PublishLibraries"`

func scanLibraryRows(rows *sql.Rows, counts map[int]int) ([]LibraryDto, error) {
	out := []LibraryDto{}
	for rows.Next() {
		var (
			id, sortOrder               int
			name                        string
			desc                        sql.NullString
			onWeb, onClient, siteHidden any
			createdAt                   any
		)
		if err := rows.Scan(&id, &name, &desc, &onWeb, &onClient, &siteHidden, &sortOrder, &createdAt); err != nil {
			return nil, err
		}
		out = append(out, LibraryDto{
			ID: id, Name: name, Description: nullableString(desc),
			VisibleOnWeb: scanBool(onWeb), VisibleOnClient: scanBool(onClient), SiteHidden: scanBool(siteHidden),
			SortOrder: sortOrder, LinkCount: counts[id], CreatedAt: isoTime(scanTime(createdAt)),
		})
	}
	return out, rows.Err()
}

// handlePublicLibraries GET /api/libraries?channel=web|client
func (a *App) handlePublicLibraries(w http.ResponseWriter, r *http.Request) {
	channel := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("channel")))
	out, err := a.publicLibraries(channel)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, out)
}

// handleAdminLibraries GET /api/admin/libraries (includes per-library link counts).
// Site-hidden libraries are excluded unless ?includeHidden=1 — only the
// manage-libraries dialog asks for them; every picker gets visible only.
func (a *App) handleAdminLibraries(w http.ResponseWriter, r *http.Request) {
	out, err := a.queryLibraries(r.URL.Query().Get("includeHidden") == "1")
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, out)
}

// handleCreateLibrary POST /api/admin/libraries
func (a *App) handleCreateLibrary(w http.ResponseWriter, r *http.Request) {
	var dto LibrarySaveRequest
	if err := decodeJSON(r, &dto, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(dto.Name)
	if name == "" {
		writeErr(w, http.StatusBadRequest, "发布库名称不能为空")
		return
	}
	if len([]rune(name)) > 100 {
		writeErr(w, http.StatusBadRequest, "名称不能超过 100 字")
		return
	}
	var exists int
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "PublishLibraries" WHERE "IsDeleted" = `+a.db.False()+` AND "Name" = ?`), name).Scan(&exists)
	if exists > 0 {
		writeErr(w, http.StatusBadRequest, "已存在同名发布库")
		return
	}
	var maxSort sql.NullInt64
	_ = a.db.sql.QueryRow(`SELECT MAX("SortOrder") FROM "PublishLibraries" WHERE "IsDeleted" = ` + a.db.False()).Scan(&maxSort)
	sortOrder := dto.SortOrder
	if sortOrder == 0 {
		sortOrder = int(maxSort.Int64) + 1
	}
	desc := dto.Description
	if desc != nil {
		trimmed := strings.TrimSpace(*desc)
		desc = &trimmed
	}
	siteHidden := dto.SiteHidden != nil && *dto.SiteHidden
	created := a.db.now()
	var id int
	if a.db.pg {
		err := a.db.sql.QueryRow(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","IsSiteHidden","SortOrder","IsDeleted","CreatedAt")
			VALUES (?,?,?,?,?,?,?,?) RETURNING "Id"`), name, nptr(desc), a.db.BoolValue(dto.VisibleOnWeb), a.db.BoolValue(dto.VisibleOnClient), a.db.BoolValue(siteHidden), sortOrder, a.db.BoolValue(false), created).Scan(&id)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
	} else {
		res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","IsSiteHidden","SortOrder","IsDeleted","CreatedAt")
			VALUES (?,?,?,?,?,?,?,?)`), name, nptr(desc), a.db.BoolValue(dto.VisibleOnWeb), a.db.BoolValue(dto.VisibleOnClient), a.db.BoolValue(siteHidden), sortOrder, a.db.BoolValue(false), created)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		last, _ := res.LastInsertId()
		id = int(last)
	}
	writeOK(w, LibraryDto{
		ID: id, Name: name, Description: desc, VisibleOnWeb: dto.VisibleOnWeb,
		VisibleOnClient: dto.VisibleOnClient, SiteHidden: siteHidden, SortOrder: sortOrder, LinkCount: 0, CreatedAt: isoTime(nowTime()),
	})
}

// handleUpdateLibrary PUT /api/admin/libraries/{id}
func (a *App) handleUpdateLibrary(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "发布库不存在")
		return
	}
	var dto LibrarySaveRequest
	if err := decodeJSON(r, &dto, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(dto.Name)
	if name == "" {
		writeErr(w, http.StatusBadRequest, "发布库名称不能为空")
		return
	}
	var target int
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "PublishLibraries" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()), id).Scan(&target)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if target == 0 {
		writeErr(w, http.StatusNotFound, "发布库不存在")
		return
	}
	var dup int
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "PublishLibraries" WHERE "IsDeleted" = `+a.db.False()+` AND "Id" <> ? AND "Name" = ?`), id, name).Scan(&dup)
	if dup > 0 {
		writeErr(w, http.StatusBadRequest, "已存在同名发布库")
		return
	}
	desc := dto.Description
	if desc != nil {
		trimmed := strings.TrimSpace(*desc)
		desc = &trimmed
	}
	sets := `"Name" = ?, "Description" = ?, "VisibleOnWeb" = ?, "VisibleOnClient" = ?`
	args := []any{name, nptr(desc), a.db.BoolValue(dto.VisibleOnWeb), a.db.BoolValue(dto.VisibleOnClient)}
	if dto.SiteHidden != nil {
		sets += `, "IsSiteHidden" = ?`
		args = append(args, a.db.BoolValue(*dto.SiteHidden))
	}
	if dto.SortOrder != 0 {
		sets += `, "SortOrder" = ?`
		args = append(args, dto.SortOrder)
	}
	args = append(args, id)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "PublishLibraries" SET `+sets+` WHERE "Id" = ?`), args...); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]string{"message": "已保存"})
}

// handleSetAllLibraryChannel POST /api/admin/libraries/channel
// Toggle visibility of "all publish libraries" on a given channel (web / client) to the same value in one shot.
// Only display switches are touched; names, ordering, and links are untouched, so a misclick can be reverted with one more click.
func (a *App) handleSetAllLibraryChannel(w http.ResponseWriter, r *http.Request) {
	var dto struct {
		Channel string `json:"channel"`
		Visible *bool  `json:"visible"`
	}
	if err := decodeJSON(r, &dto, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var col string
	switch strings.ToLower(strings.TrimSpace(dto.Channel)) {
	case "web":
		col = `"VisibleOnWeb"`
	case "client":
		col = `"VisibleOnClient"`
	default:
		writeErr(w, http.StatusBadRequest, "渠道参数无效（web / client）")
		return
	}
	if dto.Visible == nil {
		writeErr(w, http.StatusBadRequest, "缺少 visible 参数")
		return
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "PublishLibraries" SET `+col+` = ? WHERE "IsDeleted" = `+a.db.False()+` AND "IsSiteHidden" = `+a.db.False()), a.db.BoolValue(*dto.Visible))
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	n, _ := res.RowsAffected()
	msg := "已隐藏全部可见发布库"
	if *dto.Visible {
		msg = "已显示全部可见发布库"
	}
	writeOK(w, map[string]any{"message": msg, "count": n})
}

// handleReorderLibraries POST /api/admin/libraries/order
// Renumbers SortOrder as 1..n. A partial id list (visible libraries from
// the publish sidebar) fills the slots those ids originally occupied;
// unsubmitted (site-hidden) libraries keep their positions.
func (a *App) handleReorderLibraries(w http.ResponseWriter, r *http.Request) {
	var dto LibraryOrderRequest
	if err := decodeJSON(r, &dto, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(dto.IDs) == 0 {
		writeErr(w, http.StatusBadRequest, "顺序不能为空")
		return
	}
	// Partial orders are supported: the publish sidebar only sees visible
	// libraries and submits just those; they fill the SortOrder slots they
	// originally occupied while hidden libraries keep their positions. The
	// manage dialog submits the full list, which is the same code path.
	// Read and renumber in one transaction so the slot merge never runs
	// on a stale snapshot (concurrent create/delete/hide); PG locks the
	// library rows for the duration.
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	lock := ""
	if a.db.pg {
		lock = " FOR UPDATE"
	}
	rows, err := tx.Query(`SELECT "Id" FROM "PublishLibraries" WHERE "IsDeleted" = ` + a.db.False() + ` ORDER BY "SortOrder","Id"` + lock)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	var current []int
	active := map[int]bool{}
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		current = append(current, id)
		active[id] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeInternalErr(w, err)
		return
	}
	rows.Close()
	seen := map[int]bool{}
	for _, id := range dto.IDs {
		if !active[id] || seen[id] {
			writeErr(w, http.StatusBadRequest, "顺序参数不合法")
			return
		}
		seen[id] = true
	}
	next := 0
	merged := make([]int, len(current))
	for i, id := range current {
		if seen[id] {
			merged[i] = dto.IDs[next]
			next++
		} else {
			merged[i] = id
		}
	}

	for i, id := range merged {
		if _, err := tx.Exec(a.db.Rebind(`UPDATE "PublishLibraries" SET "SortOrder" = ? WHERE "Id" = ?`), i+1, id); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"message": "顺序已保存", "count": len(dto.IDs)})
}

// handleDeleteLibrary POST /api/admin/libraries/{id}/delete (password double-confirmation + cascading soft-delete of links)
func (a *App) handleDeleteLibrary(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "发布库不存在或已删除")
		return
	}
	claims := claimsFrom(r)
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "登录状态已失效，请重新登录")
		return
	}
	var req DeleteLibraryRequest
	_ = decodeJSON(r, &req, 1<<20)
	user, err := a.findUserByUsername(claims.UniqueName)
	if err != nil || user == nil {
		writeErr(w, http.StatusUnauthorized, "登录状态已失效，请重新登录")
		return
	}
	if strings.TrimSpace(req.Password) == "" || !a.verifyPassword(user, req.Password) {
		a.logf("删除发布库被拒绝：%s 密码校验未通过，库 Id=%d", claims.UniqueName, id)
		writeErr(w, http.StatusBadRequest, "密码错误，未执行删除")
		return
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	var name string
	err = tx.QueryRow(a.db.Rebind(`SELECT "Name" FROM "PublishLibraries" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()), id).Scan(&name)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "发布库不存在或已删除")
		return
	}
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	var remaining int
	_ = tx.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "PublishLibraries" WHERE "IsDeleted" = `+a.db.False()+` AND "Id" <> ?`), id).Scan(&remaining)
	if remaining == 0 {
		writeErr(w, http.StatusBadRequest, "至少保留一个发布库")
		return
	}

	res, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ? WHERE "LibraryId" = ? AND "IsDeleted" = `+a.db.False()), a.db.BoolValue(true), id)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	deletedLinks, _ := res.RowsAffected()
	if _, err := tx.Exec(a.db.Rebind(`UPDATE "PublishLibraries" SET "IsDeleted" = ? WHERE "Id" = ?`), a.db.BoolValue(true), id); err != nil {
		writeInternalErr(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.logf("发布库已删除：%s(Id=%d)，操作人 %s，连带软删除链接 %d 条", name, id, claims.UniqueName, deletedLinks)
	writeOK(w, map[string]any{"message": "已删除", "deletedLinks": deletedLinks})
}

// handleDeleteLibraryLegacy DELETE /api/admin/libraries/{id} (kept for notice only; performs no deletion)
func (a *App) handleDeleteLibraryLegacy(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusBadRequest, "删除发布库需密码验证，请刷新页面后重试")
}
