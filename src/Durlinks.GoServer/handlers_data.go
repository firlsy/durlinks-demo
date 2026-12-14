package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Data backup / restore.
//
// The database lives next to the binary (data/), so a backup is a plain file the
// admin can download and keep. PostgreSQL backups are logical `pg_dump -Fc`
// archives (consistent while the service is running); SQLite uses VACUUM INTO.
// Restoring replaces the schema+data from the chosen archive, automatically
// taking a "pre-restore" snapshot first so a bad restore is reversible.

// dataOpMu serialises backup and restore: two pg_dump/pg_restore runs on the same
// database at the same time would fight over locks.
var dataOpMu sync.Mutex

type backupInfo struct {
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	CreatedAt string `json:"createdAt"`
	Kind      string `json:"kind"`
}

func (a *App) backupDir() string {
	return filepath.Join(a.baseDir, "data", "backups")
}

func (a *App) ensureBackupDir() error {
	return os.MkdirAll(a.backupDir(), 0o750)
}

// pgConnInfo splits the configured connection string into pg_dump/pg_restore flags.
func (a *App) pgConnInfo() (host, port, user, pass, db string, err error) {
	dsn := strings.TrimSpace(a.cfg.ConnectionStrings.Postgres)
	if dsn == "" {
		return "", "", "", "", "", errors.New("未配置 PostgreSQL 连接串")
	}
	u, perr := url.Parse(dsn)
	if perr != nil || u.Scheme == "" {
		return "", "", "", "", "", errors.New("连接串格式无法解析（需要 postgres://user:pass@host:port/db）")
	}
	host = u.Hostname()
	if host == "" {
		host = "127.0.0.1"
	}
	port = u.Port()
	if port == "" {
		port = "5432"
	}
	user = u.User.Username()
	pass, _ = u.User.Password()
	db = strings.TrimPrefix(u.Path, "/")
	if db == "" {
		return "", "", "", "", "", errors.New("连接串缺少数据库名")
	}
	return host, port, user, pass, db, nil
}

// backupName follows the deployment convention <db>-YYYYMMDD-HHMMSS.dump: the
// suffix carries the date and time, so archives never overwrite each other.
func backupName(db string, t time.Time) string {
	ext := ".dump"
	return fmt.Sprintf("%s-%s%s", db, t.Format("20060102-150405"), ext)
}

func (a *App) backupKind() string {
	if a.db.pg {
		return "postgres"
	}
	return "sqlite"
}

// createBackup writes a new archive and returns its metadata.
func (a *App) createBackup(prefix string) (backupInfo, error) {
	if err := a.ensureBackupDir(); err != nil {
		return backupInfo{}, err
	}
	info := backupInfo{Kind: a.backupKind()}
	now := time.Now()
	if a.db.pg {
		host, port, user, pass, db, err := a.pgConnInfo()
		if err != nil {
			return info, err
		}
		name := backupName(prefix+"_"+db, now)
		if prefix == "" {
			name = backupName(db, now)
		}
		path := filepath.Join(a.backupDir(), name)
		cmd := exec.Command("pg_dump", "-h", host, "-p", port, "-U", user, "-d", db,
			"-Fc", "--no-owner", "--no-privileges", "-f", path)
		cmd.Env = append(os.Environ(), "PGPASSWORD="+pass)
		if out, err := cmd.CombinedOutput(); err != nil {
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = err.Error()
			}
			return info, fmt.Errorf("pg_dump 失败：%s", truncateRunes(msg, 300))
		}
		st, err := os.Stat(path)
		if err != nil {
			return info, err
		}
		info.Name = name
		info.Size = st.Size()
		info.CreatedAt = isoTime(st.ModTime())
		return info, nil
	}

	// SQLite: VACUUM INTO produces a consistent copy without stopping the service.
	name := prefix + "durlinks" + now.Format("-20060102-150405") + ".db"
	path := filepath.Join(a.backupDir(), name)
	quoted := strings.ReplaceAll(path, "'", "''")
	if _, err := a.db.sql.Exec(`VACUUM INTO '` + quoted + `'`); err != nil {
		return info, err
	}
	st, err := os.Stat(path)
	if err != nil {
		return info, err
	}
	info.Name = name
	info.Size = st.Size()
	info.CreatedAt = isoTime(st.ModTime())
	return info, nil
}

// backupPath validates a client-supplied name: the archives live in one flat
// directory, so anything with a separator or traversal is rejected outright.
func (a *App) backupPath(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return "", errors.New("备份文件名无效")
	}
	path := filepath.Join(a.backupDir(), name)
	if _, err := os.Stat(path); err != nil {
		return "", errors.New("备份文件不存在")
	}
	return path, nil
}

