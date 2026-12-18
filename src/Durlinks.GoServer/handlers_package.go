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
	"unicode/utf8"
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
	// Step-up check through the shared failure limiter (same budget as
	// MFA/password-change): a stolen session must not get unlimited
	// password guesses against the whole-site export. Failures are
	// audited (coalesced like login failures, so locked-out retries
	// cannot flood AuditLog); the detail never carries the password.
	switch stepUp, left := a.verifyStepUpPassword(r, user, req.Password); stepUp {
	case stepUpLocked:
		a.logf("导出数据包被拒绝：%s 密码校验失败次数过多已限流", claims.UniqueName)
		a.auditCoalesced(r, auditExportPackageFailed+"|"+itoa(user.ID), claims.UniqueName, user.ID,
			auditExportPackageFailed, "export", "", "导出数据包密码校验失败次数过多，已限流，未执行导出")
		writeStepUpLocked(w, left)
		return
	case stepUpWrong:
		a.logf("导出数据包被拒绝：%s 密码校验未通过", claims.UniqueName)
		a.auditCoalesced(r, auditExportPackageFailed+"|"+itoa(user.ID), claims.UniqueName, user.ID,
			auditExportPackageFailed, "export", "", "导出数据包密码校验失败，未执行导出")
		writeErr(w, http.StatusBadRequest, "密码错误，未执行导出")
		return
	}

	items, err := a.collectAllLinks(200000, nil)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	// The package is the whole-site backup, so its sheet carries the
	// admin-only memory point and manual-ok mark as trailing columns
	// (the ordinary Excel export strips both). collectAllLinks reads
	// the admin DTO, whose MemoryPoint/ManualOkAt/By are filled; the
	// package README/stats below say they are inside and the package
	// must not be shared publicly.
	xlsxBlob, err := a.buildLinksXLSXWithMemoryPoint(items)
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
	// Pending submissions in site-visible libraries ride along in
	// links.xlsx (collectAllLinks keeps them so a restore loses no
	// rows), but the sheet carries no review state: restoring the
	// package publishes them directly, without review. Say so in the
	// readme and stats instead of letting it surprise the admin.
	// Pending rows in site-hidden libraries are NOT exported at all.
	pendingInPackage := 0
	for _, it := range items {
		if it.SubmissionState == SubmissionPending {
			pendingInPackage++
		}
	}
	var hiddenPending int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links" l WHERE l."IsDeleted" = ` + a.db.False() +
		` AND l."SubmissionState" = 1 AND NOT ` + a.db.siteVisibleLinkCond("l")).Scan(&hiddenPending); err != nil {
		writeInternalErr(w, err)
		return
	}
	stats["pendingSubmissions"] = pendingInPackage
	stats["siteHiddenPendingSubmissions"] = hiddenPending
	// Memory points ride along in links.xlsx (admin-only internal
	// notes); count them so the package contents are auditable from
	// stats.json without opening the sheet.
	memoryPoints := 0
	manualOk := 0
	for _, it := range items {
		if strings.TrimSpace(it.MemoryPoint) != "" {
			memoryPoints++
		}
		if it.ManualOkAt != nil {
			manualOk++
		}
	}
	stats["memoryPoints"] = memoryPoints
	// Manual-ok marks ride along too （人工可用/人工标记人 columns);
	// count them the same way so stats.json audits the package.
	stats["manualOk"] = manualOk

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
待审核投稿：%d 条随包导出（恢复导入后将直接发布，不再经过审核，请先确认内容）；全站隐藏库中的待审核投稿 %d 条不随包导出
记忆点：%d 条链接带管理员记忆点/内部备注，随 links.xlsx 的「记忆点」列导出（普通 Excel 导出不含此列）
人工可用：%d 条链接带人工可用标记，随 links.xlsx 的「人工可用」（标记时间）/「人工标记人」列导出，恢复导入后标记与检测可用状态一并恢复（普通 Excel 导出不含这两列）

文件说明
  links.xlsx      全部未隐藏发布库的未删除链接（全站隐藏库不导出），17 列结构（导入模板 14 列 +「记忆点」+「人工可用」+「人工标记人」），可原样再导入并恢复记忆点与人工可用标记；旧版数据包无这些列也可正常恢复（无标记）
  libraries.json  发布库清单（名称/描述/渠道可见性/排序/链接数）
  stats.json      看板统计快照（含 memoryPoints：带记忆点的链接条数；manualOk：带人工可用标记的链接条数）
  README.txt      本说明

