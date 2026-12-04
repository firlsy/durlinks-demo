package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The archive name must carry the current date and time (YYYYMMDD-HHMMSS), which
// is what lets backups pile up without overwriting each other.
func TestBackupNameHasTimestamp(t *testing.T) {
	when := time.Date(2026, 12, 3, 22, 25, 30, 0, time.Local)
	got := backupName("durlinks_demo", when)
	if got != "durlinks_demo-20261203-222530.dump" {
		t.Fatalf("backupName = %q", got)
	}
}

// A SQLite backup writes a real file into ./data/backups and shows up in the list;
// restore is refused with a clear message instead of pretending it worked.
func TestSQLiteBackupAndList(t *testing.T) {
	a := newTestApp(t)
	a.baseDir = t.TempDir()
	// A table with a row so the copy is not an empty database.
	if _, err := a.db.sql.Exec(`CREATE TABLE "T" ("N" INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(`INSERT INTO "T" ("N") VALUES (42)`); err != nil {
		t.Fatal(err)
	}

	info, err := a.createBackup("")
	if err != nil {
		t.Fatalf("createBackup: %v", err)
	}
	if !strings.HasPrefix(info.Name, "durlinks-") || !strings.HasSuffix(info.Name, ".db") {
		t.Errorf("name = %q, want durlinks-YYYYMMDD-HHMMSS.db", info.Name)
	}
	if info.Size <= 0 {
		t.Errorf("size = %d", info.Size)
	}
	if _, err := os.Stat(filepath.Join(a.backupDir(), info.Name)); err != nil {
		t.Errorf("备份文件不存在: %v", err)
	}

	// Junk files in the directory are ignored by the listing.
	if err := os.WriteFile(filepath.Join(a.backupDir(), "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	list, err := a.listBackups()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != info.Name {
		t.Fatalf("list = %+v", list)
	}
	if list[0].Kind != "sqlite" {
		t.Errorf("kind = %q", list[0].Kind)
	}

	if _, err := a.restoreBackup(info.Name); err == nil || !strings.Contains(err.Error(), "SQLite") {
		t.Errorf("restore on SQLite = %v, want a clear refusal", err)
	}
}

// Path traversal must never reach the filesystem.
func TestBackupPathRejectsTraversal(t *testing.T) {
	a := newTestApp(t)
	a.baseDir = t.TempDir()
	for _, name := range []string{"", "../etc/passwd", `..\win.ini`, "sub/dir.dump", "..", "a..b"} {
		if _, err := a.backupPath(name); err == nil {
			t.Errorf("backupPath(%q) should fail", name)
		}
	}
	if err := a.ensureBackupDir(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.backupDir(), "durlinks-20261203-222530.db"), []byte("PGDMP"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.backupPath("durlinks-20261203-222530.db"); err != nil {
		t.Errorf("valid name rejected: %v", err)
	}
}

// The restore endpoint must require the typed confirmation before touching data.
func TestRestoreRequiresConfirm(t *testing.T) {
	a := newTestApp(t)
	a.baseDir = t.TempDir()
	if err := a.ensureBackupDir(); err != nil {
		t.Fatal(err)
	}
	name := "durlinks-20261203-222530.db"
	if err := os.WriteFile(filepath.Join(a.backupDir(), name), []byte("PGDMP"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := httptestNewJSON(t, "POST", "/api/admin/data/restore", `{"name":"`+name+`","confirm":"ok"}`)
	rec := httptestRecord(a.handleRestoreBackup, req)
	if rec.Code == 200 {
		t.Fatalf("restore without confirmation returned 200")
	}
}
