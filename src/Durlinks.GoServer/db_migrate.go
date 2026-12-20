package main

// Legacy-database migration (id7 stage 2): add-missing-columns, backfills,
// dictionary repair. Moved verbatim from db.go; same package, no signature
// changes. migrate() calls backfillSubmissionCodes(); both moved together.

import (
	"database/sql"
	"log"
	"strconv"
	"strings"
	"time"
)

// columnExists works with both SQLite PRAGMA and PG information_schema.
func (d *DB) columnExists(table, column string) bool {
	if d.pg {
		var n int
		// pgx only accepts $n placeholders; Rebind is mandatory here or the query always
		// fails and the migration would rerun on every startup.
		err := d.sql.QueryRow(d.Rebind(`SELECT COUNT(*) FROM information_schema.columns WHERE lower(table_name)=lower(?) AND lower(column_name)=lower(?)`), table, column).Scan(&n)
		return err == nil && n > 0
	}
	rows, err := d.sql.Query(`PRAGMA table_info("` + table + `")`)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid     int
			name    string
			ctype   string
			notnull int
			dflt    any
			pk      int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil {
			if strings.EqualFold(name, column) {
				return true
			}
		}
	}
	return false
}

// execIgnore runs a best-effort migration statement. Failures are logged,
// never silent: a swallowed ALTER/CREATE here surfaces later as a missing
// column/index with no trace of the original error.
func (d *DB) execIgnore(sqlText string) {
	if _, err := d.sql.Exec(d.Rebind(sqlText)); err != nil {
		log.Printf("迁移语句失败（继续启动）: %v | %s", err, sqlText)
	}
}

// execArgs executes with parameters (placeholders rewritten per dialect); any statement
// carrying external values or user-entered text must go through this.
func (d *DB) execArgs(sqlText string, args ...any) {
	_, _ = d.sql.Exec(d.Rebind(sqlText), args...)
}

