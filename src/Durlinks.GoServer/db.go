package main

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// DB wraps database/sql and abstracts away SQLite / PostgreSQL dialect differences.
type DB struct {
	sql *sql.DB
	pg  bool
	// path is the SQLite file path (empty for PostgreSQL); used to place the initial admin
	// password file in the same directory.
	path string
}

func (d *DB) IsPostgres() bool { return d.pg }

// Rebind converts ? placeholders to PostgreSQL's $1..$n; SQLite queries are returned as-is.
func (d *DB) Rebind(q string) string {
	if !d.pg {
		return q
	}
	var b strings.Builder
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
			b.WriteString("$")
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// BoolValue converts a bool into a value accepted by the current dialect (0/1 for SQLite, bool for PG).
func (d *DB) BoolValue(v bool) any {
	if d.pg {
		return v
	}
	if v {
		return 1
	}
	return 0
}

// False / True produce boolean literals for use inside SQL text.
func (d *DB) False() string {
	if d.pg {
		return "false"
	}
	return "0"
}

func (d *DB) True() string {
	if d.pg {
		return "true"
	}
	return "1"
}

func OpenDB(cfg *Config, baseDir string) (*DB, error) {
	var (
		driver string
		dsn    string
		pg     bool
		dbPath string
	)
	if cfg.Database.Provider == "postgres" {
		if strings.TrimSpace(cfg.ConnectionStrings.Postgres) == "" {
			return nil, fmt.Errorf("使用 PostgreSQL 时必须配置 ConnectionStrings:Postgres")
		}
		driver, dsn, pg = "pgx", normalizePostgresDSN(cfg.ConnectionStrings.Postgres), true
	} else {
		dbPath = ResolvePath(baseDir, cfg.Database.Path)
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, err
		}
		driver = "sqlite"
		dsn = "file:" + filepath.ToSlash(dbPath) + "?_pragma=busy_timeout(8000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	}

	conn, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	if !pg {
		// SQLite has a single writer: serialize connections to avoid "database is locked"
		conn.SetMaxOpenConns(1)
	} else {
		conn.SetMaxOpenConns(16)
	}
	conn.SetMaxIdleConns(4)
	conn.SetConnMaxLifetime(time.Hour)
	if err := conn.Ping(); err != nil {
		return nil, err
	}
	if pg {
		return &DB{sql: conn, pg: true}, nil
	}
	return &DB{sql: conn, pg: false, path: dbPath}, nil
}

func (d *DB) Close() error { return d.sql.Close() }

// ---------- Value scanning helpers ----------

func scanBool(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case int64:
		return t != 0
	case int:
		return t != 0
	case []byte:
		s := strings.ToLower(string(t))
		return s == "1" || s == "true" || s == "t"
	case string:
		s := strings.ToLower(t)
		return s == "1" || s == "true" || s == "t"
	}
	return false
}

var timeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02T15:04:05.9999999",
	"2006-01-02 15:04:05.9999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05",
	// Bound as a time.Time instead of a string, the SQLite driver falls back to Go's default
	// "2006-01-02 15:04:05 -0700 MST" form (and an RFC3339-ish variant with a numeric
	// offset); neither is matched by the layouts above.
	"2006-01-02 15:04:05.999999999 -0700 MST",
	"2006-01-02 15:04:05 -0700 MST",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02",
}

// scanTime parses timestamps written by EF (SQLite TEXT / PG timestamptz).
func scanTime(v any) time.Time {
	switch t := v.(type) {
	case time.Time:
		return t.UTC()
	case []byte:
		return parseTimeString(string(t))
	case string:
		return parseTimeString(t)
	case int64:
		return time.Unix(t, 0).UTC()
	}
	return time.Time{}
}

