package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// D-round four-check backend lane C regressions: browser check targets /
// completion tail / digest pending exclusion, icon write guard +
// approval icon queueing, recognition-task target validation, library
// deletion serialization guards + task re-targeting, and backup-package
// degradation (libraries.json, over-cap rows, pending disclosure).

// Browser targets hand out the first URL only, like the server probe.
func TestDFixBackendCBrowserTargetsFirstURL(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "multi", "https://example.com/main\nhttps://example.com/mirror", "", nil)

	rows, err := a.loadBrowserCheckTargets([]int{id})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].URL != "https://example.com/main" {
		t.Fatalf("loadBrowserCheckTargets = %+v, want first URL only", rows)
	}

	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(id)+`],"source":"browser"}`)
	resp := mustBrowserClaim(t, a, dto.ID, "tab-first-url")
	if len(resp.Targets) != 1 || resp.Targets[0].URL != "https://example.com/main" {
		t.Fatalf("claim targets = %+v, want first URL only", resp.Targets)
	}
}

// Browser tasks never send the failure notification / AI analysis tail;
// server tasks with failures outside selected/autohidden still do.
func TestDFixBackendCCheckTaskTailSuppressed(t *testing.T) {
	cases := []struct {
		scope, source string
		failed        int
		want          bool
	}{
		{"all", checkTaskSourceBrowser, 3, true},
		{"failed", checkTaskSourceBrowser, 1, true},
		{"all", checkTaskSourceServer, 3, false},
		{"failed", checkTaskSourceServer, 1, false},
		{"scheduled", checkTaskSourceServer, 2, false},
		{"selected", checkTaskSourceServer, 2, true},
		{"autohidden", checkTaskSourceServer, 2, true},
		{"all", checkTaskSourceServer, 0, true},
	}
	for _, c := range cases {
		if got := checkTaskTailSuppressed(c.scope, c.source, c.failed); got != c.want {
			t.Errorf("checkTaskTailSuppressed(%q,%q,%d) = %v, want %v", c.scope, c.source, c.failed, got, c.want)
		}
	}
}

// A pending submission with a server failure streak never enters the
// digest; the same row counts once approved (state <> 1).
func TestDFixBackendCDigestExcludesPending(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	pending := testLink(t, a, "pending-failed", "https://pending.example.com/x", "", nil)
	setLinkCheck(t, a, pending, checkBroken, now.AddDate(0, 0, -1))
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "SubmissionState" = ? WHERE "Id" = ?`), SubmissionPending, pending); err != nil {
		t.Fatal(err)
	}
	published := testLink(t, a, "published-failed", "https://published.example.com/x", "", nil)
	setLinkCheck(t, a, published, checkBroken, now.AddDate(0, 0, -1))

	text, total, err := a.buildWeeklyDigest(now, now.AddDate(0, 0, -7))
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || strings.Contains(text, "pending.example.com") || !strings.Contains(text, "published.example.com") {
		t.Fatalf("digest total=%d text=%q, want only the published failure", total, text)
	}
}

// saveLinkIcon refuses pending and deleted rows even when the URL matches.
func TestDFixBackendCSaveLinkIconGuards(t *testing.T) {
	a := newTestApp(t)
	pending := testLink(t, a, "pending", "https://example.com/pending", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "SubmissionState" = ? WHERE "Id" = ?`), SubmissionPending, pending); err != nil {
		t.Fatal(err)
	}
	deleted := testLink(t, a, "deleted", "https://example.com/deleted", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ? WHERE "Id" = ?`), a.db.BoolValue(true), deleted); err != nil {
		t.Fatal(err)
	}
	live := testLink(t, a, "live", "https://example.com/live", "", nil)

	a.saveLinkIcon(pending, "https://example.com/pending", "https://example.com/favicon.ico")
	a.saveLinkIcon(deleted, "https://example.com/deleted", "https://example.com/favicon.ico")
	a.saveLinkIcon(live, "https://example.com/live", "https://example.com/favicon.ico")

	iconOf := func(id int) string {
		var icon *string
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "IconUrl" FROM "Links" WHERE "Id" = ?`), id).Scan(&icon); err != nil {
			t.Fatal(err)
		}
		return ptrStr(icon)
	}
	if got := iconOf(pending); got != "" {
		t.Errorf("pending row collected icon %q", got)
	}
	if got := iconOf(deleted); got != "" {
		t.Errorf("deleted row collected icon %q", got)
	}
	if got := iconOf(live); got != "https://example.com/favicon.ico" {
		t.Errorf("live row icon = %q, want written", got)
	}
}

