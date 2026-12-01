package main

import (
	"database/sql"
	_ "embed"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xuri/excelize/v2"
)

// importCommit is a seam for tests to simulate a failed COMMIT; production commits directly.
var importCommit = func(tx *sql.Tx) error { return tx.Commit() }

// The import template is embedded in the binary: single-file deployment no longer needs to carry the xlsx.
//
//go:embed templates/import-template.xlsx
var importTemplateXLSX []byte

const (
	xlsxContentType = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	// Provide both an ASCII fallback name and an RFC 5987 Chinese name, so browsers save it as "导入模板.xlsx"
	xlsxAttachment = `attachment; filename="import-template.xlsx"; filename*=UTF-8''%E5%AF%BC%E5%85%A5%E6%A8%A1%E6%9D%BF.xlsx`
)

// ======================= Excel parsing (equivalent of ExcelImportService) =======================

type xlsxRow map[string]string

var tagSeparators = []string{";", "；", ",", "，"}

// trimCell trims whitespace and caps cell character count, preventing oversized strings from exhausting memory.
func trimCell(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxXlsxCellRunes {
		return s
	}
	// Truncate by rune to avoid cutting UTF-8 multi-byte characters in half
	r := []rune(s)
	if len(r) > maxXlsxCellRunes {
		r = r[:maxXlsxCellRunes]
	}
	return strings.TrimSpace(string(r))
}

// Zip-bomb protection: xlsx is a zip archive; a few MB compressed can expand to several GB.
// Upload size limit is 64MB; here total unzip size is capped at 128MB and per-sheet XML memory at 16MB.
const (
	maxXlsxRows       = 50000 // Max data rows per import
	maxXlsxCols       = 200   // Max column count
	maxXlsxCellRunes  = 32767 // Max characters per cell (Excel native limit)
	maxXlsxUnzipBytes = 128 << 20
	maxXlsxXMLBytes   = 16 << 20
)

// parseXlsx reads the workbook: prefers a sheet whose name contains "导入", with the first row as header.
func parseXlsx(r io.Reader) ([]xlsxRow, error) {
	f, err := excelize.OpenReader(r, excelize.Options{
		UnzipSizeLimit:    maxXlsxUnzipBytes,
		UnzipXMLSizeLimit: maxXlsxXMLBytes,
	})
	if err != nil {
		return nil, fmt.Errorf("无法读取 Excel：%w", err)
	}
	defer f.Close()

	sheets := f.GetSheetList()
	if len(sheets) == 0 {
		return nil, fmt.Errorf("Excel 中没有工作表")
	}
	sheet := sheets[0]
	for _, s := range sheets {
		if strings.Contains(s, "导入") {
			sheet = s
			break
		}
	}

	rows, err := f.Rows(sheet)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var (
		header map[int]string
		out    []xlsxRow
	)
	for rows.Next() {
		cols, err := rows.Columns()
		if err != nil {
			continue
		}
		// Column count cap: prevent overly wide headers from exhausting memory
		if len(cols) > maxXlsxCols {
			cols = cols[:maxXlsxCols]
		}
		if header == nil {
			header = map[int]string{}
			for i, v := range cols {
				name := trimCell(v)
				if name == "" {
					continue
				}
				if _, exists := header[i]; !exists {
					header[i] = name
				}
			}
			continue
		}
		item := xlsxRow{}
		empty := true
		for i, name := range header {
			val := ""
			if i < len(cols) {
				val = trimCell(cols[i])
			}
			item[name] = val
			if val != "" {
				empty = false
			}
		}
		if empty {
			continue
		}
		// Row limit checked up front: test before appending to avoid one extra allocation
		if len(out) >= maxXlsxRows {
			return out, fmt.Errorf("数据行超过 %d，请拆分后再导入", maxXlsxRows)
		}
		out = append(out, item)
	}
	return out, rows.Error()
}

type parsedLink struct {
	SortOrder   int
	LinkType    string
	GroupName   string
	Title       string
	URL         string
	ExtractCode *string
	ExpireAt    *string
	Platform    *string
	Version     *string
	Remark      *string
	Summary     *string
	CreatedAt   time.Time
	URLs        []string
	SubLinks    []struct {
		URL   string
		Title *string
	}
	Tags []string
}

