package main

import (
	"database/sql"
	"encoding/json"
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

// renameMultiValue atomically replaces old with new inside multi-value
// fields. Atoms match under sameCategoryName (trim + EqualFold), so
// case/padding variants migrate with the dictionary entry instead of
// surviving as a second spelling; duplicate atoms the rename creates
// collapse to one. Full column scan on purpose: a LIKE probe for the
// exact spelling cannot see variant atoms.
func (a *App) renameMultiValue(q dbQuerier, col, old, new string) error {
	rows, err := q.Query(`SELECT "Id", "` + col + `" FROM "Links"`)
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
		var out []string
		for _, part := range parts {
			if sameCategoryName(part, old) {
				part = new
				changed = true
			}
			if !containsFold(out, part) {
				out = append(out, part)
			}
		}
		if changed {
			updates = append(updates, update{id, joinMultiValue(out)})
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
	return a.categoryFoldConflictQ(a.db.sql, kind, name, exclude)
}

// categoryFoldConflictQ is the transaction-aware form: rename/create
// check inside the write transaction (under the category lock), so a
// concurrent create cannot slip a fold-duplicate between check and
// write. exclude is an exact spelling to skip; excludeID (0 = none)
// skips by row, which also covers a padded stored spelling.
func (a *App) categoryFoldConflictQ(q dbQuerier, kind, name, exclude string) (string, bool) {
	return a.categoryFoldConflictIDQ(q, kind, name, exclude, 0)
}

func (a *App) categoryFoldConflictIDQ(q dbQuerier, kind, name, exclude string, excludeID int) (string, bool) {
	k, ok := categoryKinds[strings.ToLower(kind)]
	if !ok {
		return "", false
	}
	rows, err := q.Query(`SELECT "Id", "Name" FROM "` + k.table + `"`)
	if err != nil {
		return "", false
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var n string
		if err := rows.Scan(&id, &n); err != nil {
			continue
		}
		if id != excludeID && n != exclude && sameCategoryName(n, name) {
			return n, true
		}
	}
	return "", false
}

// findFoldEntry returns the id and name of the dictionary entry that is
// the same category name as name under sameCategoryName (trim +
// EqualFold — SQLite LOWER only folds ASCII, so the comparison is done
// in Go; a padded legacy row " Web " is the same item as "web").
// excludeID skips one row (0 = no exclusion). Returns id 0 when there
// is no such entry. The table name comes from internal constants only
// and is never user input.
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
		if id != excludeID && sameCategoryName(n, name) {
			return id, n, nil
		}
	}
	return 0, "", rows.Err()
}