// Approving a submission (single and batch) queues icon resolution for
// the newly published row.
func TestDFixBackendCApprovalQueuesIcon(t *testing.T) {
	a := newTestApp(t)
	withPlainHTTPClient(t)
	waitIconJobIdle(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><link rel="icon" type="image/png" href="/icon.png"></head><body>x</body></html>`))
	})
	mux.HandleFunc("/icon.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}

	// Single approval.
	sid := seedTestBatch(t, a, *libID, "203.0.113.21", "单条投稿", srv.URL+"/single")
	var linkID int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "SubmissionId" = ?`), sid).Scan(&linkID); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/admin/submissions/"+itoa(linkID)+"/approve", strings.NewReader(`{}`))
	req.SetPathValue("id", itoa(linkID))
	rec := httptest.NewRecorder()
	a.handleApproveSubmission(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("单条通过 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if iconURL, _ := pollLinkIcon(t, a, srv.URL+"/single"); !strings.HasSuffix(iconURL, "/icon.png") {
		t.Fatalf("单条通过后图标 = %q, want .../icon.png", iconURL)
	}
	waitIconJobIdle(t)

	// Batch approval.
	sid2 := seedTestBatch(t, a, *libID, "203.0.113.22", "批量投稿", srv.URL+"/batch")
	if _, _, err := a.decideSubmissionBatch(sid2, true, nil); err != nil {
		t.Fatalf("批量通过失败: %v", err)
	}
	if iconURL, _ := pollLinkIcon(t, a, srv.URL+"/batch"); !strings.HasSuffix(iconURL, "/icon.png") {
		t.Fatalf("批量通过后图标 = %q, want .../icon.png", iconURL)
	}
	waitIconJobIdle(t)
}

