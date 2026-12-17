package main

// Link write operations (id6 step 2): the transaction-scoped helpers that
// handlers_links.go's HTTP handlers call — soft delete, batch execution,
// insert / replace / detail writes, category dictionaries, move/copy support.
// Moved verbatim from handlers_links.go; same package, no signature changes.
// The HTTP handlers, request parsing and the D-group URL/utility helpers stay
// in handlers_links.go.

import (
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"
)

// softDeleteLinks marks links deleted. Pending submission items are moved to rejected
// and their batch status is recomputed in the same transaction: otherwise a deleted
// pending item stays invisible to review while still counting as "pending", so the
// batch can never reach a final state.
func (a *App) softDeleteLinks(ids []int) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	// Over the cap, refuse instead of silently processing only the first 1000:
	// the old truncation made the UI report success while hundreds of rows
	// stayed behind (same anti-pattern P1-2 fixed for category batch delete).
	if len(ids) > maxBatchIDs {
		return 0, errBatchTooLarge
	}
	ph := placeholders(len(ids))
	idArgs := intsToArgs(ids)

	tx, err := a.db.sql.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(a.db.Rebind(`SELECT DISTINCT "SubmissionId" FROM "Links"
		WHERE "IsDeleted" = `+a.db.False()+` AND `+a.db.siteVisibleLinkCond(`"Links"`)+` AND "SubmissionId" IS NOT NULL AND "Id" IN (`+ph+`)`), idArgs...)
	if err != nil {
		return 0, err
	}
	var submissionIDs []int
	for rows.Next() {
		var sid int
		if err := rows.Scan(&sid); err != nil {
			rows.Close()
			return 0, err
		}
		submissionIDs = append(submissionIDs, sid)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	res, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ? WHERE "IsDeleted" = `+a.db.False()+` AND `+a.db.siteVisibleLinkCond(`"Links"`)+` AND "Id" IN (`+ph+`)`),
		append([]any{a.db.BoolValue(true)}, idArgs...)...)
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()

	// A deleted item that was still awaiting review is effectively a rejection.
	stateArgs := append([]any{SubmissionRejected, SubmissionPending}, intsToArgs(ids)...)
	if _, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "SubmissionState" = ?
		WHERE "IsDeleted" = `+a.db.True()+` AND `+a.db.siteVisibleLinkCond(`"Links"`)+` AND "SubmissionState" = ? AND "Id" IN (`+ph+`)`),
		stateArgs...); err != nil {
		return 0, err
	}
	for _, sid := range submissionIDs {
		if err := a.syncBatchStatusQ(tx, sid); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(affected), nil
}

// maxBatchIDs caps IDs per batch operation, preventing overly long IN clauses that
// cause database errors or memory issues.
const maxBatchIDs = 1000

// errBatchTooLarge is returned by the batch helpers when a caller passes more
// than maxBatchIDs ids: refusing is the only honest behaviour — silently
// processing only the first 1000 made the UI report success while hundreds of
// rows stayed behind. Callers that legitimately handle large sets (dedup) must
// chunk with softDeleteInChunks instead of passing the whole list.
var errBatchTooLarge = errors.New("batch over maxBatchIDs")

func (a *App) execOnIDs(ids []int, sqlFmt string, head ...any) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	// SQLite's variable limit is usually 999, PostgreSQL's is 65535; refuse
	// anything over maxBatchIDs instead of truncating (see errBatchTooLarge).
	if len(ids) > maxBatchIDs {
		return 0, errBatchTooLarge
	}
	ph := placeholders(len(ids))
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

// softDeleteInChunks soft-deletes in chunks.
//
// SQL's IN (...) has a variable-count limit (SQLite 999 / PostgreSQL 65535); stuffing
// tens of thousands of ids in one go errors out immediately. execOnIDs now refuses
// over-limit input instead of silently truncating it, so the chunked loop is what
// lets dedup handle a large set honestly.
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
			`UPDATE "Links" SET "IsDeleted" = ? WHERE "IsDeleted" = `+a.db.False()+` AND `+a.db.siteVisibleLinkCond(`"Links"`)+` AND "Id" IN (%s)`,
			a.db.BoolValue(true))
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

