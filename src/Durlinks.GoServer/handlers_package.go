package main

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// handleExportPackage POST /api/admin/export/package
// Requires double confirmation with the current account's password; exports a zip:
// links xlsx + publish libraries + stats + readme.
// The readme deliberately excludes database passwords, JWT secrets, LLM ApiKey, and user passwords.
func (a *App) handleExportPackage(w http.ResponseWriter, r *http.Request) {
	var req ExportPackageRequest
	if err := decodeJSON(r, &req, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	claims := claimsFrom(r)
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "登录状态已失效，请重新登录")
		return
	}
	user, err := a.findUserByUsername(claims.UniqueName)
	if err != nil || user == nil {
		writeErr(w, http.StatusUnauthorized, "登录状态已失效，请重新登录")
		return
	}
	if strings.TrimSpace(req.Password) == "" || !a.verifyPassword(user, req.Password) {
		a.logf("导出数据包被拒绝：%s 密码校验未通过", claims.UniqueName)
		writeErr(w, http.StatusBadRequest, "密码错误，未执行导出")
		return
	}

	items, err := a.collectAllLinks(200000, nil)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	xlsxBlob, err := a.buildLinksXLSX(items)
	if err != nil {
		writeInternalErr(w, err)
		return
	}

	libs, err := a.queryLibraries(false)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	stats, err := a.queryStatsMap()
	if err != nil {
		writeInternalErr(w, err)
		return
	}

	libJSON, _ := json.MarshalIndent(libs, "", "  ")
	statJSON, _ := json.MarshalIndent(stats, "", "  ")

	now := time.Now()
	readme := fmt.Sprintf(`DurLinks-demo 数据导出包
=====================================
导出时间：%s
导出账号：%s
链接条数：%d
发布库数：%d
全站隐藏：%d 个发布库、%d 条链接（未导出）

文件说明
  links.xlsx      全部未隐藏发布库的未删除链接（全站隐藏库不导出），14 列结构与本系统导入模板一致，可原样再导入
  libraries.json  发布库清单（名称/描述/渠道可见性/排序/链接数）
  stats.json      看板统计快照
  README.txt      本说明

安全说明
  本包不包含数据库口令、JWT 密钥、LLM API Key 或任何用户的密码哈希。
  如需完整数据库备份，请在服务器上直接备份 SQLite 文件（data/durlinks.db）或 PostgreSQL 库。
`, now.Format("2006-01-02 15:04:05"), claims.UniqueName, len(items), len(libs), stats["siteHiddenLibraries"], stats["siteHiddenLinks"])

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="durlinks-demo-export.zip"`)
	w.Header().Set("Cache-Control", "no-store")

	zw := zip.NewWriter(w)
	add := func(name string, content []byte) error {
		f, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = f.Write(content)
		return err
	}
	for _, pair := range []struct {
		name string
		data []byte
	}{
		{"links.xlsx", xlsxBlob},
		{"libraries.json", libJSON},
		{"stats.json", statJSON},
		{"README.txt", []byte(readme)},
	} {
		if err := add(pair.name, pair.data); err != nil {
			a.logf("导出数据包写入失败：%v", err)
			break
		}
	}
	if err := zw.Close(); err != nil {
		a.logf("导出数据包收尾失败：%v", err)
	}
	a.logf("已导出数据包：%s，链接 %d 条", claims.UniqueName, len(items))
}

// queryLibraries lists libraries with link counts. Site-hidden libraries
// are excluded unless includeHidden (manage-libraries dialog only); export
// and every picker pass false.
func (a *App) queryLibraries(includeHidden bool) ([]LibraryDto, error) {
	counts := map[int]int{}
	rows, err := a.db.sql.Query(`SELECT "LibraryId", COUNT(*) FROM "Links" WHERE "IsDeleted" = ` + a.db.False() + ` AND "LibraryId" IS NOT NULL GROUP BY "LibraryId"`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, n int
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return nil, err
		}
		counts[id] = n
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	cond := `"IsDeleted" = ` + a.db.False()
	if !includeHidden {
		cond += ` AND "IsSiteHidden" = ` + a.db.False()
	}
	rows, err = a.db.sql.Query(librarySelectSQL + ` WHERE ` + cond + ` ORDER BY "SortOrder","Id"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanLibraryRows(rows, counts)
}

