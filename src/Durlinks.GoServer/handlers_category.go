package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

type categoryKind struct {
	table   string
	linkCol string
	label   string
	plural  string
}

var categoryKinds = map[string]categoryKind{
	"group":    {table: "Groups", linkCol: "GroupName", label: "分组", plural: "groups"},
	"platform": {table: "Platforms", linkCol: "Platform", label: "平台", plural: "platforms"},
	"tag":      {table: "Tags", linkCol: "", label: "标签", plural: "tags"},
	"type":     {table: "LinkTypes", linkCol: "LinkType", label: "链接形式", plural: "types"},
}

// Multi-value fields (groups/platforms) are stored comma-separated, matching the
// atomic matching semantics in store.go.
// Single-value fields (type) and ID-linked fields (tag) don't use these helpers.
func isMultiValueCol(col string) bool { return col == "GroupName" || col == "Platform" }

// splitMultiValue splits a comma-separated multi-value field into a whitespace-trimmed atomic list.
func splitMultiValue(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// joinMultiValue reassembles into a comma-separated string (no spaces, consistent with store.go's LIKE '%,x,%' matching).
func joinMultiValue(parts []string) string { return strings.Join(parts, ",") }

// dbQuerier works with both *sql.DB and *sql.Tx.
type dbQuerier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// multiValueInUse checks whether a multi-value field contains a given atomic value (exact match wrapped in commas).
func (a *App) multiValueInUse(q dbQuerier, col, name string) (bool, error) {
	sql := a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE ` + a.db.concat(`','`, `"`+col+`"`, `','`) + ` ` + a.db.likeOp() + ` ? ESCAPE '\'`)
	var n int
	if err := q.QueryRow(sql, "%,"+escapeLike(name)+",%").Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// renameMultiValue atomically replaces old with new inside multi-value fields,
// splitting and reassembling row by row to avoid clobbering other values in the same string.
func (a *App) renameMultiValue(q dbQuerier, col, old, new string) error {
	rows, err := q.Query(a.db.Rebind(`SELECT "Id", "`+col+`" FROM "Links" WHERE `+
		a.db.concat(`','`, `"`+col+`"`, `','`)+` `+a.db.likeOp()+` ? ESCAPE '\'`), "%,"+escapeLike(old)+",%")
	if err != nil {
		return err
	}
	type update struct {
		id  int
		val string
	}
	var updates []update
	for rows.Next() {
		var id int
		var v sql.NullString
		if err := rows.Scan(&id, &v); err != nil {
			rows.Close()
			return err
		}
		if !v.Valid {
			continue
		}
		parts := splitMultiValue(v.String)
		changed := false
		for i, p := range parts {
			if p == old {
				parts[i] = new
				changed = true
			}
		}
		if changed {
			updates = append(updates, update{id, joinMultiValue(parts)})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, u := range updates {
		if _, err := q.Exec(a.db.Rebind(`UPDATE "Links" SET "`+col+`" = ? WHERE "Id" = ?`), u.val, u.id); err != nil {
			return err
		}
	}
	return nil
}

// handleCategories GET /api/admin/categories
func (a *App) handleCategories(w http.ResponseWriter, r *http.Request) {
	out := CategoryOptionsDto{Groups: []string{}, Platforms: []string{}, Tags: []string{}, LinkTypes: []string{}}
	load := func(table, orderBy string) []string {
		rows, err := a.db.sql.Query(`SELECT "Name" FROM "` + table + `" ORDER BY ` + orderBy)
		if err != nil {
			return []string{}
		}
		defer rows.Close()
		items := []string{}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err == nil {
				items = append(items, n)
			}
		}
		return items
	}
	out.Groups = load("Groups", `"Name"`)
	out.Platforms = load("Platforms", `"Name"`)
	out.Tags = load("Tags", `"Name"`)
	out.LinkTypes = load("LinkTypes", `"Id"`)
	writeOK(w, out)
}

func normalizeCategoryName(v *string) (string, bool) {
	if v == nil {
		return "", false
	}
	name := strings.TrimSpace(*v)
	if name == "" || len([]rune(name)) > 200 {
		return "", false
	}
	// Groups/platforms are multi-value fields separated by commas; a comma inside a
	// name would make `','||col||',' LIKE '%,name,%'` never match, and renaming
	// would split it into two items.
	if strings.ContainsRune(name, ',') {
		return "", false
	}
	return name, true
}

func (a *App) categoryExists(kind, name string) bool {
	k, ok := categoryKinds[strings.ToLower(kind)]
	if !ok {
		return false
	}
	var n int
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "`+k.table+`" WHERE "Name" = ?`), name).Scan(&n)
	return n > 0
}

// handleCreateCategory POST /api/admin/categories/{kind}
func (a *App) handleCreateCategory(w http.ResponseWriter, r *http.Request) {
	kind := strings.ToLower(r.PathValue("kind"))
	k, ok := categoryKinds[kind]
	if !ok {
		writeErr(w, http.StatusBadRequest, "类别必须是 group、platform、tag 或 type")
		return
	}
	var req CategoryNameRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name, valid := normalizeCategoryName(req.Name)
	if !valid {
		writeErr(w, http.StatusBadRequest, "名称不能为空、不能超过 200 个字符，也不能包含英文逗号")
		return
	}
	if a.categoryExists(kind, name) {
		writeErr(w, http.StatusConflict, "该名称已存在")
		return
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "`+k.table+`" ("Name") VALUES (?)`), name); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]string{"name": name})
}

