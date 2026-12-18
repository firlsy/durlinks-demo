package main

import (
	"bytes"
	"database/sql"
	_ "embed"
	"errors"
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
	"unicode/utf8"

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
	maxXlsxCols       = 200   // Max column count scanned per row
	maxXlsxCellRunes  = 32767 // Max characters per cell (Excel native limit)
	maxXlsxUnzipBytes = 128 << 20
	maxXlsxXMLBytes   = 16 << 20
	// maxXlsxScannedRows bounds iterator work on sheets padded with huge
	// numbers of empty rows (data rows are capped separately above).
	maxXlsxScannedRows = 200000
	// maxXlsxRetainedBytes bounds the text actually kept from mapped
	// columns. A shared-strings sheet can reference one huge string from
	// tens of thousands of cells, expanding far past the XML size caps;
	// without a retained-bytes budget that expansion lands in memory.
	maxXlsxRetainedBytes = 64 << 20
)

// xlsxImportColumns is the only set of headers the import maps. Every other
// column is dropped while streaming instead of being materialized into a
// per-row map (a 200-column sheet previously retained all 200 values of
// every row until mapping finished).
var xlsxImportColumns = []string{
	"序号", "链接形式", "分类", "名称", "链接", "附属链接", "提取码",
	"网盘过期时间", "平台", "版本", "备注", "AI摘要", "标签", "添加时间",
	// 记忆点 (E round): the admin-only memory point / internal note.
	// The import template and the data-package links.xlsx carry it as
	// the last column; older sheets without it import with an empty
	// note, and the ordinary Excel export deliberately omits it.
	"记忆点",
	// 人工可用/人工标记人： the manual-ok mark (mark time + operator),
	// carried only by the data-package sheet; older packages and
	// ordinary templates without them import unmarked.
	"人工可用", "人工标记人",
}

// xlsxImportColumnAliases maps accepted header spellings to the
// canonical import column. The memory point is labelled
// 「记忆点/内部备注」 in the admin editor, so a sheet headed that way
// (or just 「内部备注」) must land in the same field instead of being
// silently dropped as an unknown column.
var xlsxImportColumnAliases = map[string]string{
	"记忆点/内部备注": "记忆点",
	"内部备注":     "记忆点",
}

// errImportCancelled aborts a streaming parse when the background job was
// cancelled; it is not a parse failure.
var errImportCancelled = errors.New("导入已取消")

// ImportFailure is one failed/skipped row of an import, reported back to
// the caller (first maxImportFailureReport entries) instead of only a
// bare failed count. Row is the 1-based row identity when known (Excel
// sheet row, or the row's position in the shared pipeline input); Title
// and URL identify the row when the producer has them. The shape is
// shared by the Excel parse, the shared import pipeline
// (importParsedLinksReport) and the package restore, so every import
// surface reports failures the same way.
type ImportFailure struct {
	Row    int    `json:"row,omitempty"`
	Title  string `json:"title,omitempty"`
	URL    string `json:"url,omitempty"`
	Reason string `json:"reason"`
}

// maxImportFailureReport caps how many failure reasons ride along in a
// response/status; the failed count itself is always exact.
const maxImportFailureReport = 20

// ImportReport is the structured result of the shared import pipeline:
// the historical counts plus replaceable candidates and the first
// maxImportFailureReport failure reasons. Callers that only need counts
// keep using importParsedLinks / importParsedLinksLocked.
type ImportReport struct {
	// DryRun marks a 预演 (dry-run diff) report: Imported is the
	// would-import count and nothing was written. Total is the
	// pipeline input size; ReplaceableCount mirrors len(Replaceable)
	// for report UIs that only show numbers.
	//
	// Count semantics: Imported + Skipped + Failed accounts for
	// every processed row (== Total unless cancelled). Replaceable
	// is a SUBSET of Skipped — those duplicate rows were skipped
	// like the rest and only become a replace after the admin
	// confirms post-import — and SuspectedDuplicateCount is a
	// subset of Imported. Report UIs must present both as
	// subordinate 其中 items, never as parallel counts added on
	// top of the main three (that sums past Total and reads as
	// 更新/替换 happening during the import itself).
	DryRun           bool              `json:"dryRun,omitempty"`
	Total            int               `json:"total,omitempty"`
	ReplaceableCount int               `json:"replaceableCount,omitempty"`
	Imported         int               `json:"imported"`
	Skipped          int               `json:"skipped"`
	Failed           int               `json:"failed"`
	Replaceable      []ReplaceLinkItem `json:"replaceable,omitempty"`
	Failures         []ImportFailure   `json:"failures,omitempty"`
	// SuspectedDuplicates lists imported rows whose URL is a variant
	// (scheme/www/tracking-params/...) of an existing row (G2): they
	// were imported as usual — the hint is for the admin to judge.
	// First maxSuspectedReport entries; the count is exact.
	SuspectedDuplicates     []SuspectedDuplicate `json:"suspectedDuplicates,omitempty"`
	SuspectedDuplicateCount int                  `json:"suspectedDuplicateCount,omitempty"`
}

// addFailure records one failure reason, keeping only the first
// maxImportFailureReport entries.
func (r *ImportReport) addFailure(f ImportFailure) {
	if len(r.Failures) < maxImportFailureReport {
		r.Failures = append(r.Failures, f)
	}
}

// parseXlsxLinks is the strict form: the first invalid row rejects the
// whole file. The package restore still uses it until it switches to
// the per-row report form below.
func parseXlsxLinks(r io.Reader, warnings *[]string, cancelled func() bool) ([]*parsedLink, error) {
	parsed, _, err := parseXlsxLinksMode(r, warnings, cancelled, false)
	return parsed, err
}

// parseXlsxLinksReport is the per-row form: an invalid row (over a text
// or collection cap) is skipped and reported in failures instead of
// rejecting the whole file, so one bad row cannot block a 50000-row
// restore. Structural problems (unreadable workbook, row/byte budgets,
// cancellation) still fail the whole parse.
func parseXlsxLinksReport(r io.Reader, warnings *[]string, cancelled func() bool) ([]*parsedLink, []ImportFailure, error) {
	return parseXlsxLinksMode(r, warnings, cancelled, true)
}

