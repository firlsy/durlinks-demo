package main

// Seed data and file permissions (id7 stage 2): first-start defaults, the
// initial admin password file, SQLite file modes, dialect-aware now().
// Moved verbatim from db.go; same package, no signature changes.

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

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

// seed first startup: default publish library, assign uncategorized links, admin account,
// default LLM config, backfill category dictionaries.
func (d *DB) seed(logf func(string, ...any)) error {
	// First startup = no library, no check-settings row and no user yet.
	// Built-in link types seed only then; on later restarts a built-in type
	// the admin deleted as an empty item must not revive.
	var seedLibs, seedCheckRows, seedUsers int
	_ = d.sql.QueryRow(`SELECT COUNT(*) FROM "PublishLibraries"`).Scan(&seedLibs)
	_ = d.sql.QueryRow(`SELECT COUNT(*) FROM "CheckSettings"`).Scan(&seedCheckRows)
	_ = d.sql.QueryRow(`SELECT COUNT(*) FROM "Users"`).Scan(&seedUsers)
	firstInit := seedLibs == 0 && seedCheckRows == 0 && seedUsers == 0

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
		// Only a non-deleted, site-visible library may receive the
		// uncategorized links: assigning them into a hidden (or deleted)
		// library on every restart would silently swallow legacy NULL
		// rows that are meant to stay visible.
		err := d.sql.QueryRow(`SELECT "Id" FROM "PublishLibraries" WHERE "IsDeleted" = ` + d.False() + ` AND "IsSiteHidden" = ` + d.False() + ` ORDER BY "SortOrder", "Id" LIMIT 1`).Scan(&libID)
		if err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("读取默认发布库失败: %w", err)
		}
	}

	// 2) Move uncategorized links into the default library. When every
	// library is site-hidden (or deleted) there is no valid target: leave
	// NULL rows unassigned and visible; a later restart after unhiding
	// assigns them. Never create a visible library behind the admin's back.
	if libID > 0 {
		res, err := d.sql.Exec(d.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "LibraryId" IS NULL`), libID)
		if err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				logf("已将 %d 条未归类链接归入默认发布库", n)
			}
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
	if err := d.backfillCategoriesSeed(firstInit); err != nil {
		return err
	}
	return nil
}

// writeInitialPassword persists the first randomly generated admin password next to the
// database for easy viewing when running in the background.
// Returns the file path; on write failure (read-only dir etc.) returns empty and the
// caller falls back to logging only.
func (d *DB) writeInitialPassword(pwd string) string {
	dir := "data"
	if strings.TrimSpace(d.path) != "" {
		dir = filepath.Dir(d.path)
	}
	// PostgreSQL mode has no database file path; fall back to ./data next to the
	// working directory (the Docker volume mount point), otherwise the random
	// initial password would be unrecoverable and the fresh install locked out.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	p := filepath.Join(dir, "admin-initial-password.txt")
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