func (a *App) insertLink(tx *sql.Tx, l *Link) (int, error) {
	// A restored manual-ok mark (data-package import) lands with its
	// pinned ok/manual verdict; every other insert path leaves
	// ManualOkAt nil and the row starts unchecked, as before.
	checkStatus, checkSource := "", ""
	var manualOkAt any
	manualOkBy := ""
	if l.ManualOkAt != nil && !l.ManualOkAt.IsZero() {
		checkStatus, checkSource = checkOK, checkSourceManual
		manualOkAt = a.manualOkTimeArg(*l.ManualOkAt)
		manualOkBy = strings.TrimSpace(l.ManualOkBy)
	}
	// The memory point is stored trimmed on every insert path (create,
	// import, copy, submission): a whitespace-only note would otherwise
	// block the fill-only AI draft forever and skew the package stats.
	l.MemoryPoint = strings.TrimSpace(l.MemoryPoint)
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
			("SortOrder","LinkType","GroupName","Title","Url","ExtractCode","ExpireAt","Platform","Version","Remark","Summary","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","SubmissionId","LibraryId","PendingTags","MemoryPoint","ManualOkAt","ManualOkBy","CheckStatus","CheckSource")
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING "Id"`),
			l.SortOrder, l.LinkType, l.GroupName, l.Title, l.URL, nptr(l.ExtractCode), nptr(l.ExpireAt), nptr(l.Platform),
			nptr(l.Version), nptr(l.Remark), nptr(l.Summary), created, int(l.ImportSource), a.db.BoolValue(l.IsHidden),
			a.db.BoolValue(l.IsDeleted), l.SubmissionState, l.SubmissionID, l.LibraryID, l.PendingTags, l.MemoryPoint,
			manualOkAt, manualOkBy, checkStatus, checkSource).Scan(&id)
		return id, err
	}
	res, err := tx.Exec(a.db.Rebind(`INSERT INTO "Links"
		("SortOrder","LinkType","GroupName","Title","Url","ExtractCode","ExpireAt","Platform","Version","Remark","Summary","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","SubmissionId","LibraryId","PendingTags","MemoryPoint","ManualOkAt","ManualOkBy","CheckStatus","CheckSource")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`),
		l.SortOrder, l.LinkType, l.GroupName, l.Title, l.URL, nptr(l.ExtractCode), nptr(l.ExpireAt), nptr(l.Platform),
		nptr(l.Version), nptr(l.Remark), nptr(l.Summary), created, int(l.ImportSource),
		a.db.BoolValue(l.IsHidden), a.db.BoolValue(l.IsDeleted), l.SubmissionState, l.SubmissionID, l.LibraryID, l.PendingTags, l.MemoryPoint,
		manualOkAt, manualOkBy, checkStatus, checkSource)
	if err != nil {
		return 0, err
	}
	last, err := res.LastInsertId()
	return int(last), err
}

// writeLinkDetails rewrites a row's sub-URLs, tags and sub-links (D3):
// shared by the fresh-row create path and replaceLinkRow, so a detail
// type cannot land in one and be silently dropped by the other.
func (a *App) writeLinkDetails(tx *sql.Tx, id int, urlText string, tags []string, subs []SubLinkDto) error {
	if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "LinkUrls" WHERE "LinkId" = ?`), id); err != nil {
		return err
	}
	for i, u := range splitLines(urlText) {
		if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkUrls" ("LinkId","Url","SortOrder") VALUES (?,?,?)`), id, u, i); err != nil {
			return err
		}
	}
	if err := a.replaceTags(tx, id, tags); err != nil {
		return err
	}
	return a.replaceSubLinks(tx, id, subs)
}