// insertBackendCTask seeds one recognition task row directly.
func insertBackendCTask(t *testing.T, a *App, libraryID any, status, url string) int {
	t.Helper()
	items := encodeTaskItems([]TaskItem{{Title: "识别行", URL: url, LinkType: "普通网址", GroupName: "未分类"}})
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "ImportTasks"
		("LibraryId","Text","Status","ItemCount","DoneCount","ItemsJson","Message","CreatedAt","UpdatedAt")
		VALUES (?,?,?,?,?,?,?,?,?)`),
		libraryID, url, status, 1, 1, items, "", a.db.now(), a.db.now())
	if err != nil {
		t.Fatalf("插入识别任务失败: %v", err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

func insertBackendCLibrary(t *testing.T, a *App, name string, siteHidden bool) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries"
		("Name","Description","VisibleOnWeb","VisibleOnClient","IsSiteHidden","SortOrder","IsDeleted","CreatedAt")
		VALUES (?,?,?,?,?,?,?,?)`),
		name, nil, a.db.BoolValue(true), a.db.BoolValue(true), a.db.BoolValue(siteHidden), 99, a.db.BoolValue(false), a.db.now())
	if err != nil {
		t.Fatalf("插入发布库 %s 失败: %v", name, err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

// importTaskRows validates the target with resolveLibraryID before the
// claim: a deleted or hidden target errors, takes no claim, writes no
// link and never marks the task imported.
func TestDFixBackendCImportTaskRowsTargetValidation(t *testing.T) {
	a := newTestApp(t)
	defLib, err := a.db.resolveLibraryID(nil)
	if err != nil || defLib == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	deletedLib := insertBackendCLibrary(t, a, "已删库", false)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "PublishLibraries" SET "IsDeleted" = ? WHERE "Id" = ?`), a.db.BoolValue(true), deletedLib); err != nil {
		t.Fatal(err)
	}
	hiddenLib := insertBackendCLibrary(t, a, "隐藏库", true)

	for _, tc := range []struct {
		name  string
		libID int
		url   string
	}{
		{"deleted", deletedLib, "https://example.com/to-deleted"},
		{"hidden", hiddenLib, "https://example.com/to-hidden"},
		{"missing", 999999, "https://example.com/to-missing"},
	} {
		taskID := insertBackendCTask(t, a, *defLib, taskReady, tc.url)
		task, err := a.loadTask(taskID)
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, _, _, _, _, _, err = a.importTaskRows(task, tc.libID, task.Items)
		if !errors.Is(err, errTaskSiteHidden) {
			t.Fatalf("%s: err = %v, want errTaskSiteHidden (batch counts it skipped)", tc.name, err)
		}
		after, err := a.loadTask(taskID)
		if err != nil {
			t.Fatal(err)
		}
		if after.Status != taskReady {
			t.Errorf("%s: task status = %q, want ready (no claim, not imported)", tc.name, after.Status)
		}
		var n int
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "Url" = ?`), tc.url).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s: links written = %d (err %v), want 0", tc.name, n, err)
		}
	}

	// Batch import counts a task whose stored target was deleted as
	// skipped (ignored), not failed, and leaves it ready.
	taskID := insertBackendCTask(t, a, deletedLib, taskReady, "https://example.com/batch-deleted")
	req := httptestNewJSON(t, http.MethodPost, "/api/admin/import/tasks/batch-import", `{"ids":[`+itoa(taskID)+`]}`)
	rec := httptestRecord(a.handleBatchImportTasks, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("批量导入 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var res struct {
		Tasks   int `json:"tasks"`
		Ignored int `json:"ignored"`
		Failed  int `json:"failed"`
	}
	mustUnmarshal(t, rec.Body.Bytes(), &res)
	if res.Tasks != 0 || res.Ignored != 1 || res.Failed != 0 {
		t.Fatalf("批量导入结果 = %+v, want tasks=0 ignored=1 failed=0", res)
	}
	if after, err := a.loadTask(taskID); err != nil || after.Status != taskReady {
		t.Fatalf("批量跳过后任务 = %+v err=%v, want ready", after, err)
	}
}

// Deleting a library nulls the target of not-yet-imported recognition
// tasks in the same transaction; imported tasks keep theirs. Deleting
// the last remaining library is refused.
func TestDFixBackendCDeleteLibraryRetargetsTasks(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super-del", RoleSuperAdmin)
	defLib, err := a.db.resolveLibraryID(nil)
	if err != nil || defLib == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	victim := insertBackendCLibrary(t, a, "待删库", false)
	readyTask := insertBackendCTask(t, a, victim, taskReady, "https://example.com/ready-task")
	failedTask := insertBackendCTask(t, a, victim, taskFailed, "https://example.com/failed-task")
	importedTask := insertBackendCTask(t, a, victim, taskImported, "https://example.com/imported-task")

	deleteLib := func(id int) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/admin/libraries/"+itoa(id)+"/delete",
			strings.NewReader(`{"password":"long-enough-123"}`))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "super-del", Role: "SuperAdmin"}))
		req.SetPathValue("id", itoa(id))
		rec := httptest.NewRecorder()
		a.handleDeleteLibrary(rec, req)
		return rec
	}

	rec := deleteLib(victim)
	if rec.Code != http.StatusOK {
		t.Fatalf("删库 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var res struct {
		RetargetedTasks int `json:"retargetedTasks"`
	}
	mustUnmarshal(t, rec.Body.Bytes(), &res)
	if res.RetargetedTasks != 2 {
		t.Fatalf("retargetedTasks = %d, want 2 (ready+failed)", res.RetargetedTasks)
	}
	for _, id := range []int{readyTask, failedTask} {
		task, err := a.loadTask(id)
		if err != nil {
			t.Fatal(err)
		}
		if task.LibraryID != 0 {
			t.Errorf("task %d LibraryID = %d, want 0 (NULL, re-targetable)", id, task.LibraryID)
		}
	}
	if task, err := a.loadTask(importedTask); err != nil || task.LibraryID != victim {
		t.Errorf("imported task LibraryID = %d err=%v, want historical %d", task.LibraryID, err, victim)
	}

	// The default library is now the only one left: deleting it fails.
	rec = deleteLib(*defLib)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "至少保留一个发布库") {
		t.Fatalf("删最后一个库 status=%d body=%s, want 400 至少保留一个发布库", rec.Code, rec.Body.String())
	}
	if !libraryExists(t, a, "默认发布库") {
		t.Fatal("最后一个发布库被删掉了")
	}
}

