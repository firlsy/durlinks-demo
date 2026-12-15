package main

import (
	"database/sql"
	"fmt"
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
	// B-round tables are created best-effort inside migrate(); verify
	// they really exist and warn loudly if not (never refuse to start:
	// history/audit/daily-click writes all degrade gracefully).
	d.verifyBRoundTables(logf)
	// Same best-effort-migration guard for the E-round column, which
	// core link queries hard-reference (see verifyMemoryPointColumn).
	d.verifyMemoryPointColumn(logf)
	d.verifyStarredSortColumn(logf)
	d.verifyManualOkColumns(logf)
	if err := d.seed(logf); err != nil {
		return err
	}
	d.restrictFiles(logf)
	return nil
}