// replaceLinkInput carries the new content for a Phase 3 in-place
// replacement of one auto-hidden row. Keep its fields in sync with
// LinkCreateRequest (D4): a field added to the create path and forgotten
// here silently keeps the old value after a replace.
// LibraryID is nil when the replacement must keep the row's current
// library (import replace: the row already sits in the import's target
// library); the create path passes the library chosen in the form.
type replaceLinkInput struct {
	LinkType, GroupName, Title, URL                           string
	ExtractCode, ExpireAt, Platform, Version, Remark, Summary *string
	// MemoryPoint is the admin-only internal note. Unlike Remark it is
	// a personal, non-regenerable note, so nil (the replacement carried
	// no note — bookmark/OPML/AI-JSON import, a blank create form)
	// PRESERVES the old value; only an explicit string overwrites it
	// and an explicit empty string clears it.
	MemoryPoint *string
	LibraryID   *int
	Tags        []string
	SubLinks    []SubLinkDto
}

// replaceLinkRow overwrites one auto-hidden row in place (Phase 3 replace).
// The caller runs inside a transaction and has already normalized the
// categories. It re-validates that the row is still the auto-hidden match
// for this URL (it may have recovered, been deleted or been edited since
// the prompt), then updates the row, rewrites its sub-URLs, tags and
// sub-links, and resets the failure state so the link is visible again
// and needs 3 fresh consecutive failures to re-hide. SortOrder and
// CreatedAt are kept; the library moves only when in.LibraryID is set
// (nil keeps the row where it is — import replace never relocates a row).
// The row's import source is kept: a replace refreshes content, it does
// not change where the link came from. The stale AI analysis is cleared
// with the probe state (same rule as storeCheckResultSource). The UPDATE
// The manual-ok mark is cleared too: the replacement content was
// never vouched for by an admin (a marked row normally is not
// auto-hidden and so never reaches replace at all, but an
// inconsistent marked+auto-hidden row must not keep the mark on
// content nobody confirmed).
// itself re-checks the auto-hidden match and the caller verifies
// RowsAffected (P2-6): a concurrent replace of the same row cannot
// silently overwrite the first one — the second UPDATE touches 0 rows
// and reports ErrNoRows. It returns the row's stored icon address (empty
// when the row never had one) so the caller can resolve an icon only when
// there is none to keep.
func (a *App) replaceLinkRow(tx *sql.Tx, id int, in replaceLinkInput) (string, error) {
	firstURL := extractFirstURL(in.URL)
	var storedIcon sql.NullString
	var oldTitle string
	if err := tx.QueryRow(a.db.Rebind(`SELECT COALESCE("IconUrl", ''), COALESCE("Title", '') FROM "Links" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()+` AND `+a.db.siteVisibleLinkCond(`"Links"`)+` AND `+autoHiddenMatchSQL), id, firstURL, firstURL).Scan(&storedIcon, &oldTitle); err != nil {
		return "", err
	}
	// P2-1 (global review 2026-12-10): an empty replacement title keeps the
	// old title — falling back to the bare domain here would destroy the real
	// title (the 1C M1 rule: a bare domain is not a title). Only when the old
	// title is empty too does it fall back to "(未命名)".
	if strings.TrimSpace(in.Title) == "" {
		in.Title = oldTitle
		if strings.TrimSpace(in.Title) == "" {
			in.Title = "(未命名)"
		}
	}
	res, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "LinkType" = ?, "GroupName" = ?, "Title" = ?, "Url" = ?, "ExtractCode" = ?, "ExpireAt" = ?, "Platform" = ?, "Version" = ?, "Remark" = ?, "Summary" = ?, "MemoryPoint" = COALESCE(?, "MemoryPoint"), "LibraryId" = COALESCE(?, "LibraryId"), "IsHidden" = ?, "AutoHiddenAt" = NULL, "CheckStatus" = '', "CheckSource" = '', "CheckHttp" = 0, "CheckError" = '', "CheckLatency" = 0, "CheckedAt" = NULL, "CheckFailedAt" = NULL, "CheckFailStreak" = 0, "CheckAi" = '', "CheckAiAt" = NULL, "ManualOkAt" = NULL, "ManualOkBy" = '', "ContentBaseTitle" = '', "ContentBaseFinalUrl" = '', "ContentLastTitle" = '', "ContentLastFinalUrl" = '', "ContentChangedAt" = NULL, "ContentChangeReason" = '' WHERE "Id" = ? AND `+a.db.siteVisibleLinkCond(`"Links"`)+` AND `+autoHiddenMatchSQL),
		in.LinkType, in.GroupName, in.Title, in.URL, nptr(in.ExtractCode), nptr(in.ExpireAt), in.Platform, nptr(in.Version), nptr(in.Remark), nptr(in.Summary), nptr(trimMemoryPointPtr(in.MemoryPoint)), in.LibraryID, a.db.BoolValue(false), id, firstURL, firstURL)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", sql.ErrNoRows
	}
	if err := a.writeLinkDetails(tx, id, in.URL, in.Tags, in.SubLinks); err != nil {
		return "", err
	}
	return storedIcon.String, nil
}