// migrate adds missing columns and tables to legacy databases.
func (d *DB) migrate() error {
	// TokenVersion: invalidates old JWTs after a password change
	if !d.columnExists("Users", "TokenVersion") {
		d.execIgnore(`ALTER TABLE "Users" ADD COLUMN "TokenVersion" INTEGER NOT NULL DEFAULT 0`)
	}
	// PersonalTheme: per-account admin theme ('' = follow site theme).
	if !d.columnExists("Users", "PersonalTheme") {
		d.execIgnore(`ALTER TABLE "Users" ADD COLUMN "PersonalTheme" TEXT NOT NULL DEFAULT ''`)
	}
	// Disabled: super admin can suspend an account without deleting it
	// (Phase 4-5 item 11); login refuses disabled accounts.
	if !d.columnExists("Users", "Disabled") {
		if d.pg {
			d.execIgnore(`ALTER TABLE "Users" ADD COLUMN "Disabled" boolean NOT NULL DEFAULT FALSE`)
		} else {
			d.execIgnore(`ALTER TABLE "Users" ADD COLUMN "Disabled" INTEGER NOT NULL DEFAULT 0`)
		}
	}
	if !d.columnExists("Links", "LibraryId") {
		if _, err := d.sql.Exec(`ALTER TABLE "Links" ADD COLUMN "LibraryId" INTEGER NULL`); err != nil &&
			!strings.Contains(strings.ToLower(err.Error()), "duplicate") {
			return err
		}
	}
	// Index after the column exists (never in schemaStatements — see the
	// IX_Links_IsStarred note there; a legacy PG database without LibraryId
	// would crash-loop on the schema-stage index).
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_Links_LibraryId" ON "Links" ("LibraryId")`)
	// Submission states: 0=normal link, 1=pending review, 2=approved, 3=rejected
	if !d.columnExists("Links", "SubmissionState") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "SubmissionState" INTEGER NOT NULL DEFAULT 0`)
	}
	// The index must be created after the column is added: on legacy databases without the
	// column, creating the index first would fail startup outright.
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_Links_SubmissionState" ON "Links" ("SubmissionState")`)
	// Submission batch number: one submission generates a Submissions.Id and links attach
	// to that batch; the admin console views/reviews by batch.
	if !d.columnExists("Links", "SubmissionId") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "SubmissionId" INTEGER NULL`)
	}
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_Links_SubmissionId" ON "Links" ("SubmissionId")`)
	// Repair batches frozen in "pending" by previously soft-deleted pending items (they
	// were invisible to review but still counted as pending). A deleted pending item is
	// treated as rejected, then pending batches are recomputed once; idempotent.
	d.execIgnore(`UPDATE "Links" SET "SubmissionState" = 3 WHERE "IsDeleted" = ` + d.True() + ` AND "SubmissionState" = 1`)
	d.execIgnore(`UPDATE "Submissions" SET "Status" = CASE
		WHEN EXISTS (SELECT 1 FROM "Links" l WHERE l."SubmissionId" = "Submissions"."Id" AND l."SubmissionState" = 1) THEN 0
		WHEN NOT EXISTS (SELECT 1 FROM "Links" l WHERE l."SubmissionId" = "Submissions"."Id" AND l."SubmissionState" <> 3) THEN 2
		WHEN NOT EXISTS (SELECT 1 FROM "Links" l WHERE l."SubmissionId" = "Submissions"."Id" AND l."SubmissionState" <> 2) THEN 1
		ELSE 3 END
		WHERE "Status" = 0`)
	// Mark existing submission links with source "submission" (ImportSource=2): older
	// versions created them with manual import (0); correct idempotently by batch number
	// so the source badge in the list displays properly.
	d.execIgnore(`UPDATE "Links" SET "ImportSource" = 2 WHERE "ImportSource" = 0 AND "SubmissionId" IS NOT NULL`)
	// Submission code (UI-facing ID): added after the sequential format, so legacy batches get
	// one minted from their own CreatedAt. Runs before the unique index below.
	if !d.columnExists("Submissions", "Code") {
		d.execIgnore(`ALTER TABLE "Submissions" ADD COLUMN "Code" TEXT NOT NULL DEFAULT ''`)
	}
	if err := d.backfillSubmissionCodes(); err != nil {
		return err
	}
	// Partial index: legacy rows the backfill skipped (and fixtures that insert batches
	// directly) may keep an empty code, and those must not collide with each other.
	d.execIgnore(`CREATE UNIQUE INDEX IF NOT EXISTS "IX_Submissions_Code" ON "Submissions" ("Code") WHERE "Code" <> ''`)
	// Tags written by users during submission are staged here; tags and associations are
	// only created after approval, so unapproved/rejected submissions cannot flood the
	// category tables with junk tags.
	if !d.columnExists("Links", "PendingTags") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "PendingTags" TEXT NOT NULL DEFAULT ''`)
	}
	if !d.columnExists("LlmConfigs", "Name") {
		d.execIgnore(`ALTER TABLE "LlmConfigs" ADD COLUMN "Name" TEXT NOT NULL DEFAULT ''`)
	}
	if !d.columnExists("LlmConfigs", "IsDefault") {
		// PostgreSQL boolean columns must use boolean; INTEGER would fail pgx writes with a type mismatch.
		if d.pg {
			d.execIgnore(`ALTER TABLE "LlmConfigs" ADD COLUMN "IsDefault" boolean NOT NULL DEFAULT FALSE`)
		} else {
			d.execIgnore(`ALTER TABLE "LlmConfigs" ADD COLUMN "IsDefault" INTEGER NOT NULL DEFAULT 0`)
		}
	}
	if !d.columnExists("LlmConfigs", "Protocol") {
		d.execIgnore(`ALTER TABLE "LlmConfigs" ADD COLUMN "Protocol" TEXT NOT NULL DEFAULT 'openai'`)
	}
	if !d.columnExists("LlmConfigs", "ModelsJson") {
		d.execIgnore(`ALTER TABLE "LlmConfigs" ADD COLUMN "ModelsJson" TEXT NOT NULL DEFAULT ''`)
	}
	if !d.columnExists("LlmConfigs", "RetryPolicy") {
		d.execIgnore(`ALTER TABLE "LlmConfigs" ADD COLUMN "RetryPolicy" TEXT NOT NULL DEFAULT 'default'`)
	}
	if !d.columnExists("LlmConfigs", "MaxRetries") {
		d.execIgnore(`ALTER TABLE "LlmConfigs" ADD COLUMN "MaxRetries" INTEGER NOT NULL DEFAULT 8`)
	}
	if !d.columnExists("LlmConfigs", "RetryOn") {
		d.execIgnore(`ALTER TABLE "LlmConfigs" ADD COLUMN "RetryOn" TEXT NOT NULL DEFAULT 'empty,rate_limit,server,timeout,network'`)
	}
	// Link check columns: added for legacy databases so the panel works without a
	// manual migration. Defaults keep every existing link "未检测".
	tsType := "TEXT"
	if d.pg {
		tsType = "timestamp with time zone"
	}
	for _, col := range []struct{ name, ddl string }{
		{"CheckStatus", `ALTER TABLE "Links" ADD COLUMN "CheckStatus" TEXT NOT NULL DEFAULT ''`},
		{"CheckHttp", `ALTER TABLE "Links" ADD COLUMN "CheckHttp" INTEGER NOT NULL DEFAULT 0`},
		{"CheckError", `ALTER TABLE "Links" ADD COLUMN "CheckError" TEXT NOT NULL DEFAULT ''`},
		{"CheckLatency", `ALTER TABLE "Links" ADD COLUMN "CheckLatency" INTEGER NOT NULL DEFAULT 0`},
		{"CheckedAt", `ALTER TABLE "Links" ADD COLUMN "CheckedAt" ` + tsType + ` NULL`},
		{"CheckAi", `ALTER TABLE "Links" ADD COLUMN "CheckAi" TEXT NOT NULL DEFAULT ''`},
		{"CheckAiAt", `ALTER TABLE "Links" ADD COLUMN "CheckAiAt" ` + tsType + ` NULL`},
		// CheckSource records which probe produced the current CheckStatus:
		// 'server' (server-side HEAD/GET) or 'browser' (admin-page fetch). It is
		// admin-only (never sent to the public list) and is overwritten by the
		// next probe, whichever source runs it.
		{"CheckSource", `ALTER TABLE "Links" ADD COLUMN "CheckSource" TEXT NOT NULL DEFAULT ''`},
		// CheckFailedAt is the start of the current failure streak (Phase 2
		// digest: "新增失效" counts streaks, not re-probes). It is NULL
		// while the link is healthy or never checked.
		{"CheckFailedAt", `ALTER TABLE "Links" ADD COLUMN "CheckFailedAt" ` + tsType + ` NULL`},
		// CheckFailStreak counts consecutive failed probes (Phase 3
		// auto-hide: 3 in a row hides the link from the public list).
		// It resets to 0 on the next healthy verdict. Legacy rows start
		// at 0: they need 3 fresh consecutive failures to auto-hide, so
		// the deploy never hides a batch of old links at once.
		{"CheckFailStreak", `ALTER TABLE "Links" ADD COLUMN "CheckFailStreak" INTEGER NOT NULL DEFAULT 0`},
		// AutoHiddenAt marks an IsHidden set by the Phase 3 auto-hide
		// (NULL = manually hidden or visible). It is what lets a healthy
		// probe tell "I hid this, I can unhide it" apart from a manual
		// hide, which a probe must never undo.
		{"AutoHiddenAt", `ALTER TABLE "Links" ADD COLUMN "AutoHiddenAt" ` + tsType + ` NULL`},
	} {
		if !d.columnExists("Links", col.name) {
			d.execIgnore(col.ddl)
		}
	}
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_Links_CheckStatus" ON "Links" ("CheckStatus")`)
	// Backfill the streak start for legacy failed rows: their last probe time
	// is the best available approximation. Idempotent (only NULL rows move).
	d.execIgnore(`UPDATE "Links" SET "CheckFailedAt" = "CheckedAt" WHERE "CheckFailedAt" IS NULL AND "CheckedAt" IS NOT NULL AND ` + checkFailedSQL(`"CheckStatus"`))

	// Weekly digest settings (Phase 2) on the single-row notify config.
	if !d.columnExists("NotifyConfigs", "DigestEnabled") {
		// PostgreSQL boolean columns must use boolean; INTEGER would fail pgx writes with a type mismatch.
		if d.pg {
			d.execIgnore(`ALTER TABLE "NotifyConfigs" ADD COLUMN "DigestEnabled" boolean NOT NULL DEFAULT FALSE`)
		} else {
			d.execIgnore(`ALTER TABLE "NotifyConfigs" ADD COLUMN "DigestEnabled" INTEGER NOT NULL DEFAULT 0`)
		}
	}
	if !d.columnExists("NotifyConfigs", "DigestCron") {
		d.execIgnore(`ALTER TABLE "NotifyConfigs" ADD COLUMN "DigestCron" TEXT NOT NULL DEFAULT '0 9 * * 1'`)
	}
	if !d.columnExists("NotifyConfigs", "DigestLastSentAt") {
		d.execIgnore(`ALTER TABLE "NotifyConfigs" ADD COLUMN "DigestLastSentAt" ` + tsType + ` NULL`)
	}
	if !d.columnExists("NotifyConfigs", "DigestLastDeliveredAt") {
		d.execIgnore(`ALTER TABLE "NotifyConfigs" ADD COLUMN "DigestLastDeliveredAt" ` + tsType + ` NULL`)
	}

	// Site icons: resolved from the link's page right after saving (site_icon.go).
	// IconUrl keeps only the image address, so the icon survives an external CDN
	// change of mind no more than a plain <img> would; IconAt records the last
	// attempt so 补图标 can rotate through the misses instead of retrying the same
	// dead hosts first.
	if !d.columnExists("Links", "IconUrl") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "IconUrl" TEXT NOT NULL DEFAULT ''`)
	}
	if !d.columnExists("Links", "IconAt") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "IconAt" ` + tsType + ` NULL`)
	}

	// Featured channel (Phase 6 item 3 star): IsStarred marks a link the
	// admin starred in the console; StarredAt is the star time — the
	// featured list orders by it, newest first. Visibility stays derived:
	// a starred link still needs IsHidden=false, SubmissionState<>1 and a
	// web-visible library to appear in featured, so hiding one drops it
	// from featured while the star itself is kept.
	if !d.columnExists("Links", "IsStarred") {
		if d.pg {
			d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "IsStarred" boolean NOT NULL DEFAULT FALSE`)
		} else {
			d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "IsStarred" INTEGER NOT NULL DEFAULT 0`)
		}
	}
	if !d.columnExists("Links", "StarredAt") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "StarredAt" ` + tsType + ` NULL`)
	}
	// F round manual featured order: StarredSort > 0 is the admin's
	// hand-set position (1-based, ascending first); 0 means "not manually
	// ordered" and those rows follow, newest-starred first. No index:
	// the featured set is curated-small and IX_Links_IsStarred already
	// narrows it; an index here would also have to live after this ALTER
	// anyway (the IX_Links_IsStarred lesson).
	if !d.columnExists("Links", "StarredSort") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "StarredSort" INTEGER NOT NULL DEFAULT 0`)
	}
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_Links_IsStarred" ON "Links" ("IsStarred")`)

	// Click statistics (Phase 6 item 4): ClickCount counts public-page
	// clicks on the link's main URL (beacon endpoint); LastClickedAt is
	// the most recent one. The hot list orders by ClickCount. The index
	// lives here, after the columns exist — never in schemaStatements
	// (see the IX_Links_IsStarred note there).
	if !d.columnExists("Links", "ClickCount") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "ClickCount" INTEGER NOT NULL DEFAULT 0`)
	}
	if !d.columnExists("Links", "LastClickedAt") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "LastClickedAt" ` + tsType + ` NULL`)
	}
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_Links_ClickCount" ON "Links" ("ClickCount")`)

	// Memory point / internal note (E round): a one-line admin-only
	// takeaway merged with the internal-notes field. Never shown on the
	// public page and never matched by public keyword search (store.go
	// only ORs it in for the admin query). No index: keyword search is a
	// LIKE scan either way, and an index here would have to live after
	// this ALTER anyway (the IX_Links_IsStarred lesson).
	if !d.columnExists("Links", "MemoryPoint") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "MemoryPoint" TEXT NOT NULL DEFAULT ''`)
	}

	// Manual-ok mark （人工可用）: an admin vouches that a link works even
	// though probes fail (anti-bot challenge, login wall, region block).
	// ManualOkAt is when, ManualOkBy who; while set, CheckStatus stays
	// 'ok' with CheckSource 'manual' and probe verdicts no longer land
	// (checks.go). No index: the mark is read per-row with the link, and
	// an index here would have to live after this ALTER anyway (the
	// IX_Links_IsStarred lesson).
	if !d.columnExists("Links", "ManualOkAt") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "ManualOkAt" ` + tsType + ` NULL`)
	}
	if !d.columnExists("Links", "ManualOkBy") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "ManualOkBy" TEXT NOT NULL DEFAULT ''`)
	}

	// Content-change monitoring (queue round 2): baseline + latest
	// page title / landing URL from server probes, plus the sticky
	// 内容已变 flag. Admin-only, never in the public DTO. The partial
	// index lives here, after the ALTERs (the IX_Links_IsStarred
	// lesson), and only covers flagged rows.
	for _, col := range []string{"ContentBaseTitle", "ContentBaseFinalUrl", "ContentLastTitle", "ContentLastFinalUrl", "ContentChangeReason"} {
		if !d.columnExists("Links", col) {
			d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "` + col + `" TEXT NOT NULL DEFAULT ''`)
		}
	}
	if !d.columnExists("Links", "ContentChangedAt") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "ContentChangedAt" ` + tsType + ` NULL`)
	}
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_Links_ContentChangedAt" ON "Links" ("ContentChangedAt")`)

	// Submission AI recognition archive: the review dialog's recognition
	// result (submissionRecognizeItem JSON) + when it ran, so closing the
	// dialog or refreshing the page does not lose the preview and force
	// a second model call. Admin-only, never in the public DTO; cleared
	// when the entry is decided or manually edited (handlers), and
	// treated as stale when the stored URL no longer matches the row.
	// No index: read per-row with the batch detail.
	if !d.columnExists("Links", "AiRecogJson") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "AiRecogJson" TEXT NOT NULL DEFAULT ''`)
	}
	if !d.columnExists("Links", "AiRecogAt") {
		d.execIgnore(`ALTER TABLE "Links" ADD COLUMN "AiRecogAt" ` + tsType + ` NULL`)
	}

	// Site-wide library hiding: IsSiteHidden is the master switch above the
	// web/client channel switches. A hidden library (and its links) vanishes
	// from every surface except the manage-libraries dialog; data is kept and
	// the channel switches are preserved for when it is shown again.
	if !d.columnExists("PublishLibraries", "IsSiteHidden") {
		if d.pg {
			d.execIgnore(`ALTER TABLE "PublishLibraries" ADD COLUMN "IsSiteHidden" boolean NOT NULL DEFAULT FALSE`)
		} else {
			d.execIgnore(`ALTER TABLE "PublishLibraries" ADD COLUMN "IsSiteHidden" INTEGER NOT NULL DEFAULT 0`)
		}
	}
	// Check tasks snapshot the site-hidden library ids at submit time: a run
	// already started finishes its candidates even if a library is hidden
	// mid-run, while new runs exclude the then-hidden set.
	if !d.columnExists("CheckTasks", "ExcludedLibraryIds") {
		d.execIgnore(`ALTER TABLE "CheckTasks" ADD COLUMN "ExcludedLibraryIds" TEXT NOT NULL DEFAULT ''`)
	}
	// Per-task target snapshot table (2026-12-14 overlap fix). New table, so
	// CREATE TABLE + index here is safe on legacy databases; schemaStatements
	// creates it too, this is belt-and-braces for any path that reaches
	// migrate without the schema pass. Active legacy tasks get their target
	// rows materialised lazily on first claim (ensureCheckTaskTargets).
	if d.pg {
		d.execIgnore(`CREATE TABLE IF NOT EXISTS "CheckTaskTargets" ("TaskId" INTEGER NOT NULL, "LinkId" INTEGER NOT NULL, "Seq" INTEGER NOT NULL, "Done" boolean NOT NULL DEFAULT FALSE, PRIMARY KEY ("TaskId", "LinkId"))`)
	} else {
		d.execIgnore(`CREATE TABLE IF NOT EXISTS "CheckTaskTargets" ("TaskId" INTEGER NOT NULL, "LinkId" INTEGER NOT NULL, "Seq" INTEGER NOT NULL, "Done" INTEGER NOT NULL DEFAULT 0, PRIMARY KEY ("TaskId", "LinkId"))`)
	}
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_CheckTaskTargets_TaskDoneSeq" ON "CheckTaskTargets" ("TaskId", "Done", "Seq")`)
	// Orphan snapshot cleanup: rows for terminal or vanished tasks can
	// never be probed again (a finish path that failed mid-cleanup, a
	// legacy materialisation racing a stop). Active tasks keep theirs.
	d.execIgnore(`DELETE FROM "CheckTaskTargets" WHERE "TaskId" NOT IN (SELECT "Id" FROM "CheckTasks" WHERE "Status" IN ('queued','running','paused'))`)

	// B-round tables (check history / audit log / daily clicks). Brand-new
	// tables, created here in migrate() only — never in schemaStatements —
	// so a legacy database gets table + indexes together, after every
	// column they reference exists (the IX_Links_IsStarred lesson).
	// Init always runs migrate() after the schema pass, so fresh installs
	// get them too. Timestamp columns are TEXT holding isoTime values on
	// both engines: the retention sweep compares them as text, which is
	// chronological for the fixed UTC format, and no dialect-specific
	// timestamp type is needed. ClickDaily.Day is an Asia/Shanghai
	// YYYY-MM-DD (see clickLocation in history_clicks.go).
	idPK := func(name string) string {
		if d.pg {
			return `integer GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY`
		}
		return `INTEGER NOT NULL CONSTRAINT "` + name + `" PRIMARY KEY AUTOINCREMENT`
	}
	// CheckHistory: one row per probe verdict that landed on the link,
	// plus unapplied browser verdicts (Applied=false); TaskId is NULL
	// outside a check task. Url/StreakAfter/HiddenAfter/Applied were
	// added after the table first shipped, so they are nullable and
	// pre-existing rows keep NULL (the DTO surfaces that as nil).
	boolCol := "INTEGER"
	if d.pg {
		boolCol = "boolean"
	}
	d.execIgnore(`CREATE TABLE IF NOT EXISTS "CheckHistory" (
		"Id" ` + idPK("PK_CheckHistory") + `,
		"LinkId" INTEGER NOT NULL,
		"CheckedAt" TEXT NOT NULL,
		"Status" TEXT,
		"Source" TEXT,
		"HttpCode" INTEGER,
		"Error" TEXT,
		"LatencyMs" INTEGER,
		"TaskId" INTEGER NULL,
		"Url" TEXT,
		"StreakAfter" INTEGER,
		"HiddenAfter" ` + boolCol + `,
		"Applied" ` + boolCol + `,
		"ContentChange" TEXT
	)`)
	// Databases that already have CheckHistory from the first B-round
	// build get the four columns added here, in migrate() only — never
	// an index or schema-stage statement referencing them (the
	// IX_Links_IsStarred lesson).
	if !d.columnExists("CheckHistory", "Url") {
		d.execIgnore(`ALTER TABLE "CheckHistory" ADD COLUMN "Url" TEXT`)
	}
	if !d.columnExists("CheckHistory", "StreakAfter") {
		d.execIgnore(`ALTER TABLE "CheckHistory" ADD COLUMN "StreakAfter" INTEGER`)
	}
	if !d.columnExists("CheckHistory", "HiddenAfter") {
		d.execIgnore(`ALTER TABLE "CheckHistory" ADD COLUMN "HiddenAfter" ` + boolCol)
	}
	if !d.columnExists("CheckHistory", "Applied") {
		d.execIgnore(`ALTER TABLE "CheckHistory" ADD COLUMN "Applied" ` + boolCol)
	}
	// Content-change event text (queue round 2): non-empty only on
	// the probe that raised/updated/cleared the 内容已变 flag.
	if !d.columnExists("CheckHistory", "ContentChange") {
		d.execIgnore(`ALTER TABLE "CheckHistory" ADD COLUMN "ContentChange" TEXT`)
	}
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_CheckHistory_Link_Checked" ON "CheckHistory" ("LinkId", "CheckedAt")`)
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_CheckHistory_CheckedAt" ON "CheckHistory" ("CheckedAt")`)
	// AuditLog: admin write-operation audit trail (written by the audit
	// lane; created here so both lanes share one migration point).
	d.execIgnore(`CREATE TABLE IF NOT EXISTS "AuditLog" (
		"Id" ` + idPK("PK_AuditLog") + `,
		"Actor" TEXT,
		"ActorId" INTEGER,
		"Action" TEXT,
		"TargetType" TEXT,
		"TargetId" TEXT,
		"Detail" TEXT,
		"Ip" TEXT,
		"CreatedAt" TEXT
	)`)
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_AuditLog_CreatedAt" ON "AuditLog" ("CreatedAt")`)
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_AuditLog_Actor_CreatedAt" ON "AuditLog" ("Actor", "CreatedAt")`)
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_AuditLog_Action_CreatedAt" ON "AuditLog" ("Action", "CreatedAt")`)
	// ClickDaily: per-link per-day (Asia/Shanghai) click counts behind
	// the weekly
	// hot list (?hot=week) and the admin clicks7d column.
	d.execIgnore(`CREATE TABLE IF NOT EXISTS "ClickDaily" (
		"LinkId" INTEGER NOT NULL,
		"Day" TEXT NOT NULL,
		"Count" INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY ("LinkId", "Day")
	)`)
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_ClickDaily_Day" ON "ClickDaily" ("Day")`)
	// SiteSettings: single-row site preferences (admin/public themes).
	// New table only — safe on legacy databases; loadThemes degrades to
	// the default theme when the row/table is absent.
	d.execIgnore(`CREATE TABLE IF NOT EXISTS "SiteSettings" (
		"Id" INTEGER NOT NULL PRIMARY KEY,
		"AdminTheme" TEXT,
		"PublicTheme" TEXT,
		"UpdatedAt" TEXT
	)`)
	// Site information columns (站点信息 tab): added after the table
	// exists so legacy databases that already have SiteSettings get the
	// new columns too. Empty = built-in DurLinks-demo branding.
	for _, col := range []string{"SiteName", "SiteShortName", "SiteSubtitle", "SiteContact", "SiteIcp", "SiteCopyright"} {
		if !d.columnExists("SiteSettings", col) {
			d.execIgnore(`ALTER TABLE "SiteSettings" ADD COLUMN "` + col + `" TEXT NOT NULL DEFAULT ''`)
		}
	}
	// Custom brand icons (Logo/favicon upload): DB blobs so the
	// whole-site backup (full DB dump) carries them. Added in
	// migrate() only, after the table exists.
	blobType := "BLOB"
	if d.pg {
		blobType = "BYTEA"
	}
	for _, col := range []string{"LogoData", "FaviconData"} {
		if !d.columnExists("SiteSettings", col) {
			d.execIgnore(`ALTER TABLE "SiteSettings" ADD COLUMN "` + col + `" ` + blobType)
		}
	}
	for _, col := range []string{"LogoMime", "FaviconMime"} {
		if !d.columnExists("SiteSettings", col) {
			d.execIgnore(`ALTER TABLE "SiteSettings" ADD COLUMN "` + col + `" TEXT NOT NULL DEFAULT ''`)
		}
	}
	for _, col := range []string{"LogoVersion", "FaviconVersion"} {
		if !d.columnExists("SiteSettings", col) {
			d.execIgnore(`ALTER TABLE "SiteSettings" ADD COLUMN "` + col + `" INTEGER NOT NULL DEFAULT 0`)
		}
	}
	// ShareDailyLimit: per-IP daily cap on minting 收纳箱 share links,
	// super-admin configurable (0 = unlimited). Column default is the
	// product default so existing rows/installs land on it.
	if !d.columnExists("SiteSettings", "ShareDailyLimit") {
		d.execIgnore(`ALTER TABLE "SiteSettings" ADD COLUMN "ShareDailyLimit" INTEGER NOT NULL DEFAULT ` +
			strconv.Itoa(shareBoxDailyDefault))
	}
	// ShareBoxEnabled: 收纳箱 master switch (super-admin configurable,
	// default on). Off hides the front box UI and refuses minting;
	// already-minted share links keep working until expiry.
	if !d.columnExists("SiteSettings", "ShareBoxEnabled") {
		d.execIgnore(`ALTER TABLE "SiteSettings" ADD COLUMN "ShareBoxEnabled" INTEGER NOT NULL DEFAULT 1`)
	}
	// Front-end controls （前台管控）: super-admin switches/values for
	// the public site, added in migrate() only. Column defaults are
	// the product defaults so existing rows land on them.
	for _, col := range []struct{ name, ddl string }{
		{"SubmitEnabled", `INTEGER NOT NULL DEFAULT 1`},
		{"AnnouncementEnabled", `INTEGER NOT NULL DEFAULT 0`},
		{"AnnouncementText", `TEXT NOT NULL DEFAULT ''`},
		{"FeaturedTabEnabled", `INTEGER NOT NULL DEFAULT 1`},
		{"HotTabEnabled", `INTEGER NOT NULL DEFAULT 1`},
		{"RssEnabled", `INTEGER NOT NULL DEFAULT 1`},
		{"FrontPageSize", `INTEGER NOT NULL DEFAULT ` + strconv.Itoa(frontPageSizeDefault)},
		{"FrontDefaultSort", `TEXT NOT NULL DEFAULT '` + frontSortLatest + `'`},
		{"MaintenanceEnabled", `INTEGER NOT NULL DEFAULT 0`},
		{"MaintenanceText", `TEXT NOT NULL DEFAULT ''`},
		{"ShareExpireDays", `INTEGER NOT NULL DEFAULT ` + strconv.Itoa(shareExpireDaysDefault)},
	} {
		if !d.columnExists("SiteSettings", col.name) {
			d.execIgnore(`ALTER TABLE "SiteSettings" ADD COLUMN "` + col.name + `" ` + col.ddl)
		}
	}

	// ShareBoxes: 收纳箱分享短码 (public share box). New table only,
	// created here in migrate() with its indexes — never in
	// schemaStatements (the IX_Links_IsStarred lesson). LinkIds is a
	// JSON array of publicly visible link ids at mint time; the share
	// page re-checks visibility per view. Timestamps are isoTime TEXT
	// like the other B-round tables; ExpiresAt NULL = never expires
	// (minting stamps the configured expiry).
	d.execIgnore(`CREATE TABLE IF NOT EXISTS "ShareBoxes" (
		"Id" ` + idPK("PK_ShareBoxes") + `,
		"Code" TEXT NOT NULL,
		"LinkIds" TEXT NOT NULL,
		"CreatedAt" TEXT NOT NULL,
		"ExpiresAt" TEXT NULL
	)`)
	d.execIgnore(`CREATE UNIQUE INDEX IF NOT EXISTS "UX_ShareBoxes_Code" ON "ShareBoxes" ("Code")`)
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_ShareBoxes_ExpiresAt" ON "ShareBoxes" ("ExpiresAt")`)

	// FeedbackEnabled / FeedbackHourlyLimit: 问题反馈 master switch
	// (default on) and per-IP hourly cap (0 = unlimited), super-admin
	// configurable next to the 收纳箱 switch/cap. Column defaults are
	// the product defaults so existing rows land on them.
	if !d.columnExists("SiteSettings", "FeedbackEnabled") {
		d.execIgnore(`ALTER TABLE "SiteSettings" ADD COLUMN "FeedbackEnabled" INTEGER NOT NULL DEFAULT 1`)
	}
	if !d.columnExists("SiteSettings", "FeedbackHourlyLimit") {
		d.execIgnore(`ALTER TABLE "SiteSettings" ADD COLUMN "FeedbackHourlyLimit" INTEGER NOT NULL DEFAULT ` +
			strconv.Itoa(feedbackHourlyDefault))
	}

	// DefaultLanguage: site-wide front language （全站默认语言）,
	// super-admin configurable in 系统设置 → 站点信息； visitors can
	// override it with the header switcher (cookie). Default zh-CN
	// so existing installs render exactly as before.
	if !d.columnExists("SiteSettings", "DefaultLanguage") {
		d.execIgnore(`ALTER TABLE "SiteSettings" ADD COLUMN "DefaultLanguage" TEXT NOT NULL DEFAULT 'zh-CN'`)
	}

	// Feedbacks: visitor 问题反馈 rows, handled in 前端管理. New table
	// only, created here in migrate() with its indexes — never in
	// schemaStatements. Status 0 = unread, 1 = handled; timestamps
	// are isoTime TEXT like ShareBoxes.
	d.execIgnore(`CREATE TABLE IF NOT EXISTS "Feedbacks" (
		"Id" ` + idPK("PK_Feedbacks") + `,
		"Type" TEXT NOT NULL,
		"Content" TEXT NOT NULL,
		"Contact" TEXT NOT NULL DEFAULT '',
		"IP" TEXT NOT NULL DEFAULT '',
		"Status" INTEGER NOT NULL DEFAULT 0,
		"CreatedAt" TEXT NOT NULL,
		"HandledAt" TEXT NULL,
		"HandledBy" TEXT NULL
	)`)
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_Feedbacks_Status" ON "Feedbacks" ("Status", "Id")`)
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_Feedbacks_IP_CreatedAt" ON "Feedbacks" ("IP", "CreatedAt")`)

	// ApiTokens: native-client API tokens (api_tokens.go). New table
	// only, created here in migrate() with its indexes — never in
	// schemaStatements. Only the SHA-256 hash of the plaintext token is
	// stored; ExpiresAt NULL = never expires, LastUsedAt NULL = unused.
	// No foreign key (the schema has none anywhere): authentication
	// joins Users, so a deleted owner's tokens stop matching.
	// Timestamps are isoTime TEXT on both engines, like Feedbacks.
	d.execIgnore(`CREATE TABLE IF NOT EXISTS "ApiTokens" (
		"Id" ` + idPK("PK_ApiTokens") + `,
		"UserId" INTEGER NOT NULL,
		"Name" TEXT NOT NULL,
		"Remark" TEXT NOT NULL DEFAULT '',
		"TokenHash" TEXT NOT NULL,
		"Scope" TEXT NOT NULL,
		"ExpiresAt" TEXT NULL,
		"LastUsedAt" TEXT NULL,
		"CreatedAt" TEXT NOT NULL
	)`)
	d.execIgnore(`CREATE UNIQUE INDEX IF NOT EXISTS "UX_ApiTokens_TokenHash" ON "ApiTokens" ("TokenHash")`)
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_ApiTokens_UserId" ON "ApiTokens" ("UserId")`)

	// Notification matrix （事件 × 渠道） + per-event templates for
	// 链接监测/问题反馈 (the submission template stays in
	// NotifyConfigs.Template). Cell defaults are 1 = the pre-matrix
	// behaviour (every event to every enabled channel); empty
	// template = built-in default text.
	for _, col := range []string{
		"NotifySubmissionDing", "NotifySubmissionMail",
		"NotifyCheckDing", "NotifyCheckMail",
		"NotifyFeedbackDing", "NotifyFeedbackMail",
	} {
		if !d.columnExists("SiteSettings", col) {
			d.execIgnore(`ALTER TABLE "SiteSettings" ADD COLUMN "` + col + `" INTEGER NOT NULL DEFAULT 1`)
		}
	}
	for _, col := range []string{"NotifyTemplateCheck", "NotifyTemplateFeedback"} {
		if !d.columnExists("SiteSettings", col) {
			d.execIgnore(`ALTER TABLE "SiteSettings" ADD COLUMN "` + col + `" TEXT NOT NULL DEFAULT ''`)
		}
	}

	// A recognition task runs in a goroutine: a task still marked running after a
	// restart has no worker behind it, so it must not sit in "识别中" forever.
	d.execIgnore(`UPDATE "ImportTasks" SET "Status" = 'failed', "Message" = '服务重启，识别已中止，可点「重新识别」' WHERE "Status" = 'running'`)
	// A task claimed as importing when the process died goes back to ready:
	// import dedupes by URL, so re-importing is safe.
	d.execIgnore(`UPDATE "ImportTasks" SET "Status" = 'ready', "Message" = '服务重启，导入已中止，可重新导入' WHERE "Status" = 'importing'`)
	// Same rule for the link-check queue, but with the opposite landing state:
	// a check task interrupted by a restart goes back to the queue (progress
	// kept) instead of failing, so it resumes on the next worker pass. A
	// browser-source claim does not survive a restart either: the page must
	// claim the task again before probing resumes.
	d.execIgnore(`UPDATE "CheckTasks" SET "Status" = 'queued', "ClaimedBy" = '', "ClaimedAt" = NULL, "LeaseUntil" = NULL WHERE "Status" = 'running'`)
	d.execIgnore(`UPDATE "LlmConfigs" SET "Name" = '默认配置' WHERE "Name" = ''`)
	d.execIgnore(`UPDATE "LlmConfigs" SET "ModelsJson" = '["' || "Model" || '"]' WHERE "ModelsJson" = '' AND "Model" <> ''`)
	return nil
}