// mapXlsxRow maps Excel cells by column name.
func mapXlsxRow(cells xlsxRow, rowNo, sortOrder int, warnings *[]string) *parsedLink {
	get := func(name string) string {
		for k, v := range cells {
			if strings.EqualFold(strings.TrimSpace(k), name) {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	title := get("名称")
	url := get("链接")
	if title == "" && url == "" {
		return nil
	}
	l := &parsedLink{
		SortOrder:   sortOrder,
		LinkType:    nz(get("链接形式"), "普通网址"),
		GroupName:   nz(get("分类"), "未分类"),
		Title:       nz(title, nz(url, "(未命名)")),
		URL:         url,
		ExtractCode: strPtrOrNil(get("提取码")),
		ExpireAt:    strPtrOrNil(get("网盘过期时间")),
		Platform:    strPtrOrNil(get("平台")),
		Version:     strPtrOrNil(get("版本")),
		Remark:      strPtrOrNil(get("备注")),
		Summary:     strPtrOrNil(get("AI摘要")),
	}
	if raw := get("序号"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			l.SortOrder = n
		}
	}
	// Export packages carry a "添加时间" column; on import, refill with the original time.
	// Only fall back to the insert time when the column is missing or unparseable.
	if raw := get("添加时间"); raw != "" {
		if t := parseExcelTime(raw); !t.IsZero() {
			l.CreatedAt = t
		}
	}

	for i, line := range splitLines(url) {
		l.URLs = append(l.URLs, line)
		_ = i
	}
	for _, line := range splitLines(get("附属链接")) {
		l.SubLinks = append(l.SubLinks, struct {
			URL   string
			Title *string
		}{URL: line})
	}
	if raw := get("标签"); raw != "" {
		seen := map[string]bool{}
		for _, part := range splitMulti(raw, tagSeparators) {
			if part == "" || seen[strings.ToLower(part)] {
				continue
			}
			seen[strings.ToLower(part)] = true
			l.Tags = append(l.Tags, part)
		}
	}

	if warnings != nil {
		if l.LinkType == "网盘" && (l.ExtractCode == nil || *l.ExtractCode == "") {
			*warnings = append(*warnings, fmt.Sprintf("第 %d 行：网盘链接未填提取码（已导入，提取码留空）", rowNo))
		}
		if l.LinkType == "下载直链" && (l.Platform == nil || *l.Platform == "") {
			*warnings = append(*warnings, fmt.Sprintf("第 %d 行：下载直链未填平台（已导入，平台留空）", rowNo))
		}
	}
	return l
}

func splitLines(s string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func splitMulti(s string, seps []string) []string {
	parts := []string{s}
	for _, sep := range seps {
		var next []string
		for _, p := range parts {
			next = append(next, strings.Split(p, sep)...)
		}
		parts = next
	}
	var out []string
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// parseExcelTime supports Excel serial numbers and common date formats; sheet times
// are in Beijing time and interpreted as +08:00.
func parseExcelTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if serial, err := strconv.ParseFloat(raw, 64); err == nil && serial > 20000 && serial < 80000 {
		// Excel serial number → time (1900 date system)
		base := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
		t := base.Add(time.Duration(serial*24) * time.Hour)
		return t.Add(-8 * time.Hour)
	}
	// The export format is UTC RFC3339 (with milliseconds): in a custom layout "Z" is just
	// an ordinary character, and ParseInLocation would interpret it as Beijing time, shifting
	// the round-tripped time by 8 hours.
	if strings.HasSuffix(raw, "Z") || strings.Contains(raw, "+") {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t.UTC()
		}
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05", "2006/1/2 15:04:05",
		"2006-01-02T15:04:05", "2006-01-02", "2006/1/2",
	} {
		if t, err := time.ParseInLocation(layout, raw, time.FixedZone("CST", 8*3600)); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// ======================= Import (synchronous + background job) =======================

// importMu ensures only one import runs at a time. Deduplication depends on the
// seen snapshot taken at the start; with two concurrent imports each seeing a stale
// snapshot, duplicate URLs would be inserted (TOCTOU).
var importMu sync.Mutex

// importParsedLinks writes parsed results into the target library; deduplicates by URL and commits in batches.
func (a *App) importParsedLinks(links []*parsedLink, libraryID int, source ImportSource, progress func(processed, imported, skipped, failed int), cancelled func() bool) (imported, skipped, failed int) {
	importMu.Lock()
	defer importMu.Unlock()

	seen := map[string]bool{}
	// Load an existing URL snapshot: a mid-query failure must abort the import.
	// Previously err and rows.Err() were ignored; continuing with a partial snapshot
	// re-imported links that already existed.
	if rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Url" FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "LibraryId" = ?`), libraryID); err != nil {
		failed = len(links)
		if progress != nil {
			progress(0, 0, 0, failed)
		}
		return
	} else {
		for rows.Next() {
			var u string
			if err := rows.Scan(&u); err == nil {
				if k := normalizeURLKey(u); k != "" {
					seen[k] = true
				}
			}
		}
		qerr := rows.Err()
		rows.Close()
		if qerr != nil {
			failed = len(links)
			if progress != nil {
				progress(0, 0, 0, failed)
			}
			return
		}
	}

	processed := 0
	type pendingItem struct {
		pl  *parsedLink
		key string
	}
	var pending []pendingItem
	// batchSeen only deduplicates within the current batch; entries enter seen only after a real commit.
	batchSeen := map[string]bool{}
	flush := func() {
		if len(pending) == 0 {
			return
		}
		tx, err := a.db.sql.Begin()
		if err != nil {
			failed += len(pending)
			pending, batchSeen = nil, map[string]bool{}
			return
		}
		// Roll back on panic so a SQLite single connection isn't held forever, hanging all later requests
		defer tx.Rollback()
		committed := 0
		committedKeys := []string{}
		for idx, item := range pending {
			pl := item.pl
			// One SAVEPOINT per row: roll back that row on any failure, avoiding half-built links missing tags/sub-links
			sp := fmt.Sprintf("sp_import_%d", idx)
			if _, err := tx.Exec(`SAVEPOINT ` + sp); err != nil {
				failed++
				continue
			}
			ok := true
			created := pl.CreatedAt
			if created.IsZero() {
				created = time.Now().UTC()
			}
			id, err := a.insertLink(tx, &Link{
				SortOrder: pl.SortOrder, LinkType: pl.LinkType, GroupName: pl.GroupName, Title: pl.Title,
				URL: pl.URL, ExtractCode: pl.ExtractCode, ExpireAt: pl.ExpireAt, Platform: pl.Platform,
				Version: pl.Version, Remark: pl.Remark, Summary: pl.Summary, ImportSource: source,
				LibraryID: &libraryID, CreatedAt: created,
			})
			if err != nil {
				ok = false
			}
			if ok {
				for i, u := range pl.URLs {
					if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkUrls" ("LinkId","Url","SortOrder") VALUES (?,?,?)`), id, u, i); err != nil {
						ok = false
						break
					}
				}
			}
			if ok {
				for i, s := range pl.SubLinks {
					if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkSubLinks" ("LinkId","Url","Title","SortOrder") VALUES (?,?,?,?)`), id, s.URL, nptr(s.Title), i); err != nil {
						ok = false
						break
					}
				}
			}
			if ok {
				if err := a.replaceTags(tx, id, pl.Tags); err != nil {
					ok = false
				}
			}
			if ok {
				_, _ = tx.Exec(`RELEASE SAVEPOINT ` + sp)
				committed++
				if item.key != "" {
					committedKeys = append(committedKeys, item.key)
				}
			} else {
				_, _ = tx.Exec(`ROLLBACK TO SAVEPOINT ` + sp)
				_, _ = tx.Exec(`RELEASE SAVEPOINT ` + sp)
				failed++
			}
		}
		if err := importCommit(tx); err != nil {
			// This batch's committed rows were never counted in imported; don't subtract from earlier batches' successes
			failed += committed
		} else {
			imported += committed
			// Key point: register URLs only after the whole batch commits successfully.
			// Previously seen was written when entering pending; if a SAVEPOINT rolled
			// back or Commit failed, no links entered the DB while later rows with the
			// same URL were all skipped as "already in the repository".
			for _, k := range committedKeys {
				seen[k] = true
			}
		}
		pending, batchSeen = nil, map[string]bool{}
	}

	for _, pl := range links {
		if cancelled != nil && cancelled() {
			break
		}
		processed++
		// Excel can also contain dirty links like javascript:/data:; block them at import time.
		// The "链接" column allows multiple lines, so each line must be checked; sub-links likewise.
		safeURL, err := sanitizeMultilineURL(pl.URL)
		if err != nil {
			failed++
			continue
		}
		pl.URL = safeURL
		pl.URLs = splitLines(safeURL)
		unsafeSub := false
		for i := range pl.SubLinks {
			safe, err := sanitizeLinkURL(pl.SubLinks[i].URL)
			if err != nil || safe == "" {
				unsafeSub = true
				break
			}
			pl.SubLinks[i].URL = safe
		}
		if unsafeSub {
			failed++
			continue
		}
		key := normalizeURLKey(pl.URL)
		if key != "" && (seen[key] || batchSeen[key]) {
			skipped++
			if progress != nil && processed%200 == 0 {
				progress(processed, imported, skipped, failed)
			}
			continue
		}
		if key != "" {
			batchSeen[key] = true
		}
		pending = append(pending, pendingItem{pl: pl, key: key})
		if len(pending) >= 500 {
			flush()
			if progress != nil {
				progress(processed, imported, skipped, failed)
			}
		}
	}
	flush()
	if progress != nil {
		progress(processed, imported, skipped, failed)
	}
	return
}

// handleImportTemplate GET /api/admin/import/template
// A same-named template on disk takes priority (easy to swap in a custom template); otherwise fall back to the embedded one.
func (a *App) handleImportTemplate(w http.ResponseWriter, r *http.Request) {
	candidates := []string{
		filepath.Join(a.baseDir, "templates", "导入模板.xlsx"),
		filepath.Join(a.baseDir, "templates", "import-template.xlsx"),
	}
	for _, p := range candidates {
		if fileExists(p) {
			w.Header().Set("Content-Type", xlsxContentType)
			w.Header().Set("Content-Disposition", xlsxAttachment)
			http.ServeFile(w, r, p)
			return
		}
	}
	w.Header().Set("Content-Type", xlsxContentType)
	w.Header().Set("Content-Disposition", xlsxAttachment)
	w.Header().Set("Content-Length", strconv.Itoa(len(importTemplateXLSX)))
	w.Header().Set("Cache-Control", "no-store")
	if _, err := w.Write(importTemplateXLSX); err != nil {
		return
	}
}

func readUpload(w http.ResponseWriter, r *http.Request, maxBytes int64) (multipart.File, *multipart.FileHeader, error) {
	// ParseMultipartForm's maxBytes is only the memory threshold for "spill to disk beyond this", not a total limit.
	// Use MaxBytesReader to cap the whole request body so an oversized body can't fill the temp directory first.
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		return nil, nil, err
	}
	file, header, err := r.FormFile("file")
	return file, header, err
}

