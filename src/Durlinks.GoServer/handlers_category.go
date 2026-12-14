package main

import (
	"database/sql"
	"fmt"
	"log"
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

// categoryDictionaryNames lists one kind's dictionary entries in display
// order (link types keep their seeded Id order, the rest sort by name) —
// the same order handleCategories has always returned.
func (a *App) categoryDictionaryNames(kind string) ([]string, error) {
	k, ok := categoryKinds[strings.ToLower(kind)]
	if !ok {
		return nil, fmt.Errorf("unknown category kind %q", kind)
	}
	orderBy := `"Name"`
	if strings.ToLower(kind) == "type" {
		orderBy = `"Id"`
	}
	rows, err := a.db.sql.Query(`SELECT "Name" FROM "` + k.table + `" ORDER BY ` + orderBy)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		items = append(items, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// handleCategories GET /api/admin/categories
func (a *App) handleCategories(w http.ResponseWriter, r *http.Request) {
	out := CategoryOptionsDto{Groups: []string{}, Platforms: []string{}, Tags: []string{}, LinkTypes: []string{}}
	load := func(kind string) []string {
		items, err := a.categoryDictionaryNames(kind)
		if err != nil {
			return []string{}
		}
		return items
	}
	out.Groups = load("group")
	out.Platforms = load("platform")
	out.Tags = load("tag")
	out.LinkTypes = load("type")
	writeOK(w, out)
}

// handleEmptyCategories GET /api/admin/categories/{kind}/empty
//
// Lists dictionary entries referenced by zero undeleted links. The counting
// scope is categoryLinkCounts' rule (all undeleted links, whole-site hidden
// libraries included), so an item used only inside a hidden library is not
// reported empty and cannot be cleaned up by mistake. Deletion itself goes
// through batch-delete, which rechecks usage at delete time.
func (a *App) handleEmptyCategories(w http.ResponseWriter, r *http.Request) {
	kind := strings.ToLower(r.PathValue("kind"))
	k, ok := categoryKinds[kind]
	if !ok {
		writeErr(w, http.StatusBadRequest, "类别必须是 group、platform、tag 或 type")
		return
	}
	names, err := a.categoryDictionaryNames(kind)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	counts, err := a.categoryLinkCounts(kind)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	empty := []string{}
	for _, name := range names {
		if categoryUsageCount(counts, name) == 0 {
			empty = append(empty, name)
		}
	}
	writeOK(w, CategoryEmptyResult{
		Kind:       kind,
		Label:      k.label,
		Total:      len(names),
		Empty:      empty,
		EmptyCount: len(empty),
	})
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
	return a.categoryExistsQ(a.db.sql, kind, name)
}

// categoryExistsQ is the transaction-aware form of categoryExists: callers
// that already hold a tx pass it so the check and the write see one snapshot.
func (a *App) categoryExistsQ(q dbQuerier, kind, name string) bool {
	k, ok := categoryKinds[strings.ToLower(kind)]
	if !ok {
		return false
	}
	var n int
	_ = q.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "`+k.table+`" WHERE "Name" = ?`), name).Scan(&n)
	return n > 0
}

// categoryFoldConflict finds a dictionary entry whose name differs from `name`
// only by case (strings.EqualFold — SQLite LOWER only folds ASCII, so the
// comparison is done in Go). `exclude` skips one exact name (the item being
// renamed). Returns the conflicting name, or "" when there is none.
func (a *App) categoryFoldConflict(kind, name, exclude string) (string, bool) {
	k, ok := categoryKinds[strings.ToLower(kind)]
	if !ok {
		return "", false
	}
	rows, err := a.db.sql.Query(`SELECT "Name" FROM "` + k.table + `"`)
	if err != nil {
		return "", false
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			continue
		}
		if n != exclude && strings.EqualFold(n, name) {
			return n, true
		}
	}
	return "", false
}

// findFoldEntry returns the id and name of the dictionary entry that differs
// from name only by case (strings.EqualFold — SQLite LOWER only folds ASCII,
// so the comparison is done in Go). excludeID skips one row (0 = no
// exclusion). Returns id 0 when there is no such entry. The table name comes
// from internal constants only and is never user input.
func findFoldEntry(q dbQuerier, table, name string, excludeID int) (int, string, error) {
	rows, err := q.Query(`SELECT "Id", "Name" FROM "` + table + `"`)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var n string
		if err := rows.Scan(&id, &n); err != nil {
			continue
		}
		if id != excludeID && strings.EqualFold(n, name) {
			return id, n, nil
		}
	}
	return 0, "", rows.Err()
}

// containsFold reports whether list already holds v under strings.EqualFold.
// It is the in-memory counterpart of findFoldEntry: the same "same name
// ignoring case" rule, so in-memory dedup and DB lookups cannot disagree on
// non-ASCII folding the way a strings.ToLower map key would (e.g. U+0130:
// ToLower("İ") = "i" while EqualFold("İ", "i") is false, so a ToLower key
// would merge two names EqualFold keeps apart).
func containsFold(list []string, v string) bool {
	for _, s := range list {
		if strings.EqualFold(s, v) {
			return true
		}
	}
	return false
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
	if clash, found := a.categoryFoldConflict(kind, name, ""); found {
		writeErr(w, http.StatusConflict, "已存在仅大小写不同的名称「"+clash+"」")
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
	if clash, found := a.categoryFoldConflict(kind, newName, oldName); found {
		writeErr(w, http.StatusConflict, "已存在仅大小写不同的名称「"+clash+"」，请用合并功能处理")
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

// lockCategoryDeleteTx serializes a category deletion against concurrent
// link writes: PostgreSQL takes SHARE ROW EXCLUSIVE table locks (blocks
// INSERT/UPDATE/DELETE on those tables, allows reads) in a fixed order —
// Links, then LinkTags, then the dictionary — so the usage count and the
// DELETE in the same transaction see one state. SQLite needs no statement:
// its single pooled connection means the open transaction already excludes
// every other writer in this process.
func (a *App) lockCategoryDeleteTx(tx *sql.Tx, kind string, k categoryKind) error {
	if !a.db.pg {
		return nil
	}
	tables := []string{"Links"}
	if kind == "tag" {
		tables = append(tables, "LinkTags")
	}
	tables = append(tables, k.table)
	for _, table := range tables {
		if _, err := tx.Exec(`LOCK TABLE "` + table + `" IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
	}
	return nil
}

// handleDeleteCategory DELETE /api/admin/categories/{kind}?name=[&force=1]
//
// Groups / platforms / link types are free text on links; dictionary entries are
// just dropdown candidates: reject deletion while still in use.
// "In use" is categoryLinkCounts' scope: undeleted links only, whole-site
// hidden libraries included — the same rule empty-item detection reports.
// The count and the DELETE share one transaction under table locks, so a
// link created concurrently cannot slip between check and delete.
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
	rawName := r.URL.Query().Get("name")
	if rawName == "" {
		writeErr(w, http.StatusBadRequest, "名称无效")
		return
	}
	force := r.URL.Query().Get("force") == "1"

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	if err := a.lockCategoryDeleteTx(tx, kind, k); err != nil {
		writeInternalErr(w, err)
		return
	}

	// Prefer the exact spelling when it exists (a legacy dirty row such as
	// " Web " deletes itself, not the clean row); otherwise resolve
	// case-insensitively like create/rename/merge, so deleting "web"
	// removes the "Web" entry.
	name := rawName
	if !a.categoryExistsQ(tx, kind, name) {
		trimmed := strings.TrimSpace(rawName)
		if trimmed == "" {
			writeErr(w, http.StatusBadRequest, "名称无效")
			return
		}
		if _, existing, err := findFoldEntry(tx, k.table, trimmed, 0); err != nil {
			writeInternalErr(w, err)
			return
		} else if existing == "" {
			writeErr(w, http.StatusNotFound, "项目不存在")
			return
		} else {
			name = existing
		}
	}

	counts, err := a.categoryLinkCountsQ(tx, kind)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	used := categoryUsageCount(counts, name)
	if used > 0 && !(kind == "tag" && force) {
		if kind == "tag" {
			// Let the frontend show a second confirmation with the remaining count, not just a bare 409
			writeJSON(w, http.StatusConflict, map[string]any{
				"message": "该标签仍被 " + itoa(used) + " 条链接使用",
				"inUse":   used,
			})
		} else {
			writeErr(w, http.StatusConflict, "该"+k.label+"仍被链接使用，请先调整链接"+k.label)
		}
		return
	}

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
		// Unlinking and tag deletion must share one transaction: a mid-way failure
		// must not leave "tag present, associations all gone". All associations
		// go, including soft-deleted links', so none are orphaned. PendingTags
		// snapshots are submission data and stay; approval recreates the tag.
		if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "LinkTags" WHERE "TagId" = ?`), tagID); err != nil {
			writeInternalErr(w, err)
			return
		}
		if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "Tags" WHERE "Id" = ?`), tagID); err != nil {
			writeInternalErr(w, err)
			return
		}
	} else {
		res, err := tx.Exec(a.db.Rebind(`DELETE FROM "`+k.table+`" WHERE "Name" = ?`), name)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeErr(w, http.StatusNotFound, "项目不存在")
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
//
// Names are exact dictionary spellings (empty-item detection returns them
// verbatim): no trimming and no length filter, so legacy dirty rows —
// padded, over-long or empty names — delete exactly the row named instead
// of a clean namesake or nothing at all. Usage is rechecked inside the
// delete transaction under table locks, under the same undeleted-link
// scope empty detection reports: an item that became used after the scan
// (or was never empty) is skipped, never deleted. A database error rolls
// the whole chunk back and fails the request rather than masquerading as
// "skipped".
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
	for _, name := range req.Names {
		if seen[name] {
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
		writeErr(w, http.StatusBadRequest, "一次最多删除 1000 项")
		return
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	if err := a.lockCategoryDeleteTx(tx, kind, k); err != nil {
		writeInternalErr(w, err)
		return
	}
	counts, err := a.categoryLinkCountsQ(tx, kind)
	if err != nil {
		writeInternalErr(w, err)
		return
	}

	result := CategoryBatchDeleteResult{Deleted: []string{}, Skipped: []string{}}
	fail := func(err error) {
		log.Printf("批量删除分类 %s 失败，整批回滚: %v", kind, err)
		writeInternalErr(w, err)
	}
	if kind == "tag" {
		// Batch deletion also follows "skip if in use": that's the semantics stated in the confirm dialog.
		// For forced deletion, go one-by-one through the two-step flow (?force=1), so one
		// misclick can't wipe tags from dozens of links.
		ph := placeholders(len(names))
		rows, err := tx.Query(a.db.Rebind(`SELECT t."Id", t."Name"
			FROM "Tags" t WHERE t."Name" IN (`+ph+`)`), strArgs(names)...)
		if err != nil {
			fail(err)
			return
		}
		ids := map[string]int{}
		for rows.Next() {
			var id int
			var name string
			if err := rows.Scan(&id, &name); err != nil {
				rows.Close()
				fail(err)
				return
			}
			ids[name] = id
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			fail(err)
			return
		}
		rows.Close()
		for _, name := range names {
			id, exists := ids[name]
			if !exists || categoryUsageCount(counts, name) > 0 {
				result.Skipped = append(result.Skipped, name)
				continue
			}
			// Associations and the tag are deleted together or not at all;
			// all associations go, including soft-deleted links'.
			if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "LinkTags" WHERE "TagId" = ?`), id); err != nil {
				fail(err)
				return
			}
			res, err := tx.Exec(a.db.Rebind(`DELETE FROM "Tags" WHERE "Id" = ?`), id)
			if err != nil {
				fail(err)
				return
			}
			if n, _ := res.RowsAffected(); n > 0 {
				result.Deleted = append(result.Deleted, name)
			} else {
				result.Skipped = append(result.Skipped, name)
			}
		}
	} else {
		for _, name := range names {
			if categoryUsageCount(counts, name) > 0 {
				result.Skipped = append(result.Skipped, name)
				continue
			}
			res, err := tx.Exec(a.db.Rebind(`DELETE FROM "`+k.table+`" WHERE "Name" = ?`), name)
			if err != nil {
				fail(err)
				return
			}
			if n, _ := res.RowsAffected(); n > 0 {
				result.Deleted = append(result.Deleted, name)
			} else {
				result.Skipped = append(result.Skipped, name)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		fail(err)
		return
	}
	sort.Strings(result.Deleted)
	sort.Strings(result.Skipped)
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

		// EqualFold in Go: SQLite LOWER only folds ASCII, so a SQL LOWER
		// comparison would miss non-ASCII case variants of the target name.
		targetID, _, err := findFoldEntry(tx, "Tags", norm, t.id)
		if err != nil {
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

// handleMergeCategory POST /api/admin/categories/{kind}/merge
// {to, sources[]}: migrate every source's links to `to`, then delete the sources.
// A single `from` is still accepted as a one-element sources list. All sources
// merge inside one transaction, so the batch is atomic.
func (a *App) handleMergeCategory(w http.ResponseWriter, r *http.Request) {
	kind := strings.ToLower(r.PathValue("kind"))
	if _, ok := categoryKinds[kind]; !ok {
		writeErr(w, http.StatusBadRequest, "类别必须是 group、platform、tag 或 type")
		return
	}
	var req CategoryMergeRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	to, ok := normalizeCategoryName(req.To)
	if !ok {
		writeErr(w, http.StatusBadRequest, "名称不能为空、不能超过 200 个字符，也不能包含英文逗号")
		return
	}
	rawSources := req.Sources
	if len(rawSources) == 0 && req.From != nil {
		rawSources = []string{*req.From}
	}
	if len(rawSources) == 0 {
		writeErr(w, http.StatusBadRequest, "请至少选择一个被合并项")
		return
	}
	sources := make([]string, 0, len(rawSources))
	seen := make(map[string]struct{}, len(rawSources))
	for _, s := range rawSources {
		name, ok := normalizeCategoryName(&s)
		if !ok {
			writeErr(w, http.StatusBadRequest, "名称不能为空、不能超过 200 个字符，也不能包含英文逗号")
			return
		}
		if name == to {
			writeErr(w, http.StatusBadRequest, "被合并项和保留项不能相同")
			return
		}
		if _, dup := seen[name]; dup {
			writeErr(w, http.StatusBadRequest, "被合并项不能重复")
			return
		}
		seen[name] = struct{}{}
		sources = append(sources, name)
	}
	if len(sources) > maxMergeSources {
		writeErr(w, http.StatusBadRequest, "一次最多合并 50 项")
		return
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	// Existence is checked inside the transaction: between a pre-transaction
	// check and the merge, a concurrent request could delete a source, and
	// the merge would then silently report moved: 0 (or 500 for tags).
	for _, s := range sources {
		if !a.categoryExistsQ(tx, kind, s) {
			writeErr(w, http.StatusNotFound, "被合并项「"+s+"」不存在")
			return
		}
	}
	if !a.categoryExistsQ(tx, kind, to) {
		writeErr(w, http.StatusNotFound, "保留项不存在")
		return
	}
	details := make([]CategoryCaseMergeDetail, 0, len(sources))
	movedTotal := 0
	for _, s := range sources {
		moved, err := a.mergeCategoryTx(tx, kind, s, to)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		movedTotal += moved
		details = append(details, CategoryCaseMergeDetail{From: s, To: to, Moved: moved})
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, CategoryMergeResult{To: to, Moved: movedTotal, Details: details})
}

// handleMergeCaseDuplicates POST /api/admin/categories/{kind}/merge-case-duplicates
// Finds dictionary entries that differ only by case, merges each group into the
// keeper chosen by pickCaseKeeper, and reports what happened.
func (a *App) handleMergeCaseDuplicates(w http.ResponseWriter, r *http.Request) {
	kind := strings.ToLower(r.PathValue("kind"))
	k, ok := categoryKinds[kind]
	if !ok {
		writeErr(w, http.StatusBadRequest, "类别必须是 group、platform、tag 或 type")
		return
	}
	rows, err := a.db.sql.Query(`SELECT "Id", "Name" FROM "` + k.table + `" ORDER BY "Id"`)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	var entries []dictEntry
	for rows.Next() {
		var e dictEntry
		if err := rows.Scan(&e.id, &e.name); err == nil {
			entries = append(entries, e)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}

	groups := map[string][]dictEntry{}
	var order []string
	for _, e := range entries {
		key := strings.ToLower(e.name)
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], e)
	}
	// Second pass: strings.ToLower misses a few EqualFold-equal pairs (e.g.
	// long s ſ vs s). Merge any two groups whose names still compare
	// EqualFold-equal, so no duplicate survives the sweep.
	for i := 0; i < len(order); i++ {
		for j := i + 1; j < len(order); {
			if strings.EqualFold(groups[order[i]][0].name, groups[order[j]][0].name) {
				groups[order[i]] = append(groups[order[i]], groups[order[j]]...)
				delete(groups, order[j])
				order = append(order[:j], order[j+1:]...)
				continue
			}
			j++
		}
	}

	counts, err := a.categoryLinkCounts(kind)
	if err != nil {
		writeInternalErr(w, err)
		return
	}

	result := CategoryCaseMergeResult{Details: []CategoryCaseMergeDetail{}}
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	for _, key := range order {
		members := groups[key]
		if len(members) < 2 {
			continue
		}
		keeper := pickCaseKeeper(members, counts)
		for _, m := range members {
			if m.name == keeper.name {
				continue
			}
			moved, err := a.mergeCategoryTx(tx, kind, m.name, keeper.name)
			if err != nil {
				writeInternalErr(w, err)
				return
			}
			result.Details = append(result.Details, CategoryCaseMergeDetail{From: m.name, To: keeper.name, Moved: moved})
			result.Moved += moved
		}
		result.MergedGroups++
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, result)
}