// containsFold reports whether list already holds v under
// sameCategoryName (trim + EqualFold). It is the in-memory counterpart
// of findFoldEntry: the same identity rule, so in-memory dedup and DB
// lookups cannot disagree on padding or on non-ASCII folding the way a
// strings.ToLower map key would (e.g. U+0130: ToLower("İ") = "i" while
// EqualFold("İ", "i") is false, so a ToLower key would merge two names
// EqualFold keeps apart).
func containsFold(list []string, v string) bool {
	for _, s := range list {
		if sameCategoryName(s, v) {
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
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	if err := a.lockCategoryWriteTx(tx, k); err != nil {
		writeInternalErr(w, err)
		return
	}
	if clash, found := a.categoryFoldConflictQ(tx, kind, name, ""); found {
		writeErr(w, http.StatusConflict, "已存在仅大小写不同的名称「"+clash+"」")
		return
	}
	if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "`+k.table+`" ("Name") VALUES (?)`), name); err != nil {
		writeInternalErr(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditCategoryCreate, "category:"+kind, name, "新建分类 "+name)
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
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	if err := a.lockCategoryWriteTx(tx, k); err != nil {
		writeInternalErr(w, err)
		return
	}
	// Resolve the stored spelling: renaming "web" renames the "Web"
	// dictionary row (and every variant atom on links), it does not 404
	// or leave the variant behind.
	variants, err := dictVariantEntries(tx, k.table, oldName)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if len(variants) == 0 {
		writeErr(w, http.StatusNotFound, "项目不存在")
		return
	}
	var undoRows []undoRow
	undoOK := false
	if kind == "group" {
		undoRows, undoOK = a.snapshotGroupRenameRows(tx, oldName)
	}
	// A fold-equal entry that is not a variant of the renamed item is a
	// different item: merge first. Variants of the item itself are
	// retired below, including one already carrying the exact target
	// spelling (case-only rename "Web" -> "web" with both rows present:
	// updating the first variant to "web" would hit the unique index).
	if clash, found := a.categoryFoldConflictQ(tx, kind, newName, ""); found && !sameCategoryName(clash, oldName) {
		writeErr(w, http.StatusConflict, "已存在仅大小写不同的名称「"+clash+"」，请用合并功能处理")
		return
	}
	// Keeper: the row already carrying the exact target spelling when
	// one exists (it needs no rename), otherwise the first variant.
	keeper := variants[0]
	for _, v := range variants {
		if v.name == newName {
			keeper = v
			break
		}
	}
	// Retire every other variant BEFORE renaming the keeper, so the
	// rename can never collide with a variant row on the unique index.
	for _, variant := range variants {
		if variant.id == keeper.id {
			continue
		}
		if kind == "tag" {
			// Associations move to the keeper row before it goes.
			if _, err := a.mergeTagSet(tx, variant.name, keeper.name); err != nil {
				writeInternalErr(w, err)
				return
			}
		}
		if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "`+k.table+`" WHERE "Id" = ?`), variant.id); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if keeper.name != newName {
		res, err := tx.Exec(a.db.Rebind(`UPDATE "`+k.table+`" SET "Name" = ? WHERE "Id" = ?`), newName, keeper.id)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeErr(w, http.StatusNotFound, "项目不存在")
			return
		}
	}
	if kind == "tag" {
		// Pending snapshots follow the rename, or approval recreates
		// the old tag.
		if _, err := a.rewritePendingTags(tx, oldName, newName, false); err != nil {
			writeInternalErr(w, err)
			return
		}
	} else if isMultiValueCol(k.linkCol) {
		if err := a.renameMultiValue(tx, k.linkCol, oldName, newName); err != nil {
			writeInternalErr(w, err)
			return
		}
	} else {
		if _, err := a.mergeSingleValueSet(tx, k.linkCol, oldName, newName); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditCategoryRename, "category:"+kind, newName, "分类重命名 "+oldName+" → "+newName)
	var undo any
	if undoOK && len(undoRows) > 0 {
		undo = a.issueUndoEntry(r, &undoEntry{label: "已改分组「" + oldName + "」→「" + newName + "」" + itoa(len(undoRows)) + " 条", rows: undoRows, groupRenameOld: oldName, groupRenameNew: newName})
	}
	writeOK(w, map[string]any{"name": newName, "undo": undo})
}