// handleImportExcel POST /api/admin/import/excel?libraryId= (≤10MB synchronous import)
func (a *App) handleImportExcel(w http.ResponseWriter, r *http.Request) {
	file, header, err := readUpload(w, r, 16<<20)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "未上传文件")
		return
	}
	defer file.Close()
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	if header.Size > 10*1024*1024 {
		writeErr(w, http.StatusBadRequest, "文件不能超过 10MB")
		return
	}
	libID, err := a.db.resolveLibraryID(queryIntPtr(r, "libraryId"))
	if err != nil || libID == nil {
		writeErr(w, http.StatusBadRequest, "发布库不存在")
		return
	}
	rows, err := parseXlsx(file)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var warnings []string
	var parsed []*parsedLink
	for i, row := range rows {
		if pl := mapXlsxRow(row, i+2, i+1, &warnings); pl != nil {
			parsed = append(parsed, pl)
		}
	}
	imported, skipped, failed := a.importParsedLinks(parsed, *libID, ImportManual, nil, nil)
	msg := fmt.Sprintf("已导入 %d 条，跳过重复 %d 条，失败 %d 条", imported, skipped, failed)
	if len(warnings) > 0 {
		if len(warnings) > 20 {
			warnings = warnings[:20]
		}
		msg += "；警告：" + strings.Join(warnings, "；")
	}
	writeOK(w, map[string]any{"imported": imported, "skipped": skipped, "failed": failed, "message": msg})
}