// A libraries.json that fails validation degrades: no library creation,
// a warning naming the library and the limit, links still restore into
// the chosen library.
func TestDFixBackendCPackageLibrariesDegrade(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super-pkg", RoleSuperAdmin)
	defLib, err := a.db.resolveLibraryID(nil)
	if err != nil || defLib == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	longName := strings.Repeat("库", maxLibraryNameRunes+1)
	longDesc := strings.Repeat("述", maxLibraryDescRunes+1)
	cases := []struct {
		name    string
		libJSON []byte
		wantMsg []string
	}{
		{"损坏的 json", []byte(`{bad json`), []string{"libraries.json 校验失败", "已跳过新建发布库"}},
		{"库名为空", []byte(`[{"name":""}]`), []string{"名称为空", "上限 100"}},
		{"库名超限", packageLibrariesJSON(t, []LibraryDto{{Name: longName}}), []string{"名称 101 字超过上限 100 字"}},
		{"描述超限", packageLibrariesJSON(t, []LibraryDto{{Name: "描述超限库", Description: &longDesc}}),
			[]string{"描述超限库", "描述 10001 字超过上限 10000 字"}},
	}
	for _, tc := range cases {
		zipBytes := makePackageZip(t, map[string][]byte{
			"links.xlsx":     packageLinksXLSX(t, a),
			"libraries.json": tc.libJSON,
		})
		req := newImportPackageRequest(t, zipBytes, "super-pkg", "SuperAdmin", "long-enough-123", itoa(*defLib))
		code, res, _ := callImportPackage(t, a, req)
		if code != http.StatusOK {
			t.Fatalf("[%s] status=%d message=%s, want degraded 200", tc.name, code, res.Message)
		}
		if res.LibrariesCreated != 0 {
			t.Errorf("[%s] librariesCreated = %d, want 0", tc.name, res.LibrariesCreated)
		}
		for _, want := range tc.wantMsg {
			if !strings.Contains(res.Message, want) {
				t.Errorf("[%s] message %q 缺少 %q", tc.name, res.Message, want)
			}
		}
		if libraryExists(t, a, "描述超限库") {
			t.Errorf("[%s] 校验失败的库不应被创建", tc.name)
		}
		// Clean restored links so the next case imports afresh.
		if _, err := a.db.sql.Exec(`DELETE FROM "Links"`); err != nil {
			t.Fatal(err)
		}
	}
}