// handleRenameCategory PUT /api/admin/categories/{kind}
func (a *App) handleRenameCategory(w http.ResponseWriter, r *http.Request) {
	kind := strings.ToLower(r.PathValue("kind"))
	k, ok := categoryKinds[kind]
	if !ok {
		writeErr(w, http.StatusBadRequest, "类别必须是 group、platform、tag 或 type")
		return
	}
	var req CategoryRenameRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	oldName, ok1 := normalizeCategoryName(req.OldName)
	newName, ok2 := normalizeCategoryName(req.NewName)
	if !ok1 || !ok2 {
		writeErr(w, http.StatusBadRequest, "名称不能为空、不能超过 200 个字符，也不能包含英文逗号")
		return
	}
	if oldName == newName {
		writeOK(w, map[string]string{"name": newName})
		return
	}
	if a.categoryExists(kind, newName) {
		writeErr(w, http.StatusConflict, "目标名称已存在")
		return
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	res, err := tx.Exec(a.db.Rebind(`UPDATE "`+k.table+`" SET "Name" = ? WHERE "Name" = ?`), newName, oldName)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusNotFound, "项目不存在")
		return
	}
	if k.linkCol != "" {
		if isMultiValueCol(k.linkCol) {
			// Multi-value field: split and replace atomically, so combined values like "音乐,电影" aren't missed
			if err := a.renameMultiValue(tx, k.linkCol, oldName, newName); err != nil {
				writeInternalErr(w, err)
				return
			}
		} else {
			// Single-value field (LinkType): exact replacement
			if _, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "`+k.linkCol+`" = ? WHERE "`+k.linkCol+`" = ?`), newName, oldName); err != nil {
				writeInternalErr(w, err)
				return
			}
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]string{"name": newName})
}

// handleDeleteCategory DELETE /api/admin/categories/{kind}?name=[&force=1]
//
// Groups / platforms / link types are free text on links; dictionary entries are
// just dropdown candidates: reject deletion while still in use.
// Tags are a real foreign-key relationship; deleting removes tags from links, so
// it's a two-step flow:
//   - Without force and still in use: return 409 + inUse count; the frontend shows a confirmation;
//   - With force: delete LinkTags first, then the tag (irreversible).
func (a *App) handleDeleteCategory(w http.ResponseWriter, r *http.Request) {
	kind := strings.ToLower(r.PathValue("kind"))
	k, ok := categoryKinds[kind]
	if !ok {
		writeErr(w, http.StatusBadRequest, "类别必须是 group、platform、tag 或 type")
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		writeErr(w, http.StatusBadRequest, "名称无效")
		return
	}
	if !a.categoryExists(kind, name) {
		writeErr(w, http.StatusNotFound, "项目不存在")
		return
	}
	force := r.URL.Query().Get("force") == "1"

	if k.linkCol != "" {
		used := false
		if isMultiValueCol(k.linkCol) {
			var err error
			used, err = a.multiValueInUse(a.db.sql, k.linkCol, name)
			if err != nil {
				writeInternalErr(w, err)
				return
			}
		} else {
			var n int
			if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "`+k.linkCol+`" = ?`), name).Scan(&n); err != nil {
				writeInternalErr(w, err)
				return
			}
			used = n > 0
		}
		if used {
			writeErr(w, http.StatusConflict, "该"+k.label+"仍被链接使用，请先调整链接"+k.label)
			return
		}
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	if kind == "tag" {
		var tagID int
		if err := tx.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Tags" WHERE "Name" = ?`), name).Scan(&tagID); err != nil {
			if err == sql.ErrNoRows {
				writeErr(w, http.StatusNotFound, "项目不存在")
				return
			}
			writeInternalErr(w, err)
			return
		}
		var used int
		if err := tx.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "LinkTags" WHERE "TagId" = ?`), tagID).Scan(&used); err != nil {
			writeInternalErr(w, err)
			return
		}
		if used > 0 && !force {
			// Let the frontend show a second confirmation with the remaining count, not just a bare 409
			writeJSON(w, http.StatusConflict, map[string]any{
				"message": "该标签仍被 " + itoa(used) + " 条链接使用",
				"inUse":   used,
			})
			return
		}
		// Unlinking and tag deletion must share one transaction: a mid-way failure
		// must not leave "tag present, associations all gone".
		if used > 0 {
			if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "LinkTags" WHERE "TagId" = ?`), tagID); err != nil {
				writeInternalErr(w, err)
				return
			}
		}
		if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "Tags" WHERE "Id" = ?`), tagID); err != nil {
			writeInternalErr(w, err)
			return
		}
	} else {
		if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "`+k.table+`" WHERE "Name" = ?`), name); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleBatchDeleteCategories POST /api/admin/categories/{kind}/batch-delete