// queryStatsMap uses the same statistics as /api/admin/stats.
func (a *App) queryStatsMap() (map[string]int, error) {
	out := map[string]int{}
	// Same site-hidden exclusion + annotation as /api/admin/stats.
	vis := ` AND ` + a.db.siteVisibleLinkCond("l")
	queries := map[string]string{
		"total":    `SELECT COUNT(*) FROM "Links" l WHERE l."IsDeleted" = ` + a.db.False() + vis,
		"hidden":   `SELECT COUNT(*) FROM "Links" l WHERE l."IsDeleted" = ` + a.db.False() + ` AND l."IsHidden" = ` + a.db.True() + vis,
		"aiCount":  `SELECT COUNT(*) FROM "Links" l WHERE l."IsDeleted" = ` + a.db.False() + ` AND l."ImportSource" = 1` + vis,
		"subCount": `SELECT COUNT(*) FROM "Links" l WHERE l."IsDeleted" = ` + a.db.False() + ` AND l."ImportSource" = 2` + vis,
		"tags":     `SELECT COUNT(DISTINCT tg."Id") FROM "Tags" tg WHERE EXISTS (SELECT 1 FROM "LinkTags" lt JOIN "Links" l ON l."Id" = lt."LinkId" WHERE lt."TagId" = tg."Id" AND l."IsDeleted" = ` + a.db.False() + vis + `)`,
		"netdisk":  `SELECT COUNT(*) FROM "Links" l WHERE l."IsDeleted" = ` + a.db.False() + ` AND l."LinkType" = '网盘'` + vis,
		"download": `SELECT COUNT(*) FROM "Links" l WHERE l."IsDeleted" = ` + a.db.False() + ` AND l."LinkType" = '下载直链'` + vis,
	}
	for k, q := range queries {
		var n int
		if err := a.db.sql.QueryRow(q).Scan(&n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	// Group count deduplicates after splitting on commas (multi-value
	// field), consistent with the filter page — not COUNT(DISTINCT).
	groupSet := map[string]bool{}
	rows, err := a.db.sql.Query(`SELECT l."GroupName" FROM "Links" l WHERE l."IsDeleted" = ` + a.db.False() + vis)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var g sql.NullString
		if err := rows.Scan(&g); err != nil {
			rows.Close()
			return nil, err
		}
		if g.Valid {
			for _, atom := range strings.Split(g.String, ",") {
				if s := strings.TrimSpace(atom); s != "" {
					groupSet[s] = true
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	out["groups"] = len(groupSet)
	shLibs, shLinks, err := a.db.siteHiddenStats()
	if err != nil {
		return nil, err
	}
	out["siteHiddenLibraries"] = shLibs
	out["siteHiddenLinks"] = shLinks
	return out, nil
}

// ======================= 导入备份包（导出包的镜像） =======================

// Backup-package import limits: the uploaded zip is capped at 10MB (same as
// the Excel import); the outer zip's total uncompressed size is capped at
// 128MB, matching the xlsx unzip guard, so a small compressed bomb cannot
// expand without bound.
const (
	maxPackageFileBytes  = 10 << 20
	maxPackageTotalBytes = 128 << 20
)

// packageEntryNames is the allowlist for zip entries. Anything else —
// including paths with "..", absolute paths, backslashes or directory
// entries — is rejected, so the zip can never write outside its own entries.
var packageEntryNames = map[string]bool{
	"links.xlsx":     true,
	"libraries.json": true,
	"stats.json":     true,
	"README.txt":     true,
}

// handleImportPackage POST /api/admin/import/package (multipart: file=zip,
// libraryId, password). SuperAdmin only + current-password confirmation;
// restores data from a previously exported backup package, the mirror of
// handleExportPackage.
//
// Semantics, decided by the export format:
//   - links.xlsx is required and drives the restore; libraries.json is
//     optional, stats.json / README.txt are ignored (a stats snapshot is not
//     restorable state, the readme is documentation).
//   - The export carries no per-row library, so every restored link goes
//     into the library chosen in the form (libraryId; absent = default
//     library). Missing libraries from libraries.json are recreated by
//     name instead (exact match first, then case-insensitive, so a package
//     exported before a case cleanup does not recreate a library that only
//     differs by case).
//   - URLs are deduplicated globally (across all libraries), not just
//     within the target library: a URL that already lives in another
//     library is skipped, never duplicated.
//   - Nothing secret is ever written: the package contains no passwords,
//     keys or hashes, and only the four expected entries are read.
//   - Restored links become ImportManual (the export does not carry the
//     original source), keep their original "添加时间", sort order, tags,
//     sub-links and extract codes. Fields the export does not carry —
//     per-link library, hidden flag, probe/check data, extra LinkUrls
//     lines — are not restored.
func (a *App) handleImportPackage(w http.ResponseWriter, r *http.Request) {
	file, header, err := readUpload(w, r, 16<<20)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "未上传文件")
		return
	}
	defer file.Close()
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	if header.Size > maxPackageFileBytes {
		writeErr(w, http.StatusBadRequest, "文件不能超过 10MB")
		return
	}
	password := r.FormValue("password")
	claims := claimsFrom(r)
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "登录状态已失效，请重新登录")
		return
	}
	user, err := a.findUserByUsername(claims.UniqueName)
	if err != nil || user == nil {
		writeErr(w, http.StatusUnauthorized, "登录状态已失效，请重新登录")
		return
	}
	if strings.TrimSpace(password) == "" || !a.verifyPassword(user, password) {
		a.logf("导入备份包被拒绝：%s 密码校验未通过", claims.UniqueName)
		writeErr(w, http.StatusBadRequest, "密码错误，未执行导入")
		return
	}
	var libIDPtr *int
	if raw := strings.TrimSpace(r.FormValue("libraryId")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			writeErr(w, http.StatusBadRequest, "发布库不存在")
			return
		}
		libIDPtr = &n
	}
	if libIDPtr != nil {
		// Explicit target must be usable before any package library is
		// created as a side effect.
		pre, err := a.db.resolveLibraryID(libIDPtr)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if pre == nil {
			writeErr(w, http.StatusBadRequest, "发布库不存在或已全站隐藏")
			return
		}
	}

	blob, err := io.ReadAll(file)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "读取上传文件失败")
		return
	}
	xlsxBlob, libBlob, err := readPackageZip(blob)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if xlsxBlob == nil {
		writeErr(w, http.StatusBadRequest, "备份包缺少 links.xlsx")
		return
	}

	rows, err := parseXlsx(bytes.NewReader(xlsxBlob))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var warnings []string
	var parsed []*parsedLink
	for i, row := range rows {
		pl, err := mapXlsxRow(row, i+2, i+1, &warnings)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if pl != nil {
			parsed = append(parsed, pl)
		}
	}

	// The whole restore runs under the import lock (see importMu): the
	// import must see a stable state, or a concurrent import could land a
	// duplicate mid-restore.
	importMu.Lock()
	defer importMu.Unlock()

	// Decide target availability BEFORE creating package libraries, so a
	// package that cannot land anywhere leaves no side effects: with no
	// explicit target there must be an existing visible library, or a
	// visible package library that will actually be created (a same-name
	// existing hidden library is skipped by ensure and gives no target).
	if libIDPtr == nil {
		existing, err := a.db.resolveLibraryID(nil)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if existing == nil {
			creatable, err := a.packageHasCreatableVisibleLibrary(libBlob)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			if !creatable {
				writeErr(w, http.StatusBadRequest, "没有可用的发布库（全部已全站隐藏）")
				return
			}
		}
	}

	createdLibs := 0
	if libBlob != nil {
		createdLibs, err = a.ensurePackageLibraries(libBlob)
		if err != nil {
			if errors.Is(err, errPackageInvalid) {
				writeErr(w, http.StatusBadRequest, err.Error())
			} else {
				writeInternalErr(w, err)
			}
			return
		}
	}
	// Resolve after ensuring package libraries: with every existing
	// library site-hidden, a package carrying a visible library can
	// still restore into it.
	libID, err := a.db.resolveLibraryID(libIDPtr)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if libID == nil {
		writeErr(w, http.StatusBadRequest, "没有可用的发布库（全部已全站隐藏）")
		return
	}

	// M4 (global logic 2026-12-10): no global pre-filter — dedup is
	// per-library, like every other import path. The old cross-library
	// snapshot skipped a link just because it existed in ANOTHER library,
	// so restoring a backup into a fresh library silently lost links.
	// importParsedLinksLocked builds its own per-library snapshot under
	// the same importMu lock, so removing this loses no concurrency safety.
	// The 4th return (Phase 3 replace candidates) is intentionally dropped
	// here: a backup restore must not resurrect auto-hidden links — the
	// skipped rows stay skipped, exactly as the backup recorded them.
	imported, skipped, failed, _ := a.importParsedLinksLocked(parsed, *libID, ImportManual, nil, nil)
	msg := fmt.Sprintf("已恢复 %d 条，跳过重复 %d 条，失败 %d 条，新建发布库 %d 个", imported, skipped, failed, createdLibs)
	if len(warnings) > 0 {
		if len(warnings) > 20 {
			warnings = warnings[:20]
		}
		msg += "；警告：" + strings.Join(warnings, "；")
	}
	a.logf("已导入备份包：%s，恢复 %d 条，跳过 %d 条，失败 %d 条，新建库 %d 个", claims.UniqueName, imported, skipped, failed, createdLibs)
	writeOK(w, map[string]any{"imported": imported, "skipped": skipped, "failed": failed, "librariesCreated": createdLibs, "message": msg})
}