安全说明
  本包不包含数据库口令、JWT 密钥、LLM API Key 或任何用户的密码哈希。
  本包包含仅管理员可见的记忆点/内部备注与人工可用标记（含标记人账号），请勿公开分享本数据包；需要对外提供链接清单时请用普通 Excel 导出（不含记忆点与人工可用标记）。
  点击统计不随包导出：周榜（ClickDaily 每日点击明细）恢复导入后不恢复、重新累计。
  如需完整数据库备份，请在服务器上直接备份 SQLite 文件（data/durlinks.db）或 PostgreSQL 库。
`, now.Format("2006-01-02 15:04:05"), claims.UniqueName, len(items), len(libs), stats["siteHiddenLibraries"], stats["siteHiddenLinks"], pendingInPackage, hiddenPending, memoryPoints, manualOk)

	w.Header().Set("Content-Type", "application/zip")
	a.auditLog(r, auditExportPackage, "export", "", auditDetailf("导出数据包：链接 %d 条，发布库 %d 个", len(items), len(libs)))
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
	// maxPackageEntries bounds the central-directory walk; a real package
	// has four entries, so anything beyond a small slack is hostile.
	maxPackageEntries = 16
	// Per-entry caps: libraries.json is a small manifest (1000 libraries
	// of name+description fit easily), and the ignored stats/README
	// entries are documentation, never megabytes of payload.
	maxPackageLibrariesBytes = 1 << 20
	maxPackageLibraries      = 1000
	maxPackageIgnoredBytes   = 1 << 20
	// Library name/description caps are the admin API's
	// (maxLibraryNameRunes / maxLibraryDescRunes in handlers_library.go).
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
//   - Transaction semantics: recreating missing libraries is atomic
//     (one transaction, all-or-nothing, and the created count is only
//     reported after that commit). Link restore itself is NOT one
//     transaction — it uses the shared import pipeline, which commits in
//     500-row batches with a SAVEPOINT per row, so a mid-restore failure
//     keeps earlier batches and reports imported/skipped/failed counts
//     instead of rolling the whole package back. Libraries created by a
//     restore whose links then partially fail are kept (they are valid
//     empty libraries the admin can delete).
//   - Restored links become ImportManual (the export does not carry the
//     original source), keep their original "添加时间", sort order, tags,
//     sub-links, extract codes, memory points and manual-ok marks
//     (the package sheet's trailing 「记忆点」/「人工可用」/
//     「人工标记人」 columns; an old package without them restores
//     with empty notes and no marks, a restored mark lands with its
//     ok/manual verdict). Fields the export does not carry —
//     per-link library, hidden flag, probe/check data, extra LinkUrls
//     lines — are not restored. Pending submissions exported from
//     site-visible libraries therefore publish directly on restore
//     (the export readme/stats state their count); pending rows in
//     site-hidden libraries are not in the package at all.
//   - A libraries.json that fails validation (unparseable, over the
//     count/name/description caps) degrades instead of rejecting the
//     package: library creation is skipped, a warning naming the
//     library and the limit is reported, and the links still restore
//     into the chosen/default library. Only when no usable target
//     library exists at all does the restore fail, with no side
//     effects. Likewise one over-cap links.xlsx row is skipped and
//     counted as failed with a warning, never a whole-package reject.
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
	// Same shared step-up failure limiter as the package export (and
	// MFA/password-change): rotating between export and import must not
	// multiply the guess budget. Failures are audited coalesced, with
	// no password in the detail.
	switch stepUp, left := a.verifyStepUpPassword(r, user, password); stepUp {
	case stepUpLocked:
		a.logf("导入备份包被拒绝：%s 密码校验失败次数过多已限流", claims.UniqueName)
		a.auditCoalesced(r, auditImportPackageFailed+"|"+itoa(user.ID), claims.UniqueName, user.ID,
			auditImportPackageFailed, "import", "", "导入备份包密码校验失败次数过多，已限流，未执行导入")
		writeStepUpLocked(w, left)
		return
	case stepUpWrong:
		a.logf("导入备份包被拒绝：%s 密码校验未通过", claims.UniqueName)
		a.auditCoalesced(r, auditImportPackageFailed+"|"+itoa(user.ID), claims.UniqueName, user.ID,
			auditImportPackageFailed, "import", "", "导入备份包密码校验失败，未执行导入")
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

	var warnings []string
	// Per-row parse (shared pipeline report form): one over-cap row is
	// skipped and reported in failures, it no longer rejects the whole
	// package.
	parsed, parseFailures, err := parseXlsxLinksReport(bytes.NewReader(xlsxBlob), &warnings, nil)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	if dryRunRequested(r) {
		// 预演： same parse + classification, zero writes — package
		// libraries are counted, not created, and the link plan runs
		// against the target library's snapshot (or an empty one when
		// the restore would land in a to-be-created library).
		wouldCreate, perr := a.planPackageLibraries(libBlob)
		if perr != nil {
			if errors.Is(perr, errPackageInvalid) {
				wouldCreate = 0
				warnings = append([]string{"libraries.json 校验失败，已跳过新建发布库，链接恢复到所选/默认发布库：" +
					strings.TrimPrefix(perr.Error(), errPackageInvalid.Error()+"：")}, warnings...)
			} else {
				writeInternalErr(w, perr)
				return
			}
		}
		target := 0
		if libIDPtr != nil {
			resolved, err := a.db.resolveLibraryID(libIDPtr)
			if err != nil {
				writeInternalErr(w, err)
				return
			}
			if resolved == nil {
				writeErr(w, http.StatusBadRequest, "发布库不存在或已全站隐藏")
				return
			}
			target = *resolved
		} else if resolved, err := a.db.resolveLibraryID(nil); err != nil {
			writeInternalErr(w, err)
			return
		} else if resolved != nil {
			target = *resolved
		} else {
			creatable, err := a.packageHasCreatableVisibleLibrary(libBlob)
			if err != nil || !creatable {
				writeErr(w, http.StatusBadRequest, "没有可用的发布库（全部已全站隐藏）")
				return
			}
			target = 0 // empty-snapshot plan
		}
		report := a.planParsedLinksReport(parsed, target, ImportManual)
		failed, failures := mergeImportFailures(parseFailures, report)
		// A package restore deliberately drops the auto-hidden replace
		// candidates (see the real import below: skipped rows stay
		// skipped, a backup must not resurrect auto-hidden links), so
		// the preview must not promise a 将更新/替换 count the restore
		// will never perform. replaceableCount stays in the response
		// for shape compatibility with the other import previews but
		// is always 0 for a package dry-run; the admin.js copy must
		// not render a replaceable item for package previews.
		msg := fmt.Sprintf("预演：将恢复新增 %d 条，重复跳过 %d 条，疑似变体 %d 条，失败 %d 条，将新建发布库 %d 个（尚未写入）",
			report.Imported, report.Skipped, report.SuspectedDuplicateCount, failed, wouldCreate)
		if len(warnings) > 20 {
			warnings = warnings[:20]
		}
		if len(warnings) > 0 {
			msg += "；警告：" + strings.Join(warnings, "；")
		}
		writeOK(w, map[string]any{"dryRun": true, "total": len(parsed) + len(parseFailures), "imported": report.Imported, "skipped": report.Skipped, "failed": failed, "librariesCreated": wouldCreate, "message": msg, "failures": failures, "replaceableCount": 0,
			"suspectedDuplicates": report.SuspectedDuplicates, "suspectedDuplicateCount": report.SuspectedDuplicateCount})
		return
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
				if errors.Is(err, errPackageInvalid) {
					// Degraded libraries.json gives no target either:
					// fail before any side effect, naming both causes.
					writeErr(w, http.StatusBadRequest, "没有可用的发布库（全部已全站隐藏），且 libraries.json 校验失败无法新建："+strings.TrimPrefix(err.Error(), errPackageInvalid.Error()+"："))
					return
				}
				writeInternalErr(w, err)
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
				// Degrade, don't reject: the links are the payload, the
				// library manifest is auxiliary. Skip creation, warn
				// with the library name and limit, and restore into
				// the chosen/default library below.
				createdLibs = 0
				warnings = append([]string{"libraries.json 校验失败，已跳过新建发布库，链接恢复到所选/默认发布库：" +
					strings.TrimPrefix(err.Error(), errPackageInvalid.Error()+"：")}, warnings...)
			} else {
				writeInternalErr(w, err)
				return
			}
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
	report := a.importParsedLinksLockedReport(parsed, *libID, ImportManual, nil, nil)
	imported, skipped := report.Imported, report.Skipped
	failed, failures := mergeImportFailures(parseFailures, report)
	msg := fmt.Sprintf("已恢复 %d 条，跳过重复 %d 条，失败 %d 条，新建发布库 %d 个", imported, skipped, failed, createdLibs) + suspectedNote(report.SuspectedDuplicateCount)
	if len(failures) > 0 {
		msg += "；失败原因：" + failures[0].Reason
		if failed > 1 {
			msg += fmt.Sprintf("（等 %d 条，详见 failures）", failed)
		}
	}
	if len(warnings) > 0 {
		if len(warnings) > 20 {
			warnings = warnings[:20]
		}
		msg += "；警告：" + strings.Join(warnings, "；")
	}
	a.logf("已导入备份包：%s，恢复 %d 条，跳过 %d 条，失败 %d 条，新建库 %d 个", claims.UniqueName, imported, skipped, failed, createdLibs)
	a.auditLog(r, auditImportPackage, "import", "", auditDetailf("数据包恢复导入 %d 条，跳过 %d 条，失败 %d 条，新建发布库 %d 个", imported, skipped, failed, createdLibs))
	writeOK(w, map[string]any{"imported": imported, "skipped": skipped, "failed": failed, "librariesCreated": createdLibs, "message": msg, "failures": failures,
		"suspectedDuplicates": report.SuspectedDuplicates, "suspectedDuplicateCount": report.SuspectedDuplicateCount})
}

// readPackageZip validates the zip entries against the allowlist and returns
// the links.xlsx and libraries.json contents (either may be absent; the
// caller requires links.xlsx). The ignored entries (stats.json /
// README.txt) are never opened: only their declared uncompressed size is
// checked against the caps, so a package cannot make the server inflate
// megabytes of documentation it is going to throw away. (A lying declared
// size is harmless for the same reason — the content is discarded unread.)
// Entry count, per-entry size and total uncompressed size are all capped.
func readPackageZip(blob []byte) (xlsxBlob, libBlob []byte, err error) {
	zr, err := zip.NewReader(bytes.NewReader(blob), int64(len(blob)))
	if err != nil {
		return nil, nil, fmt.Errorf("不是有效的 zip 备份包")
	}
	if len(zr.File) > maxPackageEntries {
		return nil, nil, fmt.Errorf("备份包条目过多（%d，上限 %d）", len(zr.File), maxPackageEntries)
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
		// Per-entry cap by role; the total cap below still applies to all.
		entryCap := int64(maxPackageTotalBytes)
		switch name {
		case "libraries.json":
			entryCap = maxPackageLibrariesBytes
		case "stats.json", "README.txt":
			entryCap = maxPackageIgnoredBytes
		}
		if f.UncompressedSize64 > uint64(entryCap) || f.UncompressedSize64 > maxPackageTotalBytes {
			return nil, nil, fmt.Errorf("备份包条目过大：%s", name)
		}
		total += int64(f.UncompressedSize64)
		if total > maxPackageTotalBytes {
			return nil, nil, fmt.Errorf("备份包解压后过大")
		}
		if name != "links.xlsx" && name != "libraries.json" {
			continue // ignored entry: size-checked above, content never read
		}
		rc, err := f.Open()
		if err != nil {
			return nil, nil, fmt.Errorf("无法读取备份包条目：%s", name)
		}
		data, err := io.ReadAll(io.LimitReader(rc, entryCap+1))
		rc.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("无法读取备份包条目：%s", name)
		}
		if int64(len(data)) > entryCap {
			return nil, nil, fmt.Errorf("备份包条目过大：%s", name)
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

// errPackageInvalid marks package-content validation failures (400), as
// opposed to database errors during ensure (500).
var errPackageInvalid = errors.New("备份包内容无效")

// parsePackageLibraries decodes and fully validates libraries.json before
// anything is written: size and count caps, every name 1..100 runes, every
// description within maxLibraryDescRunes (the admin API caps). Every
// failure names the offending library and the limit it broke, because the
// restore degrades to "skip library creation + warning" and the warning
// is all the admin gets to fix the package by. Validating the whole list
// up front is what lets ensurePackageLibraries run as one transaction
// with no mid-list validation failure.
func parsePackageLibraries(libBlob []byte) ([]LibraryDto, error) {
	if len(libBlob) > maxPackageLibrariesBytes {
		return nil, fmt.Errorf("%w：libraries.json 大小 %d 字节超过上限 %d 字节", errPackageInvalid, len(libBlob), maxPackageLibrariesBytes)
	}
	var libs []LibraryDto
	if err := json.Unmarshal(libBlob, &libs); err != nil {
		return nil, fmt.Errorf("%w：libraries.json 无法解析（%v）", errPackageInvalid, err)
	}
	if len(libs) > maxPackageLibraries {
		return nil, fmt.Errorf("%w：发布库个数 %d 超过上限 %d", errPackageInvalid, len(libs), maxPackageLibraries)
	}
	for i, lib := range libs {
		name := strings.TrimSpace(lib.Name)
		if name == "" {
			return nil, fmt.Errorf("%w：第 %d 个发布库名称为空（名称上限 %d 字）", errPackageInvalid, i+1, maxLibraryNameRunes)
		}
		if n := utf8.RuneCountInString(name); n > maxLibraryNameRunes {
			return nil, fmt.Errorf("%w：发布库「%s」名称 %d 字超过上限 %d 字", errPackageInvalid, truncateRunes(name, 40), n, maxLibraryNameRunes)
		}
		if lib.Description != nil {
			if n := utf8.RuneCountInString(strings.TrimSpace(*lib.Description)); n > maxLibraryDescRunes {
				return nil, fmt.Errorf("%w：发布库「%s」描述 %d 字超过上限 %d 字", errPackageInvalid, name, n, maxLibraryDescRunes)
			}
		}
	}
	return libs, nil
}

// existingLibraryFoldNames loads every non-deleted library name once as an
// EqualFold set, replacing the old per-library full-table scan
// (O(package × existing) with a query per library).
func (a *App) existingLibraryFoldNames(q dbQuerier) (foldSet, error) {
	rows, err := q.Query(`SELECT "Name" FROM "PublishLibraries" WHERE "IsDeleted" = ` + a.db.False())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := newFoldSet(0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names.add(name)
	}
	return names, rows.Err()
}

// packageHasCreatableVisibleLibrary reports whether libraries.json carries
// a site-visible library that ensurePackageLibraries would actually create.
// It simulates ensure's in-order dedupe exactly: every first occurrence of
// a name — hidden or visible — claims the name, so a hidden library listed
// before a visible same-name one means the visible entry would be skipped
// as a duplicate and gives no restore target. (The old check skipped
// hidden entries without claiming their names, promised a target, and
// the restore then created the hidden library as a side effect before
// failing with "no usable library".)
func (a *App) packageHasCreatableVisibleLibrary(libBlob []byte) (bool, error) {
	if libBlob == nil {
		return false, nil
	}
	libs, err := parsePackageLibraries(libBlob)
	if err != nil {
		return false, err
	}
	existing, err := a.existingLibraryFoldNames(a.db.sql)
	if err != nil {
		return false, err
	}
	for _, lib := range libs {
		name := strings.TrimSpace(lib.Name)
		if !existing.add(name) {
			continue // already in the DB, or claimed by an earlier entry
		}
		if !lib.SiteHidden {
			return true, nil
		}
	}
	return false, nil
}

// planPackageLibraries counts how many libraries ensurePackageLibraries
// would create, simulating its in-order EqualFold dedupe exactly.
// Read-only: the dry-run report's 将新建发布库 number.
func (a *App) planPackageLibraries(libBlob []byte) (int, error) {
	if libBlob == nil {
		return 0, nil
	}
	libs, err := parsePackageLibraries(libBlob)
	if err != nil {
		return 0, err
	}
	existing, err := a.existingLibraryFoldNames(a.db.sql)
	if err != nil {
		return 0, err
	}
	created := 0
	for _, lib := range libs {
		if existing.add(strings.TrimSpace(lib.Name)) {
			created++
		}
	}
	return created, nil
}

// ensurePackageLibraries recreates the libraries listed in libraries.json
// that do not already exist (exact match first, then case-insensitive, so a
// package exported before a case cleanup does not recreate a library that
// only differs by case — both collapse into the EqualFold name set). The
// whole list is validated before the transaction opens, duplicates inside
// the package itself are created once, and all inserts commit or roll
// back together; the returned count is exact because it is only reported
// after a successful commit.
func (a *App) ensurePackageLibraries(libBlob []byte) (int, error) {
	libs, err := parsePackageLibraries(libBlob)
	if err != nil {
		return 0, err
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	existing, err := a.existingLibraryFoldNames(tx)
	if err != nil {
		return 0, err
	}
	created := 0
	for _, lib := range libs {
		name := strings.TrimSpace(lib.Name)
		if !existing.add(name) {
			continue // already in the DB, or listed twice in the package
		}
		desc := lib.Description
		if desc != nil {
			trimmed := strings.TrimSpace(*desc)
			desc = &trimmed
		}
		if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","IsSiteHidden","SortOrder","IsDeleted","CreatedAt") VALUES (?,?,?,?,?,?,?,?)`),
			name, nptr(desc), a.db.BoolValue(lib.VisibleOnWeb), a.db.BoolValue(lib.VisibleOnClient), a.db.BoolValue(lib.SiteHidden), lib.SortOrder, a.db.BoolValue(false), a.db.now()); err != nil {
			return 0, err
		}
		created++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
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
	names, err := a.existingLibraryFoldNames(a.db.sql)
	return err == nil && names.has(name)
}