func (a *App) handleBatchDeleteCategories(w http.ResponseWriter, r *http.Request) {
	kind := strings.ToLower(r.PathValue("kind"))
	k, ok := categoryKinds[kind]
	if !ok {
		writeErr(w, http.StatusBadRequest, "类别必须是 group、platform、tag 或 type")
		return
	}
	var req CategoryBatchDeleteRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	seen := map[string]bool{}
	var names []string
	for _, raw := range req.Names {
		name := strings.TrimSpace(raw)
		if name == "" || len([]rune(name)) > 200 || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	if len(names) == 0 {
		writeErr(w, http.StatusBadRequest, "未选择有效项目")
		return
	}
	if len(names) > maxBatchIDs {
		names = names[:maxBatchIDs]
	}

	result := CategoryBatchDeleteResult{Deleted: []string{}, Skipped: []string{}}
	if kind == "tag" {
		// Batch deletion also follows "skip if in use": that's the semantics stated in the confirm dialog.
		// For forced deletion, go one-by-one through the two-step flow (?force=1), so one
		// misclick can't wipe tags from dozens of links.
		ph := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
		args := strArgs(names)
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT t."Id", t."Name", COUNT(lt."LinkId")
			FROM "Tags" t LEFT JOIN "LinkTags" lt ON lt."TagId" = t."Id"
			WHERE t."Name" IN (`+ph+`) GROUP BY t."Id", t."Name"`), args...)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		type pair struct {
			id   int
			name string
			used int
		}
		var pairs []pair
		for rows.Next() {
			var p pair
			if err := rows.Scan(&p.id, &p.name, &p.used); err != nil {
				rows.Close()
				writeInternalErr(w, err)
				return
			}
			pairs = append(pairs, p)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		rows.Close()
		for _, p := range pairs {
			if p.used > 0 {
				result.Skipped = append(result.Skipped, p.name)
				continue
			}
			// Same atomicity as single deletion: associations and the tag are deleted together or not at all.
			tx, err := a.db.sql.Begin()
			if err != nil {
				result.Skipped = append(result.Skipped, p.name)
				continue
			}
			if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "LinkTags" WHERE "TagId" = ?`), p.id); err != nil {
				_ = tx.Rollback()
				result.Skipped = append(result.Skipped, p.name)
				continue
			}
			if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "Tags" WHERE "Id" = ?`), p.id); err != nil {
				_ = tx.Rollback()
				result.Skipped = append(result.Skipped, p.name)
				continue
			}
			if err := tx.Commit(); err != nil {
				result.Skipped = append(result.Skipped, p.name)
				continue
			}
			result.Deleted = append(result.Deleted, p.name)
		}
		sort.Strings(result.Deleted)
		sort.Strings(result.Skipped)
		// Fill in only names that were neither deleted nor recorded as skipped (nonexistent
		// items); otherwise "in use" would be counted both above and here, showing duplicates in the frontend.
		for _, n := range names {
			if containsString(result.Deleted, n) || containsString(result.Skipped, n) {
				continue
			}
			result.Skipped = append(result.Skipped, n)
		}
		sort.Strings(result.Skipped)
		writeOK(w, result)
		return
	}

	// group/platform/type: skip those still referenced by links
	used := map[string]bool{}
	if isMultiValueCol(k.linkCol) {
		// Multi-value field: atomic matching, so "音乐" inside "音乐,电影" isn't missed
		for _, name := range names {
			inUse, err := a.multiValueInUse(a.db.sql, k.linkCol, name)
			if err != nil {
				writeInternalErr(w, err)
				return
			}
			if inUse {
				used[name] = true
			}
		}
	} else {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT DISTINCT "`+k.linkCol+`" FROM "Links" WHERE "`+k.linkCol+`" IN (`+ph+`)`), strArgs(names)...)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		for rows.Next() {
			var v sql.NullString
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				writeInternalErr(w, err)
				return
			}
			if v.Valid {
				used[v.String] = true
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		rows.Close()
	}
	for _, name := range names {
		if used[name] {
			result.Skipped = append(result.Skipped, name)
			continue
		}
		res, err := a.db.sql.Exec(a.db.Rebind(`DELETE FROM "`+k.table+`" WHERE "Name" = ?`), name)
		if err != nil {
			result.Skipped = append(result.Skipped, name)
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 {
			result.Deleted = append(result.Deleted, name)
		} else {
			result.Skipped = append(result.Skipped, name)
		}
	}
	writeOK(w, result)
}

