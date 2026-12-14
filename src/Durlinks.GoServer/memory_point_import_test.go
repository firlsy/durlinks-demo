package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"
)

// Memory point (E round) import/export surface: Excel column import
// (incl. the 「记忆点/内部备注」 alias and old templates without the
// column), ordinary-export stripping, data-package round-trip, the
// over-cap row skip report, and the template download column.

func memoryPointImportSheet(t *testing.T, rows [][]string) []byte {
	t.Helper()
	f := excelize.NewFile()
	sheet := f.GetSheetName(0)
	for r, row := range rows {
		for c, v := range row {
			cell, _ := excelize.CoordinatesToCellName(c+1, r+1)
			if err := f.SetCellValue(sheet, cell, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func storedMemoryPointByURL(t *testing.T, a *App, url string) string {
	t.Helper()
	var mp string
	if err := a.db.sql.QueryRow(a.db.Rebind(
		`SELECT COALESCE("MemoryPoint",'') FROM "Links" WHERE "Url" = ? AND "IsDeleted" = `+a.db.False()), url).Scan(&mp); err != nil {
		t.Fatalf("查 %s 的记忆点失败: %v", url, err)
	}
	return mp
}

func importMemorySheet(t *testing.T, a *App, blob []byte) ImportReport {
	t.Helper()
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	parsed, parseFailures, err := parseXlsxLinksReport(bytes.NewReader(blob), nil, nil)
	if err != nil {
		t.Fatalf("解析 Excel 失败: %v", err)
	}
	report := a.importParsedLinksReport(parsed, *libID, ImportManual, nil, nil)
	failed, failures := mergeImportFailures(parseFailures, report)
	report.Failed = failed
	report.Failures = failures
	return report
}

// Excel with a 记忆点 column imports the note; the alias header
// 「记忆点/内部备注」 lands in the same field.
func TestMemoryPointExcelImport(t *testing.T) {
	a := newTestApp(t)
	blob := memoryPointImportSheet(t, [][]string{
		{"名称", "链接", "记忆点"},
		{"工具甲", "https://example.com/mp-a", "查文档时用这个"},
		{"工具乙", "https://example.com/mp-b", ""},
	})
	report := importMemorySheet(t, a, blob)
	if report.Imported != 2 || report.Failed != 0 {
		t.Fatalf("导入结果 = %+v, want imported=2 failed=0", report)
	}
	if got := storedMemoryPointByURL(t, a, "https://example.com/mp-a"); got != "查文档时用这个" {
		t.Errorf("记忆点 = %q, want 查文档时用这个", got)
	}
	if got := storedMemoryPointByURL(t, a, "https://example.com/mp-b"); got != "" {
		t.Errorf("空记忆点应落空字符串, got %q", got)
	}

	// Alias header, parsed only (same field, no second import needed).
	alias := memoryPointImportSheet(t, [][]string{
		{"名称", "链接", "记忆点/内部备注"},
		{"工具丙", "https://example.com/mp-c", "别名列的记忆点"},
	})
	parsed, failures, err := parseXlsxLinksReport(bytes.NewReader(alias), nil, nil)
	if err != nil || len(failures) != 0 || len(parsed) != 1 {
		t.Fatalf("别名列解析 err=%v failures=%v parsed=%d", err, failures, len(parsed))
	}
	if parsed[0].MemoryPoint == nil || *parsed[0].MemoryPoint != "别名列的记忆点" {
		t.Errorf("别名列 MemoryPoint = %v, want 别名列的记忆点", parsed[0].MemoryPoint)
	}
}

// An old template without the column still imports, with empty notes.
func TestMemoryPointOldTemplateNoColumn(t *testing.T) {
	a := newTestApp(t)
	blob := memoryPointImportSheet(t, [][]string{
		{"名称", "链接", "备注"},
		{"旧模板行", "https://example.com/mp-old", "旧备注"},
	})
	report := importMemorySheet(t, a, blob)
	if report.Imported != 1 || report.Failed != 0 {
		t.Fatalf("旧模板导入 = %+v, want imported=1 failed=0", report)
	}
	if got := storedMemoryPointByURL(t, a, "https://example.com/mp-old"); got != "" {
		t.Errorf("旧模板记忆点应为空, got %q", got)
	}
}

// The ordinary Excel export strips the memory point entirely (no
// column, no value); only the package builder carries it.
func TestMemoryPointOrdinaryExportStrips(t *testing.T) {
	a := newTestApp(t)
	const note = "绝不能出现在普通导出的内部备注"
	items := []LinkDto{
		{SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: "带记忆点",
			URL: "https://example.com/mp-export", MemoryPoint: note},
	}
	blob, err := a.buildLinksXLSX(items)
	if err != nil {
		t.Fatal(err)
	}
	f, err := excelize.OpenReader(bytes.NewReader(blob))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := f.GetRows(f.GetSheetName(0))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || len(rows[0]) != 14 {
		t.Fatalf("普通导出应为表头+1 行、14 列, got %d 行 × %d 列", len(rows), len(rows[0]))
	}
	for _, row := range rows {
		for _, cell := range row {
			if cell == "记忆点" || strings.Contains(cell, note) {
				t.Errorf("普通导出不应含记忆点列/值, got cell %q", cell)
			}
		}
	}
	// The package variant is the one place the column exists.
	pkgBlob, err := a.buildLinksXLSXWithMemoryPoint(items)
	if err != nil {
		t.Fatal(err)
	}
	parsed, failures, err := parseXlsxLinksReport(bytes.NewReader(pkgBlob), nil, nil)
	if err != nil || len(failures) != 0 || len(parsed) != 1 {
		t.Fatalf("数据包 sheet 解析 err=%v failures=%v parsed=%d", err, failures, len(parsed))
	}
	if parsed[0].MemoryPoint == nil || *parsed[0].MemoryPoint != note {
		t.Errorf("数据包 sheet MemoryPoint = %v, want %q", parsed[0].MemoryPoint, note)
	}
}

// Full package round-trip: export carries the note (sheet column,
// stats count, README warning), restoring into a fresh install
// brings it back. An old package without the column restores with
// empty notes.
func TestMemoryPointPackageRoundTrip(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super-mp", RoleSuperAdmin)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	note := "恢复后也要在的记忆点"
	report := a.importParsedLinksReport([]*parsedLink{{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: "包内链接",
		URL: "https://example.com/mp-package", URLs: []string{"https://example.com/mp-package"},
		MemoryPoint: &note,
	}}, *libID, ImportManual, nil, nil)
	if report.Imported != 1 {
		t.Fatalf("种子导入 = %+v, want imported=1", report)
	}

	req := httptest.NewRequest("POST", "/api/admin/export/package",
		strings.NewReader(`{"password":"long-enough-123"}`))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey,
		&JWTClaims{UniqueName: "super-mp", Role: "SuperAdmin"}))
	rec := httptest.NewRecorder()
	a.handleExportPackage(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("导出数据包 status=%d body=%s", rec.Code, rec.Body.String())
	}
	zipBytes := rec.Body.Bytes()
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string][]byte{}
	for _, entry := range zr.File {
		rc, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(rc); err != nil {
			t.Fatal(err)
		}
		rc.Close()
		entries[entry.Name] = buf.Bytes()
	}
	readme := string(entries["README.txt"])
	for _, want := range []string{"记忆点", "请勿公开分享"} {
		if !strings.Contains(readme, want) {
			t.Errorf("包内 README.txt 缺少 %q:\n%s", want, readme)
		}
	}
	var stats map[string]int
	if err := json.Unmarshal(entries["stats.json"], &stats); err != nil {
		t.Fatal(err)
	}
	if stats["memoryPoints"] != 1 {
		t.Errorf("stats memoryPoints = %d, want 1", stats["memoryPoints"])
	}
	parsed, failures, err := parseXlsxLinksReport(bytes.NewReader(entries["links.xlsx"]), nil, nil)
	if err != nil || len(failures) != 0 || len(parsed) != 1 ||
		parsed[0].MemoryPoint == nil || *parsed[0].MemoryPoint != note {
		t.Fatalf("包内 links.xlsx 应带记忆点 %q, err=%v failures=%v parsed=%+v", note, err, failures, parsed)
	}

	// Restore into a fresh install: the note comes back.
	b := newTestApp(t)
	insertTestUser(t, b, "super-mp2", RoleSuperAdmin)
	code, res, _ := callImportPackage(t, b,
		newImportPackageRequest(t, zipBytes, "super-mp2", "SuperAdmin", "long-enough-123", ""))
	if code != http.StatusOK || res.Imported != 1 || res.Failed != 0 {
		t.Fatalf("恢复导入 code=%d res=%+v", code, res)
	}
	if got := storedMemoryPointByURL(t, b, "https://example.com/mp-package"); got != note {
		t.Errorf("恢复后记忆点 = %q, want %q", got, note)
	}

	// Old package (14-column sheet, no memory point) still restores.
	oldXLSX, err := b.buildLinksXLSX([]LinkDto{
		{SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: "旧包链接",
			URL: "https://example.com/mp-old-package"},
	})
	if err != nil {
		t.Fatal(err)
	}
	oldZip := makePackageZip(t, map[string][]byte{"links.xlsx": oldXLSX})
	c := newTestApp(t)
	insertTestUser(t, c, "super-mp3", RoleSuperAdmin)
	code, res, _ = callImportPackage(t, c,
		newImportPackageRequest(t, oldZip, "super-mp3", "SuperAdmin", "long-enough-123", ""))
	if code != http.StatusOK || res.Imported != 1 || res.Failed != 0 {
		t.Fatalf("旧包恢复 code=%d res=%+v", code, res)
	}
	if got := storedMemoryPointByURL(t, c, "https://example.com/mp-old-package"); got != "" {
		t.Errorf("旧包恢复记忆点应为空, got %q", got)
	}
}

// A memory point over the 500-rune cap skips only its own row and is
// reported; the rest of the sheet imports. The same cap guards the
// shared pipeline (AI JSON / task producers) and replace candidates.
func TestMemoryPointOverCapRowSkipped(t *testing.T) {
	a := newTestApp(t)
	over := strings.Repeat("记", linkCapMemoryPoint+1)
	blob := memoryPointImportSheet(t, [][]string{
		{"名称", "链接", "记忆点"},
		{"超限行", "https://example.com/mp-over", over},
		{"正常行", "https://example.com/mp-ok", strings.Repeat("记", linkCapMemoryPoint)},
	})
	report := importMemorySheet(t, a, blob)
	if report.Imported != 1 || report.Failed != 1 {
		t.Fatalf("导入结果 = %+v, want imported=1 failed=1", report)
	}
	if len(report.Failures) != 1 || report.Failures[0].Row != 2 ||
		!strings.Contains(report.Failures[0].Reason, "记忆点太长") {
		t.Errorf("failures = %+v, want one row-2 记忆点太长 failure", report.Failures)
	}
	if n := countLinks(t, a); n != 1 {
		t.Errorf("库中应只有正常行 1 条, got %d", n)
	}
	if got := storedMemoryPointByURL(t, a, "https://example.com/mp-ok"); got != strings.Repeat("记", linkCapMemoryPoint) {
		t.Errorf("恰好 500 字应原样落库, got %d runes", len([]rune(got)))
	}

	// Shared pipeline validation (every parsedLink producer).
	libID, _ := a.db.resolveLibraryID(nil)
	rep := a.importParsedLinksReport([]*parsedLink{{
		LinkType: "普通网址", GroupName: "未分类", Title: "管道超限",
		URL: "https://example.com/mp-pipe-over", MemoryPoint: &over,
	}}, *libID, ImportAI, nil, nil)
	if rep.Imported != 0 || rep.Failed != 1 || len(rep.Failures) != 1 ||
		!strings.Contains(rep.Failures[0].Reason, "记忆点太长") {
		t.Errorf("管道超限 = %+v, want failed=1 with 记忆点太长", rep)
	}
	// Replace-candidate pre-check shares the cap.
	if reason := replaceSkipReason(ReplaceLinkItem{
		URL: "https://example.com/mp-replace", Title: "替换候选", MemoryPoint: &over,
	}); !strings.Contains(reason, "记忆点") {
		t.Errorf("replaceSkipReason = %q, want 记忆点 over-cap reason", reason)
	}
}

// The template download carries a 记忆点 column (appended to the
// embedded template at serve time) and keeps the example row.
func TestMemoryPointTemplateDownload(t *testing.T) {
	a := newTestApp(t)
	rec := httptest.NewRecorder()
	a.handleImportTemplate(rec, httptest.NewRequest("GET", "/api/admin/import/template", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("模板下载 status=%d", rec.Code)
	}
	f, err := excelize.OpenReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("模板不是有效 xlsx: %v", err)
	}
	sheet := ""
	for _, s := range f.GetSheetList() {
		if strings.Contains(s, "导入") {
			sheet = s
			break
		}
	}
	if sheet == "" {
		sheet = f.GetSheetName(0)
	}
	rows, err := f.GetRows(sheet)
	if err != nil || len(rows) == 0 {
		t.Fatalf("读模板行失败 err=%v rows=%d", err, len(rows))
	}
	found := false
	for _, cell := range rows[0] {
		if strings.TrimSpace(cell) == "记忆点" {
			found = true
		}
	}
	if !found {
		t.Errorf("模板表头应含记忆点列, got %v", rows[0])
	}
	// The rewritten template must still parse as an import sheet.
	if _, _, err := parseXlsxLinksReport(bytes.NewReader(rec.Body.Bytes()), nil, nil); err != nil {
		t.Errorf("模板应可被导入解析: %v", err)
	}
	// Appending the column must not strip the template's data
	// validations (link-type dropdown etc.) or its example row.
	if validations, err := f.GetDataValidations(sheet); err != nil || len(validations) == 0 {
		t.Errorf("模板数据验证应保留, got %d (err %v)", len(validations), err)
	}
	if len(rows) < 2 {
		t.Errorf("模板示例行应保留, got %d 行", len(rows))
	}
	// The 说明 sheet documents the new column.
	documented := false
	for _, s := range f.GetSheetList() {
		if !strings.Contains(s, "说明") {
			continue
		}
		docRows, err := f.GetRows(s)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range docRows {
			if len(row) > 0 && strings.TrimSpace(row[0]) == "记忆点" {
				documented = true
			}
		}
	}
	if !documented {
		t.Error("说明页应有记忆点列的填写规则")
	}
}
