package main

import (
	"database/sql"
	"net/http"
	"strings"
	"unicode/utf8"
)

// Library field caps, shared by create/update and the backup-package
// restore (libraries.json): a library the package path may recreate must
// be one the admin API would accept, and vice versa.
const (
	maxLibraryNameRunes = 100
	maxLibraryDescRunes = 10000
)

// libraryFieldError validates a trimmed library name/description pair
// against the caps, returning the user-facing message ("" = valid).
func libraryFieldError(name string, desc *string) string {
	if utf8.RuneCountInString(name) > maxLibraryNameRunes {
		return "名称不能超过 100 字"
	}
	if desc != nil && utf8.RuneCountInString(strings.TrimSpace(*desc)) > maxLibraryDescRunes {
		return "描述不能超过 10000 字"
	}
	return ""
}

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
	// Same maintenance refusal as /api/links: the public library
	// list closes with the site (admin library endpoints are
	// unaffected — maintenance never locks the console).
	if a.loadFrontControls().MaintenanceEnabled {
		writeErr(w, http.StatusServiceUnavailable, tr(a.apiLang(r), "apiMaintGeneric"))
		return
	}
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
	if msg := libraryFieldError(name, dto.Description); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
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
	a.auditLog(r, auditLibraryCreate, "library", auditID(id), "新建发布库 "+name+auditDetailf("（全站隐藏=%v）", siteHidden))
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
	if msg := libraryFieldError(name, dto.Description); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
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
	libAction := auditLibraryUpdate
	libDetail := "编辑发布库 " + name
	if dto.SiteHidden != nil {
		libAction = auditLibraryHide
		libDetail = auditDetailf("发布库 %s 全站隐藏=%v", name, *dto.SiteHidden)
	}
	a.auditLog(r, libAction, "library", auditID(id), libDetail)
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
	a.auditLog(r, auditLibraryChannel, "library", "", auditDetailf("全部发布库渠道 %s 可见=%v，影响 %d 个", dto.Channel, *dto.Visible, n))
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
	a.auditLog(r, auditLibraryReorder, "library", "", auditDetailf("发布库重排 %d 个", len(dto.IDs)))
	writeOK(w, map[string]any{"message": "顺序已保存", "count": len(dto.IDs)})
}

// deleteLibraryAdvisoryKey serializes library deletions on PostgreSQL.
// Negative on purpose: the per-IP submission keys (advisoryLockKey) are
// crc32 values in [0, 2^32), so this can never collide with one.
const deleteLibraryAdvisoryKey = -0x4455524C // "DURL"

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
	if err := a.lockLinkWriteOrder(tx); err != nil {
		writeInternalErr(w, err)
		return
	}
	// Serialize deletions before the "at least one library" count:
	// locking only the target row let two concurrent deletes of the
	// last two libraries each count the other as remaining and both
	// commit, leaving zero. The advisory lock is taken after the
	// Links/LinkTags table locks and before any library/link row lock
	// (the established order), and only deleters take this key — a
	// waiting deleter holds nothing but self-compatible ROW EXCLUSIVE
	// table locks, so it can never be part of a lock cycle with the
	// holder. SQLite serializes on its single connection instead.
	if a.db.pg {
		if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, deleteLibraryAdvisoryKey); err != nil {
			writeInternalErr(w, err)
			return
		}
	}

	var name string
	libQuery := `SELECT "Name" FROM "PublishLibraries" WHERE "Id" = ? AND "IsDeleted" = ` + a.db.False()
	if a.db.pg {
		libQuery += ` FOR UPDATE`
	}
	err = tx.QueryRow(a.db.Rebind(libQuery), id).Scan(&name)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "发布库不存在或已删除")
		return
	}
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	// Counted under the advisory lock above, so a concurrent delete of
	// another library has either committed (and is excluded here) or
	// not started counting yet.
	var remaining int
	if err := tx.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "PublishLibraries" WHERE "IsDeleted" = `+a.db.False()+` AND "Id" <> ?`), id).Scan(&remaining); err != nil {
		writeInternalErr(w, err)
		return
	}
	if remaining == 0 {
		writeErr(w, http.StatusBadRequest, "至少保留一个发布库")
		return
	}

	// Pending submissions targeting this library are rejected in the
	// same transaction and their batches recalculated: soft-deleting
	// them while still SubmissionState=pending would leave the batch
	// pending forever (nothing left to review, status never settles).
	pendingRows, err := tx.Query(a.db.Rebind(`SELECT DISTINCT "SubmissionId" FROM "Links"
		WHERE "LibraryId" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()+` AND "SubmissionId" IS NOT NULL`), id, SubmissionPending)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	var batchIDs []int
	for pendingRows.Next() {
		var batchID int
		if err := pendingRows.Scan(&batchID); err != nil {
			pendingRows.Close()
			writeInternalErr(w, err)
			return
		}
		batchIDs = append(batchIDs, batchID)
	}
	pendingRows.Close()
	if err := pendingRows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}
	rejRes, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ?, "IsHidden" = ?, "SubmissionState" = ?,
		"AiRecogJson" = '', "AiRecogAt" = NULL
		WHERE "LibraryId" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()),
		a.db.BoolValue(true), a.db.BoolValue(true), SubmissionRejected, id, SubmissionPending)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	rejectedPending, _ := rejRes.RowsAffected()
	for _, batchID := range batchIDs {
		if err := a.syncBatchStatusQ(tx, batchID); err != nil {
			writeInternalErr(w, err)
			return
		}
	}

	res, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ? WHERE "LibraryId" = ? AND "IsDeleted" = `+a.db.False()), a.db.BoolValue(true), id)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	deletedLinks, _ := res.RowsAffected()
	deletedLinks += rejectedPending
	// Recognition tasks that have not been imported yet lose their
	// target with the library: null it in the same transaction so the
	// task stays visible and re-targetable (NULL-library tasks are
	// site-visible and follow the default-library assignment) instead
	// of pointing at a deleted library that import would reject.
	// Imported tasks keep their historical target.
	taskRes, err := tx.Exec(a.db.Rebind(`UPDATE "ImportTasks" SET "LibraryId" = NULL WHERE "LibraryId" = ? AND "Status" <> ?`), id, taskImported)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	retargetedTasks, _ := taskRes.RowsAffected()
	if _, err := tx.Exec(a.db.Rebind(`UPDATE "PublishLibraries" SET "IsDeleted" = ? WHERE "Id" = ?`), a.db.BoolValue(true), id); err != nil {
		writeInternalErr(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.logf("发布库已删除：%s(Id=%d)，操作人 %s，连带软删除链接 %d 条（其中待审核投稿拒绝 %d 条），未导入识别任务 %d 个已解除目标库", name, id, claims.UniqueName, deletedLinks, rejectedPending, retargetedTasks)
	a.auditLog(r, auditLibraryDelete, "library", auditID(id), auditDetailf("删除发布库 %s，连带删除链接 %d 条", name, deletedLinks))
	writeOK(w, map[string]any{"message": "已删除", "deletedLinks": deletedLinks, "rejectedPending": rejectedPending, "retargetedTasks": retargetedTasks})
}

// handleDeleteLibraryLegacy DELETE /api/admin/libraries/{id} (kept for notice only; performs no deletion)
func (a *App) handleDeleteLibraryLegacy(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusBadRequest, "删除发布库需密码验证，请刷新页面后重试")
}