// readPackageZip validates the zip entries against the allowlist and returns
// the links.xlsx and libraries.json contents (either may be absent; the
// caller requires links.xlsx).
func readPackageZip(blob []byte) (xlsxBlob, libBlob []byte, err error) {
	zr, err := zip.NewReader(bytes.NewReader(blob), int64(len(blob)))
	if err != nil {
		return nil, nil, fmt.Errorf("不是有效的 zip 备份包")
	}
	seen := map[string]bool{}
	var total int64
	for _, f := range zr.File {
		name := f.Name
		if strings.Contains(name, "..") || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.HasSuffix(name, "/") {
			return nil, nil, fmt.Errorf("备份包包含非法路径：%s", name)
		}
		if !packageEntryNames[name] {
			return nil, nil, fmt.Errorf("备份包包含不支持的文件：%s", name)
		}
		if seen[name] {
			return nil, nil, fmt.Errorf("备份包包含重复文件：%s", name)
		}
		seen[name] = true
		if f.UncompressedSize64 > maxPackageTotalBytes {
			return nil, nil, fmt.Errorf("备份包解压后过大")
		}
		total += int64(f.UncompressedSize64)
		if total > maxPackageTotalBytes {
			return nil, nil, fmt.Errorf("备份包解压后过大")
		}
		rc, err := f.Open()
		if err != nil {
			return nil, nil, fmt.Errorf("无法读取备份包条目：%s", name)
		}
		data, err := io.ReadAll(io.LimitReader(rc, maxPackageTotalBytes+1))
		rc.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("无法读取备份包条目：%s", name)
		}
		if int64(len(data)) > maxPackageTotalBytes {
			return nil, nil, fmt.Errorf("备份包解压后过大")
		}
		switch name {
		case "links.xlsx":
			xlsxBlob = data
		case "libraries.json":
			libBlob = data
		}
	}
	return xlsxBlob, libBlob, nil
}