// lockCategoryDeleteTx is the deletion entry to the global category
// lock order (Links, then LinkTags, then the dictionary — see
// lockCategoryWriteTx). Deletion used to lock in this order while
// rename/merge took no table locks and wrote the dictionary first,
// which could deadlock against a concurrent link create on PostgreSQL;
// now every category write path takes the same locks first.
func (a *App) lockCategoryDeleteTx(tx *sql.Tx, kind string, k categoryKind) error {
	return a.lockCategoryWriteTx(tx, k)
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
	a.auditLog(r, auditCategoryDelete, "category:"+kind, name, "删除分类 "+name)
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
	a.auditLog(r, auditCategoryDelete, "category:"+kind, "", auditDetailf("批量删除空分类 %d 项，跳过 %d 项", len(result.Deleted), len(result.Skipped)))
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
	if err := a.lockCategoryWriteTx(tx, categoryKinds["tag"]); err != nil {
		writeInternalErr(w, err)
		return
	}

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
			// Noise tags leave pending snapshots too, or approval
			// recreates them.
			if _, err := a.rewritePendingTags(tx, t.name, "", true); err != nil {
				writeInternalErr(w, err)
				return
			}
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
			if _, err := a.rewritePendingTags(tx, t.name, norm, false); err != nil {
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
		var targetName string
		if err := tx.QueryRow(a.db.Rebind(`SELECT "Name" FROM "Tags" WHERE "Id" = ?`), targetID).Scan(&targetName); err != nil {
			writeInternalErr(w, err)
			return
		}
		if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "Tags" WHERE "Id" = ?`), t.id); err != nil {
			writeInternalErr(w, err)
			return
		}
		if _, err := a.rewritePendingTags(tx, t.name, targetName, false); err != nil {
			writeInternalErr(w, err)
			return
		}
		merged++
	}

	// Snapshot-only tags: a pending submission can carry noise or
	// synonym tags that never reached the dictionary, so the loop
	// above never saw them — approving later would recreate them
	// verbatim. Normalize every distinct raw snapshot entry the same
	// way (noise dropped, synonym converged to the dictionary
	// spelling when one exists, otherwise to the canonical name the
	// approval will create).
	snapRows, err := tx.Query(a.db.Rebind(`SELECT COALESCE("PendingTags", '') FROM "Links"
		WHERE "IsDeleted" = `+a.db.False()+` AND "SubmissionState" = ? AND COALESCE("PendingTags", '') <> ''`), SubmissionPending)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	snapSeen := map[string]bool{}
	var snapTags []string
	for snapRows.Next() {
		var raw string
		if err := snapRows.Scan(&raw); err != nil {
			snapRows.Close()
			writeInternalErr(w, err)
			return
		}
		var tags []string
		if json.Unmarshal([]byte(raw), &tags) != nil {
			continue
		}
		for _, tag := range tags {
			if !snapSeen[tag] {
				snapSeen[tag] = true
				snapTags = append(snapTags, tag)
			}
		}
	}
	snapRows.Close()
	if err := snapRows.Err(); err != nil {
		writeInternalErr(w, err)
		return
	}
	for _, rawTag := range snapTags {
		norm := normalizeExistingTag(rawTag)
		if norm == rawTag {
			continue
		}
		if norm == "" {
			if _, err := a.rewritePendingTags(tx, rawTag, "", true); err != nil {
				writeInternalErr(w, err)
				return
			}
			removed++
			continue
		}
		targetID, targetName, err := findFoldEntry(tx, "Tags", norm, 0)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if targetID != 0 {
			if _, err := a.rewritePendingTags(tx, rawTag, targetName, false); err != nil {
				writeInternalErr(w, err)
				return
			}
			merged++
		} else {
			if _, err := a.rewritePendingTags(tx, rawTag, norm, false); err != nil {
				writeInternalErr(w, err)
				return
			}
			renamed++
		}
	}

	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditCategoryNormalize, "category:tag", "", auditDetailf("标签规范化：规范 %d 项，合并 %d 项，删除 %d 项", renamed, merged, removed))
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
		// Fold-equal sources are the same item: merging both would
		// delete it on the first pass and fail the second.
		if _, dup := seen[foldKey(name)]; dup {
			writeErr(w, http.StatusBadRequest, "被合并项不能重复")
			return
		}
		seen[foldKey(name)] = struct{}{}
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
	k := categoryKinds[kind]
	if err := a.lockCategoryWriteTx(tx, k); err != nil {
		writeInternalErr(w, err)
		return
	}
	// Existence and spelling resolution happen inside the transaction
	// under the category lock: a concurrent delete/rename cannot slip
	// between check and merge, and naming a variant spelling ("web" for
	// the stored "Web") merges that item instead of 404ing.
	toVariants, err := dictVariantEntries(tx, k.table, to)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if len(toVariants) == 0 {
		writeErr(w, http.StatusNotFound, "保留项不存在")
		return
	}
	// Prefer the exact spelling the caller named when it exists;
	// otherwise the first stored variant is the keeper row.
	keeper := toVariants[0]
	for _, v := range toVariants {
		if v.name == to {
			keeper = v
			break
		}
	}
	to = keeper.name
	details := make([]CategoryCaseMergeDetail, 0, len(sources))
	movedUnion := map[int]bool{}
	for _, src := range sources {
		variants, err := dictVariantEntries(tx, k.table, src)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if len(variants) == 0 {
			writeErr(w, http.StatusNotFound, "被合并项「"+src+"」不存在")
			return
		}
		// Merging a case/padding variant into the keeper is the point
		// of the tool; only merging the keeper row into itself (no
		// other variant to retire) is rejected.
		onlyKeeper := true
		for _, v := range variants {
			if v.id != keeper.id {
				onlyKeeper = false
			}
		}
		if onlyKeeper {
			writeErr(w, http.StatusBadRequest, "被合并项和保留项不能相同")
			return
		}
		moved, err := a.mergeCategoryTxSet(tx, kind, variants[0].name, to)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		// Details count each link once across the whole request: a
		// link holding two sources is one migrated link, in the
		// total and in the per-source details alike.
		detailMoved := 0
		for id := range moved {
			if !movedUnion[id] {
				movedUnion[id] = true
				detailMoved++
			}
		}
		details = append(details, CategoryCaseMergeDetail{From: variants[0].name, To: to, Moved: detailMoved})
	}
	// Keeper variant cleanup: merging Unix -> Web while the dictionary
	// also holds "web" must not leave the variant behind (links
	// carrying the "web" atom migrate to "Web" too), or the duplicate
	// revives on the next backfill.
	remaining, err := dictVariantEntries(tx, k.table, to)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	for _, variant := range remaining {
		if variant.id == keeper.id {
			continue
		}
		moved, err := a.mergeCategoryTxSet(tx, kind, variant.name, to)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		detailMoved := 0
		for id := range moved {
			if !movedUnion[id] {
				movedUnion[id] = true
				detailMoved++
			}
		}
		details = append(details, CategoryCaseMergeDetail{From: variant.name, To: to, Moved: detailMoved})
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditCategoryMerge, "category:"+kind, to, auditDetailf("分类合并到 %s，迁移 %d 条链接", to, len(movedUnion)))
	writeOK(w, CategoryMergeResult{To: to, Moved: len(movedUnion), Details: details})
}

// handleMergeCaseDuplicates POST /api/admin/categories/{kind}/merge-case-duplicates
// Finds dictionary entries that differ only by case or padding, merges
// each group into the keeper chosen by pickCaseKeeper, and reports what
// happened. Entries and usage counts are read inside the merge
// transaction under the category lock, so the sweep never acts on a
// stale snapshot.
func (a *App) handleMergeCaseDuplicates(w http.ResponseWriter, r *http.Request) {
	kind := strings.ToLower(r.PathValue("kind"))
	k, ok := categoryKinds[kind]
	if !ok {
		writeErr(w, http.StatusBadRequest, "类别必须是 group、platform、tag 或 type")
		return
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()
	if err := a.lockCategoryWriteTx(tx, k); err != nil {
		writeInternalErr(w, err)
		return
	}
	rows, err := tx.Query(`SELECT "Id", "Name" FROM "` + k.table + `" ORDER BY "Id"`)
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

	// Group by the trimmed fold key: " Web ", "web" and "WEB" are one
	// item. foldKey follows EqualFold exactly (ToLower would merge a
	// few pairs EqualFold keeps apart, and miss long-s ſ vs s).
	groups := map[string][]dictEntry{}
	var order []string
	for _, e := range entries {
		key := foldKey(strings.TrimSpace(e.name))
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], e)
	}

	counts, err := a.categoryLinkCountsQ(tx, kind)
	if err != nil {
		writeInternalErr(w, err)
		return
	}

	result := CategoryCaseMergeResult{Details: []CategoryCaseMergeDetail{}}
	movedUnion := map[int]bool{}
	for _, key := range order {
		members := groups[key]
		if len(members) < 2 {
			continue
		}
		keeper := pickCaseKeeper(members, counts)
		// Per-group dedup for Details: a link holding two variant
		// spellings counts once in the group's details, not once
		// per variant merged.
		groupMoved := map[int]bool{}
		for _, m := range members {
			if m.id == keeper.id {
				continue
			}
			moved, err := a.mergeCategoryTxSet(tx, kind, m.name, keeper.name)
			if err != nil {
				writeInternalErr(w, err)
				return
			}
			detailMoved := 0
			for id := range moved {
				movedUnion[id] = true
				if !groupMoved[id] {
					groupMoved[id] = true
					detailMoved++
				}
			}
			result.Details = append(result.Details, CategoryCaseMergeDetail{From: m.name, To: keeper.name, Moved: detailMoved})
		}
		result.MergedGroups++
	}
	result.Moved = len(movedUnion)
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditCategoryMerge, "category:"+kind, "", auditDetailf("大小写重复分类合并 %d 组，迁移 %d 条链接", result.MergedGroups, result.Moved))
	writeOK(w, result)
}