// backfillSubmissionCodes mints a code for batches created before the "Code" column existed.
// The date part comes from CreatedAt, so a historical batch still reads as submitted on its
// own day; the code is written once and never regenerated, keeping IDs printed in earlier
// notification messages valid. Idempotent: rows that already have a code are skipped.
func (d *DB) backfillSubmissionCodes() error {
	rows, err := d.sql.Query(`SELECT "Id", "CreatedAt" FROM "Submissions" WHERE COALESCE("Code",'') = '' ORDER BY "Id"`)
	if err != nil {
		return err
	}
	type legacyBatch struct {
		id int
		at any
	}
	legacy := []legacyBatch{}
	for rows.Next() {
		var it legacyBatch
		if err := rows.Scan(&it.id, &it.at); err != nil {
			rows.Close()
			return err
		}
		legacy = append(legacy, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, it := range legacy {
		at := scanTime(it.at)
		if at.IsZero() {
			at = time.Now()
		}
		// On SQLite a duplicate UPDATE is retried with a fresh code; on PostgreSQL the unique
		// index is not yet in place here, so this is a plain best-effort write.
		var lastErr error
		for attempt := 0; attempt < 8; attempt++ {
			code, err := newSubmissionCode(at)
			if err != nil {
				return err
			}
			var taken int
			if err := d.sql.QueryRow(d.Rebind(`SELECT COUNT(*) FROM "Submissions" WHERE "Code" = ?`), code).Scan(&taken); err != nil {
				return err
			}
			if taken > 0 {
				continue
			}
			_, lastErr = d.sql.Exec(d.Rebind(`UPDATE "Submissions" SET "Code" = ? WHERE "Id" = ?`), code, it.id)
			if lastErr == nil {
				break
			}
		}
		if lastErr != nil {
			return lastErr
		}
	}
	return nil
}

// migrateLinkTypeRename merges the legacy "官网/普通网址" type into "普通网址".
func (d *DB) migrateLinkTypeRename() error {
	const oldName, newName = "官网/普通网址", "普通网址"
	if _, err := d.sql.Exec(d.Rebind(`UPDATE "Links" SET "LinkType" = ? WHERE "LinkType" = ?`), newName, oldName); err != nil {
		return err
	}
	var oldCount, newCount int
	if err := d.sql.QueryRow(d.Rebind(`SELECT COUNT(*) FROM "LinkTypes" WHERE "Name" = ?`), oldName).Scan(&oldCount); err != nil {
		return err
	}
	if oldCount == 0 {
		return nil
	}
	if err := d.sql.QueryRow(d.Rebind(`SELECT COUNT(*) FROM "LinkTypes" WHERE "Name" = ?`), newName).Scan(&newCount); err != nil {
		return err
	}
	if newCount > 0 {
		_, err := d.sql.Exec(d.Rebind(`DELETE FROM "LinkTypes" WHERE "Name" = ?`), oldName)
		return err
	}
	_, err := d.sql.Exec(d.Rebind(`UPDATE "LinkTypes" SET "Name" = ? WHERE "Name" = ?`), newName, oldName)
	return err
}

// backfillMultiValueDict inserts every atomic value of a comma-separated link
// column into its dictionary table (Groups / Platforms).
func (d *DB) backfillMultiValueDict(table, col string) error {
	rows, err := d.sql.Query(`SELECT DISTINCT "` + col + `" FROM "Links" WHERE "IsDeleted" = ` + d.False() + ` AND "` + col + `" IS NOT NULL AND "` + col + `" <> ''`)
	if err != nil {
		return err
	}
	var values []string
	for rows.Next() {
		var v sql.NullString
		if err := rows.Scan(&v); err == nil && v.Valid {
			values = append(values, v.String)
		}
	}
	qerr := rows.Err()
	rows.Close()
	if qerr != nil {
		return qerr
	}
	// Dedup by EqualFold (ToLower misses a few Unicode pairs) and reuse the
	// dictionary spelling when one differs only by case: links holding both
	// "web" and "Web" must backfill a single entry, not revive the duplicate.
	var seen []string
	foldSeen := func(name string) bool {
		for _, s := range seen {
			if strings.EqualFold(s, name) {
				return true
			}
		}
		return false
	}
	for _, raw := range values {
		for _, name := range splitMultiValue(raw) {
			if foldSeen(name) {
				continue
			}
			seen = append(seen, name)
			if _, existing, err := findFoldEntry(d.sql, table, name, 0); err != nil {
				return err
			} else if existing != "" {
				continue
			}
			if _, err := d.sql.Exec(d.Rebind(`INSERT INTO "`+table+`" ("Name") VALUES (?) ON CONFLICT ("Name") DO NOTHING`), name); err != nil {
				return err
			}
		}
	}
	return nil
}

// splitCombinedDictRows replaces dictionary rows that hold a comma-joined value
// ("音乐,歌单") with their atomic parts.
func (d *DB) splitCombinedDictRows(table string) error {
	rows, err := d.sql.Query(`SELECT "Name" FROM "` + table + `" WHERE "Name" LIKE '%,%'`)
	if err != nil {
		return err
	}
	var combined []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err == nil {
			combined = append(combined, n)
		}
	}
	qerr := rows.Err()
	rows.Close()
	if qerr != nil {
		return qerr
	}
	for _, name := range combined {
		parts := splitMultiValue(name)
		if len(parts) < 2 {
			continue
		}
		for _, p := range parts {
			// A part that differs only by case from an existing entry must
			// not be inserted as a second row.
			if _, existing, err := findFoldEntry(d.sql, table, p, 0); err != nil {
				return err
			} else if existing != "" {
				continue
			}
			if _, err := d.sql.Exec(d.Rebind(`INSERT INTO "`+table+`" ("Name") VALUES (?) ON CONFLICT ("Name") DO NOTHING`), p); err != nil {
				return err
			}
		}
		if _, err := d.sql.Exec(d.Rebind(`DELETE FROM "`+table+`" WHERE "Name" = ?`), name); err != nil {
			return err
		}
	}
	return nil
}

// backfillCategories refills dictionaries from undeleted links only: a
// category referenced solely by soft-deleted links was judged empty by
// empty-item detection, and deleting it must stick across restarts.
func (d *DB) backfillCategories() error {
	return d.backfillCategoriesSeed(false)
}

func (d *DB) backfillCategoriesSeed(seedBuiltin bool) error {
	// Rename migration (idempotent): the "普通网址" link type replaced the older
	// "官网/普通网址" label - move stored links across and merge the type entry so
	// existing installs upgrade themselves on startup.
	if err := d.migrateLinkTypeRename(); err != nil {
		return err
	}
	// Groups / platforms are multi-value columns: split comma-joined values into
	// atomic dictionary entries, otherwise the dropdown ends up with combined
	// options like "音乐,歌单" instead of the two groups the links actually use.
	for _, c := range []struct{ table, col string }{
		{"Groups", "GroupName"},
		{"Platforms", "Platform"},
	} {
		if err := d.backfillMultiValueDict(c.table, c.col); err != nil {
			return err
		}
	}
	// A comma in an option name can only be a legacy combined value: the API
	// rejects commas and the UI treats them as separators. Split those rows into
	// their atomic parts instead of leaving unusable options in the dropdown.
	for _, table := range []string{"Groups", "Platforms"} {
		if err := d.splitCombinedDictRows(table); err != nil {
			return err
		}
	}

	// Link types: four built-in categories (first startup only, so deleting
	// an unused built-in type through empty-item cleanup sticks instead of
	// reviving on the next restart) plus historical values.
	builtin := []string{}
	if seedBuiltin {
		builtin = []string{"下载直链", "普通网址", "网盘", "磁力"}
	}
	for _, name := range builtin {
		_, existing, err := findFoldEntry(d.sql, "LinkTypes", name, 0)
		if err != nil {
			return err
		}
		if existing == "" {
			d.execArgs(`INSERT INTO "LinkTypes" ("Name") VALUES (?)`, name)
		}
	}
	rows2, err := d.sql.Query(`SELECT DISTINCT "LinkType" FROM "Links" WHERE "IsDeleted" = ` + d.False() + ` AND "LinkType" IS NOT NULL AND "LinkType" <> ''`)
	if err != nil {
		return err
	}
	var types []string
	for rows2.Next() {
		var t sql.NullString
		if err := rows2.Scan(&t); err == nil && t.Valid {
			types = append(types, strings.TrimSpace(t.String))
		}
	}
	rows2.Close()
	for _, name := range types {
		if name == "" {
			continue
		}
		_, existing, err := findFoldEntry(d.sql, "LinkTypes", name, 0)
		if err != nil {
			return err
		}
		if existing == "" {
			d.execArgs(`INSERT INTO "LinkTypes" ("Name") VALUES (?)`, name)
		}
	}

	// Tags: backfill tags already attached to links into the dictionary
	rows3, err := d.sql.Query(`SELECT DISTINCT tg."Name" FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id" = lt."TagId" JOIN "Links" l ON l."Id" = lt."LinkId" AND l."IsDeleted" = ` + d.False())
	if err != nil {
		return err
	}
	var tagNames []string
	for rows3.Next() {
		var n string
		if err := rows3.Scan(&n); err == nil {
			tagNames = append(tagNames, n)
		}
	}
	qerr := rows3.Err()
	rows3.Close()
	if qerr != nil {
		return qerr
	}
	for _, n := range tagNames {
		if strings.TrimSpace(n) == "" {
			continue
		}
		var exists int
		_ = d.sql.QueryRow(d.Rebind(`SELECT COUNT(*) FROM "Tags" WHERE "Name" = ?`), n).Scan(&exists)
		if exists == 0 {
			d.execArgs(`INSERT INTO "Tags" ("Name") VALUES (?)`, n)
		}
	}
	return nil
}