// parseXlsxLinksMode streams the workbook row by row and maps each row to a
// parsedLink immediately, so peak memory holds the parsed links only —
// never the full []xlsxRow table plus the parsed copy of it. Only the
// known import columns are retained (first occurrence wins when a header
// repeats, instead of the old map iteration picking one at random), and
// the retained text is budgeted by maxXlsxRetainedBytes. Row numbers in
// errors count yielded sheet rows (header = row 1). A row whose known columns
// are all empty is skipped, exactly as a fully empty row was before.
// With collectFailures, a row mapXlsxRow rejects is skipped and recorded
// in failures (all of them, so the caller can count exact failed rows;
// responses cap the reported reasons at maxImportFailureReport).
func parseXlsxLinksMode(r io.Reader, warnings *[]string, cancelled func() bool, collectFailures bool) ([]*parsedLink, []ImportFailure, error) {
	f, err := excelize.OpenReader(r, excelize.Options{
		UnzipSizeLimit:    maxXlsxUnzipBytes,
		UnzipXMLSizeLimit: maxXlsxXMLBytes,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("无法读取 Excel：%w", err)
	}
	defer f.Close()

	sheets := f.GetSheetList()
	if len(sheets) == 0 {
		return nil, nil, fmt.Errorf("Excel 中没有工作表")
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
		return nil, nil, err
	}
	defer rows.Close()

	var (
		header    map[int]string // column index -> canonical import header
		seenNames map[string]bool
		out       []*parsedLink
		failures  []ImportFailure
		retained  int64
		scanned   int
		dataRows  int
	)
	for rows.Next() {
		scanned++
		if scanned > maxXlsxScannedRows {
			return nil, nil, fmt.Errorf("工作表行数超过 %d，请拆分后再导入", maxXlsxScannedRows)
		}
		if cancelled != nil && cancelled() {
			return nil, nil, errImportCancelled
		}
		cols, err := rows.Columns()
		if err != nil {
			continue
		}
		if len(cols) > maxXlsxCols {
			cols = cols[:maxXlsxCols]
		}
		if header == nil {
			header = map[int]string{}
			seenNames = map[string]bool{}
			for i, v := range cols {
				name := trimCell(v)
				if canonical, ok := xlsxImportColumnAliases[name]; ok {
					name = canonical
				}
				for _, known := range xlsxImportColumns {
					if strings.EqualFold(name, known) && !seenNames[known] {
						header[i] = known
						seenNames[known] = true
						break
					}
				}
			}
			continue
		}
		item := make(xlsxRow, len(header))
		empty := true
		for i, name := range header {
			val := ""
			if i < len(cols) {
				val = trimCell(cols[i])
			}
			retained += int64(len(val))
			if retained > maxXlsxRetainedBytes {
				return nil, nil, fmt.Errorf("表格内容过大（保留文本超过 %d MB），请拆分后再导入", maxXlsxRetainedBytes>>20)
			}
			item[name] = val
			if val != "" {
				empty = false
			}
		}
		if empty {
			continue
		}
		if dataRows >= maxXlsxRows {
			return nil, nil, fmt.Errorf("数据行超过 %d，请拆分后再导入", maxXlsxRows)
		}
		dataRows++
		pl, err := mapXlsxRow(item, scanned, dataRows, warnings)
		if err != nil {
			if !collectFailures {
				return nil, nil, err
			}
			// Per-row skip: the row is dropped, the reason (with its
			// sheet row number) is reported, the rest imports.
			failures = append(failures, ImportFailure{
				Row: scanned, Title: item["名称"],
				URL: extractFirstURL(item["链接"]), Reason: err.Error(),
			})
			continue
		}
		if pl != nil {
			out = append(out, pl)
		}
	}
	if err := rows.Error(); err != nil {
		return nil, nil, err
	}
	return out, failures, nil
}

type parsedLink struct {
	// RowNo is the producer's 1-based row identity (Excel sheet row)
	// for failure reporting; 0 means "use the pipeline position".
	RowNo       int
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
	// MemoryPoint is the admin-only memory point / internal note
	// (E round, cap linkCapMemoryPoint). Pointer like Remark/Summary:
	// nil = the producer carried no note (old template, bookmark/OPML,
	// AI JSON without the field), which imports as the empty note.
	MemoryPoint *string
	// ManualOkAt/ManualOkBy restore the 人工可用 mark from a data
	// package sheet （人工可用 = mark time, 人工标记人 = operator).
	// nil ManualOkAt = no mark (old packages without the columns,
	// ordinary templates, bookmark/OPML/AI producers). The shared
	// xlsx parser fills them, so a hand-added column in an ordinary
	// Excel import restores marks too — admin-only either way.
	ManualOkAt *time.Time
	ManualOkBy string
	CreatedAt  time.Time
	URLs       []string
	SubLinks   []struct {
		URL   string
		Title *string
	}
	Tags []string
}

// Per-row collection caps for imported links. The submission path is
// stricter (10 tags of 24 runes, 3 group/platform atoms, 20 sub-links);
// import is an admin restore path, so the caps are deliberately looser —
// they exist to bound write amplification (every tag/atom costs dictionary
// lookups in replaceTags/ensureLinkCategories), not to second-guess
// legitimate historical data. Over-cap rows are rejected with an explicit
// error, never silently truncated, matching validateParsedLink's existing
// philosophy for text fields.
const (
	maxImportTags          = 50
	maxImportTagRunes      = 100
	maxImportSubLinks      = 20 // same as replaceSubLinks / submitMaxSubLinks
	maxImportURLLines      = 50
	maxImportGroupAtoms    = 20
	maxImportPlatformAtoms = 20
)

// foldSet is a linear-time EqualFold set, replacing containsFold's O(n)
// scan per insert (O(n²) per row) on the import/enrich paths.
type foldSet map[string]bool

func newFoldSet(capacity int) foldSet {
	if capacity < 0 {
		capacity = 0
	}
	return make(foldSet, capacity)
}

// add records v and reports whether it was new.
func (s foldSet) add(v string) bool {
	k := foldKey(v)
	if s[k] {
		return false
	}
	s[k] = true
	return true
}

func (s foldSet) has(v string) bool { return s[foldKey(v)] }

// dedupeFoldStrings trims, drops empties and EqualFold duplicates, and
// caps the result at max entries (max <= 0 means no cap), in linear time.
// Preallocation is clamped to min(len(raw), max): a model/client list of
// 100000 tags capped at 5 must not allocate for 100000.
func dedupeFoldStrings(raw []string, max int) []string {
	hint := len(raw)
	if max > 0 && hint > max {
		hint = max
	}
	seen := newFoldSet(hint)
	out := make([]string, 0, hint)
	for _, v := range raw {
		v = strings.TrimSpace(v)
		if v == "" || !seen.add(v) {
			continue
		}
		out = append(out, v)
		if max > 0 && len(out) >= max {
			break
		}
	}
	return out
}

// ---- Shared collection caps (create / edit / review-edit / 409 replace /
// import / replace-hidden all enforce the same set) ----
//
// Counts are taken AFTER dedup, matching what actually lands in the
// database: tags and group/platform atoms dedupe EqualFold (trimmed),
// URL lines and sub-links dedupe exact (trimmed, sub-links after the
// https:// prefix normalization replaceSubLinks applies, invalid
// schemes dropped there too). A violation returns an explicit message;
// callers turn it into a 400 (form paths) or a per-row failure/skip
// reason (import paths) — never silent truncation. Scans stop adding
// to the seen set once the cap is exceeded, so a huge client list
// cannot force unbounded allocation just to be rejected.

// tagCapViolation checks 标签 ≤ maxImportTags (deduped) and each tag
// ≤ maxImportTagRunes runes.
func tagCapViolation(tags []string) string {
	seen := newFoldSet(min(len(tags), maxImportTags+1))
	distinct := 0
	for _, raw := range tags {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if utf8.RuneCountInString(name) > maxImportTagRunes {
			return fmt.Sprintf("单个标签太长，请控制在 %d 字以内", maxImportTagRunes)
		}
		if distinct <= maxImportTags && seen.add(name) {
			distinct++
			if distinct > maxImportTags {
				return fmt.Sprintf("标签个数超过上限 %d（去重后）", maxImportTags)
			}
		}
	}
	return ""
}

// subLinkCapViolation checks 附属链接 ≤ maxImportSubLinks (deduped,
// empties and dangerous schemes dropped as replaceSubLinks drops them).
func subLinkCapViolation(subs []SubLinkDto) string {
	return subLinkCapViolationOf(subs, func(s SubLinkDto) (string, *string) { return s.URL, s.Title })
}

func subLinkCapViolationOf[T any](subs []T, fields func(T) (string, *string)) string {
	seen := make(map[string]bool, min(len(subs), maxImportSubLinks+1))
	distinct := 0
	for _, s := range subs {
		subURL, subTitle := fields(s)
		raw := strings.TrimSpace(subURL)
		if raw == "" {
			continue
		}
		if len(raw) > linkCapURLBytes {
			return "附属链接过长"
		}
		if utf8.RuneCountInString(ptrStr(subTitle)) > linkCapTitle {
			return fmt.Sprintf("附属链接标题太长，请控制在 %d 字以内", linkCapTitle)
		}
		if !strings.Contains(raw, "://") {
			raw = "https://" + strings.TrimLeft(raw, "/")
		}
		u, err := sanitizeLinkURL(raw)
		if err != nil || u == "" || seen[u] {
			continue
		}
		distinct++
		if distinct > maxImportSubLinks {
			return fmt.Sprintf("附属链接个数超过上限 %d（去重后）", maxImportSubLinks)
		}
		seen[u] = true
	}
	return ""
}

// urlLineCapViolation checks URL 行 ≤ maxImportURLLines (deduped).
func urlLineCapViolation(urlText string) string {
	seen := make(map[string]bool, maxImportURLLines+1)
	distinct := 0
	for _, line := range splitLines(urlText) {
		if seen[line] {
			continue
		}
		distinct++
		if distinct > maxImportURLLines {
			return fmt.Sprintf("链接行数超过上限 %d（去重后）", maxImportURLLines)
		}
		seen[line] = true
	}
	return ""
}

// atomCapViolation checks a comma-separated group/platform field:
// atoms ≤ maxAtoms (deduped EqualFold), each ≤ atomRunes runes.
func atomCapViolation(label, v string, maxAtoms, atomRunes int) string {
	seen := newFoldSet(maxAtoms + 1)
	distinct := 0
	rest := v
	for {
		atom, tail, more := strings.Cut(rest, ",")
		atom = strings.TrimSpace(atom)
		if atom != "" {
			if utf8.RuneCountInString(atom) > atomRunes {
				return fmt.Sprintf("%s单个值太长，请控制在 %d 字以内", label, atomRunes)
			}
			if distinct <= maxAtoms && seen.add(atom) {
				distinct++
				if distinct > maxAtoms {
					return fmt.Sprintf("%s个数超过上限 %d（去重后）", label, maxAtoms)
				}
			}
		}
		if !more {
			break
		}
		rest = tail
	}
	return ""
}

// collectionCapViolation runs the whole shared set over one link's
// collections. Empty/zero fields pass (callers that only validate
// supplied fields pass only those).
func collectionCapViolation(tags []string, subs []SubLinkDto, urlText, groupName, platform string) string {
	if msg := tagCapViolation(tags); msg != "" {
		return msg
	}
	if msg := subLinkCapViolation(subs); msg != "" {
		return msg
	}
	if msg := urlLineCapViolation(urlText); msg != "" {
		return msg
	}
	if msg := atomCapViolation("分组", groupName, maxImportGroupAtoms, linkCapGroup); msg != "" {
		return msg
	}
	return atomCapViolation("平台", platform, maxImportPlatformAtoms, linkCapPlatform)
}

// collectDistinctAtoms returns the distinct (EqualFold, trimmed) atoms
// of a comma-separated field, at most max of them, without splitting
// the whole field into a slice first.
func collectDistinctAtoms(v string, max int) []string {
	seen := newFoldSet(max + 1)
	var out []string
	rest := v
	for {
		atom, tail, more := strings.Cut(rest, ",")
		if atom = strings.TrimSpace(atom); atom != "" && seen.add(atom) {
			out = append(out, atom)
			if len(out) >= max {
				return out
			}
		}
		if !more {
			return out
		}
		rest = tail
	}
}

// preInsertBatchDictEntries inserts every dictionary entry this import
// batch will need (link types, group/platform atoms, tags) that does
// not already exist under sameCategoryName, in global (table,
// normalized name) order via insertDictEntriesSorted. Concurrent link
// writes inserting the same new names then contend in the same order
// instead of speculatively deadlocking on the unique indexes; the
// per-row ensureLinkCategories/replaceTags afterwards find the
// entries already present.
func (a *App) preInsertBatchDictEntries(tx *sql.Tx, links []*parsedLink) error {
	type candidate struct{ table, name string }
	seenCand := map[string]bool{}
	var candidates []candidate
	add := func(table, name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		key := table + "\x00" + foldKey(name)
		if seenCand[key] {
			return
		}
		seenCand[key] = true
		candidates = append(candidates, candidate{table, name})
	}
	for _, pl := range links {
		add("LinkTypes", pl.LinkType)
		for _, atom := range collectDistinctAtoms(pl.GroupName, maxImportGroupAtoms) {
			add("Groups", atom)
		}
		for _, atom := range collectDistinctAtoms(ptrStr(pl.Platform), maxImportPlatformAtoms) {
			add("Platforms", atom)
		}
		for _, tag := range dedupeFoldStrings(pl.Tags, maxImportTags) {
			add("Tags", tag)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	// Load each needed dictionary once and drop candidates that already
	// exist under a variant spelling (inserting them would create the
	// case duplicates the merge tool cleans up).
	tables := map[string]bool{}
	for _, c := range candidates {
		tables[c.table] = true
	}
	existing := map[string]foldSet{}
	for table := range tables {
		set := newFoldSet(0)
		rows, err := tx.Query(`SELECT "Name" FROM "` + table + `"`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return err
			}
			set.add(strings.TrimSpace(name))
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		existing[table] = set
	}
	var missing []dictEntryInsert
	for _, c := range candidates {
		if !existing[c.table].has(c.name) {
			missing = append(missing, dictEntryInsert{table: c.table, name: c.name})
		}
	}
	return a.insertDictEntriesSorted(tx, missing)
}

// clampRunes truncates s to at most max runes.
func clampRunes(s string, max int) string {
	if max < 0 {
		max = 0
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

// maxINChunk bounds one SQL IN (...) placeholder list. PostgreSQL allows
// 65535 bind variables and SQLite historically 999; 500 keeps every query
// far below both, with room for the other parameters beside the list.
const maxINChunk = 500

// chunkInts splits ids into consecutive chunks of at most size (clamped to
// maxINChunk), for chunked IN queries over explicit id lists.
func chunkInts(ids []int, size int) [][]int {
	if size <= 0 || size > maxINChunk {
		size = maxINChunk
	}
	var out [][]int
	for start := 0; start < len(ids); start += size {
		end := min(start+size, len(ids))
		out = append(out, ids[start:end])
	}
	return out
}

// validateParsedLink enforces the business text caps (linkTextCaps) and the
// per-row collection caps above on one imported row. The 32767-rune Excel
// format cap in trimCell stays as the outer guard; anything over a cap
// rejects the row (one skipped+reported row for xlsx imports via
// parseXlsxLinksReport, one failed row for the shared import pipeline)
// instead of silently landing an
// over-long value in the database. It runs in mapXlsxRow AND again in
// importParsedLinksLocked, so every parsedLink producer (xlsx, package,
// bookmark/OPML, recognition tasks, AI JSON import) is bounded by the
// same rules.
func validateParsedLink(l *parsedLink, rowNo int) error {
	over := func(label, v string, max int) error {
		if utf8.RuneCountInString(v) > max {
			return fmt.Errorf("第 %d 行：%s太长，请控制在 %d 字以内", rowNo, label, max)
		}
		return nil
	}
	if err := over("名称", l.Title, linkCapTitle); err != nil {
		return err
	}
	if len(l.URL) > linkCapURLBytes {
		return fmt.Errorf("第 %d 行：链接过长", rowNo)
	}
	if msg := urlLineCapViolation(l.URL); msg != "" {
		return fmt.Errorf("第 %d 行：%s", rowNo, msg)
	}
	if err := over("链接形式", l.LinkType, linkCapLinkType); err != nil {
		return err
	}
	// Collection caps count after dedup, the same rule the form paths
	// enforce (collectionCapViolation): a row repeating one atom 30
	// times stores one atom and must not be rejected for it.
	if msg := atomCapViolation("分类", l.GroupName, maxImportGroupAtoms, linkCapGroup); msg != "" {
		return fmt.Errorf("第 %d 行：%s", rowNo, msg)
	}
	if msg := atomCapViolation("平台", ptrStr(l.Platform), maxImportPlatformAtoms, linkCapPlatform); msg != "" {
		return fmt.Errorf("第 %d 行：%s", rowNo, msg)
	}
	if err := over("摘要", ptrStr(l.Summary), linkCapSummary); err != nil {
		return err
	}
	if err := over("备注", ptrStr(l.Remark), linkCapRemark); err != nil {
		return err
	}
	l.MemoryPoint = trimMemoryPointPtr(l.MemoryPoint)
	if err := over("记忆点", ptrStr(l.MemoryPoint), linkCapMemoryPoint); err != nil {
		return err
	}
	l.ManualOkBy = strings.TrimSpace(l.ManualOkBy)
	if err := over("人工标记人", l.ManualOkBy, 100); err != nil {
		return err
	}
	if err := over("版本", ptrStr(l.Version), linkCapVersion); err != nil {
		return err
	}
	if err := over("提取码", ptrStr(l.ExtractCode), linkCapExtractCode); err != nil {
		return err
	}
	if err := over("有效期", ptrStr(l.ExpireAt), linkCapExpireAt); err != nil {
		return err
	}
	if msg := tagCapViolation(l.Tags); msg != "" {
		return fmt.Errorf("第 %d 行：%s", rowNo, msg)
	}
	if msg := subLinkCapViolationOf(l.SubLinks, func(sub struct {
		URL   string
		Title *string
	}) (string, *string) {
		return sub.URL, sub.Title
	}); msg != "" {
		return fmt.Errorf("第 %d 行：%s", rowNo, msg)
	}
	return nil
}

// mapXlsxRow maps Excel cells by column name.
func mapXlsxRow(cells xlsxRow, rowNo, sortOrder int, warnings *[]string) (*parsedLink, error) {
	// Cells arrive keyed by the canonical header names (parseXlsxLinks
	// resolved case variants and duplicates while streaming), so lookup
	// is a direct map hit instead of a scan per field.
	get := func(name string) string {
		return strings.TrimSpace(cells[name])
	}
	title := get("名称")
	url := get("链接")
	if title == "" && url == "" {
		return nil, nil
	}
	l := &parsedLink{
		RowNo:       rowNo,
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
		MemoryPoint: strPtrOrNil(get("记忆点")),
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
	// 人工可用 (data-package column): the mark time, or empty. A
	// hand-written truthy token （是/true/1/yes) marks at import time;
	// anything else unparseable rejects the row instead of silently
	// dropping — or inventing — an admin's vouch. Old packages and
	// ordinary templates have no such column: get returns "" and the
	// row imports unmarked, exactly as before.
	if raw := get("人工可用"); raw != "" {
		if t := parseExcelTime(raw); !t.IsZero() {
			l.ManualOkAt = &t
		} else if isManualOkTruthy(raw) {
			now := time.Now().UTC()
			l.ManualOkAt = &now
		} else {
			return nil, fmt.Errorf("第 %d 行：人工可用列无法识别（应为标记时间或留空）", rowNo)
		}
		l.ManualOkBy = get("人工标记人")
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
		// Linear EqualFold dedup; the count/length caps are enforced by
		// validateParsedLink below (reject, not truncate).
		l.Tags = dedupeFoldStrings(splitMulti(raw, tagSeparators), maxImportTags+1)
	}

	// Cap retained warnings: callers only display the first 20, and a
	// 50000-row sheet must not accumulate 100000 warning strings.
	if warnings != nil && len(*warnings) < 100 {
		if l.LinkType == "网盘" && (l.ExtractCode == nil || *l.ExtractCode == "") {
			*warnings = append(*warnings, fmt.Sprintf("第 %d 行：网盘链接未填提取码（已导入，提取码留空）", rowNo))
		}
		if l.LinkType == "下载直链" && (l.Platform == nil || *l.Platform == "") {
			*warnings = append(*warnings, fmt.Sprintf("第 %d 行：下载直链未填平台（已导入，平台留空）", rowNo))
		}
	}
	if err := validateParsedLink(l, rowNo); err != nil {
		return nil, err
	}
	return l, nil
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

// isManualOkTruthy accepts the hand-written tokens an admin might put
// in the 人工可用 column instead of a timestamp.
func isManualOkTruthy(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "是", "true", "1", "yes", "y", "✓", "✔":
		return true
	}
	return false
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
// replaceable lists the skipped rows that match auto-hidden failed links
// (Phase 3): the caller reports them so the frontend can offer a replace.
func (a *App) importParsedLinks(links []*parsedLink, libraryID int, source ImportSource, progress func(processed, imported, skipped, failed int), cancelled func() bool) (imported, skipped, failed int, replaceable []ReplaceLinkItem) {
	rep := a.importParsedLinksReport(links, libraryID, source, progress, cancelled)
	return rep.Imported, rep.Skipped, rep.Failed, rep.Replaceable
}

// importParsedLinksReport is importParsedLinks with the structured
// ImportReport (counts + replaceable + first failure reasons).
func (a *App) importParsedLinksReport(links []*parsedLink, libraryID int, source ImportSource, progress func(processed, imported, skipped, failed int), cancelled func() bool) ImportReport {
	return a.importParsedLinksReportMode(links, libraryID, source, progress, cancelled, false)
}

// planParsedLinksReport is the dry-run （预演） form: the exact same
// classification loop as the real import (validation, URL sanitize,
// exact-duplicate skip, auto-hidden replace candidates, variant
// hints) with the write side simulated, so the preview numbers are
// the numbers the confirmed import produces — no second判定 logic
// to drift. Nothing is written: no links, tags, dictionary entries
// or sort-order claims. libraryID <= 0 plans against an empty
// snapshot (package restore into a library that would be created).
func (a *App) planParsedLinksReport(links []*parsedLink, libraryID int, source ImportSource) ImportReport {
	return a.importParsedLinksReportMode(links, libraryID, source, nil, nil, true)
}

func (a *App) importParsedLinksReportMode(links []*parsedLink, libraryID int, source ImportSource, progress func(processed, imported, skipped, failed int), cancelled func() bool, dryRun bool) ImportReport {
	importMu.Lock()
	defer importMu.Unlock()
	return a.importParsedLinksLockedReportMode(links, libraryID, source, progress, cancelled, dryRun)
}

// dryRunRequested reports whether the request asks for a 预演 report
// instead of a real import (?dryRun=1).
func dryRunRequested(r *http.Request) bool {
	v := r.URL.Query().Get("dryRun")
	return v == "1" || v == "true"
}

// importParsedLinksLocked is importParsedLinks with the lock already held
// (see importMu): the backup-package import takes the global URL snapshot
// and the import under the same lock, so a concurrent import cannot land a
// duplicate between the two.
func (a *App) importParsedLinksLocked(links []*parsedLink, libraryID int, source ImportSource, progress func(processed, imported, skipped, failed int), cancelled func() bool) (imported, skipped, failed int, replaceable []ReplaceLinkItem) {
	rep := a.importParsedLinksLockedReport(links, libraryID, source, progress, cancelled)
	return rep.Imported, rep.Skipped, rep.Failed, rep.Replaceable
}

// importParsedLinksLockedReport is the shared pipeline core. Every
// batch re-locks the target library row after lockLinkWriteOrder and
// re-checks visibility: a library hidden/deleted mid-import stops the
// import — the current batch and every remaining row fail with a
// reported reason and nothing more is inserted.
func (a *App) importParsedLinksLockedReport(links []*parsedLink, libraryID int, source ImportSource, progress func(processed, imported, skipped, failed int), cancelled func() bool) (report ImportReport) {
	return a.importParsedLinksLockedReportMode(links, libraryID, source, progress, cancelled, false)
}

func (a *App) importParsedLinksLockedReportMode(links []*parsedLink, libraryID int, source ImportSource, progress func(processed, imported, skipped, failed int), cancelled func() bool, dryRun bool) (report ImportReport) {
	var imported, skipped, failed int
	var replaceable []ReplaceLinkItem
	var failures []ImportFailure
	var suspected []SuspectedDuplicate
	suspectedCount := 0
	recordFailure := func(pl *parsedLink, row int, reason string) {
		if len(failures) >= maxImportFailureReport {
			return
		}
		f := ImportFailure{Row: row, Reason: reason}
		if pl != nil {
			if f.Row == 0 {
				f.Row = pl.RowNo
			}
			f.Title = pl.Title
			f.URL = extractFirstURL(pl.URL)
		}
		failures = append(failures, f)
	}
	finish := func() ImportReport {
		return ImportReport{DryRun: dryRun, Total: len(links), ReplaceableCount: len(replaceable),
			Imported: imported, Skipped: skipped, Failed: failed, Replaceable: replaceable, Failures: failures,
			SuspectedDuplicates: suspected, SuspectedDuplicateCount: suspectedCount}
	}
	// Re-verify the target at import start: callers resolved it earlier,
	// and a library hidden in between must not receive new rows. Each
	// batch re-checks under the library row lock (see flush).
	if dryRun && libraryID <= 0 {
		// Plan against an empty snapshot (target library would be
		// created by the real import, e.g. package restore).
	} else if resolved, err := a.db.resolveLibraryID(&libraryID); err != nil || resolved == nil {
		a.logf("导入中止：目标发布库 %d 不存在或已全站隐藏 (err=%v)", libraryID, err)
		failed = len(links)
		for i, pl := range links {
			recordFailure(pl, i+1, "目标发布库不存在或已全站隐藏，未导入")
		}
		if progress != nil {
			progress(0, 0, 0, failed)
		}
		return finish()
	}
	seen := map[string]bool{}
	// autoHidden maps a normalized URL key to the auto-hidden row it
	// matches (Phase 3): a skipped row whose key is here is offered as a
	// replace candidate instead of being silently dropped.
	type autoHiddenRow struct {
		id    int
		title string
	}
	autoHidden := map[string]autoHiddenRow{}
	// variants maps a G2 variant key to the first existing row with
	// that key (snapshot rows first, then rows this import commits):
	// an incoming row whose exact key is new but whose variant key is
	// here is imported as usual and hinted as a suspected duplicate.
	// Built in the same snapshot pass as seen — no extra query, and
	// the per-row check is one map lookup, so a 70k-row library adds
	// no per-row scan to the import.
	type variantRow struct {
		id    int
		title string
		url   string
	}
	variants := map[string]variantRow{}
	registerVariant := func(id int, title, rawURL string) {
		first := extractFirstURL(rawURL)
		if vk := variantURLKey(first); vk != "" {
			if _, ok := variants[vk]; !ok {
				variants[vk] = variantRow{id: id, title: title, url: stripUserinfo(first)}
			}
		}
	}
	// Load an existing URL snapshot: a mid-query failure must abort the import.
	// Previously err and rows.Err() were ignored; continuing with a partial snapshot
	// re-imported links that already existed.
	// The snapshot is keyed by first URL (M1): the row's identity is its
	// first address, like the 409 prompt and the submission dedup — a
	// multi-line row's key is its first line, and every sub-URL in
	// LinkUrls is a key too, so an import matching any of them is a
	// duplicate (and, when the row is auto-hidden, a replace candidate).
	loadSnapshot := func() bool {
		if rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id", "Title", "Url", "AutoHiddenAt" FROM "Links" WHERE "IsDeleted" = `+a.db.False()+` AND "LibraryId" = ?`), libraryID); err != nil {
			return false
		} else {
			for rows.Next() {
				var (
					id           int
					title, u     string
					autoHiddenAt any
				)
				if err := rows.Scan(&id, &title, &u, &autoHiddenAt); err == nil {
					registerVariant(id, title, u)
					if k := normalizeURLKey(extractFirstURL(u)); k != "" {
						seen[k] = true
						if !scanTime(autoHiddenAt).IsZero() {
							autoHidden[k] = autoHiddenRow{id: id, title: title}
						}
					}
				}
			}
			qerr := rows.Err()
			rows.Close()
			if qerr != nil {
				return false
			}
		}
		if rows, err := a.db.sql.Query(a.db.Rebind(`SELECT l."Id", l."Title", l."AutoHiddenAt", lu."Url" FROM "LinkUrls" lu JOIN "Links" l ON l."Id" = lu."LinkId" WHERE l."IsDeleted" = `+a.db.False()+` AND l."LibraryId" = ?`), libraryID); err != nil {
			return false
		} else {
			for rows.Next() {
				var (
					id           int
					title, u     string
					autoHiddenAt any
				)
				if err := rows.Scan(&id, &title, &autoHiddenAt, &u); err == nil {
					registerVariant(id, title, u)
					if k := normalizeURLKey(u); k != "" {
						seen[k] = true
						if !scanTime(autoHiddenAt).IsZero() {
							autoHidden[k] = autoHiddenRow{id: id, title: title}
						}
					}
				}
			}
			qerr := rows.Err()
			rows.Close()
			if qerr != nil {
				return false
			}
		}
		return true
	}
	if !(dryRun && libraryID <= 0) && !loadSnapshot() {
		failed = len(links)
		for i, pl := range links {
			recordFailure(pl, i+1, "读取已有链接快照失败，导入中止")
		}
		if progress != nil {
			progress(0, 0, 0, failed)
		}
		return finish()
	}

	processed := 0
	type pendingItem struct {
		pl  *parsedLink
		key string
		row int
		// hint is the G2 suspected-duplicate candidate computed when
		// the row was queued; it is only reported if the row actually
		// commits (a failed row was not imported, so no hint).
		hint *SuspectedDuplicate
		// idx is the row's position in the current batch; hintFrom is
		// the batch position of the row the hint points at (-1 when
		// it points at a snapshot/committed row). A hint whose batch
		// source failed to land is dropped at flush.
		idx      int
		hintFrom int
	}
	libraryGone := false
	var pending []pendingItem
	// batchSeen only deduplicates within the current batch; entries enter seen only after a real commit.
	batchSeen := map[string]bool{}
	// batchVariants mirrors batchSeen for variant keys: a variant of
	// an earlier row in the same uncommitted batch hints against
	// that row; committed rows move into variants (see flush).
	type batchVariant struct {
		row variantRow
		idx int
	}
	batchVariants := map[string]batchVariant{}
	// candidateKeys keeps one replace candidate per auto-hidden URL: a
	// repeated URL inside one batch must not list the same old row twice.
	candidateKeys := map[string]bool{}
	flush := func() {
		if len(pending) == 0 {
			return
		}
		if dryRun {
			// Simulated commit: same bookkeeping as a landed batch
			// (seen keys, variant snapshot, hints) with zero writes —
			// no transaction, dictionary pre-insert or icon job.
			imported += len(pending)
			committedIdx := map[int]bool{}
			for _, item := range pending {
				committedIdx[item.idx] = true
			}
			for _, item := range pending {
				if item.key != "" {
					seen[item.key] = true
				}
				if item.hint != nil && (item.hintFrom < 0 || committedIdx[item.hintFrom]) {
					suspectedCount++
					if len(suspected) < maxSuspectedReport {
						suspected = append(suspected, *item.hint)
					}
				}
				registerVariant(0, item.pl.Title, item.pl.URL)
				for _, u := range item.pl.URLs {
					registerVariant(0, item.pl.Title, u)
				}
			}
			pending, batchSeen, batchVariants = nil, map[string]bool{}, map[string]batchVariant{}
			return
		}
		failBatch := func(reason string) {
			failed += len(pending)
			for _, item := range pending {
				recordFailure(item.pl, item.row, reason)
			}
			pending, batchSeen, batchVariants = nil, map[string]bool{}, map[string]batchVariant{}
		}
		tx, err := a.db.sql.Begin()
		if err != nil {
			failBatch("开启导入事务失败：" + err.Error())
			return
		}
		// Roll back on panic so a SQLite single connection isn't held forever, hanging all later requests
		defer tx.Rollback()
		// Global lock order (Links, LinkTags, then dictionary): taken
		// before ensureLinkCategories/replaceTags touch a dictionary,
		// so a concurrent category write (SHARE ROW EXCLUSIVE on the
		// same tables in the same order) can only wait, never deadlock.
		// importMu is held for the whole import, but category writes
		// never take importMu, and this batch tx holds nothing else
		// while waiting for the table locks — no lock cycle through
		// importMu either. Batches commit independently, so the table
		// locks are only held for one batch at a time.
		if err := a.lockLinkWriteOrder(tx); err != nil {
			failBatch("导入加锁失败：" + err.Error())
			return
		}
		// Per-batch library re-check under its row lock (after
		// lockLinkWriteOrder, before any dictionary/link write): a
		// library hidden or deleted since the previous batch stops
		// the import — this batch inserts nothing and the caller
		// fails every remaining row with the same reason.
		if visible, err := a.db.lockVisibleLibraryQ(tx, libraryID); err != nil {
			failBatch("复核目标发布库失败：" + err.Error())
			return
		} else if !visible {
			libraryGone = true
			failBatch("目标发布库不存在或已全站隐藏，本批未导入")
			return
		}
		// Pre-insert this batch's dictionary entries in global
		// (table, normalized name) order: concurrent link writes
		// inserting the same new names then wait in the same order
		// instead of speculatively deadlocking on the unique indexes.
		// Per-row ensureLinkCategories/replaceTags afterwards only
		// find existing entries.
		batchLinks := make([]*parsedLink, len(pending))
		for i, item := range pending {
			batchLinks[i] = item.pl
		}
		if err := a.preInsertBatchDictEntries(tx, batchLinks); err != nil {
			failBatch("预插入分类字典失败：" + err.Error())
			return
		}
		committed := 0
		var committedItems []pendingItem
		committedKeys := []string{}
		committedIDs := []int{}
		for idx, item := range pending {
			pl := item.pl
			// One SAVEPOINT per row: roll back that row on any failure, avoiding half-built links missing tags/sub-links
			sp := fmt.Sprintf("sp_import_%d", idx)
			if _, err := tx.Exec(`SAVEPOINT ` + sp); err != nil {
				failed++
				recordFailure(pl, item.row, "导入失败："+err.Error())
				continue
			}
			ok := true
			var rowErr error
			created := pl.CreatedAt
			if created.IsZero() {
				created = time.Now().UTC()
			}
			if ok {
				// Normalize category spellings to the dictionary like the save
				// path does, so an imported "web" does not land on the row
				// while the dictionary only has "Web".
				canon, cerr := a.ensureLinkCategories(tx, pl.LinkType, pl.GroupName, ptrStr(pl.Platform))
				if cerr != nil {
					ok, rowErr = false, cerr
				} else {
					pl.LinkType, pl.GroupName = canon.linkType, canon.groupName
					if pl.Platform != nil {
						p := canon.platform
						pl.Platform = &p
					}
				}
			}
			id := 0
			if ok {
				var err error
				id, err = a.insertLink(tx, &Link{
					SortOrder: pl.SortOrder, LinkType: pl.LinkType, GroupName: pl.GroupName, Title: pl.Title,
					URL: pl.URL, ExtractCode: pl.ExtractCode, ExpireAt: pl.ExpireAt, Platform: pl.Platform,
					Version: pl.Version, Remark: pl.Remark, Summary: pl.Summary,
					MemoryPoint: ptrStr(pl.MemoryPoint), ImportSource: source,
					ManualOkAt: pl.ManualOkAt, ManualOkBy: pl.ManualOkBy,
					LibraryID: &libraryID, CreatedAt: created,
				})
				if err != nil {
					ok, rowErr = false, err
				}
			}
			if ok {
				for i, u := range pl.URLs {
					if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkUrls" ("LinkId","Url","SortOrder") VALUES (?,?,?)`), id, u, i); err != nil {
						ok, rowErr = false, err
						break
					}
				}
			}
			if ok {
				for i, s := range pl.SubLinks {
					if _, err := tx.Exec(a.db.Rebind(`INSERT INTO "LinkSubLinks" ("LinkId","Url","Title","SortOrder") VALUES (?,?,?,?)`), id, s.URL, nptr(s.Title), i); err != nil {
						ok, rowErr = false, err
						break
					}
				}
			}
			if ok {
				if err := a.replaceTags(tx, id, pl.Tags); err != nil {
					ok, rowErr = false, err
				}
			}
			if ok {
				_, _ = tx.Exec(`RELEASE SAVEPOINT ` + sp)
				committed++
				committedItems = append(committedItems, item)
				committedIDs = append(committedIDs, id)
				if item.key != "" {
					committedKeys = append(committedKeys, item.key)
				}
			} else {
				_, _ = tx.Exec(`ROLLBACK TO SAVEPOINT ` + sp)
				_, _ = tx.Exec(`RELEASE SAVEPOINT ` + sp)
				failed++
				reason := "导入失败"
				if rowErr != nil {
					reason += "：" + rowErr.Error()
				}
				recordFailure(pl, item.row, reason)
			}
		}
		if err := importCommit(tx); err != nil {
			// This batch's committed rows were never counted in imported; don't subtract from earlier batches' successes
			failed += committed
			for _, item := range committedItems {
				recordFailure(item.pl, item.row, "导入提交失败："+err.Error())
			}
		} else {
			imported += committed
			// Key point: register URLs only after the whole batch commits successfully.
			// Previously seen was written when entering pending; if a SAVEPOINT rolled
			// back or Commit failed, no links entered the DB while later rows with the
			// same URL were all skipped as "already in the repository".
			for _, k := range committedKeys {
				seen[k] = true
			}
			// G2: hints only for rows that really landed, and the
			// landed rows join the variant snapshot so a later variant
			// in the same import hints against them.
			committedIdx := map[int]bool{}
			for _, item := range committedItems {
				committedIdx[item.idx] = true
			}
			for i, item := range committedItems {
				if item.hint != nil && (item.hintFrom < 0 || committedIdx[item.hintFrom]) {
					suspectedCount++
					if len(suspected) < maxSuspectedReport {
						suspected = append(suspected, *item.hint)
					}
				}
				if i < len(committedIDs) {
					registerVariant(committedIDs[i], item.pl.Title, item.pl.URL)
					for _, u := range item.pl.URLs {
						registerVariant(committedIDs[i], item.pl.Title, u)
					}
				}
			}
			// Imported rows never triggered icon resolution before (only the
			// manual save path did), so task-center / Excel / package imports
			// landed without icons. Resolve them with the bounded backfill
			// job: async, so the import response is not delayed; if a run is
			// already in progress this batch is skipped and the rows keep
			// their placeholder until the next 补图标 run.
			a.startIconsForIDs(committedIDs)
		}
		pending, batchSeen, batchVariants = nil, map[string]bool{}, map[string]batchVariant{}
	}

	for idx, pl := range links {
		if cancelled != nil && cancelled() {
			break
		}
		processed++
		rowID := pl.RowNo
		if rowID == 0 {
			rowID = processed
		}
		// Unified per-row caps for every producer (xlsx rows were already
		// validated at map time; bookmark/OPML, task and AI-JSON rows reach
		// the pipeline without that step). An over-cap row fails alone
		// instead of amplifying into unbounded tag/sub-link writes.
		if err := validateParsedLink(pl, rowID); err != nil {
			failed++
			recordFailure(pl, rowID, err.Error())
			continue
		}
		// Excel can also contain dirty links like javascript:/data:; block them at import time.
		// The "链接" column allows multiple lines, so each line must be checked; sub-links likewise.
		safeURL, err := sanitizeMultilineURL(pl.URL)
		if err != nil {
			failed++
			recordFailure(pl, rowID, "链接不合法："+err.Error())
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
			recordFailure(pl, rowID, "附属链接不合法（空或不允许的协议）")
			continue
		}
		key := normalizeURLKey(extractFirstURL(pl.URL))
		if key != "" && (seen[key] || batchSeen[key]) {
			// Exact-duplicate skip: the existing row is not touched
			// at all — in particular its manual-ok mark (if any) is
			// kept as-is, and a mark carried by the skipped import
			// row is NOT applied over it. Restoring a package over
			// a live library therefore never strips or overwrites
			// marks the admin set since.
			skipped++
			// Phase 3: a skipped row that matches an auto-hidden failed
			// link is offered as a replace candidate (first occurrence
			// per key only). It still counts as skipped: it was not
			// imported this time, the admin decides whether to replace.
			if row, ok := autoHidden[key]; ok && !candidateKeys[key] {
				candidateKeys[key] = true
				replaceable = append(replaceable, replaceLinkItemFromParsed(row.id, row.title, pl))
			}
			if progress != nil && processed%200 == 0 {
				progress(processed, imported, skipped, failed)
			}
			continue
		}
		if key != "" {
			batchSeen[key] = true
		}
		// G2: exact key is new (checked above) — a variant-key hit
		// against the snapshot or an earlier row of this batch is a
		// suspected duplicate. Hint only: the row imports as usual.
		var hint *SuspectedDuplicate
		hintFrom := -1
		if vk := variantURLKey(extractFirstURL(pl.URL)); vk != "" {
			if existing, ok := variants[vk]; ok {
				hint = &SuspectedDuplicate{
					Title: pl.Title, URL: stripUserinfo(extractFirstURL(pl.URL)),
					ExistingID: existing.id, ExistingTitle: existing.title, ExistingURL: existing.url,
				}
			} else if bv, ok := batchVariants[vk]; ok {
				hint = &SuspectedDuplicate{
					Title: pl.Title, URL: stripUserinfo(extractFirstURL(pl.URL)),
					ExistingTitle: bv.row.title, ExistingURL: bv.row.url,
				}
				hintFrom = bv.idx
			}
			if _, ok := batchVariants[vk]; !ok {
				batchVariants[vk] = batchVariant{
					row: variantRow{title: pl.Title, url: stripUserinfo(extractFirstURL(pl.URL))},
					idx: len(pending),
				}
			}
		}
		pending = append(pending, pendingItem{pl: pl, key: key, row: rowID, hint: hint, idx: len(pending), hintFrom: hintFrom})
		if len(pending) >= 500 {
			flush()
			if progress != nil {
				progress(processed, imported, skipped, failed)
			}
			if libraryGone {
				// Stop the import: every remaining row fails with
				// the same reason, nothing more is inserted.
				for _, rest := range links[idx+1:] {
					processed++
					failed++
					restRow := rest.RowNo
					if restRow == 0 {
						restRow = processed
					}
					recordFailure(rest, restRow, "目标发布库不存在或已全站隐藏，未导入")
				}
				break
			}
		}
	}
	if !libraryGone {
		flush()
	}
	if progress != nil {
		progress(processed, imported, skipped, failed)
	}
	return finish()
}

// replaceLinkItemFromParsed converts one skipped parsed row into the
// replace-candidate shape the frontend sends back to the replace endpoint.
func replaceLinkItemFromParsed(existingID int, existingTitle string, pl *parsedLink) ReplaceLinkItem {
	item := ReplaceLinkItem{
		ExistingID: existingID, ExistingTitle: existingTitle,
		URL: pl.URL, Title: pl.Title, LinkType: pl.LinkType, GroupName: pl.GroupName,
		Platform: pl.Platform, Version: pl.Version, ExtractCode: pl.ExtractCode,
		ExpireAt: pl.ExpireAt, Remark: pl.Remark, Summary: pl.Summary,
		MemoryPoint: pl.MemoryPoint, Tags: pl.Tags,
	}
	for _, s := range pl.SubLinks {
		item.SubLinks = append(item.SubLinks, SubLinkDto{URL: s.URL, Title: s.Title})
	}
	// Pre-check against the replace endpoint's own rules so an
	// unreplaceable candidate is annotated here instead of being
	// offered and then silently skipped by the endpoint.
	item.SkipReason = replaceSkipReason(item)
	return item
}

// replaceSkipReason reports why a replace candidate would be skipped
// by handleReplaceHiddenLinks (over a cap / dangerous scheme), or ""
// when it is replaceable. Shared by candidate generation and tests.
func replaceSkipReason(item ReplaceLinkItem) string {
	if _, err := sanitizeMultilineURL(item.URL); err != nil {
		return "链接不合法：" + err.Error()
	}
	title := strings.TrimSpace(item.Title)
	if msg := overlongText([]textLimit{
		{"标题", &title, linkCapTitle},
		{"摘要", item.Summary, linkCapSummary},
		{"备注", item.Remark, linkCapRemark},
		{"记忆点", item.MemoryPoint, linkCapMemoryPoint},
		{"链接形式", &item.LinkType, linkCapLinkType},
		{"版本", item.Version, linkCapVersion},
		{"提取码", item.ExtractCode, linkCapExtractCode},
		{"有效期", item.ExpireAt, linkCapExpireAt},
	}); msg != "" {
		return msg
	}
	return collectionCapViolation(item.Tags, item.SubLinks, item.URL, item.GroupName, ptrStr(item.Platform))
}

// handleReplaceHiddenLinks POST /api/admin/import/replace-hidden
// Replaces auto-hidden failed rows with the imported content the frontend
// sends back after an import reported them as replaceable (Phase 3).
// Each item runs in its own transaction: one stale item (recovered,
// deleted or edited since the prompt) is skipped with a note instead of
// failing the whole batch. No merge is offered, per the user's decision.
func (a *App) handleReplaceHiddenLinks(w http.ResponseWriter, r *http.Request) {
	// No libraryId in the request: an import replace keeps the old row in
	// its own library (P1/H1) — the frontend never sent one, and the old
	// fallback to the first library silently relocated rows on a
	// multi-library install.
	var req struct {
		Items []ReplaceLinkItem `json:"items"`
	}
	if err := decodeJSON(r, &req, 2<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Items) == 0 {
		writeErr(w, http.StatusBadRequest, "没有要替换的链接")
		return
	}
	// P3-3: one item is one transaction; cap the batch like the other
	// bulk endpoints instead of letting a 2MB body run for minutes.
	if len(req.Items) > 500 {
		writeErr(w, http.StatusBadRequest, "单次最多替换 500 条")
		return
	}
	var replaced int
	var skipped []string
	// Skip reasons are classified so the admin can tell "fix the data"
	// (overLimit/invalid) from "nothing to do" (recovered/notFound).
	skippedReasons := map[string]int{"overLimit": 0, "recovered": 0, "notFound": 0, "invalid": 0, "other": 0}
	for _, item := range req.Items {
		skip := func(kind string) {
			skipped = append(skipped, item.Title)
			skippedReasons[kind]++
		}
		if item.ExistingID <= 0 {
			skip("notFound")
			continue
		}
		if strings.TrimSpace(item.URL) == "" {
			skip("invalid")
			continue
		}
		urlText, err := sanitizeMultilineURL(item.URL)
		if err != nil {
			skip("invalid")
			continue
		}
		// An empty title stays empty here — replaceLinkRow keeps the old
		// title instead of falling back to the bare domain (P2-1).
		title := strings.TrimSpace(item.Title)
		// Same text + collection caps as create/edit/import (deduped
		// counts): this endpoint trusts client fields directly, so an
		// uncapped item could amplify into unbounded dictionary
		// writes inside one transaction.
		if msg := replaceSkipReason(item); msg != "" {
			if strings.HasPrefix(msg, "链接不合法") {
				skip("invalid")
			} else {
				skip("overLimit")
			}
			continue
		}
		tx, err := a.db.sql.Begin()
		if err != nil {
			skip("other")
			continue
		}
		// Global lock order first (Links, LinkTags, then dictionary):
		// ensureLinkCategories below writes dictionaries, and without
		// the table locks a concurrent category write could deadlock
		// against this transaction on PostgreSQL.
		if err := a.lockLinkWriteOrder(tx); err != nil {
			tx.Rollback()
			skip("other")
			continue
		}
		// Normalize the category spellings like the save path does, so a
		// replaced "web" does not land while the dictionary has "Web".
		canon, err := a.ensureLinkCategories(tx, nz(item.LinkType, "普通网址"), nz(item.GroupName, "未分类"), ptrStr(item.Platform))
		if err != nil {
			tx.Rollback()
			skip("other")
			continue
		}
		platform := item.Platform
		if platform != nil {
			p := canon.platform
			platform = &p
		}
		icon, err := a.replaceLinkRow(tx, item.ExistingID, replaceLinkInput{
			LinkType: canon.linkType, GroupName: canon.groupName, Title: title, URL: urlText,
			ExtractCode: item.ExtractCode, ExpireAt: item.ExpireAt, Platform: platform,
			Version: item.Version, Remark: item.Remark, Summary: item.Summary,
			// Memory point: a candidate without a note (nil — bookmark/
			// OPML/AI-JSON sources carry none) preserves the old row's
			// personal note; only an explicit value overwrites it and
			// an explicit empty string clears it (replaceLinkRow).
			MemoryPoint: item.MemoryPoint,
			Tags:        item.Tags, SubLinks: item.SubLinks,
		})
		if err != nil {
			tx.Rollback()
			if err == sql.ErrNoRows {
				// Distinguish "row gone" from "row recovered/edited
				// since the prompt": the latter still exists.
				var exists int
				qerr := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()), item.ExistingID).Scan(&exists)
				if qerr == nil && exists == 0 {
					skip("notFound")
				} else {
					skip("recovered")
				}
			} else {
				skip("other")
			}
			continue
		}
		if err := tx.Commit(); err != nil {
			skip("other")
			continue
		}
		replaced++
		if strings.TrimSpace(icon) == "" {
			a.refreshLinkIcon(item.ExistingID, urlText)
		}
	}
	msg := "已替换 " + itoa(replaced) + " 条"
	if len(skipped) > 0 {
		msg += fmt.Sprintf("，跳过 %d 条（超限 %d、已恢复 %d、不存在 %d、链接不合法 %d、其他 %d）",
			len(skipped), skippedReasons["overLimit"], skippedReasons["recovered"],
			skippedReasons["notFound"], skippedReasons["invalid"], skippedReasons["other"])
	}
	a.auditLog(r, auditImportReplace, "link", "", auditDetailf("替换自动隐藏链接 %d 条，跳过 %d 条", replaced, len(skipped)))
	writeOK(w, map[string]any{"replaced": replaced, "skipped": skipped, "skippedReasons": skippedReasons, "message": msg})
}

// handleImportTemplate GET /api/admin/import/template
// A same-named template on disk takes priority (easy to swap in a custom template); otherwise fall back to the embedded one.
// Either way the served sheet carries a 「记忆点」 column (E round):
// the embedded template predates the field and a custom template may
// too, so the column is appended at download time instead of
// regenerating the binary asset. A template that already has the
// column (or its 「记忆点/内部备注」 alias) is served unchanged, and
// any failure to rewrite falls back to the original bytes — a
// template without the column still imports, just with empty notes.
func (a *App) handleImportTemplate(w http.ResponseWriter, r *http.Request) {
	blob := importTemplateXLSX
	candidates := []string{
		filepath.Join(a.baseDir, "templates", "导入模板.xlsx"),
		filepath.Join(a.baseDir, "templates", "import-template.xlsx"),
	}
	for _, p := range candidates {
		if fileExists(p) {
			if data, err := os.ReadFile(p); err == nil {
				blob = data
			} else {
				// The admin placed a custom template there; silently
				// serving the embedded one instead would hand back a
				// different file than they expect — say so in the log.
				a.logf("读取自定义导入模板 %s 失败（%v），改发内置模板", p, err)
			}
			break
		}
	}
	if withMemory, err := withMemoryPointTemplateColumn(blob); err == nil {
		blob = withMemory
	} else {
		a.logf("导入模板追加记忆点列失败（%v），按原模板下发", err)
	}
	w.Header().Set("Content-Type", xlsxContentType)
	w.Header().Set("Content-Disposition", xlsxAttachment)
	w.Header().Set("Content-Length", strconv.Itoa(len(blob)))
	w.Header().Set("Cache-Control", "no-store")
	if _, err := w.Write(blob); err != nil {
		return
	}
}

// withMemoryPointTemplateColumn appends a 「记忆点」 header to the
// template's import sheet (the first sheet whose name contains
// 导入, else the first sheet — the same choice parseXlsxLinksMode
// makes) when no memory-point column is present yet, and documents
// the column on a 说明 sheet when the template has one. The header
// goes after the last non-empty header cell so existing column
// positions never shift.
func withMemoryPointTemplateColumn(blob []byte) ([]byte, error) {
	f, err := excelize.OpenReader(bytes.NewReader(blob))
	if err != nil {
		return nil, err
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
	var header []string
	if rows.Next() {
		header, err = rows.Columns()
		if err != nil {
			rows.Close()
			return nil, err
		}
	}
	rows.Close()
	last := -1
	for i, v := range header {
		name := trimCell(v)
		if name == "" {
			continue
		}
		last = i
		if name == "记忆点" || xlsxImportColumnAliases[name] == "记忆点" {
			return blob, nil // already carries the column
		}
	}
	col := last + 2 // 1-based column after the last header cell
	cell, err := excelize.CoordinatesToCellName(col, 1)
	if err != nil {
		return nil, err
	}
	if err := f.SetCellValue(sheet, cell, "记忆点"); err != nil {
		return nil, err
	}
	if colName, err := excelize.ColumnNumberToName(col); err == nil {
		_ = f.SetColWidth(sheet, colName, colName, 30)
	}
	// Document the column on the 说明 sheet when present (best
	// effort: the header above is the functional part).
	for _, s := range sheets {
		if !strings.Contains(s, "说明") {
			continue
		}
		docRows, err := f.GetRows(s)
		if err != nil {
			break
		}
		documented := false
		for _, row := range docRows {
			if len(row) > 0 && trimCell(row[0]) == "记忆点" {
				documented = true
				break
			}
		}
		if !documented {
			next := len(docRows) + 1
			_ = f.SetCellValue(s, "A"+strconv.Itoa(next), "记忆点")
			_ = f.SetCellValue(s, "B"+strconv.Itoa(next), "选填")
			_ = f.SetCellValue(s, "C"+strconv.Itoa(next),
				"仅管理员可见的一句话记忆提示/内部备注（≤500字），前台不显示、可在管理端搜索；普通 Excel 导出不含此列，整站数据包包含")
		}
		break
	}
	buf, err := f.WriteToBuffer()
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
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

// mergeImportFailures combines Excel parse failures with the pipeline
// report: exact failed total, reasons capped at maxImportFailureReport
// (parse failures first — they are the earliest rows).
func mergeImportFailures(parseFailures []ImportFailure, report ImportReport) (int, []ImportFailure) {
	failures := make([]ImportFailure, 0, maxImportFailureReport)
	for _, f := range parseFailures {
		if len(failures) >= maxImportFailureReport {
			break
		}
		failures = append(failures, f)
	}
	for _, f := range report.Failures {
		if len(failures) >= maxImportFailureReport {
			break
		}
		failures = append(failures, f)
	}
	return len(parseFailures) + report.Failed, failures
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
	var warnings []string
	// Per-row parse: one over-cap row is skipped and reported, it no
	// longer rejects the whole file.
	parsed, parseFailures, err := parseXlsxLinksReport(file, &warnings, nil)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	dryRun := dryRunRequested(r)
	var report ImportReport
	if dryRun {
		report = a.planParsedLinksReport(parsed, *libID, ImportManual)
	} else {
		report = a.importParsedLinksReport(parsed, *libID, ImportManual, nil, nil)
	}
	failed, failures := mergeImportFailures(parseFailures, report)
	msg := fmt.Sprintf("已导入 %d 条，跳过重复 %d 条，失败 %d 条", report.Imported, report.Skipped, failed) + suspectedNote(report.SuspectedDuplicateCount)
	if dryRun {
		msg = fmt.Sprintf("预演：将新增 %d 条，重复跳过 %d 条，失败 %d 条（尚未写入）；其中可替换自动隐藏 %d 条（导入后另行确认），疑似变体 %d 条（包含在将新增中）",
			report.Imported, report.Skipped, failed, report.ReplaceableCount, report.SuspectedDuplicateCount)
	}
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
	if !dryRun {
		a.auditLog(r, auditImportExcel, "import", "", auditDetailf("Excel 导入 %d 条，跳过 %d 条，失败 %d 条", report.Imported, report.Skipped, failed))
	}
	writeOK(w, map[string]any{"dryRun": dryRun, "total": len(parsed) + len(parseFailures), "imported": report.Imported, "skipped": report.Skipped, "failed": failed, "message": msg, "replaceable": report.Replaceable, "replaceableCount": report.ReplaceableCount, "failures": failures,
		"suspectedDuplicates": report.SuspectedDuplicates, "suspectedDuplicateCount": report.SuspectedDuplicateCount})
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
	if dryRunRequested(r) {
		// 预演 for large sheets runs synchronously and starts no job:
		// parse + plan only, zero writes, same numbers the confirmed
		// background import will produce.
		var warnings []string
		parsed, parseFailures, err := parseXlsxLinksReport(file, &warnings, nil)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		report := a.planParsedLinksReport(parsed, *libID, ImportManual)
		failed, failures := mergeImportFailures(parseFailures, report)
		msg := fmt.Sprintf("预演：将新增 %d 条，重复跳过 %d 条，失败 %d 条（尚未写入）；其中可替换自动隐藏 %d 条（导入后另行确认），疑似变体 %d 条（包含在将新增中）",
			report.Imported, report.Skipped, failed, report.ReplaceableCount, report.SuspectedDuplicateCount)
		writeOK(w, map[string]any{"dryRun": true, "total": len(parsed) + len(parseFailures), "imported": report.Imported, "skipped": report.Skipped, "failed": failed, "message": msg, "replaceable": report.Replaceable, "replaceableCount": report.ReplaceableCount, "failures": failures,
			"suspectedDuplicates": report.SuspectedDuplicates, "suspectedDuplicateCount": report.SuspectedDuplicateCount})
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
		var warnings []string
		parsed, parseFailures, err := parseXlsxLinksReport(f, &warnings, globalImportJob.isCancelled)
		if err != nil {
			globalImportJob.update(func(s *ExcelImportStatus) {
				s.Running = false
				if errors.Is(err, errImportCancelled) {
					s.Message = "已取消：导入 0 条"
				} else {
					s.Message = "解析失败：" + err.Error()
				}
				now := isoTime(time.Now())
				s.FinishedAt = &now
			})
			return
		}
		globalImportJob.update(func(s *ExcelImportStatus) { s.Message = "解析完成，开始入库…" })
		// P3-7: the total is known once parsing finishes, so the progress
		// bar can divide processed by it instead of showing 100% at once.
		globalImportJob.update(func(s *ExcelImportStatus) { s.Total = len(parsed) + len(parseFailures) })
		report := a.importParsedLinksReport(parsed, *libID, ImportManual,
			func(processed, imp, skip, fail int) {
				globalImportJob.update(func(s *ExcelImportStatus) {
					s.Processed = processed + len(parseFailures)
					s.Imported = imp
					s.Skipped = skip
					s.Failed = fail + len(parseFailures)
					s.Message = fmt.Sprintf("处理中… %d 条", s.Processed)
				})
			}, globalImportJob.isCancelled)
		failed, failures := mergeImportFailures(parseFailures, report)
		globalImportJob.update(func(s *ExcelImportStatus) {
			s.Running = false
			s.Imported = report.Imported
			s.Skipped = report.Skipped
			s.Failed = failed
			s.Replaceable = report.Replaceable
			s.Failures = failures
			s.SuspectedDuplicates = report.SuspectedDuplicates
			s.SuspectedDuplicateCount = report.SuspectedDuplicateCount
			// On cancel, don't overwrite processed count with total rows, or progress would show "all processed"
			if !s.CancelRequested {
				s.Processed = len(parsed) + len(parseFailures)
			}
			now := isoTime(time.Now())
			s.FinishedAt = &now
			if s.CancelRequested {
				s.Message = fmt.Sprintf("已取消：导入 %d 条", report.Imported)
			} else {
				s.Message = fmt.Sprintf("完成：导入 %d 条，跳过 %d 条，失败 %d 条", report.Imported, report.Skipped, failed) + suspectedNote(report.SuspectedDuplicateCount)
				if len(failures) > 0 {
					s.Message += "；失败原因：" + failures[0].Reason
				}
			}
		})
	}()
	a.auditLog(r, auditImportExcel, "import", "", "Excel 后台导入已启动")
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
	a.auditLog(r, auditImportExcelCancel, "import", "", "取消 Excel 后台导入")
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
// It keeps its historical semantics — every undeleted, site-visible row,
// pending submissions included — because the data-package export
// (handleExportPackage) shares it and must not silently lose rows.
// Ordinary exports use collectExportableLinks instead.
func (a *App) collectAllLinks(limit int, libraryID *int) ([]LinkDto, error) {
	return a.collectLinks(limit, libraryID, false)
}

// collectExportableLinks is collectAllLinks minus pending submissions
// (SubmissionState = 1): an unreviewed submission is not a published link,
// and exporting it into a re-importable sheet would let it bypass review
// on the way back in.
func (a *App) collectExportableLinks(limit int, libraryID *int) ([]LinkDto, error) {
	return a.collectLinks(limit, libraryID, true)
}

func (a *App) collectLinks(limit int, libraryID *int, excludePending bool) ([]LinkDto, error) {
	if limit <= 0 || limit > 200000 {
		limit = 200000
	}
	var items []LinkDto
	fetched := 0
	for page := 1; len(items) < limit; page++ {
		itemsPage, total, err := a.db.queryLinks(LinkQuery{
			Page: page, PageSize: adminMaxPageSize, LibraryID: libraryID,
		}, false)
		if err != nil {
			return nil, err
		}
		fetched += len(itemsPage)
		for _, it := range itemsPage {
			if excludePending && it.SubmissionState == SubmissionPending {
				continue
			}
			items = append(items, it)
		}
		// Termination tracks rows fetched, not rows kept: with pending
		// rows filtered out, len(items) alone would page past the end.
		if len(itemsPage) == 0 || len(itemsPage) < adminMaxPageSize || fetched >= total {
			break
		}
	}
	if len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}

// buildLinksXLSX builds an xlsx with the same structure as the import template (14 columns, re-importable).
// The admin-only memory point and manual-ok mark are deliberately
// NOT columns here: this builder backs the ordinary Excel export,
// which must never carry internal notes or operator names out of the
// console. Only the data package (whole-site backup) uses
// buildLinksXLSXWithMemoryPoint.
func (a *App) buildLinksXLSX(items []LinkDto) ([]byte, error) {
	return a.buildLinksXLSXMode(items, false)
}

// buildLinksXLSXWithMemoryPoint is buildLinksXLSX plus the trailing
// admin-only package columns — 「记忆点」, 「人工可用」 (mark time or
// empty) and 「人工标记人」 (17 columns) — for the data-package
// export: a restore must bring the admin notes and manual-ok marks
// back, so the package sheet carries them and its README warns
// against sharing the package. The ordinary Excel export
// (buildLinksXLSX) carries none of the three.
func (a *App) buildLinksXLSXWithMemoryPoint(items []LinkDto) ([]byte, error) {
	return a.buildLinksXLSXMode(items, true)
}

func (a *App) buildLinksXLSXMode(items []LinkDto, includePackageColumns bool) ([]byte, error) {
	f := excelize.NewFile()
	sheet := "链接"
	idx, _ := f.NewSheet(sheet)
	f.SetActiveSheet(idx)
	// excelize.NewFile ships with an empty Sheet1 by default; without deleting it, users see an empty sheet first
	_ = f.DeleteSheet("Sheet1")
	headers := []string{"序号", "链接形式", "分类", "名称", "链接", "附属链接", "提取码", "网盘过期时间", "平台", "版本", "备注", "AI摘要", "标签", "添加时间"}
	if includePackageColumns {
		headers = append(headers, "记忆点", "人工可用", "人工标记人")
	}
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
		if includePackageColumns {
			manualOkAt := ""
			if it.ManualOkAt != nil {
				manualOkAt = *it.ManualOkAt
			}
			values = append(values, it.MemoryPoint, manualOkAt, it.ManualOkBy)
		}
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
	if libID := queryIntPtr(r, "libraryId"); libID != nil && *libID > 0 {
		if hidden, err := a.db.isSiteHiddenLibrary(*libID); err != nil {
			writeInternalErr(w, err)
			return
		} else if hidden {
			writeErr(w, http.StatusBadRequest, "发布库不存在")
			return
		}
	}
	items, err := a.collectExportableLinks(queryInt(r, "limit", 200000), queryIntPtr(r, "libraryId"))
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
	a.auditLog(r, auditExportExcel, "export", "", auditDetailf("导出 Excel 链接 %d 条", len(items)))
	w.Header().Set("Content-Disposition", `attachment; filename="links-export.xlsx"`)
	w.Header().Set("Content-Length", itoa(len(blob)))
	_, _ = w.Write(blob)
}
