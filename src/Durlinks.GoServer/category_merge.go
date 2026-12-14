package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxMergeSources caps the number of sources in one merge request: each source
// costs a full Links-table scan plus per-row updates inside one transaction.
const maxMergeSources = 50

type dictEntry struct {
	id   int
	name string
}

// pickCaseKeeper chooses the surviving name of a case-duplicate group:
// uppercase first letter wins; ties (or no uppercase first letter) go to the
// most-used entry; still tied, the smallest Id wins.
func pickCaseKeeper(members []dictEntry, counts map[string]int) dictEntry {
	var upper []dictEntry
	for _, m := range members {
		if r := []rune(m.name); len(r) > 0 && unicode.IsUpper(r[0]) {
			upper = append(upper, m)
		}
	}
	cands := upper
	if len(cands) == 0 {
		cands = members
	}
	best := cands[0]
	for _, m := range cands[1:] {
		// Exact-spelling usage on purpose: the keeper is the spelling most
		// links already carry, so merging rewrites the fewest rows. (Folded
		// usage would tie every member of the duplicate group.)
		if counts[m.name] > counts[best.name] || (counts[m.name] == counts[best.name] && m.id < best.id) {
			best = m
		}
	}
	return best
}

// categoryLinkCounts returns how many undeleted links reference each
// category name. This is the single usage-counting rule shared by empty-item
// detection, category deletion rechecks and case-duplicate keeper choice:
//
//   - soft-deleted links never count;
//   - whole-site hidden libraries, hidden links and pending submissions do
//     count (the 2A scope: all undeleted links, so hidden-library usage is
//     never misreported as empty);
//   - a pending submission's tags live in its PendingTags snapshot until
//     approval writes LinkTags, so the snapshot counts for the tag kind; a
//     link carrying the tag both formally and in its snapshot counts once.
//
// Keys are the spellings found on links, which may differ from dictionary
// spellings only by case or surrounding space; callers match names through
// categoryUsageCount (EqualFold) instead of a raw map lookup. Counting per
// dictionary entry (one query each) would be N+1 against hundreds of tags,
// so each kind is one scan.
func (a *App) categoryLinkCounts(kind string) (map[string]int, error) {
	return a.categoryLinkCountsQ(a.db.sql, kind)
}