// dictEntryInsert is one dictionary row to create (table is an
// internal constant, never user input).
type dictEntryInsert struct {
	table string
	name  string
}

// insertDictEntriesSorted creates dictionary entries in one global
// order — table name, then normalized (foldKey) name, then spelling —
// deduplicated EqualFold per table. Every link-write path that creates
// dictionary rows (ensureLinkCategories, replaceTags, applyEnrich,
// import batch pre-insert) goes through here, so concurrent
// transactions inserting the same new names contend on the unique
// indexes in the same order instead of speculatively deadlocking
// (PostgreSQL speculative insertion waits on the other transaction's
// uncommitted row). ON CONFLICT DO NOTHING keeps a lost race harmless.
func (a *App) insertDictEntriesSorted(tx *sql.Tx, entries []dictEntryInsert) error {
	seen := map[string]bool{}
	uniq := entries[:0]
	for _, e := range entries {
		e.name = strings.TrimSpace(e.name)
		if e.name == "" {
			continue
		}
		key := e.table + "\x00" + foldKey(e.name)
		if seen[key] {
			continue
		}
		seen[key] = true
		uniq = append(uniq, e)
	}
	sort.Slice(uniq, func(i, j int) bool {
		if uniq[i].table != uniq[j].table {
			return uniq[i].table < uniq[j].table
		}
		if fi, fj := foldKey(uniq[i].name), foldKey(uniq[j].name); fi != fj {
			return fi < fj
		}
		return uniq[i].name < uniq[j].name
	})
	for _, e := range uniq {
		if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "`+e.table+`" ("Name") VALUES (?) ON CONFLICT ("Name") DO NOTHING`), e.name); err != nil {
			return err
		}
	}
	return nil
}

// replaceTags writes link tags in overwrite mode (dedup, auto-create tags).
func (a *App) replaceTags(tx *sql.Tx, linkID int, tags []string) error {
	if _, err := tx.Exec(a.db.Rebind(`DELETE FROM "LinkTags" WHERE "LinkId" = ?`), linkID); err != nil {
		return err
	}
	// Dedup within this request by EqualFold (ToLower misses a few Unicode
	// pairs, e.g. long s ſ vs s), and reuse the dictionary spelling when one
	// differs only by case, so saving a link never recreates a case duplicate.
	// Missing entries are collected first and created in global sorted
	// order (insertDictEntriesSorted), not in request order.
	seenNames := newFoldSet(min(len(tags), maxImportTags+1))
	var names []string
	var missing []dictEntryInsert
	for _, raw := range tags {
		name := strings.TrimSpace(raw)
		if name == "" || !seenNames.add(name) {
			continue
		}
		if _, existing, err := findFoldEntry(tx, "Tags", name, 0); err != nil {
			return err
		} else if existing != "" {
			name = existing
		} else {
			missing = append(missing, dictEntryInsert{table: "Tags", name: name})
		}
		names = append(names, name)
	}
	if err := a.insertDictEntriesSorted(tx, missing); err != nil {
		return err
	}
	for _, name := range names {
		var tagID int
		err := tx.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Tags" WHERE "Name" = ?`), name).Scan(&tagID)
		if err == sql.ErrNoRows {
			// The entry vanished between resolve and insert (concurrent
			// category delete): recreate it. ON CONFLICT swallows a
			// concurrent identical insert — PostgreSQL would otherwise
			// abort the whole transaction on the failed statement.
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

// replaceSubLinks writes sub-links in overwrite mode (maps to the "附属链接" column of the import template).
// Empty values, invalid protocols, and duplicate addresses are dropped; at most 20 are kept,
// so a row can't swallow an entire address book.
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
		// Users often paste "pan.baidu.com/s/xxx" directly; adding the protocol is friendlier than erroring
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

// canonicalCategories holds the link-row spellings of the three category fields
// after ensureLinkCategories ran: each atom is the dictionary spelling when an
// entry differs only by case, otherwise the value exactly as typed. Callers
// must store these (not the raw input) so the link row and the dictionary
// never disagree on case — the merge tool only scans the dictionary, so a
// "web" left on the row would keep reviving the duplicate.
type canonicalCategories struct {
	linkType  string
	groupName string
	platform  string
}

// ensureLinkCategories adds values typed into the link form to the option
// dictionaries (link type / group / platform). Those fields are free text, but
// the dropdowns read only the dictionaries: without this, a newly typed group
// exists on the link yet never shows up as a candidate until the next restart
// backfill.
//
// LinkType stays free text on the admin side by design: the submission
// whitelist (linkTypeWhitelist in handlers_submit.go) constrains the
// submission entry only. A fifth link type written here is stored as-is; only
// its length (linkCapLinkType) and the comma ban are enforced at save time.
func (a *App) ensureLinkCategories(tx *sql.Tx, linkType, groupName, platform string) (canonicalCategories, error) {
	var out canonicalCategories
	var missing []dictEntryInsert
	// foldOne resolves one single-value dictionary entry and returns the
	// spelling the link row should use. A value that matches nothing is
	// returned untouched, so callers keep the exact input unless a fold hit
	// rewrote it; its dictionary row is queued in missing and created
	// afterwards in global sorted order (insertDictEntriesSorted).
	foldOne := func(table, name string) (string, error) {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return name, nil
		}
		// Reuse the existing entry when one differs only by case: the
		// dictionary feeds the dropdowns, and inserting "web" next to "Web"
		// would recreate the case duplicates the merge tool cleans up.
		if _, existing, err := findFoldEntry(tx, table, trimmed, 0); err != nil {
			return "", err
		} else if existing != "" {
			return existing, nil
		}
		missing = append(missing, dictEntryInsert{table: table, name: trimmed})
		return name, nil
	}
	// foldMulti does the same per atom of a comma-separated field, rewriting
	// only the atoms that hit a case-different entry and keeping the original
	// separators and untouched atoms as typed.
	foldMulti := func(table, val string) (string, error) {
		if strings.TrimSpace(val) == "" {
			return val, nil
		}
		parts := strings.Split(val, ",")
		changed := false
		for i, p := range parts {
			atom := strings.TrimSpace(p)
			if atom == "" {
				continue
			}
			c, err := foldOne(table, atom)
			if err != nil {
				return "", err
			}
			if c != atom {
				parts[i] = strings.Replace(p, atom, c, 1)
				changed = true
			}
		}
		if !changed {
			return val, nil
		}
		return strings.Join(parts, ","), nil
	}
	var err error
	if out.linkType, err = foldOne("LinkTypes", linkType); err != nil {
		return out, err
	}
	if out.groupName, err = foldMulti("Groups", groupName); err != nil {
		return out, err
	}
	if out.platform, err = foldMulti("Platforms", platform); err != nil {
		return out, err
	}
	if err := a.insertDictEntriesSorted(tx, missing); err != nil {
		return out, err
	}
	return out, nil
}

// maxSortOrder returns the highest SortOrder in a library (0 when the library is empty).
// Callers append after it so a moved/copied row lands at the end of the list.
func (a *App) maxSortOrder(tx *sql.Tx, libID int) int {
	var maxSort sql.NullInt64
	_ = tx.QueryRow(a.db.Rebind(`SELECT MAX("SortOrder") FROM "Links" WHERE "LibraryId" = ? AND "IsDeleted" = `+a.db.False()), libID).Scan(&maxSort)
	return int(maxSort.Int64)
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