func parseTimeString(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if strings.HasSuffix(s, "Z") {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC()
		}
	}
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// isoTime emits ISO8601 (UTC, millisecond precision) that the frontend can parse with new Date().
func isoTime(t time.Time) string {
	if t.IsZero() {
		return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

func nullableString(v sql.NullString) *string {
	if v.Valid {
		s := v.String
		return &s
	}
	return nil
}

func nullableInt(v sql.NullInt64) *int {
	if v.Valid {
		n := int(v.Int64)
		return &n
	}
	return nil
}

// ---------- Schema and migration ----------

// Init creates tables (idempotent), adds missing columns, backfills dictionaries, and seeds defaults.
func (d *DB) Init(logf func(string, ...any)) error {
	for _, stmt := range d.schemaStatements() {
		if _, err := d.sql.Exec(stmt); err != nil {
			return fmt.Errorf("建表失败: %w\nSQL: %s", err, stmt)
		}
	}
	if err := d.migrate(); err != nil {
		return err
	}
	if err := d.seed(logf); err != nil {
		return err
	}
	d.restrictFiles(logf)
	return nil
}

// restrictFiles tightens the SQLite database file and its WAL / SHM companions.
// The database stores MFA seeds, LLM / SMTP credentials and every link, so other
// accounts on the same machine must not be able to read it. WAL/SHM appear lazily;
// missing files are skipped and picked up on the next startup.
func (d *DB) restrictFiles(logf func(string, ...any)) {
	if d.pg || d.path == "" {
		return
	}
	for _, p := range []string{d.path, d.path + "-wal", d.path + "-shm"} {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if err := restrictPrivatePath(p, 0o600); err != nil {
			logf("数据库文件权限收紧失败（%s）：%v", p, err)
		}
	}
}

func (d *DB) schemaStatements() []string {
	pk := `INTEGER NOT NULL CONSTRAINT "%s" PRIMARY KEY AUTOINCREMENT`
	if d.pg {
		pk = `integer GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY`
	}
	pkf := func(name string) string {
		if d.pg {
			return fmt.Sprintf(`%s`, pk)
		}
		return fmt.Sprintf(`%s`, fmt.Sprintf(pk, name))
	}
	text := "TEXT"
	boolT := "INTEGER"
	ts := "TEXT"
	if d.pg {
		text = "text"
		boolT = "boolean"
		ts = "timestamp with time zone"
	}
	stmt := func(body string) []string { return []string{body} }
	var out []string

	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "Users" (
		"Id" %s,
		"Username" %s NOT NULL,
		"PasswordHash" %s NOT NULL,
		"Role" INTEGER NOT NULL,
		"MfaSecret" %s NULL,
		"MfaEnabled" %s NOT NULL,
		"TokenVersion" INTEGER NOT NULL DEFAULT 0,
		"CreatedAt" %s NOT NULL
	)`, pkf("PK_Users"), text, text, text, boolT, ts))...)
	out = append(out, `CREATE UNIQUE INDEX IF NOT EXISTS "IX_Users_Username" ON "Users" ("Username")`)

	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "Links" (
		"Id" %s,
		"SortOrder" INTEGER NOT NULL,
		"LinkType" %s NOT NULL,
		"GroupName" %s NOT NULL,
		"Title" %s NOT NULL,
		"Url" %s NOT NULL,
		"ExtractCode" %s NULL,
		"ExpireAt" %s NULL,
		"Platform" %s NULL,
		"Version" %s NULL,
		"Remark" %s NULL,
		"Summary" %s NULL,
		"CreatedAt" %s NOT NULL,
		"ImportSource" INTEGER NOT NULL,
		"IsHidden" %s NOT NULL,
		"IsDeleted" %s NOT NULL,
		"SubmissionState" INTEGER NOT NULL DEFAULT 0,
		"LibraryId" INTEGER NULL,
		"CheckStatus" %s NOT NULL DEFAULT '',
		"CheckHttp" INTEGER NOT NULL DEFAULT 0,
		"CheckError" %s NOT NULL DEFAULT '',
		"CheckLatency" INTEGER NOT NULL DEFAULT 0,
		"CheckedAt" %s NULL,
		"CheckAi" %s NOT NULL DEFAULT '',
		"CheckAiAt" %s NULL,
		"IconUrl" %s NOT NULL DEFAULT '',
		"IconAt" %s NULL
	)`, pkf("PK_Links"), text, text, text, text, text, text, text, text, text, text, ts, boolT, boolT, text, text, ts, text, ts, text, ts))...)
	for _, idx := range []struct{ name, col string }{
		{"IX_Links_IsDeleted", "IsDeleted"},
		{"IX_Links_GroupName", "GroupName"},
		{"IX_Links_LinkType", "LinkType"},
		{"IX_Links_ImportSource", "ImportSource"},
		{"IX_Links_LibraryId", "LibraryId"},
	} {
		out = append(out, fmt.Sprintf(`CREATE INDEX IF NOT EXISTS "%s" ON "Links" ("%s")`, idx.name, idx.col))
	}

	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "LinkUrls" (
		"Id" %s,
		"LinkId" INTEGER NOT NULL,
		"Url" %s NOT NULL,
		"SortOrder" INTEGER NOT NULL
	)`, pkf("PK_LinkUrls"), text))...)
	out = append(out, `CREATE INDEX IF NOT EXISTS "IX_LinkUrls_LinkId" ON "LinkUrls" ("LinkId")`)

	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "LinkSubLinks" (
		"Id" %s,
		"LinkId" INTEGER NOT NULL,
		"Url" %s NOT NULL,
		"Title" %s NULL,
		"SortOrder" INTEGER NOT NULL
	)`, pkf("PK_LinkSubLinks"), text, text))...)
	out = append(out, `CREATE INDEX IF NOT EXISTS "IX_LinkSubLinks_LinkId" ON "LinkSubLinks" ("LinkId")`)

	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "Tags" (
		"Id" %s,
		"Name" %s NOT NULL
	)`, pkf("PK_Tags"), text))...)
	out = append(out, `CREATE UNIQUE INDEX IF NOT EXISTS "IX_Tags_Name" ON "Tags" ("Name")`)

	out = append(out, `CREATE TABLE IF NOT EXISTS "LinkTags" (
		"LinkId" INTEGER NOT NULL,
		"TagId" INTEGER NOT NULL,
		PRIMARY KEY ("LinkId", "TagId")
	)`)
	out = append(out, `CREATE INDEX IF NOT EXISTS "IX_LinkTags_TagId" ON "LinkTags" ("TagId")`)

	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "Groups" (
		"Id" %s, "Name" %s NOT NULL
	)`, pkf("PK_Groups"), text))...)
	out = append(out, `CREATE UNIQUE INDEX IF NOT EXISTS "IX_Groups_Name" ON "Groups" ("Name")`)

	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "Platforms" (
		"Id" %s, "Name" %s NOT NULL
	)`, pkf("PK_Platforms"), text))...)
	out = append(out, `CREATE UNIQUE INDEX IF NOT EXISTS "IX_Platforms_Name" ON "Platforms" ("Name")`)

	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "LinkTypes" (
		"Id" %s, "Name" %s NOT NULL
	)`, pkf("PK_LinkTypes"), text))...)
	out = append(out, `CREATE UNIQUE INDEX IF NOT EXISTS "IX_LinkTypes_Name" ON "LinkTypes" ("Name")`)

	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "PublishLibraries" (
		"Id" %s,
		"Name" %s NOT NULL,
		"Description" %s NULL,
		"VisibleOnWeb" %s NOT NULL,
		"VisibleOnClient" %s NOT NULL,
		"SortOrder" INTEGER NOT NULL,
		"IsDeleted" %s NOT NULL,
		"CreatedAt" %s NOT NULL
	)`, pkf("PK_PublishLibraries"), text, text, boolT, boolT, boolT, ts))...)
	out = append(out, `CREATE INDEX IF NOT EXISTS "IX_PublishLibraries_IsDeleted" ON "PublishLibraries" ("IsDeleted")`)
	out = append(out, `CREATE INDEX IF NOT EXISTS "IX_PublishLibraries_SortOrder" ON "PublishLibraries" ("SortOrder")`)

	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "LlmConfigs" (
		"Id" %s,
		"Name" %s NOT NULL,
		"Protocol" %s NOT NULL,
		"RetryPolicy" %s NOT NULL,
		"MaxRetries" INTEGER NOT NULL,
		"RetryOn" %s NOT NULL,
		"ApiEndpoint" %s NOT NULL,
		"ApiKey" %s NOT NULL,
		"Model" %s NOT NULL,
		"ModelsJson" %s NOT NULL,
		"IsConfigured" %s NOT NULL,
		"IsDefault" %s NOT NULL,
		"UpdatedAt" %s NOT NULL
	)`, pkf("PK_LlmConfigs"), text, text, text, text, text, text, text, text, boolT, boolT, ts))...)

	// Submission batches: one submission creates one batch number with 1-10 links attached.
	// "Code" is the UI-facing submission ID (S{YYYYMMDD}+4 random digits); it is stored rather
	// than derived from "Id" so the display no longer reveals how many submissions came in.
	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "Submissions" (
		"Id" %s,
		"Code" %s NOT NULL DEFAULT '',
		"Ip" %s NOT NULL,
		"UserAgent" %s NOT NULL,
		"LibraryId" INTEGER NULL,
		"ItemCount" INTEGER NOT NULL,
		"Status" INTEGER NOT NULL DEFAULT 0,
		"Content" %s NOT NULL,
		"CreatedAt" %s NOT NULL
	)`, pkf("PK_Submissions"), text, text, text, text, ts))...)
	out = append(out, `CREATE INDEX IF NOT EXISTS "IX_Submissions_Ip" ON "Submissions" ("Ip")`)
	out = append(out, `CREATE INDEX IF NOT EXISTS "IX_Submissions_CreatedAt" ON "Submissions" ("CreatedAt")`)
	// IX_Submissions_Code is created in migrate(), after legacy rows are backfilled: on an old
	// database every row starts with Code='' and a unique index would reject the duplicates.

	// Submission IP rules: Kind 1=whitelist (exempt from the hourly limit), 2=blacklist (rejected outright)
	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "SubmitIpRules" (
		"Id" %s,
		"Ip" %s NOT NULL,
		"Kind" INTEGER NOT NULL,
		"Note" %s NOT NULL,
		"CreatedAt" %s NOT NULL
	)`, pkf("PK_SubmitIpRules"), text, text, ts))...)
	out = append(out, `CREATE UNIQUE INDEX IF NOT EXISTS "IX_SubmitIpRules_Ip" ON "SubmitIpRules" ("Ip")`)

	// Notification channels: single-row config (Id=1); a key-value table is avoided for
	// explicit field types and simpler migration.
	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "NotifyConfigs" (
		"Id" INTEGER NOT NULL PRIMARY KEY,
		"DingEnabled" %s NOT NULL,
		"DingWebhook" %s NOT NULL,
		"DingSecret" %s NOT NULL,
		"MailEnabled" %s NOT NULL,
		"SmtpHost" %s NOT NULL,
		"SmtpPort" INTEGER NOT NULL,
		"SmtpUser" %s NOT NULL,
		"SmtpPassword" %s NOT NULL,
		"MailFrom" %s NOT NULL,
		"MailTo" %s NOT NULL,
		"UseTLS" %s NOT NULL,
		"Template" %s NOT NULL,
		"UpdatedAt" %s NOT NULL
	)`, boolT, text, text, boolT, text, text, text, text, text, boolT, text, ts))...)

	// AI recognition tasks: the pasted text is persisted first and recognized in
	// the background, so closing the browser never loses a running recognition.
	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "ImportTasks" (
		"Id" %s,
		"LibraryId" INTEGER NULL,
		"Text" %s NOT NULL,
		"Status" %s NOT NULL,
		"ItemCount" INTEGER NOT NULL,
		"DoneCount" INTEGER NOT NULL,
		"ItemsJson" %s NOT NULL,
		"Message" %s NOT NULL,
		"CreatedAt" %s NOT NULL,
		"UpdatedAt" %s NOT NULL
	)`, pkf("PK_ImportTasks"), text, text, text, text, ts, ts))...)
	out = append(out, `CREATE INDEX IF NOT EXISTS "IX_ImportTasks_CreatedAt" ON "ImportTasks" ("CreatedAt")`)

	// Link validity checks: one settings row (Id=1) governs the scheduler; the
	// per-link result lives on Links (Check* columns) so the list is a single query.
	out = append(out, stmt(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "CheckSettings" (
		"Id" INTEGER NOT NULL PRIMARY KEY,
		"Enabled" %s NOT NULL,
		"IntervalHours" INTEGER NOT NULL,
		"Notify" %s NOT NULL,
		"AiAuto" %s NOT NULL,
		"LastRunAt" %s NULL,
		"LastRunStatus" %s NOT NULL DEFAULT '',
		"UpdatedAt" %s NOT NULL
	)`, boolT, boolT, boolT, ts, text, ts))...)

	return out
}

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

func (d *DB) execIgnore(sqlText string) {
	_, _ = d.sql.Exec(d.Rebind(sqlText))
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
	if !d.columnExists("Links", "LibraryId") {
		if _, err := d.sql.Exec(`ALTER TABLE "Links" ADD COLUMN "LibraryId" INTEGER NULL`); err != nil &&
			!strings.Contains(strings.ToLower(err.Error()), "duplicate") {
			return err
		}
	}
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
	d.execIgnore(`UPDATE "Links" SET "SubmissionState" = 3 WHERE "IsDeleted" = 1 AND "SubmissionState" = 1`)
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
	} {
		if !d.columnExists("Links", col.name) {
			d.execIgnore(col.ddl)
		}
	}
	d.execIgnore(`CREATE INDEX IF NOT EXISTS "IX_Links_CheckStatus" ON "Links" ("CheckStatus")`)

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

	// A recognition task runs in a goroutine: a task still marked running after a
	// restart has no worker behind it, so it must not sit in "识别中" forever.
	d.execIgnore(`UPDATE "ImportTasks" SET "Status" = 'failed', "Message" = '服务重启，识别已中止，可点「重新识别」' WHERE "Status" = 'running'`)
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

// seed first startup: default publish library, assign uncategorized links, admin account,
// default LLM config, backfill category dictionaries.
func (d *DB) seed(logf func(string, ...any)) error {
	// 1) At least one publish library
	var libCount int
	if err := d.sql.QueryRow(`SELECT COUNT(*) FROM "PublishLibraries"`).Scan(&libCount); err != nil {
		return err
	}
	var libID int
	if libCount == 0 {
		if d.pg {
			err := d.sql.QueryRow(d.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","CreatedAt") VALUES (?,?,?,?,?,?,?) RETURNING "Id"`),
				"默认发布库", "系统初始化创建，可在发布管理中改名", d.BoolValue(true), d.BoolValue(true), 0, d.BoolValue(false), time.Now().UTC()).Scan(&libID)
			if err != nil {
				return err
			}
		} else {
			res, err := d.sql.Exec(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","CreatedAt") VALUES (?,?,?,?,?,?,?)`,
				"默认发布库", "系统初始化创建，可在发布管理中改名", 1, 1, 0, 0, time.Now().UTC().Format(time.RFC3339Nano))
			if err != nil {
				return err
			}
			id, _ := res.LastInsertId()
			libID = int(id)
		}
		logf("已创建默认发布库 Id=%d", libID)
	} else {
		if err := d.sql.QueryRow(`SELECT "Id" FROM "PublishLibraries" ORDER BY "SortOrder", "Id" LIMIT 1`).Scan(&libID); err != nil {
			// Without a library id we cannot continue: the UPDATE below would set the
			// uncategorized links' LibraryId to 0, pointing at a nonexistent library.
			return fmt.Errorf("读取默认发布库失败: %w", err)
		}
	}

	// 2) Move uncategorized links into the default library
	if libID <= 0 {
		return fmt.Errorf("默认发布库 Id 非法(%d)，已中止归库", libID)
	}
	res, err := d.sql.Exec(d.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "LibraryId" IS NULL`), libID)
	if err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			logf("已将 %d 条未归类链接归入默认发布库", n)
		}
	}

	// 2b) Link-check settings row (scheduler off by default, notify on, AI auto off)
	var checkRows int
	if err := d.sql.QueryRow(`SELECT COUNT(*) FROM "CheckSettings"`).Scan(&checkRows); err != nil {
		return err
	}
	if checkRows == 0 {
		if _, err := d.sql.Exec(d.Rebind(`INSERT INTO "CheckSettings" ("Id","Enabled","IntervalHours","Notify","AiAuto","LastRunAt","LastRunStatus","UpdatedAt")
			VALUES (1,?,?,?,?,NULL,'',?)`),
			d.BoolValue(false), 24, d.BoolValue(true), d.BoolValue(false), d.now()); err != nil {
			return err
		}
	}

	// 3) Default admin: admin. The password prefers $DURLINKS_ADMIN_PASSWORD;
	// without the env var a random one is generated, written to admin-initial-password.txt
	// next to the database and printed. A public deployment must not ship "a fixed password
	// written in the README" — that is publishing the admin key on the web.
	var userCount int
	if err := d.sql.QueryRow(`SELECT COUNT(*) FROM "Users"`).Scan(&userCount); err != nil {
		return err
	}
	if userCount == 0 {
		adminPwd := strings.TrimSpace(os.Getenv("DURLINKS_ADMIN_PASSWORD"))
		generated := adminPwd == ""
		if generated {
			adminPwd = randomSecret(24)
		}
		hash := HashPassword(adminPwd)
		if _, err := d.sql.Exec(d.Rebind(`INSERT INTO "Users" ("Username","PasswordHash","Role","MfaSecret","MfaEnabled","CreatedAt") VALUES (?,?,?,?,?,?)`),
			"admin", hash, int(RoleSuperAdmin), nil, d.BoolValue(false), d.now()); err != nil {
			return err
		}
		if !generated {
			logf("已创建管理员账号 admin（口令取自 DURLINKS_ADMIN_PASSWORD）")
		} else {
			// The initial password goes only into a 0600 file, never into logs; the log file
			// used to be 0644, and writing it there would expose the super-admin key in a
			// public directory on the same machine.
			if p := d.writeInitialPassword(adminPwd); p != "" {
				logf("已创建管理员账号 admin，初始口令已写入 %s（首次登录后请立即修改密码并删除该文件）", p)
			} else {
				logf("已创建管理员账号 admin，但初始口令文件写入失败；请检查数据目录权限或改用 DURLINKS_ADMIN_PASSWORD 预置口令")
			}
		}
	}

	// 4) At least one LLM config
	var llmCount int
	if err := d.sql.QueryRow(`SELECT COUNT(*) FROM "LlmConfigs"`).Scan(&llmCount); err != nil {
		return err
	}
	if llmCount == 0 {
		_, err := d.sql.Exec(d.Rebind(`INSERT INTO "LlmConfigs"
			("Name","Protocol","RetryPolicy","MaxRetries","RetryOn","ApiEndpoint","ApiKey","Model","ModelsJson","IsConfigured","IsDefault","UpdatedAt")
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`),
			"默认配置", "openai", "default", 8, "empty,rate_limit,server,timeout,network", "", "", "", "", d.BoolValue(false), d.BoolValue(true), d.now())
		if err != nil {
			return err
		}
	} else {
		var defaults int
		_ = d.sql.QueryRow(`SELECT COUNT(*) FROM "LlmConfigs" WHERE "IsDefault" = ` + d.True()).Scan(&defaults)
		if defaults == 0 {
			d.execIgnore(`UPDATE "LlmConfigs" SET "IsDefault" = ` + d.True() + ` WHERE "Id" = (SELECT MIN("Id") FROM "LlmConfigs")`)
		}
	}

	// 5) Backfill category dictionaries (groups / platforms / link types / tags)
	if err := d.backfillCategories(); err != nil {
		return err
	}
	return nil
}

// writeInitialPassword persists the first randomly generated admin password next to the
// database for easy viewing when running in the background.
// Returns the file path; on write failure (read-only dir etc.) returns empty and the
// caller falls back to logging only.
func (d *DB) writeInitialPassword(pwd string) string {
	if strings.TrimSpace(d.path) == "" {
		return ""
	}
	p := filepath.Join(filepath.Dir(d.path), "admin-initial-password.txt")
	body := "Durlinks 管理员初始口令\n用户名：admin\n口令：" + pwd +
		"\n\n首次登录后请立即修改密码，并删除本文件。\n"
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return ""
	}
	if _, err := f.WriteString(body); err != nil {
		_ = f.Close()
		return ""
	}
	if err := f.Close(); err != nil {
		return ""
	}
	// Older versions may already have produced a 0644 file; tighten existing files here too.
	// On Windows the platform-specific implementation writes real NTFS ACLs
	// (os.Chmod only toggles the read-only bit).
	if err := restrictPrivatePath(p, 0o600); err != nil {
		return ""
	}
	return p
}

func (d *DB) now() any {
	if d.pg {
		return time.Now().UTC()
	}
	return time.Now().UTC().Format(time.RFC3339Nano)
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
	rows, err := d.sql.Query(`SELECT DISTINCT "` + col + `" FROM "Links" WHERE "` + col + `" IS NOT NULL AND "` + col + `" <> ''`)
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
	seen := map[string]bool{}
	for _, raw := range values {
		for _, name := range splitMultiValue(raw) {
			if seen[name] {
				continue
			}
			seen[name] = true
			var exists int
			if err := d.sql.QueryRow(d.Rebind(`SELECT COUNT(*) FROM "`+table+`" WHERE "Name" = ?`), name).Scan(&exists); err != nil {
				return err
			}
			if exists == 0 {
				if _, err := d.sql.Exec(d.Rebind(`INSERT INTO "`+table+`" ("Name") VALUES (?) ON CONFLICT ("Name") DO NOTHING`), name); err != nil {
					return err
				}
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

func (d *DB) backfillCategories() error {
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

	// Link types: four built-in categories plus historical values
	builtin := []string{"下载直链", "普通网址", "网盘", "磁力"}
	for _, name := range builtin {
		var exists int
		_ = d.sql.QueryRow(d.Rebind(`SELECT COUNT(*) FROM "LinkTypes" WHERE "Name" = ?`), name).Scan(&exists)
		if exists == 0 {
			d.execArgs(`INSERT INTO "LinkTypes" ("Name") VALUES (?)`, name)
		}
	}
	rows2, err := d.sql.Query(`SELECT DISTINCT "LinkType" FROM "Links" WHERE "LinkType" IS NOT NULL AND "LinkType" <> ''`)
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
		var exists int
		_ = d.sql.QueryRow(d.Rebind(`SELECT COUNT(*) FROM "LinkTypes" WHERE "Name" = ?`), name).Scan(&exists)
		if exists == 0 {
			d.execArgs(`INSERT INTO "LinkTypes" ("Name") VALUES (?)`, name)
		}
	}

	// Tags: backfill tags already attached to links into the dictionary
	rows3, err := d.sql.Query(`SELECT DISTINCT tg."Name" FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id" = lt."TagId"`)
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

// normalizePostgresDSN accepts two connection string forms:
//   - the recommended URL form: postgres://user:pass@host:5432/db?sslmode=disable
//   - semicolon-separated keyword=value form: Host=x;Port=5432;Database=y;Username=u;Password=p
//
// pgx only understands URLs and "space-separated keyword=value". Feeding the semicolon
// form to pgx does not error — it silently falls back to host=localhost, database="".
// At deploy time this shows up as "cannot connect to localhost" and completely derails
// troubleshooting (deploy/docker-compose.prod.yml uses exactly that form).
func normalizePostgresDSN(dsn string) string {
	s := strings.TrimSpace(dsn)
	if s == "" || !strings.Contains(s, ";") {
		return s
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "postgres://") || strings.HasPrefix(low, "postgresql://") {
		// URL form may contain semicolons (in the password); do not treat them as separators
		return s
	}

	kv := map[string]string{}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return s // not a well-formed k=v; let pgx decide
		}
		kv[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	get := func(keys ...string) string {
		for _, k := range keys {
			if v := kv[k]; v != "" {
				return v
			}
		}
		return ""
	}
	host := get("host", "server", "hostaddr", "data source")
	if host == "" || strings.ContainsAny(host, "/,") {
		// Multi-host or unix-socket style values cannot be assembled into a URL; pass through
		return s
	}
	port := get("port")
	if port == "" {
		port = "5432"
	}
	db := get("database", "dbname", "initial catalog")
	user := get("username", "user", "user id", "uid")
	pwd := get("password", "pwd")

	u := &url.URL{Scheme: "postgres", Host: host + ":" + port, Path: "/" + db}
	if user != "" {
		u.User = url.UserPassword(user, pwd)
	}
	// Remaining keys (sslmode, connect_timeout, etc.) are carried over to the query string as-is
	extra := url.Values{}
	for k, v := range kv {
		switch k {
		case "host", "server", "hostaddr", "data source",
			"port", "database", "dbname", "initial catalog",
			"username", "user", "user id", "uid", "password", "pwd":
			continue
		}
		extra.Set(k, v)
	}
	u.RawQuery = extra.Encode()
	return u.String()
}