// categoryLinkCountsQ is the transaction-aware form: deletion paths count
// inside the same transaction (and table locks) as the DELETE, so an item
// that becomes used concurrently cannot slip between count and delete.
func (a *App) categoryLinkCountsQ(q dbQuerier, kind string) (map[string]int, error) {
	kind = strings.ToLower(kind)
	k, ok := categoryKinds[kind]
	if !ok {
		return nil, fmt.Errorf("unknown category kind %q", kind)
	}
	counts := map[string]int{}
	if kind == "tag" {
		// Seed zero counts for every dictionary tag, then union formal
		// associations with pending snapshots per link: the same link
		// holding a tag in both places is one referencing link, not two.
		rows, err := q.Query(`SELECT "Name" FROM "Tags"`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return nil, err
			}
			if _, ok := counts[name]; !ok {
				counts[name] = 0
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()

		seen := map[string]map[int]bool{}
		addRef := func(linkID int, name string) {
			name = strings.TrimSpace(name)
			if name == "" {
				return
			}
			key := foldKey(name)
			byLink := seen[key]
			if byLink == nil {
				byLink = map[int]bool{}
				seen[key] = byLink
			}
			if byLink[linkID] {
				return
			}
			byLink[linkID] = true
			counts[name]++
		}

		rows, err = q.Query(`SELECT t."Name", l."Id"
			FROM "Tags" t
			JOIN "LinkTags" lt ON lt."TagId" = t."Id"
			JOIN "Links" l ON l."Id" = lt."LinkId" AND l."IsDeleted" = ` + a.db.False())
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name string
			var linkID int
			if err := rows.Scan(&name, &linkID); err != nil {
				rows.Close()
				return nil, err
			}
			addRef(linkID, name)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()

		refs, err := a.pendingTagRefs(q)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			addRef(ref.linkID, ref.name)
		}
		return counts, nil
	}
	if isMultiValueCol(k.linkCol) {
		// No GROUP BY can express atomic matching inside a comma-separated
		// field: scan the column once and count the atoms in Go instead.
		rows, err := q.Query(`SELECT "` + k.linkCol + `" FROM "Links" WHERE "IsDeleted" = ` + a.db.False())
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var v sql.NullString
			if err := rows.Scan(&v); err != nil {
				return nil, err
			}
			if !v.Valid {
				continue
			}
			// One link counts once per atom even if the field repeats it
			// (including under another case spelling).
			var seen []string
			for _, p := range splitMultiValue(v.String) {
				if containsFold(seen, p) {
					continue
				}
				seen = append(seen, p)
				counts[p]++
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return counts, nil
	}
	rows, err := q.Query(`SELECT "` + k.linkCol + `", COUNT(*) FROM "Links"
		WHERE "IsDeleted" = ` + a.db.False() + ` GROUP BY "` + k.linkCol + `"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var v sql.NullString
		var n int
		if err := rows.Scan(&v, &n); err != nil {
			return nil, err
		}
		if v.Valid {
			if name := strings.TrimSpace(v.String); name != "" {
				counts[name] += n
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return counts, nil
}

type pendingTagRef struct {
	linkID int
	name   string
}

// pendingTagRefs lists tag references in pending submissions' PendingTags
// snapshots (undeleted rows only), one entry per link and tag.
func (a *App) pendingTagRefs(q dbQuerier) ([]pendingTagRef, error) {
	var refs []pendingTagRef
	rows, err := q.Query(a.db.Rebind(`SELECT "Id", COALESCE("PendingTags", '') FROM "Links"
		WHERE "IsDeleted" = `+a.db.False()+` AND "SubmissionState" = ?`), SubmissionPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var linkID int
		var raw string
		if err := rows.Scan(&linkID, &raw); err != nil {
			return nil, err
		}
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var tags []string
		if json.Unmarshal([]byte(raw), &tags) != nil {
			continue
		}
		// One pending link counts once per tag, even if the snapshot
		// repeats it under another case spelling.
		var seen []string
		for _, tag := range tags {
			tag = strings.TrimSpace(tag)
			if tag == "" || containsFold(seen, tag) {
				continue
			}
			seen = append(seen, tag)
			refs = append(refs, pendingTagRef{linkID: linkID, name: tag})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return refs, nil
}

// foldKey canonicalizes a name for EqualFold identity: each rune maps to
// the smallest rune in its unicode.SimpleFold cycle, so two names share a
// key exactly when strings.EqualFold calls them the same (strings.ToLower
// would merge U+0130 with "i", which EqualFold keeps apart, and "ſ" folds
// with "s" but lowercases to itself). Invalid UTF-8 bytes keep a
// byte-exact marker so distinct garbage never collides (strings.Map
// would fold every invalid byte to U+FFFD). This is the one canonical
// implementation; the import path's foldSet keys on it too.
func foldKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && size == 1 {
			b.WriteByte(0)
			b.WriteByte(s[0])
			s = s[1:]
			continue
		}
		min := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < min {
				min = f
			}
		}
		b.WriteRune(min)
		s = s[size:]
	}
	return b.String()
}

// categoryUsageCount sums the counts of every spelling that is the same
// category name as `name` ignoring case and surrounding space
// (strings.EqualFold, the same rule create/rename/delete use for
// dictionary identity; a legacy dictionary row " Web " is the same item
// as the "Web" links carry).
func categoryUsageCount(counts map[string]int, name string) int {
	name = strings.TrimSpace(name)
	total := 0
	for used, n := range counts {
		if n > 0 && strings.EqualFold(strings.TrimSpace(used), name) {
			total += n
		}
	}
	return total
}

// sameCategoryName is the one identity rule for category names: surrounding
// space and case do not make a different item. Counting
// (categoryUsageCount), dictionary identity and every migration below use
// it, so a variant spelling ("web", " Web ") can never survive a merge or
// rename and revive the item on the next startup backfill.
func sameCategoryName(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// lockCategoryWriteTx takes the global category write lock order —
// Links, then LinkTags, then the dictionary — in SHARE ROW EXCLUSIVE
// mode on PostgreSQL (blocks INSERT/UPDATE/DELETE, allows reads). Every
// category write path (create, rename, merge, case-merge, normalize,
// delete, batch-delete) takes it first, and link write paths take
// lockLinkWriteOrder (ROW EXCLUSIVE on Links/LinkTags) before touching a
// dictionary, so the two families can only wait on each other, never
// deadlock. SQLite needs no statement: its single pooled connection
// means the open transaction already excludes every other writer.
func (a *App) lockCategoryWriteTx(tx *sql.Tx, k categoryKind) error {
	if !a.db.pg {
		return nil
	}
	for _, table := range []string{"Links", "LinkTags", k.table} {
		if _, err := tx.Exec(`LOCK TABLE "` + table + `" IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
	}
	return nil
}

// lockLinkWriteOrder is the link-write side of the global lock order:
// ROW EXCLUSIVE table locks on Links then LinkTags, taken before any
// dictionary write (ensureLinkCategories / replaceTags) and before
// locking a PublishLibraries row. ROW EXCLUSIVE is self-compatible, so
// concurrent link writes do not block each other; it only conflicts
// with a category transaction's SHARE ROW EXCLUSIVE, which then waits
// (or is waited on) with nothing else held — no lock cycle.
func (a *App) lockLinkWriteOrder(tx *sql.Tx) error {
	if !a.db.pg {
		return nil
	}
	for _, table := range []string{"Links", "LinkTags"} {
		if _, err := tx.Exec(`LOCK TABLE "` + table + `" IN ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
	}
	return nil
}

// rewritePendingTags rewrites pending submissions' PendingTags snapshots
// in the caller's transaction: entries that are the same tag as `from`
// (trim + EqualFold) become `to`, or are dropped when remove is true.
// Without this, approving a submission after its tag was merged, renamed
// or normalized away would recreate the source tag from the snapshot and
// undo the category operation. Returns the ids of links whose snapshot
// changed.
func (a *App) rewritePendingTags(tx *sql.Tx, from, to string, remove bool) (map[int]bool, error) {
	changed := map[int]bool{}
	rows, err := tx.Query(a.db.Rebind(`SELECT "Id", COALESCE("PendingTags", '') FROM "Links"
		WHERE "IsDeleted" = `+a.db.False()+` AND "SubmissionState" = ? AND COALESCE("PendingTags", '') <> ''`), SubmissionPending)
	if err != nil {
		return nil, err
	}
	type pendingRow struct {
		id   int
		tags []string
	}
	var pending []pendingRow
	for rows.Next() {
		var id int
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		var tags []string
		if json.Unmarshal([]byte(raw), &tags) != nil {
			continue
		}
		pending = append(pending, pendingRow{id, tags})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, row := range pending {
		var out []string
		touched := false
		for _, tag := range row.tags {
			if sameCategoryName(tag, from) && (remove || tag != to) {
				// A snapshot entry already carrying the exact target
				// spelling is not a move (case-merge counting: the
				// keeper's own links must not count as migrated).
				touched = true
				if remove {
					continue
				}
				tag = to
			}
			if !containsFold(out, tag) {
				out = append(out, tag)
			}
		}
		if !touched {
			continue
		}
		if out == nil {
			out = []string{}
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "PendingTags" = ? WHERE "Id" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()),
			string(raw), row.id, SubmissionPending); err != nil {
			return nil, err
		}
		changed[row.id] = true
	}
	return changed, nil
}

// dictVariantEntries lists every dictionary row that is the same item as
// name under sameCategoryName, so a merge/rename can retire all variant
// spellings, not just the exact one the caller named.
func dictVariantEntries(q dbQuerier, table, name string) ([]dictEntry, error) {
	rows, err := q.Query(`SELECT "Id", "Name" FROM "` + table + `" ORDER BY "Id"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dictEntry
	for rows.Next() {
		var e dictEntry
		if err := rows.Scan(&e.id, &e.name); err != nil {
			return nil, err
		}
		if sameCategoryName(e.name, name) {
			out = append(out, e)
		}
	}
	return out, rows.Err()
}

// mergeMultiValueSet moves links from one atomic value to another inside
// a comma-separated multi-value field. Atoms match under
// sameCategoryName, so case/padding variants migrate too; a link holding
// both values (in any spelling) keeps only `to`, once. Soft-deleted rows
// are rewritten as well (so no variant survives anywhere) but are not
// counted: the returned set holds the undeleted links that held `from`.
// The scan is a full column read on purpose: a LIKE probe for the exact
// spelling cannot see " Web " or "web" atoms.
func (a *App) mergeMultiValueSet(q dbQuerier, col, from, to string) (map[int]bool, error) {
	rows, err := q.Query(`SELECT "Id", "` + col + `", "IsDeleted" FROM "Links"`)
	if err != nil {
		return nil, err
	}
	type update struct {
		id  int
		val string
	}
	var updates []update
	moved := map[int]bool{}
	for rows.Next() {
		var id int
		var v sql.NullString
		var deleted any
		if err := rows.Scan(&id, &v, &deleted); err != nil {
			rows.Close()
			return nil, err
		}
		if !v.Valid {
			continue
		}
		parts := splitMultiValue(v.String)
		hasFrom := false
		for _, p := range parts {
			// An atom already carrying the exact target spelling is
			// not a move (merging "web" into "Web" must not count
			// links that already say "Web").
			if sameCategoryName(p, from) && p != to {
				hasFrom = true
				break
			}
		}
		if !hasFrom {
			continue
		}
		// Rebuild: the first from/to atom becomes `to` in place, every
		// other from/to spelling drops, unrelated atoms keep order.
		var out []string
		placed := false
		for _, p := range parts {
			if sameCategoryName(p, from) || sameCategoryName(p, to) {
				if !placed {
					out = append(out, to)
					placed = true
				}
				continue
			}
			out = append(out, p)
		}
		updates = append(updates, update{id, joinMultiValue(out)})
		if !scanBool(deleted) {
			moved[id] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, u := range updates {
		if _, err := q.Exec(a.db.Rebind(`UPDATE "Links" SET "`+col+`" = ? WHERE "Id" = ?`), u.val, u.id); err != nil {
			return nil, err
		}
	}
	return moved, nil
}

// mergeMultiValue is the counting form of mergeMultiValueSet.
func (a *App) mergeMultiValue(q dbQuerier, col, from, to string) (int, error) {
	moved, err := a.mergeMultiValueSet(q, col, from, to)
	return len(moved), err
}

// mergeSingleValueSet is mergeMultiValueSet for single-value columns
// (LinkType): every row whose value is the same item as `from` becomes
// `to`; soft-deleted rows are rewritten but not counted.
func (a *App) mergeSingleValueSet(q dbQuerier, col, from, to string) (map[int]bool, error) {
	rows, err := q.Query(`SELECT "Id", "` + col + `", "IsDeleted" FROM "Links"`)
	if err != nil {
		return nil, err
	}
	var ids []int
	moved := map[int]bool{}
	for rows.Next() {
		var id int
		var v sql.NullString
		var deleted any
		if err := rows.Scan(&id, &v, &deleted); err != nil {
			rows.Close()
			return nil, err
		}
		if !v.Valid || !sameCategoryName(v.String, from) || v.String == to {
			continue
		}
		ids = append(ids, id)
		if !scanBool(deleted) {
			moved[id] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, err := q.Exec(a.db.Rebind(`UPDATE "Links" SET "`+col+`" = ? WHERE "Id" = ?`), to, id); err != nil {
			return nil, err
		}
	}
	return moved, nil
}

// mergeTagSet moves LinkTags rows from every dictionary variant of
// `from` to the `to` tag, skipping links that already have the target,
// then clears the source variants' rows. PendingTags snapshots naming
// `from` (any spelling) are rewritten to `to` in the same transaction,
// so approval cannot resurrect the source tag. The returned set holds
// the undeleted links that held `from` formally or in a snapshot;
// soft-deleted associations are still cleared but not counted. The
// dictionary rows themselves are mergeCategoryTx's job.
func (a *App) mergeTagSet(tx *sql.Tx, from, to string) (map[int]bool, error) {
	var toID int
	if err := tx.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Tags" WHERE "Name" = ?`), to).Scan(&toID); err != nil {
		return nil, err
	}
	variants, err := dictVariantEntries(tx, "Tags", from)
	if err != nil {
		return nil, err
	}
	moved := map[int]bool{}
	for _, variant := range variants {
		if variant.id == toID {
			continue
		}
		rows, err := tx.Query(a.db.Rebind(`SELECT lt."LinkId", l."IsDeleted" FROM "LinkTags" lt
			JOIN "Links" l ON l."Id" = lt."LinkId" WHERE lt."TagId" = ?`), variant.id)
		if err != nil {
			return nil, err
		}
		type assoc struct {
			linkID  int
			deleted bool
		}
		var assocs []assoc
		for rows.Next() {
			var linkID int
			var deleted any
			if err := rows.Scan(&linkID, &deleted); err != nil {
				rows.Close()
				return nil, err
			}
			assocs = append(assocs, assoc{linkID, scanBool(deleted)})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for _, as := range assocs {
			var exists int
			err := tx.QueryRow(a.db.Rebind(`SELECT 1 FROM "LinkTags" WHERE "LinkId" = ? AND "TagId" = ? LIMIT 1`), as.linkID, toID).Scan(&exists)
			if err == sql.ErrNoRows {
				if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkTags" ("LinkId", "TagId") VALUES (?, ?)`), as.linkID, toID); err != nil {
					return nil, err
				}
			} else if err != nil {
				return nil, err
			}
			if !as.deleted {
				moved[as.linkID] = true
			}
		}
		if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "LinkTags" WHERE "TagId" = ?`), variant.id); err != nil {
			return nil, err
		}
	}
	pending, err := a.rewritePendingTags(tx, from, to, false)
	if err != nil {
		return nil, err
	}
	for id := range pending {
		moved[id] = true
	}
	return moved, nil
}

// mergeTag is the counting form of mergeTagSet. It needs a transaction
// (snapshot rewrite), so unlike the old dbQuerier form it takes *sql.Tx.
func (a *App) mergeTag(tx *sql.Tx, from, to string) (int, error) {
	moved, err := a.mergeTagSet(tx, from, to)
	return len(moved), err
}

// mergeCategoryTxSet migrates every link association from `from` to `to`
// (all variant spellings, pending snapshots included for tags) and
// deletes every dictionary variant of `from` except the `to` row itself,
// all inside the caller's transaction. Deleting a source that vanished
// concurrently is an error (RowsAffected checked), never a silent
// moved: 0. Returns the undeleted links that held `from`.
func (a *App) mergeCategoryTxSet(tx *sql.Tx, kind, from, to string) (map[int]bool, error) {
	k, ok := categoryKinds[strings.ToLower(kind)]
	if !ok {
		return nil, fmt.Errorf("unknown category kind %q", kind)
	}
	var moved map[int]bool
	var err error
	switch {
	case kind == "tag":
		moved, err = a.mergeTagSet(tx, from, to)
	case isMultiValueCol(k.linkCol):
		moved, err = a.mergeMultiValueSet(tx, k.linkCol, from, to)
	default:
		moved, err = a.mergeSingleValueSet(tx, k.linkCol, from, to)
	}
	if err != nil {
		return nil, err
	}
	variants, err := dictVariantEntries(tx, k.table, from)
	if err != nil {
		return nil, err
	}
	deleted := 0
	for _, variant := range variants {
		if variant.name == to {
			continue
		}
		res, err := tx.Exec(a.db.Rebind(`DELETE FROM "`+k.table+`" WHERE "Id" = ?`), variant.id)
		if err != nil {
			return nil, err
		}
		n, _ := res.RowsAffected()
		deleted += int(n)
	}
	if deleted == 0 && !sameCategoryName(from, to) {
		return nil, fmt.Errorf("被合并项「%s」不存在", from)
	}
	// deleted == 0 with from/to the same item means an earlier source in
	// this batch already retired every variant (case-duplicate sweep):
	// converged, not an error. The handler still rejects merging the
	// keeper row into itself when nothing else exists.
	return moved, nil
}

// mergeCategoryTx is the counting form of mergeCategoryTxSet.
func (a *App) mergeCategoryTx(tx *sql.Tx, kind, from, to string) (int, error) {
	moved, err := a.mergeCategoryTxSet(tx, kind, from, to)
	return len(moved), err
}
