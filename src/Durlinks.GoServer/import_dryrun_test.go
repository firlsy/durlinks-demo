package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Dry-run （预演） tests: the preview must write nothing and its
// numbers must equal the confirmed import's numbers, because both
// run the same classification loop.

func dryCount(t *testing.T, a *App, query string) int {
	t.Helper()
	var n int
	if err := a.db.sql.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPlanParsedLinksZeroWritesAndMatchesReal(t *testing.T) {
	a := newTestApp(t)
	libID := shSeedLib(t, a)
	// Existing row + an auto-hidden row for the replace candidate.
	seed := a.importParsedLinksReport([]*parsedLink{
		{Title: "已有", URL: "https://example.com/exist", LinkType: "普通网址", GroupName: "开发"},
		{Title: "灰链", URL: "https://example.com/grey", LinkType: "普通网址", GroupName: "开发"},
	}, libID, ImportManual, nil, nil)
	if seed.Imported != 2 {
		t.Fatalf("seed = %+v", seed)
	}
	if _, err := a.db.sql.Exec(`UPDATE "Links" SET "AutoHiddenAt" = '2026-12-01T00:00:00.000Z', "IsHidden" = 1 WHERE "Url" = 'https://example.com/grey'`); err != nil {
		t.Fatal(err)
	}
	linksBefore := dryCount(t, a, `SELECT COUNT(*) FROM "Links"`)
	tagsBefore := dryCount(t, a, `SELECT COUNT(*) FROM "Tags"`)
	groupsBefore := dryCount(t, a, `SELECT COUNT(*) FROM "Groups"`)

	mk := func() []*parsedLink {
		return []*parsedLink{
			{Title: "新一", URL: "https://example.com/new1", LinkType: "普通网址", GroupName: "新分组甲", Tags: []string{"新标签甲"}},
			{Title: "重复已有", URL: "https://example.com/exist", LinkType: "普通网址", GroupName: "开发"},
			{Title: "重复批内", URL: "https://example.com/new1", LinkType: "普通网址", GroupName: "开发"},
			{Title: "灰链替换", URL: "https://example.com/grey", LinkType: "普通网址", GroupName: "开发"},
			{Title: "变体", URL: "http://www.example.com/new1?utm_source=x", LinkType: "普通网址", GroupName: "开发"},
			{Title: "坏链接", URL: "javascript:alert(1)", LinkType: "普通网址", GroupName: "开发"},
		}
	}
	plan := a.planParsedLinksReport(mk(), libID, ImportManual)
	if !plan.DryRun || plan.Total != 6 {
		t.Fatalf("plan header = %+v", plan)
	}
	if plan.Imported != 2 || plan.Skipped != 3 || plan.Failed != 1 || plan.ReplaceableCount != 1 || plan.SuspectedDuplicateCount != 1 {
		t.Fatalf("plan = %+v", plan)
	}
	if len(plan.Failures) != 1 {
		t.Fatalf("plan failures = %+v", plan.Failures)
	}
	// Zero writes: links, tag dictionary and group dictionary untouched.
	if n := dryCount(t, a, `SELECT COUNT(*) FROM "Links"`); n != linksBefore {
		t.Fatalf("预演写了链接: %d != %d", n, linksBefore)
	}
	if n := dryCount(t, a, `SELECT COUNT(*) FROM "Tags"`); n != tagsBefore {
		t.Fatalf("预演写了标签字典: %d != %d", n, tagsBefore)
	}
	if n := dryCount(t, a, `SELECT COUNT(*) FROM "Groups"`); n != groupsBefore {
		t.Fatalf("预演写了分组字典: %d != %d", n, groupsBefore)
	}
	// Confirmed import produces exactly the preview numbers.
	real := a.importParsedLinksReport(mk(), libID, ImportManual, nil, nil)
	if real.Imported != plan.Imported || real.Skipped != plan.Skipped || real.Failed != plan.Failed ||
		real.ReplaceableCount != plan.ReplaceableCount || real.SuspectedDuplicateCount != plan.SuspectedDuplicateCount {
		t.Fatalf("预演与实际不一致: plan=%+v real=%+v", plan, real)
	}
}

func uploadBytesReq(t *testing.T, path, filename string, content []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func decodeDry(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["dryRun"] != true {
		t.Fatalf("应为预演报告: %v", out)
	}
	return out
}

func TestImportDryRunHandlersZeroWrites(t *testing.T) {
	a := newTestApp(t)
	libID := shSeedLib(t, a)

	// Bookmarks dry-run, then real import matches.
	rec := httptest.NewRecorder()
	a.handleImportBookmarks(rec, uploadReq(t, "/api/admin/import/bookmarks?dryRun=1&libraryId="+itoa(libID), "b.html", sampleBookmarks))
	out := decodeDry(t, rec)
	if out["imported"] != float64(3) {
		t.Fatalf("书签预演 = %v", out)
	}
	if n := countLinks(t, a); n != 0 {
		t.Fatalf("书签预演写入了 %d 条", n)
	}
	rec = httptest.NewRecorder()
	a.handleImportBookmarks(rec, uploadReq(t, "/api/admin/import/bookmarks?libraryId="+itoa(libID), "b.html", sampleBookmarks))
	var real map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &real)
	if real["imported"] != out["imported"] || countLinks(t, a) != 3 {
		t.Fatalf("书签实际导入与预演不一致: %v", real)
	}

	// OPML dry-run.
	opml := `<?xml version="1.0"?><opml version="1.0"><body><outline text="开发"><outline text="Go" htmlUrl="https://example.com/go2"/></outline></body></opml>`
	rec = httptest.NewRecorder()
	a.handleImportOPML(rec, uploadReq(t, "/api/admin/import/opml?dryRun=1&libraryId="+itoa(libID), "f.opml", opml))
	out = decodeDry(t, rec)
	if out["imported"] != float64(1) || countLinks(t, a) != 3 {
		t.Fatalf("OPML 预演 = %v links=%d", out, countLinks(t, a))
	}

	// Excel dry-run (sync endpoint).
	blob, err := a.buildLinksXLSX([]LinkDto{{SortOrder: 1, LinkType: "普通网址", GroupName: "开发", Title: "Excel新", URL: "https://example.com/excel-new"}})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	a.handleImportExcel(rec, uploadBytesReq(t, "/api/admin/import/excel?dryRun=1&libraryId="+itoa(libID), "x.xlsx", blob))
	out = decodeDry(t, rec)
	if out["imported"] != float64(1) || countLinks(t, a) != 3 {
		t.Fatalf("Excel 预演 = %v links=%d", out, countLinks(t, a))
	}

	// AI JSON dry-run.
	body := `[{"title":"AI新","url":"https://example.com/ai-new"},{"title":"重复","url":"https://example.com/go"}]`
	rec = httptest.NewRecorder()
	a.handleImportLinks(rec, httptest.NewRequest(http.MethodPost, "/api/admin/import/links?dryRun=1&libraryId="+itoa(libID), strings.NewReader(body)))
	out = decodeDry(t, rec)
	if out["imported"] != float64(1) || out["skipped"] != float64(1) || countLinks(t, a) != 3 {
		t.Fatalf("AI JSON 预演 = %v links=%d", out, countLinks(t, a))
	}
}

func TestImportPackageDryRunZeroWrites(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super2", RoleSuperAdmin)
	zipBytes := makePackageZip(t, map[string][]byte{
		"links.xlsx":     packageLinksXLSX(t, a),
		"libraries.json": packageLibrariesJSON(t, []LibraryDto{{Name: "默认发布库"}, {Name: "AI 工具", VisibleOnWeb: true, VisibleOnClient: true}}),
	})
	req := newImportPackageRequest(t, zipBytes, "super2", "SuperAdmin", "long-enough-123", "")
	req.URL.RawQuery = "dryRun=1"
	rec := httptest.NewRecorder()
	a.handleImportPackage(rec, req)
	out := decodeDry(t, rec)
	if out["imported"] != float64(3) || out["librariesCreated"] != float64(1) {
		t.Fatalf("数据包预演 = %v", out)
	}
	if n := countLinks(t, a); n != 0 {
		t.Fatalf("数据包预演写入了 %d 条", n)
	}
	if libraryExists(t, a, "AI 工具") {
		t.Fatal("数据包预演不应新建发布库")
	}
	// Confirmed import matches the preview.
	code, res, _ := callImportPackage(t, a, newImportPackageRequest(t, zipBytes, "super2", "SuperAdmin", "long-enough-123", ""))
	if code != http.StatusOK || res.Imported != 3 || res.LibrariesCreated != 1 {
		t.Fatalf("数据包实际导入 = %d %+v", code, res)
	}
}

func TestTaskBatchImportDryRunZeroWrites(t *testing.T) {
	a := newTestApp(t)
	libID := shSeedLib(t, a)
	mkTask := func(url string) int {
		items := []TaskItem{{Title: "任务行", URL: url, LinkType: "普通网址", GroupName: "开发"}}
		res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "ImportTasks" ("LibraryId","Text","Status","ItemCount","DoneCount","ItemsJson","Message","CreatedAt","UpdatedAt") VALUES (?,?,?,?,?,?,?,?,?)`),
			libID, url, taskReady, 1, 1, encodeTaskItems(items), "", a.db.now(), a.db.now())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return int(id)
	}
	// Two tasks carrying the same URL: preview must dedupe across tasks.
	id1 := mkTask("https://example.com/task-dup")
	id2 := mkTask("https://example.com/task-dup")
	body := `{"ids":[` + itoa(id1) + `,` + itoa(id2) + `],"dryRun":true}`
	rec := httptest.NewRecorder()
	a.handleBatchImportTasks(rec, httptest.NewRequest(http.MethodPost, "/api/admin/import/tasks/batch-import", strings.NewReader(body)))
	out := decodeDry(t, rec)
	if out["imported"] != float64(1) || out["skipped"] != float64(1) {
		t.Fatalf("任务批量预演 = %v", out)
	}
	if n := countLinks(t, a); n != 0 {
		t.Fatalf("任务预演写入了 %d 条", n)
	}
	for _, id := range []int{id1, id2} {
		tk, err := a.loadTask(id)
		if err != nil || tk.Status != taskReady {
			t.Fatalf("预演不应改变任务状态: %+v %v", tk, err)
		}
	}
	// Single-task dry-run likewise.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/admin/import/tasks/"+itoa(id1)+"/import", strings.NewReader(`{"dryRun":true}`))
	req.SetPathValue("id", itoa(id1))
	a.handleImportImportTask(rec, req)
	out = decodeDry(t, rec)
	if out["imported"] != float64(1) || countLinks(t, a) != 0 {
		t.Fatalf("单任务预演 = %v", out)
	}
}