// listBackups reads the archive directory, newest first.
func (a *App) listBackups() ([]backupInfo, error) {
	if err := a.ensureBackupDir(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(a.backupDir())
	if err != nil {
		return nil, err
	}
	out := []backupInfo{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".dump") && !strings.HasSuffix(name, ".db") {
			continue
		}
		st, err := e.Info()
		if err != nil {
			continue
		}
		kind := "postgres"
		if strings.HasSuffix(name, ".db") {
			kind = "sqlite"
		}
		out = append(out, backupInfo{Name: name, Size: st.Size(), CreatedAt: isoTime(st.ModTime()), Kind: kind})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out, nil
}

// restoreBackup replaces the current database content from an archive. A safety
// snapshot is written first; the restore itself runs in one transaction for
// PostgreSQL, so a failure leaves the database untouched.
func (a *App) restoreBackup(name string) (backupInfo, error) {
	path, err := a.backupPath(name)
	if err != nil {
		return backupInfo{}, err
	}
	if strings.HasSuffix(name, ".db") {
		return backupInfo{}, errors.New("SQLite 部署不支持在线恢复，请停止服务后替换 data 目录中的数据库文件")
	}
	if !a.db.pg {
		return backupInfo{}, errors.New("当前为 SQLite 部署，在线恢复仅支持 PostgreSQL")
	}
	host, port, user, pass, db, err := a.pgConnInfo()
	if err != nil {
		return backupInfo{}, err
	}
	// Verify the archive is a pg_dump custom-format file before touching anything.
	f, err := os.Open(path)
	if err != nil {
		return backupInfo{}, err
	}
	magic := make([]byte, 5)
	_, _ = f.Read(magic)
	_ = f.Close()
	if string(magic) != "PGDMP" {
		return backupInfo{}, errors.New("不是有效的 pg_dump 备份文件（缺少 PGDMP 头）")
	}

	safety, err := a.createBackup("pre-restore")
	if err != nil {
		return backupInfo{}, fmt.Errorf("恢复前的自动备份失败，已中止：%v", err)
	}

	cmd := exec.Command("pg_restore",
		"--clean", "--if-exists", "--no-owner", "--no-privileges",
		"--single-transaction", "--lock-wait-timeout=45s",
		"-h", host, "-p", port, "-U", user, "-d", db, path)
	cmd.Env = append(os.Environ(), "PGPASSWORD="+pass)
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return safety, fmt.Errorf("恢复失败（数据库未被修改，安全备份：%s）：%s", safety.Name, truncateRunes(msg, 300))
	}
	// The restored dump may predate newer columns (e.g. IsSiteHidden):
	// re-run schema/migrate/seed so the running process does not query
	// columns the restored database does not have yet.
	if err := a.db.Init(a.logf); err != nil {
		return safety, fmt.Errorf("恢复后迁移失败（请重启服务）：%v", err)
	}
	return safety, nil
}

// ---------- HTTP ----------

// handleListBackups GET /api/admin/data/backups
func (a *App) handleListBackups(w http.ResponseWriter, r *http.Request) {
	list, err := a.listBackups()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{
		"items":      list,
		"dir":        a.backupDir(),
		"engine":     a.backupKind(),
		"canRestore": a.db.pg,
	})
}

// handleCreateBackup POST /api/admin/data/backup
func (a *App) handleCreateBackup(w http.ResponseWriter, r *http.Request) {
	if !dataOpMu.TryLock() {
		writeErr(w, http.StatusConflict, "已有备份或恢复任务在进行，请稍候")
		return
	}
	defer dataOpMu.Unlock()
	info, err := a.createBackup("")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.logf("数据备份完成：%s（%d 字节）", info.Name, info.Size)
	a.auditLog(r, auditBackupCreate, "backup", info.Name, auditDetailf("创建数据备份 %s（%d 字节）", info.Name, info.Size))
	writeOK(w, info)
}

// handleDownloadBackup GET /api/admin/data/backups/{name}
func (a *App) handleDownloadBackup(w http.ResponseWriter, r *http.Request) {
	path, err := a.backupPath(r.PathValue("name"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filepath.Base(path)+`"`)
	w.Header().Set("Cache-Control", "no-store")
	a.auditLog(r, auditBackupDownload, "backup", filepath.Base(path), "下载数据备份 "+filepath.Base(path))
	http.ServeFile(w, r, path)
}

// handleDeleteBackup DELETE /api/admin/data/backups/{name}
func (a *App) handleDeleteBackup(w http.ResponseWriter, r *http.Request) {
	path, err := a.backupPath(r.PathValue("name"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if !dataOpMu.TryLock() {
		writeErr(w, http.StatusConflict, "已有备份或恢复任务在进行，请稍候")
		return
	}
	defer dataOpMu.Unlock()
	if err := os.Remove(path); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditBackupDelete, "backup", filepath.Base(path), "删除数据备份 "+filepath.Base(path))
	writeOK(w, map[string]any{"deleted": true})
}

// handleRestoreBackup POST /api/admin/data/restore {name, confirm}
func (a *App) handleRestoreBackup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name    string `json:"name"`
		Confirm string `json:"confirm"`
	}
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Confirm) != "恢复" {
		writeErr(w, http.StatusBadRequest, "请输入「恢复」以确认操作")
		return
	}
	if !dataOpMu.TryLock() {
		writeErr(w, http.StatusConflict, "已有备份或恢复任务在进行，请稍候")
		return
	}
	defer dataOpMu.Unlock()

	safety, err := a.restoreBackup(req.Name)
	if err != nil {
		a.logf("数据恢复失败（%s）：%v", req.Name, err)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.logf("数据恢复完成：%s（恢复前备份 %s）", req.Name, safety.Name)
	a.auditLog(r, auditBackupRestore, "backup", req.Name, "从备份恢复数据 "+req.Name)
	writeOK(w, map[string]any{
		"restored": true,
		"safety":   safety.Name,
		"message":  "已从 " + req.Name + " 恢复；恢复前的数据已备份为 " + safety.Name,
	})
}