// ensurePackageLibraries recreates the libraries listed in libraries.json
// that do not already exist (exact match first, then case-insensitive, so a
// package exported before a case cleanup does not recreate a library that
// only differs by case). It returns how many libraries were created.
// errPackageInvalid marks package-content validation failures (400), as
// opposed to database errors during ensure (500).
var errPackageInvalid = errors.New("备份包内容无效")

// packageHasCreatableVisibleLibrary reports whether libraries.json carries
// a site-visible library that ensurePackageLibraries would actually create.
func (a *App) packageHasCreatableVisibleLibrary(libBlob []byte) (bool, error) {
	if libBlob == nil {
		return false, nil
	}
	var libs []LibraryDto
	if err := json.Unmarshal(libBlob, &libs); err != nil {
		return false, fmt.Errorf("%w：libraries.json 无法解析", errPackageInvalid)
	}
	for _, lib := range libs {
		name := strings.TrimSpace(lib.Name)
		if name == "" || lib.SiteHidden {
			continue
		}
		if !a.libraryExistsByName(name) {
			return true, nil
		}
	}
	return false, nil
}

func (a *App) ensurePackageLibraries(libBlob []byte) (int, error) {
	var libs []LibraryDto
	if err := json.Unmarshal(libBlob, &libs); err != nil {
		return 0, fmt.Errorf("%w：libraries.json 无法解析", errPackageInvalid)
	}
	created := 0
	for _, lib := range libs {
		name := strings.TrimSpace(lib.Name)
		if name == "" || len([]rune(name)) > 100 {
			return 0, fmt.Errorf("%w：发布库名称无效", errPackageInvalid)
		}
		if a.libraryExistsByName(name) {
			continue
		}
		desc := lib.Description
		if desc != nil {
			trimmed := strings.TrimSpace(*desc)
			desc = &trimmed
		}
		if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","IsSiteHidden","SortOrder","IsDeleted","CreatedAt") VALUES (?,?,?,?,?,?,?,?)`),
			name, nptr(desc), a.db.BoolValue(lib.VisibleOnWeb), a.db.BoolValue(lib.VisibleOnClient), a.db.BoolValue(lib.SiteHidden), lib.SortOrder, a.db.BoolValue(false), a.db.now()); err != nil {
			return 0, err
		}
		created++
	}
	return created, nil
}

// libraryExistsByName reports whether a non-deleted library with this name
// exists, matching exactly first and then case-insensitively.
func (a *App) libraryExistsByName(name string) bool {
	var n int
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "PublishLibraries" WHERE "IsDeleted" = `+a.db.False()+` AND "Name" = ?`), name).Scan(&n)
	if n > 0 {
		return true
	}
	rows, err := a.db.sql.Query(`SELECT "Name" FROM "PublishLibraries" WHERE "IsDeleted" = ` + a.db.False())
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var existing string
		if err := rows.Scan(&existing); err == nil && strings.EqualFold(existing, name) {
			return true
		}
	}
	return false
}
