package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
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
// would merge U+0130 with "i", which EqualFold keeps apart).
func foldKey(s string) string {
	return strings.Map(func(r rune) rune {
		min := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < min {
				min = f
			}
		}
		return min
	}, s)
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

// mergeMultiValue moves links from one atomic value to another inside a
// comma-separated multi-value field. A link holding both values keeps only
// `to` (no duplicates); a link holding only `from` gets it replaced in place.
// Returns the number of links that held `from`.
func (a *App) mergeMultiValue(q dbQuerier, col, from, to string) (int, error) {
	rows, err := q.Query(a.db.Rebind(`SELECT "Id", "`+col+`" FROM "Links" WHERE `+
		a.db.concat(`','`, `"`+col+`"`, `','`)+` `+a.db.likeOp()+` ? ESCAPE '\'`), "%,"+escapeLike(from)+",%")
	if err != nil {
		return 0, err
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
			return 0, err
		}
		if !v.Valid {
			continue
		}
		parts := splitMultiValue(v.String)
		hasFrom, hasTo := false, false
		for _, p := range parts {
			if p == from {
				hasFrom = true
			}
			if p == to {
				hasTo = true
			}
		}
		if !hasFrom {
			continue
		}
		var out []string
		if hasTo {
			for _, p := range parts {
				if p != from {
					out = append(out, p)
				}
			}
		} else {
			replaced := false
			for _, p := range parts {
				if p == from {
					if !replaced {
						out = append(out, to)
						replaced = true
					}
					continue
				}
				out = append(out, p)
			}
		}
		updates = append(updates, update{id, joinMultiValue(out)})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, u := range updates {
		if _, err := q.Exec(a.db.Rebind(`UPDATE "Links" SET "`+col+`" = ? WHERE "Id" = ?`), u.val, u.id); err != nil {
			return 0, err
		}
	}
	return len(updates), nil
}

// mergeTag moves LinkTags rows from one tag to another, skipping links that
// already have the target tag, then clears the source tag's rows.
// Returns the number of links that held the source tag.
func (a *App) mergeTag(q dbQuerier, from, to string) (int, error) {
	var fromID, toID int
	if err := q.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Tags" WHERE "Name" = ?`), from).Scan(&fromID); err != nil {
		return 0, err
	}
	if err := q.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Tags" WHERE "Name" = ?`), to).Scan(&toID); err != nil {
		return 0, err
	}
	rows, err := q.Query(a.db.Rebind(`SELECT "LinkId" FROM "LinkTags" WHERE "TagId" = ?`), fromID)
	if err != nil {
		return 0, err
	}
	var linkIDs []int
	for rows.Next() {
		var linkID int
		if err := rows.Scan(&linkID); err != nil {
			rows.Close()
			return 0, err
		}
		linkIDs = append(linkIDs, linkID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, linkID := range linkIDs {
		var exists int
		err := q.QueryRow(a.db.Rebind(`SELECT 1 FROM "LinkTags" WHERE "LinkId" = ? AND "TagId" = ? LIMIT 1`), linkID, toID).Scan(&exists)
		if err == sql.ErrNoRows {
			if _, err := q.Exec(a.db.Rebind(`INSERT INTO "LinkTags" ("LinkId", "TagId") VALUES (?, ?)`), linkID, toID); err != nil {
				return 0, err
			}
		} else if err != nil {
			return 0, err
		}
	}
	if _, err := q.Exec(a.db.Rebind(`DELETE FROM "LinkTags" WHERE "TagId" = ?`), fromID); err != nil {
		return 0, err
	}
	return len(linkIDs), nil
}

// mergeCategoryTx migrates every link association from `from` to `to` and
// deletes the `from` dictionary entry, all inside the caller's transaction.
// Returns how many links held `from`.
func (a *App) mergeCategoryTx(tx *sql.Tx, kind, from, to string) (int, error) {
	k := categoryKinds[strings.ToLower(kind)]
	moved := 0
	var err error
	if kind == "tag" {
		moved, err = a.mergeTag(tx, from, to)
		if err != nil {
			return 0, err
		}
	} else if k.linkCol != "" {
		if isMultiValueCol(k.linkCol) {
			moved, err = a.mergeMultiValue(tx, k.linkCol, from, to)
			if err != nil {
				return 0, err
			}
		} else {
			var res sql.Result
			res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET "`+k.linkCol+`" = ? WHERE "`+k.linkCol+`" = ?`), to, from)
			if err != nil {
				return 0, err
			}
			n, _ := res.RowsAffected()
			moved = int(n)
		}
	}
	if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "`+k.table+`" WHERE "Name" = ?`), from); err != nil {
		return 0, err
	}
	return moved, nil
}
