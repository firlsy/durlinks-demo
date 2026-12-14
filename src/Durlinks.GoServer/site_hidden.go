package main

import (
	"database/sql"
	"sort"
	"strconv"
	"strings"
)

// Site-wide library hiding (IsSiteHidden) is the master switch above the
// web/client channel switches: a hidden library and its links are excluded
// from every surface — public site, client, admin publish list, task and
// check lists, import/create/edit library pickers, dashboard stats and
// ordinary exports — and no new processing task is created for it. The only
// place it stays visible is the manage-libraries dialog (so it can be shown
// again), plus two deliberate exceptions: submission review (a pending
// submission targeting a hidden library stays reviewable and approves into
// it) and the whole-site backup package (data safety). Links with no
// library (LibraryId NULL, legacy rows) keep their current visibility.

// siteVisibleJoinCond is the predicate for a LEFT JOINed PublishLibraries
// alias: rows with no library stay visible, site-hidden ones drop out.
func (d *DB) siteVisibleJoinCond(alias string) string {
	return `(` + alias + `."Id" IS NULL OR ` + alias + `."IsSiteHidden" = ` + d.False() + `)`
}

// siteHiddenLibraryIDs returns the ids of currently site-hidden libraries.
func (d *DB) siteHiddenLibraryIDs() ([]int, error) {
	rows, err := d.sql.Query(`SELECT "Id" FROM "PublishLibraries" WHERE "IsDeleted" = ` + d.False() + ` AND "IsSiteHidden" = ` + d.True() + ` ORDER BY "Id"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// isSiteHiddenLibrary reports whether the library exists and is site-hidden.
func (d *DB) isSiteHiddenLibrary(id int) (bool, error) {
	var n int
	err := d.sql.QueryRow(d.Rebind(`SELECT COUNT(*) FROM "PublishLibraries" WHERE "Id" = ? AND "IsSiteHidden" = `+d.True()), id).Scan(&n)
	return n > 0, err
}

// siteHiddenStats counts hidden libraries and their (non-deleted) links, for
// the dashboard annotation next to the visible-only totals.
func (d *DB) siteHiddenStats() (libraries int, links int, err error) {
	err = d.sql.QueryRow(`SELECT COUNT(*) FROM "PublishLibraries" WHERE "IsDeleted" = ` + d.False() + ` AND "IsSiteHidden" = ` + d.True()).Scan(&libraries)
	if err != nil {
		return 0, 0, err
	}
	// Links count includes residual rows of a soft-deleted hidden library
	// (the predicate below excludes them from visible totals too), so
	// visible total + hidden links = all non-deleted links holds.
	err = d.sql.QueryRow(`SELECT COUNT(*) FROM "Links" l JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"
		WHERE l."IsDeleted" = ` + d.False() + ` AND lib."IsSiteHidden" = ` + d.True()).Scan(&links)
	return libraries, links, err
}

// encodeIDList / decodeIDList persist an id snapshot (check-task excluded
// libraries) as a comma list. (TargetIds/PendingIds use JSON instead; the
// formats differ deliberately — this list is only ever read back whole.)
func encodeIDList(ids []int) string {
	if len(ids) == 0 {
		return ""
	}
	sorted := append([]int(nil), ids...)
	sort.Ints(sorted)
	parts := make([]string, len(sorted))
	for i, id := range sorted {
		parts[i] = strconv.Itoa(id)
	}
	return strings.Join(parts, ",")
}

func decodeIDList(s string) []int {
	var ids []int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if id, err := strconv.Atoi(part); err == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	return ids
}

// excludedLibrariesCond builds the candidate predicate for a check run: links
// in the snapshot-excluded libraries are skipped. An empty snapshot (task
// submitted when nothing was hidden, or a legacy task) excludes nothing, so
// a run already started finishes even if a library is hidden mid-run.
func excludedLibrariesCond(excluded []int) string {
	if len(excluded) == 0 {
		return "(1 = 1)"
	}
	return `(l."LibraryId" IS NULL OR l."LibraryId" NOT IN (` + encodeIDList(excluded) + `))`
}

// siteVisibleTaskCond excludes recognition tasks targeting a site-hidden
// library; NULL-library tasks stay visible. Same predicate as links.
func (d *DB) siteVisibleTaskCond(alias string) string {
	return d.siteVisibleLinkCond(alias)
}

// siteVisibleLinkCond is the predicate for queries over Links without a
// library join: NULL-library rows stay visible, site-hidden ones drop out.
// A soft-deleted library that was site-hidden still excludes its residual
// rows (no IsDeleted condition), matching siteVisibleJoinCond: deleting a
// hidden library must not resurrect its links/tasks in admin surfaces.
func (d *DB) siteVisibleLinkCond(alias string) string {
	return `(` + alias + `."LibraryId" IS NULL OR NOT EXISTS (SELECT 1 FROM "PublishLibraries" sh WHERE sh."Id" = ` + alias + `."LibraryId" AND sh."IsSiteHidden" = ` + d.True() + `))`
}

// lockVisibleLibraryQ re-checks inside a transaction that the target
// library is still usable (exists, not deleted, not site-hidden) and, on
// PostgreSQL, locks its row FOR UPDATE so a concurrent hide cannot commit
// between the check and the caller's write. SQLite serializes writers on
// its single connection, so a plain read inside the write tx suffices.
func (d *DB) lockVisibleLibraryQ(q dbQuerier, id int) (bool, error) {
	query := `SELECT "IsDeleted", "IsSiteHidden" FROM "PublishLibraries" WHERE "Id" = ?`
	if d.pg {
		query += ` FOR UPDATE`
	}
	var deleted, hidden any
	err := q.QueryRow(d.Rebind(query), id).Scan(&deleted, &hidden)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	return !scanBool(deleted) && !scanBool(hidden), nil
}