// ---------- Background job (large sheets) ----------

type importJob struct {
	mu     sync.Mutex
	status ExcelImportStatus
	cancel bool
}

var globalImportJob = &importJob{}

func (j *importJob) snapshot() ExcelImportStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.status
}

func (j *importJob) start(fileName string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.status.Running {
		return false
	}
	now := isoTime(time.Now())
	j.status = ExcelImportStatus{Running: true, FileName: fileName, Message: "准备中…", StartedAt: &now}
	j.cancel = false
	return true
}

func (j *importJob) requestCancel() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.status.Running {
		return false
	}
	j.cancel = true
	j.status.CancelRequested = true
	j.status.Message = "正在取消…"
	return true
}

func (j *importJob) update(fn func(*ExcelImportStatus)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	fn(&j.status)
}

func (j *importJob) isCancelled() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.cancel
}

// handleStartExcelImport POST /api/admin/import/excel/jobs
func (a *App) handleStartExcelImport(w http.ResponseWriter, r *http.Request) {
	file, header, err := readUpload(w, r, 64<<20)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "未上传文件")
		return
	}
	defer file.Close()
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	if header.Size > 64*1024*1024 {
		writeErr(w, http.StatusBadRequest, "文件不能超过 64MB")
		return
	}
	libID, err := a.db.resolveLibraryID(queryIntPtr(r, "libraryId"))
	if err != nil || libID == nil {
		writeErr(w, http.StatusBadRequest, "发布库不存在")
		return
	}
	tmp, err := os.CreateTemp("", "durlinks-import-*.xlsx")
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	tmpPath := tmp.Name()
	if _, err := io.Copy(tmp, file); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		writeInternalErr(w, err)
		return
	}
	tmp.Close()

	if !globalImportJob.start(header.Filename) {
		os.Remove(tmpPath)
		writeErr(w, http.StatusConflict, "已有导入任务在运行")
		return
	}
	go func() {
		defer os.Remove(tmpPath)
		defer func() {
			if rec := recover(); rec != nil {
				globalImportJob.update(func(s *ExcelImportStatus) {
					s.Running = false
					s.Message = fmt.Sprintf("导入异常：%v", rec)
					now := isoTime(time.Now())
					s.FinishedAt = &now
				})
			}
		}()
		f, err := os.Open(tmpPath)
		if err != nil {
			globalImportJob.update(func(s *ExcelImportStatus) {
				s.Running = false
				s.Message = "读取临时文件失败：" + err.Error()
				now := isoTime(time.Now())
				s.FinishedAt = &now
			})
			return
		}
		defer f.Close()
		rows, err := parseXlsx(f)
		if err != nil {
			globalImportJob.update(func(s *ExcelImportStatus) {
				s.Running = false
				s.Message = "解析失败：" + err.Error()
				now := isoTime(time.Now())
				s.FinishedAt = &now
			})
			return
		}
		globalImportJob.update(func(s *ExcelImportStatus) { s.Message = "解析完成，开始入库…" })
		var warnings []string
		parsed := make([]*parsedLink, 0, len(rows))
		for i, row := range rows {
			if globalImportJob.isCancelled() {
				break
			}
			if pl := mapXlsxRow(row, i+2, i+1, &warnings); pl != nil {
				parsed = append(parsed, pl)
			}
		}
		imported, skipped, failed := a.importParsedLinks(parsed, *libID, ImportManual,
			func(processed, imp, skip, fail int) {
				globalImportJob.update(func(s *ExcelImportStatus) {
					s.Processed = processed
					s.Imported = imp
					s.Skipped = skip
					s.Failed = fail
					s.Message = fmt.Sprintf("处理中… %d 条", processed)
				})
			}, globalImportJob.isCancelled)
		globalImportJob.update(func(s *ExcelImportStatus) {
			s.Running = false
			s.Imported = imported
			s.Skipped = skipped
			s.Failed = failed
			// On cancel, don't overwrite processed count with total rows, or progress would show "all processed"
			if !s.CancelRequested {
				s.Processed = len(parsed)
			}
			now := isoTime(time.Now())
			s.FinishedAt = &now
			if s.CancelRequested {
				s.Message = fmt.Sprintf("已取消：导入 %d 条", imported)
			} else {
				s.Message = fmt.Sprintf("完成：导入 %d 条，跳过 %d 条，失败 %d 条", imported, skipped, failed)
			}
		})
	}()
	writeOK(w, map[string]any{"started": true, "status": globalImportJob.snapshot()})
}