// Create/update library enforce the same name/description caps as the
// package restore.
func TestDFixBackendCLibraryFieldCaps(t *testing.T) {
	a := newTestApp(t)
	longName := strings.Repeat("名", maxLibraryNameRunes+1)
	longDesc := strings.Repeat("述", maxLibraryDescRunes+1)
	mkBody := func(name, desc string) string {
		blob, _ := json.Marshal(map[string]any{"name": name, "description": desc, "visibleOnWeb": true, "visibleOnClient": true})
		return string(blob)
	}
	create := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.handleCreateLibrary(rec, httptest.NewRequest("POST", "/api/admin/libraries", strings.NewReader(body)))
		return rec
	}
	if rec := create(mkBody(longName, "")); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "100") {
		t.Fatalf("建库名超限 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := create(mkBody("描述超限库", longDesc)); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "10000") {
		t.Fatalf("建库描述超限 status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := create(mkBody("上限内库", strings.Repeat("述", maxLibraryDescRunes)))
	if rec.Code != http.StatusOK {
		t.Fatalf("上限内建库 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created LibraryDto
	mustUnmarshal(t, rec.Body.Bytes(), &created)

	update := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("PUT", "/api/admin/libraries/"+itoa(created.ID), strings.NewReader(body))
		req.SetPathValue("id", itoa(created.ID))
		rec := httptest.NewRecorder()
		a.handleUpdateLibrary(rec, req)
		return rec
	}
	if rec := update(mkBody(longName, "")); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "100") {
		t.Fatalf("改库名超限 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := update(mkBody("上限内库", longDesc)); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "10000") {
		t.Fatalf("改库描述超限 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := update(mkBody("上限内库改名", "短描述")); rec.Code != http.StatusOK {
		t.Fatalf("上限内改库 status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// Hidden-first same-name package libraries give no restore target: the
// precheck simulates ensure's order, so the restore fails before any
// side effect instead of creating the hidden library then erroring.
func TestDFixBackendCPackageHiddenFirstSameName(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super-pkg2", RoleSuperAdmin)
	// Hide every existing library: no default target.
	if _, err := a.db.sql.Exec(`UPDATE "PublishLibraries" SET "IsSiteHidden" = ` + a.db.True()); err != nil {
		t.Fatal(err)
	}
	zipBytes := makePackageZip(t, map[string][]byte{
		"links.xlsx": packageLinksXLSX(t, a),
		"libraries.json": packageLibrariesJSON(t, []LibraryDto{
			{Name: "同名库", SiteHidden: true, VisibleOnWeb: true, VisibleOnClient: true},
			{Name: "同名库", SiteHidden: false, VisibleOnWeb: true, VisibleOnClient: true},
		}),
	})
	req := newImportPackageRequest(t, zipBytes, "super-pkg2", "SuperAdmin", "long-enough-123", "")
	code, _, msg := callImportPackage(t, a, req)
	if code != http.StatusBadRequest {
		t.Fatalf("status=%d msg=%s, want 400 没有可用的发布库", code, msg)
	}
	if libraryExists(t, a, "同名库") {
		t.Fatal("预检失败不应产生副作用：同名库被创建了")
	}
	if n := countLinks(t, a); n != 0 {
		t.Fatalf("links = %d, want 0", n)
	}

	// Visible-first same name does give a target and restores into it.
	zipBytes = makePackageZip(t, map[string][]byte{
		"links.xlsx": packageLinksXLSX(t, a),
		"libraries.json": packageLibrariesJSON(t, []LibraryDto{
			{Name: "同名库", SiteHidden: false, VisibleOnWeb: true, VisibleOnClient: true},
			{Name: "同名库", SiteHidden: true, VisibleOnWeb: true, VisibleOnClient: true},
		}),
	})
	req = newImportPackageRequest(t, zipBytes, "super-pkg2", "SuperAdmin", "long-enough-123", "")
	code, res, _ := callImportPackage(t, a, req)
	if code != http.StatusOK || res.Imported != 3 || res.LibrariesCreated != 1 {
		t.Fatalf("可见优先应恢复成功 code=%d res=%+v", code, res)
	}
}

// One over-cap links.xlsx row is skipped and reported; the rest restore.
func TestDFixBackendCPackageOverCapRowSkipped(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super-pkg3", RoleSuperAdmin)
	items := []LinkDto{
		{SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: "正常行", URL: "https://example.com/good-row"},
		{SortOrder: 2, LinkType: "普通网址", GroupName: "未分类", Title: strings.Repeat("题", linkCapTitle+1), URL: "https://example.com/over-cap-row"},
		{SortOrder: 3, LinkType: "普通网址", GroupName: "未分类", Title: "另一正常行", URL: "https://example.com/good-row-2"},
	}
	xlsxBlob, err := a.buildLinksXLSX(items)
	if err != nil {
		t.Fatal(err)
	}
	zipBytes := makePackageZip(t, map[string][]byte{"links.xlsx": xlsxBlob})
	req := newImportPackageRequest(t, zipBytes, "super-pkg3", "SuperAdmin", "long-enough-123", "")
	code, res, _ := callImportPackage(t, a, req)
	if code != http.StatusOK {
		t.Fatalf("status=%d message=%s, want 200 with one skipped row", code, res.Message)
	}
	if res.Imported != 2 || res.Failed != 1 {
		t.Fatalf("res = %+v, want imported=2 failed=1", res)
	}
	if len(res.Failures) != 1 || res.Failures[0].Row != 3 || !strings.Contains(res.Failures[0].Reason, "名称太长") {
		t.Errorf("failures = %+v, want one row-3 over-cap failure", res.Failures)
	}
	if n := countLinks(t, a); n != 2 {
		t.Fatalf("links = %d, want 2", n)
	}
}

// The export package states pending counts in README.txt and stats.json,
// and hidden-library pending rows are not exported.
func TestDFixBackendCPackageExportPendingDisclosure(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super-exp", RoleSuperAdmin)
	defLib, err := a.db.resolveLibraryID(nil)
	if err != nil || defLib == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	hiddenLib := insertBackendCLibrary(t, a, "隐藏导出库", true)
	seedTestBatch(t, a, *defLib, "203.0.113.31", "可见待审核", "https://example.com/pending-visible")
	seedTestBatch(t, a, hiddenLib, "203.0.113.32", "隐藏待审核", "https://example.com/pending-hidden")
	testLink(t, a, "已发布", "https://example.com/published", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Url" = ?`), *defLib, "https://example.com/published"); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/api/admin/export/package", strings.NewReader(`{"password":"long-enough-123"}`))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "super-exp", Role: "SuperAdmin"}))
	rec := httptest.NewRecorder()
	a.handleExportPackage(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("导出 status=%d body=%s", rec.Code, rec.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(rc); err != nil {
			t.Fatal(err)
		}
		rc.Close()
		entries[f.Name] = buf.Bytes()
	}
	readme := string(entries["README.txt"])
	for _, want := range []string{"待审核投稿：1 条随包导出", "直接发布", "全站隐藏库中的待审核投稿 1 条不随包导出"} {
		if !strings.Contains(readme, want) {
			t.Errorf("README.txt 缺少 %q:\n%s", want, readme)
		}
	}
	var stats map[string]int
	if err := json.Unmarshal(entries["stats.json"], &stats); err != nil {
		t.Fatal(err)
	}
	if stats["pendingSubmissions"] != 1 || stats["siteHiddenPendingSubmissions"] != 1 {
		t.Errorf("stats pending = %d/%d, want 1/1", stats["pendingSubmissions"], stats["siteHiddenPendingSubmissions"])
	}
	// The hidden pending row is not in links.xlsx; the visible one is.
	parsed, parseFailures, err := parseXlsxLinksReport(bytes.NewReader(entries["links.xlsx"]), nil, nil)
	if err != nil || len(parseFailures) != 0 {
		t.Fatalf("parseXlsxLinksReport err=%v failures=%v", err, parseFailures)
	}
	urls := map[string]bool{}
	for _, pl := range parsed {
		urls[pl.URL] = true
	}
	if !urls["https://example.com/pending-visible"] || urls["https://example.com/pending-hidden"] {
		t.Errorf("导出链接 urls = %v, want visible pending only", urls)
	}
}