func strArgs(items []string) []any {
	out := make([]any, len(items))
	for i, v := range items {
		out[i] = v
	}
	return out
}

// handleNormalizeTags POST /api/admin/categories/tags/normalize
// Tidy historical tags: converge synonyms to one canonical name, delete noise tags and migrate their associations.
func (a *App) handleNormalizeTags(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "仅支持 POST")
		return
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT "Id", "Name" FROM "Tags" ORDER BY "Id"`)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	type tagRecord struct {
		id   int
		name string
	}
	var tags []tagRecord
	for rows.Next() {
		var t tagRecord
		if err := rows.Scan(&t.id, &t.name); err != nil {
			rows.Close()
			writeInternalErr(w, err)
			return
		}
		tags = append(tags, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}

	renamed, merged, removed := 0, 0, 0
	for _, t := range tags {
		norm := normalizeExistingTag(t.name)
		if norm == "" {
			if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "LinkTags" WHERE "TagId" = ?`), t.id); err != nil {
				writeInternalErr(w, err)
				return
			}
			if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "Tags" WHERE "Id" = ?`), t.id); err != nil {
				writeInternalErr(w, err)
				return
			}
			removed++
			continue
		}
		if norm == t.name {
			continue
		}

		var targetID int
		err := tx.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Tags" WHERE LOWER("Name") = LOWER(?) AND "Id" <> ? LIMIT 1`), norm, t.id).Scan(&targetID)
		if err != nil && err != sql.ErrNoRows {
			writeInternalErr(w, err)
			return
		}
		if targetID == 0 {
			if _, err := tx.Exec(a.db.Rebind(`UPDATE "Tags" SET "Name" = ? WHERE "Id" = ?`), norm, t.id); err != nil {
				writeInternalErr(w, err)
				return
			}
			renamed++
			continue
		}

		linkRows, err := tx.Query(a.db.Rebind(`SELECT "LinkId" FROM "LinkTags" WHERE "TagId" = ?`), t.id)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		var linkIDs []int
		for linkRows.Next() {
			var linkID int
			if err := linkRows.Scan(&linkID); err != nil {
				linkRows.Close()
				writeInternalErr(w, err)
				return
			}
			linkIDs = append(linkIDs, linkID)
		}
		linkRows.Close()
		if err := linkRows.Err(); err != nil {
			writeInternalErr(w, err)
			return
		}

		for _, linkID := range linkIDs {
			var exists int
			err := tx.QueryRow(a.db.Rebind(`SELECT 1 FROM "LinkTags" WHERE "LinkId" = ? AND "TagId" = ? LIMIT 1`), linkID, targetID).Scan(&exists)
			if err == sql.ErrNoRows {
				if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkTags" ("LinkId", "TagId") VALUES (?, ?)`), linkID, targetID); err != nil {
					writeInternalErr(w, err)
					return
				}
			} else if err != nil {
				writeInternalErr(w, err)
				return
			}
		}
		if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "LinkTags" WHERE "TagId" = ?`), t.id); err != nil {
			writeInternalErr(w, err)
			return
		}
		if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "Tags" WHERE "Id" = ?`), t.id); err != nil {
			writeInternalErr(w, err)
			return
		}
		merged++
	}

	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{
		"ok":      true,
		"renamed": renamed,
		"merged":  merged,
		"removed": removed,
		"message": fmt.Sprintf("整理完成：规范 %d 项，合并 %d 项，删除 %d 项", renamed, merged, removed),
	})
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