// handleExcelImportStatus GET /api/admin/import/excel/jobs/status
func (a *App) handleExcelImportStatus(w http.ResponseWriter, r *http.Request) {
	writeOK(w, globalImportJob.snapshot())
}

// handleCancelExcelImport POST /api/admin/import/excel/jobs/cancel
func (a *App) handleCancelExcelImport(w http.ResponseWriter, r *http.Request) {
	if !globalImportJob.requestCancel() {
		writeErr(w, http.StatusBadRequest, "没有正在运行的导入任务")
		return
	}
	writeOK(w, map[string]any{"cancelling": true})
}

// excelSafe guards against formula injection: strings starting with = + - @ or tab/CR
// are executed as formulas by Excel. Prefixing a single quote forces text display.
func excelSafe(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

// collectAllLinks fetches all links with pagination (shared by export and data packages).
func (a *App) collectAllLinks(limit int, libraryID *int) ([]LinkDto, error) {
	if limit <= 0 || limit > 200000 {
		limit = 200000
	}
	var items []LinkDto
	for page := 1; len(items) < limit; page++ {
		itemsPage, total, err := a.db.queryLinks(LinkQuery{
			Page: page, PageSize: adminMaxPageSize, LibraryID: libraryID,
		}, false)
		if err != nil {
			return nil, err
		}
		items = append(items, itemsPage...)
		if len(itemsPage) == 0 || len(itemsPage) < adminMaxPageSize || len(items) >= total {
			break
		}
	}
	if len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}

// buildLinksXLSX builds an xlsx with the same structure as the import template (14 columns, re-importable).
func (a *App) buildLinksXLSX(items []LinkDto) ([]byte, error) {
	f := excelize.NewFile()
	sheet := "链接"
	idx, _ := f.NewSheet(sheet)
	f.SetActiveSheet(idx)
	// excelize.NewFile ships with an empty Sheet1 by default; without deleting it, users see an empty sheet first
	_ = f.DeleteSheet("Sheet1")
	headers := []string{"序号", "链接形式", "分类", "名称", "链接", "附属链接", "提取码", "网盘过期时间", "平台", "版本", "备注", "AI摘要", "标签", "添加时间"}
	for i, h := range headers {
		cell, _ := excelize.CoordinatesToCellName(i+1, 1)
		_ = f.SetCellValue(sheet, cell, h)
	}
	for i, it := range items {
		row := i + 2
		subs := make([]string, 0, len(it.SubLinks))
		for _, sl := range it.SubLinks {
			subs = append(subs, sl.URL)
		}
		values := []any{it.SortOrder, it.LinkType, it.GroupName, it.Title, it.URL, strings.Join(subs, "\n"),
			ptrStr(it.ExtractCode), ptrStr(it.ExpireAt), ptrStr(it.Platform), ptrStr(it.Version),
			ptrStr(it.Remark), ptrStr(it.Summary), strings.Join(it.Tags, ";"), it.CreatedAt}
		for c, v := range values {
			cell, _ := excelize.CoordinatesToCellName(c+1, row)
			_ = f.SetCellValue(sheet, cell, excelSafe(v))
		}
	}
	buf, err := f.WriteToBuffer()
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// handleExportEnriched GET /api/admin/ai/enrich/export (export enrichment results as xlsx)
func (a *App) handleExportEnriched(w http.ResponseWriter, r *http.Request) {
	items, err := a.collectAllLinks(queryInt(r, "limit", 200000), queryIntPtr(r, "libraryId"))
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	blob, err := a.buildLinksXLSX(items)
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", `attachment; filename="links-export.xlsx"`)
	w.Header().Set("Content-Length", itoa(len(blob)))
	_, _ = w.Write(blob)
}
