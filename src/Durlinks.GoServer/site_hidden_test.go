package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Site-wide library hiding (IsSiteHidden): master switch above web/client.

func shInsertLib(t *testing.T, a *App, name string, sort int, hidden bool) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries"
		("Name","Description","VisibleOnWeb","VisibleOnClient","IsSiteHidden","SortOrder","IsDeleted","CreatedAt")
		VALUES (?,?,?,?,?,?,?,?)`), name, "", a.db.BoolValue(true), a.db.BoolValue(true),
		a.db.BoolValue(hidden), sort, a.db.BoolValue(false), a.db.now())
	if err != nil {
		t.Fatalf("插入发布库 %s 失败: %v", name, err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

func shInsertLink(t *testing.T, a *App, title string, libID *int, subState int) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links"
		("SortOrder","LinkType","GroupName","Title","Url","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","PendingTags","CheckStatus","LibraryId","ClickCount")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`),
		1, "普通网址", "未分类", title, "https://example.com/"+title, a.db.now(), int(ImportManual),
		a.db.BoolValue(subState == SubmissionPending), a.db.BoolValue(false), subState, "", "", libID, 0)
	if err != nil {
		t.Fatalf("插入链接 %s 失败: %v", title, err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

func shSeedLib(t *testing.T, a *App) int {
	t.Helper()
	var id int
	if err := a.db.sql.QueryRow(`SELECT "Id" FROM "PublishLibraries" ORDER BY "SortOrder","Id" LIMIT 1`).Scan(&id); err != nil {
		t.Fatalf("读取种子发布库失败: %v", err)
	}
	return id
}

func shSetHidden(t *testing.T, a *App, libID int, hidden bool) {
	t.Helper()
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "PublishLibraries" SET "IsSiteHidden" = ? WHERE "Id" = ?`),
		a.db.BoolValue(hidden), libID); err != nil {
		t.Fatalf("设置全站隐藏失败: %v", err)
	}
}

func TestSiteHiddenMigrationDefaults(t *testing.T) {
	a := newTestApp(t)
	// Simulate a pre-feature database, then rerun Init (migrate+seed):
	// both columns must come back with safe defaults.
	for _, q := range []string{
		`ALTER TABLE "PublishLibraries" DROP COLUMN "IsSiteHidden"`,
		`ALTER TABLE "CheckTasks" DROP COLUMN "ExcludedLibraryIds"`,
	} {
		if _, err := a.db.sql.Exec(q); err != nil {
			t.Fatalf("模拟旧库失败 %s: %v", q, err)
		}
	}
	if err := a.db.Init(func(string, ...any) {}); err != nil {
		t.Fatalf("旧库迁移失败: %v", err)
	}
	var hidden any
	if err := a.db.sql.QueryRow(`SELECT "IsSiteHidden" FROM "PublishLibraries" ORDER BY "Id" LIMIT 1`).Scan(&hidden); err != nil {
		t.Fatalf("迁移后读 IsSiteHidden 失败: %v", err)
	}
	if scanBool(hidden) {
		t.Error("迁移默认应为未隐藏")
	}
	now := isoTime(time.Now())
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "CheckTasks"
		("Scope","Source","Origin","SingleRound","Status","TargetIds","PendingIds","Total","Done","Ok","Failed","Unsupported","Message","CreatedAt","UpdatedAt")
		VALUES ('all','server','manual',0,'queued','','',0,0,0,0,0,'',?,?)`), now, now); err != nil {
		t.Fatalf("插入旧式检测任务失败: %v", err)
	}
	var excluded string
	if err := a.db.sql.QueryRow(`SELECT "ExcludedLibraryIds" FROM "CheckTasks" ORDER BY "Id" DESC LIMIT 1`).Scan(&excluded); err != nil {
		t.Fatalf("迁移后读 ExcludedLibraryIds 失败: %v", err)
	}
	if excluded != "" {
		t.Errorf("ExcludedLibraryIds 默认应为空，实际 %q", excluded)
	}
}

func TestSiteHiddenIsolationSurfaces(t *testing.T) {
	a := newTestApp(t)
	visLib := shSeedLib(t, a)
	hidLib := shInsertLib(t, a, "隐藏库", 90, true)
	visLink := shInsertLink(t, a, "vis-link", &visLib, 0)
	hidLink := shInsertLink(t, a, "hid-link", &hidLib, 0)
	nullLink := shInsertLink(t, a, "null-link", nil, 0)
	pendLink := shInsertLink(t, a, "pend-link", &hidLib, SubmissionPending)

	// Library lists: default/public exclude, includeHidden includes.
	libs, err := a.queryLibraries(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range libs {
		if l.ID == hidLib {
			t.Error("queryLibraries(false) 不应含隐藏库")
		}
	}
	all, err := a.queryLibraries(true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, l := range all {
		if l.ID == hidLib {
			found = true
			if !l.SiteHidden {
				t.Error("隐藏库 DTO SiteHidden 应为 true")
			}
		}
	}
	if !found {
		t.Error("queryLibraries(true) 应含隐藏库")
	}
	pub, err := a.publicLibraries("web")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range pub {
		if l.ID == hidLib {
			t.Error("publicLibraries 不应含隐藏库")
		}
	}

	// Link lists: admin keeps NULL-library, drops hidden; public too.
	admin, _, _, _, err := a.db.queryLinksClamped(LinkQuery{Page: 1, PageSize: 50}, false, adminMaxPageSize)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[int]bool{}
	for _, it := range admin {
		ids[it.ID] = true
	}
	if !ids[visLink] || !ids[nullLink] || ids[hidLink] || ids[pendLink] {
		t.Errorf("管理列表隔离错误: %v", ids)
	}
	// Single pending row stays loadable for review edit.
	one, _, _, _, err := a.db.queryLinksClamped(LinkQuery{ID: pendLink, Page: 1, PageSize: 1}, false, adminMaxPageSize)
	if err != nil || len(one) != 1 {
		t.Errorf("待审核单条应可加载: len=%d err=%v", len(one), err)
	}
	one, _, _, _, err = a.db.queryLinksClamped(LinkQuery{ID: hidLink, Page: 1, PageSize: 1}, false, adminMaxPageSize)
	if err != nil || len(one) != 0 {
		t.Errorf("隐藏库普通链接单条不应加载: len=%d err=%v", len(one), err)
	}
	pubItems, _, _, _, err := a.db.queryLinksClamped(LinkQuery{Page: 1, PageSize: 50}, true, publicMaxPageSize)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range pubItems {
		if it.ID == hidLink || it.ID == pendLink {
			t.Error("公开列表不应含隐藏库链接")
		}
	}

	// Stats both paths: visible total + hidden annotation.
	stats, err := a.queryStatsMap()
	if err != nil {
		t.Fatal(err)
	}
	if stats["siteHiddenLibraries"] != 1 || stats["siteHiddenLinks"] != 2 {
		t.Errorf("queryStatsMap 隐藏标注错误: %v", stats)
	}
	if stats["total"] != 2 { // vis + null
		t.Errorf("queryStatsMap total 应为 2，实际 %d", stats["total"])
	}
	rec := httptest.NewRecorder()
	a.handleStats(rec, httptest.NewRequest("GET", "/api/admin/stats", nil))
	var hs map[string]int
	mustUnmarshal(t, rec.Body.Bytes(), &hs)
	if hs["total"] != 2 || hs["siteHiddenLibraries"] != 1 || hs["siteHiddenLinks"] != 2 {
		t.Errorf("handleStats 错误: %v", hs)
	}

	// Ordinary export excludes hidden.
	exported, err := a.collectAllLinks(100, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range exported {
		if it.ID == hidLink || it.ID == pendLink {
			t.Error("普通导出不应含隐藏库链接")
		}
	}

	// Click beacon does not count hidden-library links.
	req := httptest.NewRequest("POST", "/api/links/"+itoa(hidLink)+"/click", nil)
	req.SetPathValue("id", itoa(hidLink))
	a.handleLinkClick(httptest.NewRecorder(), req)
	if c, _ := readClicks(t, a, hidLink); c != 0 {
		t.Errorf("隐藏库链接点击不应计数，实际 %d", c)
	}

	// Check list/counts exclude hidden (current boolean).
	counts, err := a.checkCounts()
	if err != nil {
		t.Fatal(err)
	}
	// total counts vis+null (pending inconsistency preserved: pending in
	// visible libs counts, but this pending is in the hidden lib).
	if counts["total"] != 2 {
		t.Errorf("checkCounts total 应为 2，实际 %v", counts)
	}
	rec = httptest.NewRecorder()
	a.handleListChecks(rec, httptest.NewRequest("GET", "/api/admin/checks?grouped=1", nil))
	if strings.Contains(rec.Body.String(), "hid-link") || strings.Contains(rec.Body.String(), "隐藏库") {
		t.Errorf("检测分组列表不应含隐藏库: %s", rec.Body.String())
	}

	// Batch hide reports skippedSiteHidden and leaves the row untouched.
	rec = httptestRecord(a.handleBatchHidden, httptestNewJSON(t, "PATCH", "/api/admin/links/batch/hidden",
		`{"ids":[`+itoa(hidLink)+`,`+itoa(visLink)+`],"hidden":true}`))
	var batch map[string]any
	mustUnmarshal(t, rec.Body.Bytes(), &batch)
	if batch["skippedSiteHidden"] != float64(1) {
		t.Errorf("批量隐藏应回告 skippedSiteHidden=1: %v", batch)
	}
}

func TestSiteHiddenChannelSwitchesPreserve(t *testing.T) {
	a := newTestApp(t)
	hidLib := shInsertLib(t, a, "渠道保留库", 91, true)
	// Channel-only update omitting isSiteHidden keeps hidden state.
	req := httptestNewJSON(t, "PUT", "/api/admin/libraries/"+itoa(hidLib),
		`{"name":"渠道保留库","description":"","visibleOnWeb":false,"visibleOnClient":true}`)
	req.SetPathValue("id", itoa(hidLib))
	rec := httptestRecord(a.handleUpdateLibrary, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("渠道更新失败: %d %s", rec.Code, rec.Body.String())
	}
	if hidden, _ := a.db.isSiteHiddenLibrary(hidLib); !hidden {
		t.Error("省略 isSiteHidden 的更新不应冲掉全站隐藏")
	}
	// All-libraries channel toggle must not touch hidden library channels.
	rec = httptestRecord(a.handleSetAllLibraryChannel, httptestNewJSON(t, "POST", "/api/admin/libraries/channel",
		`{"channel":"web","visible":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("渠道全切失败: %d %s", rec.Code, rec.Body.String())
	}
	var web any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "VisibleOnWeb" FROM "PublishLibraries" WHERE "Id" = ?`), hidLib).Scan(&web); err != nil {
		t.Fatal(err)
	}
	if scanBool(web) {
		t.Error("渠道全切不应改动隐藏库的渠道开关")
	}
	// Partial reorder keeps the hidden library's slot.
	visLib := shSeedLib(t, a)
	other := shInsertLib(t, a, "另一可见库", 92, false)
	// Current order by SortOrder: seed(0), hid(91), other(92). Submit the
	// visible pair reversed; hidden keeps the middle slot.
	rec = httptestRecord(a.handleReorderLibraries, httptestNewJSON(t, "POST", "/api/admin/libraries/order",
		`{"ids":[`+itoa(other)+`,`+itoa(visLib)+`]}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("部分排序失败: %d %s", rec.Code, rec.Body.String())
	}
	libs, err := a.queryLibraries(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(libs) != 3 || libs[0].ID != other || libs[1].ID != hidLib || libs[2].ID != visLib {
		t.Errorf("部分排序应保留隐藏库槽位: %+v", libs)
	}
}

func TestSiteHiddenAllHidden(t *testing.T) {
	a := newTestApp(t)
	visLib := shSeedLib(t, a)
	shInsertLink(t, a, "only-link", &visLib, 0)
	shSetHidden(t, a, visLib, true)

	if id, err := a.db.resolveLibraryID(nil); err != nil || id != nil {
		t.Errorf("全部隐藏时 resolve 应为 nil: %v %v", id, err)
	}
	// Create link rejects.
	rec := httptestRecord(a.handleCreateLink, httptestNewJSON(t, "POST", "/api/admin/links",
		`{"title":"x","url":"https://example.com/x"}`))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("全部隐藏新建链接应 400，实际 %d %s", rec.Code, rec.Body.String())
	}
	// Recognition task creation rejects and creates nothing.
	rec = httptestRecord(a.handleCreateImportTask, httptestNewJSON(t, "POST", "/api/admin/import/tasks",
		`{"text":"https://example.com/a"}`))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("全部隐藏新建识别任务应 400，实际 %d", rec.Code)
	}
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "ImportTasks"`).Scan(&n); err != nil || n != 0 {
		t.Errorf("不应落 NULL 库任务: n=%d err=%v", n, err)
	}
	// Check task submission: no candidates (scheduler advances watermark
	// on this exact message).
	if _, err := a.submitCheckTask("all", checkTaskSourceServer, checkTaskOriginScheduled, nil, true); err == nil ||
		err.Error() != "没有需要检测的链接" {
		t.Errorf("全部隐藏定时检测应无候选: %v", err)
	}
	// Manage list still sees the library (recovery path).
	libs, err := a.queryLibraries(true)
	if err != nil || len(libs) != 1 || !libs[0].SiteHidden {
		t.Errorf("全部隐藏时管理列表应仍可见: %+v %v", libs, err)
	}
}

func TestSiteHiddenSubmissionException(t *testing.T) {
	a := newTestApp(t)
	hidLib := shInsertLib(t, a, "投稿隐藏库", 93, true)
	pend := shInsertLink(t, a, "pend-sub", &hidLib, SubmissionPending)

	// Review list/count include it.
	rows, total, err := a.querySubmissions(SubmissionPending, 1, 20)
	if err != nil || total != 1 || len(rows) != 1 || rows[0].ID != pend {
		t.Fatalf("审核列表应含隐藏库投稿: total=%d rows=%v err=%v", total, rows, err)
	}
	counts, err := a.countSubmissions()
	if err != nil || counts[SubmissionPending] != 1 {
		t.Errorf("审核计数应含隐藏库投稿: %v %v", counts, err)
	}
	// Review edit (PUT link, naming its current hidden library) works.
	req := httptestNewJSON(t, "PUT", "/api/admin/links/"+itoa(pend),
		`{"title":"pend-sub-edited","libraryId":`+itoa(hidLib)+`}`)
	req.SetPathValue("id", itoa(pend))
	rec := httptestRecord(a.handleUpdateLink, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("待审核编辑应成功: %d %s", rec.Code, rec.Body.String())
	}
	// Approve enters the hidden library and stays invisible afterwards.
	req = httptestNewJSON(t, "POST", "/api/admin/submissions/"+itoa(pend)+"/approve", `{}`)
	req.SetPathValue("id", itoa(pend))
	rec = httptestRecord(a.handleApproveSubmission, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("审核通过应成功: %d %s", rec.Code, rec.Body.String())
	}
	var libID *int
	var state int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "LibraryId","SubmissionState" FROM "Links" WHERE "Id" = ?`), pend).Scan(&libID, &state); err != nil {
		t.Fatal(err)
	}
	if libID == nil || *libID != hidLib || state != SubmissionApproved {
		t.Errorf("通过后应进隐藏库: lib=%v state=%d", libID, state)
	}
	admin, _, _, _, err := a.db.queryLinksClamped(LinkQuery{Page: 1, PageSize: 50}, false, adminMaxPageSize)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range admin {
		if it.ID == pend {
			t.Error("通过进隐藏库后不应出现在发布列表")
		}
	}
}

func TestSiteHiddenCheckTaskSnapshot(t *testing.T) {
	a := newTestApp(t)
	visLib := shSeedLib(t, a)
	otherLib := shInsertLib(t, a, "检测库B", 94, false)
	visLink := shInsertLink(t, a, "chk-vis", &visLib, 0)
	otherLink := shInsertLink(t, a, "chk-other", &otherLib, 0)

	// Submit while both visible, then hide B: started task keeps B.
	task, err := a.submitCheckTask("all", checkTaskSourceServer, checkTaskOriginManual, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if task.Total != 2 || len(task.ExcludedLibraryIDs) != 0 {
		t.Fatalf("提交时快照错误: %+v", task)
	}
	shSetHidden(t, a, otherLib, true)
	targets, err := a.checkCandidatesFiltered(nil, "all", 100, time.Time{}, task.ExcludedLibraryIDs)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 {
		t.Errorf("已开始任务应跑完（含中途隐藏库），候选 %d", len(targets))
	}
	// New task excludes B at submission. (Finish the first task first: a
	// same scope+source re-submit while it is active now dedupes to it.)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "CheckTasks" SET "Status" = 'done' WHERE "Id" = ?`), task.ID); err != nil {
		t.Fatal(err)
	}
	task2, err := a.submitCheckTask("all", checkTaskSourceServer, checkTaskOriginManual, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if task2.Total != 1 || len(task2.ExcludedLibraryIDs) != 1 || task2.ExcludedLibraryIDs[0] != otherLib {
		t.Fatalf("新任务应排除隐藏库: %+v", task2)
	}
	targets, err = a.checkCandidatesFiltered(nil, "all", 100, time.Time{}, task2.ExcludedLibraryIDs)
	if err != nil || len(targets) != 1 || targets[0].ID != visLink {
		t.Errorf("新任务候选应仅可见库: %v %v", targets, err)
	}
	// Selected scope strips hidden rows at submission.
	task3, err := a.submitCheckTask("selected", checkTaskSourceServer, checkTaskOriginManual,
		[]int{visLink, otherLink}, false)
	if err != nil {
		t.Fatal(err)
	}
	if task3.Total != 1 || len(task3.TargetIDs) != 1 || task3.TargetIDs[0] != visLink {
		t.Errorf("selected 应剔除隐藏库链接: %+v", task3)
	}
}

func TestSiteHiddenRecognitionTaskGuards(t *testing.T) {
	a := newTestApp(t)
	hidLib := shInsertLib(t, a, "任务隐藏库", 95, true)
	now := a.db.now()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "ImportTasks"
		("LibraryId","Text","Status","ItemCount","DoneCount","ItemsJson","Message","CreatedAt","UpdatedAt")
		VALUES (?,?,?,?,?,?,?,?,?)`), hidLib, "https://example.com/a", taskReady, 1, 1,
		`[{"title":"a","url":"https://example.com/a"}]`, "", now, now)
	if err != nil {
		t.Fatal(err)
	}
	taskID64, _ := res.LastInsertId()
	taskID := int(taskID64)

	// List/counts exclude it.
	rec := httptestRecord(a.handleListImportTasks, httptest.NewRequest("GET", "/api/admin/import/tasks", nil))
	if strings.Contains(rec.Body.String(), "example.com/a") {
		t.Errorf("任务列表不应含隐藏任务: %s", rec.Body.String())
	}
	// Get/update/retry/import blocked (404).
	for name, h := range map[string]http.HandlerFunc{
		"get":    a.handleGetImportTask,
		"update": a.handleUpdateImportTask,
		"retry":  a.handleRetryImportTask,
		"import": a.handleImportImportTask,
	} {
		method := "POST"
		if name == "get" {
			method = "GET"
		}
		if name == "update" {
			method = "PUT"
		}
		req := httptestNewJSON(t, method, "/api/admin/import/tasks/"+itoa(taskID), `{}`)
		req.SetPathValue("id", itoa(taskID))
		if rec := httptestRecord(h, req); rec.Code != http.StatusNotFound {
			t.Errorf("隐藏任务 %s 应 404，实际 %d %s", name, rec.Code, rec.Body.String())
		}
	}
	// Batch import counts it as ignored.
	rec = httptestRecord(a.handleBatchImportTasks, httptestNewJSON(t, "POST", "/api/admin/import/tasks/batch-import",
		`{"ids":[`+itoa(taskID)+`]}`))
	var batch map[string]any
	mustUnmarshal(t, rec.Body.Bytes(), &batch)
	if rec.Code != http.StatusOK || batch["ignored"] != float64(1) {
		t.Errorf("批量导入隐藏任务应计 ignored: %d %v", rec.Code, batch)
	}
	// Cancel allowed, then delete allowed.
	req := httptestNewJSON(t, "POST", "/api/admin/import/tasks/"+itoa(taskID)+"/cancel", `{}`)
	req.SetPathValue("id", itoa(taskID))
	if rec := httptestRecord(a.handleCancelImportTask, req); rec.Code != http.StatusOK {
		t.Errorf("隐藏任务取消应放行: %d %s", rec.Code, rec.Body.String())
	}
	req = httptestNewJSON(t, "DELETE", "/api/admin/import/tasks/"+itoa(taskID), `{}`)
	req.SetPathValue("id", itoa(taskID))
	if rec := httptestRecord(a.handleDeleteImportTask, req); rec.Code != http.StatusOK {
		t.Errorf("隐藏任务删除应放行: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSiteHiddenPackageImportHonoursFlag(t *testing.T) {
	a := newTestApp(t)
	blob, _ := json.Marshal([]LibraryDto{
		{Name: "包内隐藏库", VisibleOnWeb: true, VisibleOnClient: true, SiteHidden: true, SortOrder: 96},
		{Name: "包内可见库", VisibleOnWeb: true, VisibleOnClient: true, SiteHidden: false, SortOrder: 97},
	})
	created, err := a.ensurePackageLibraries(blob)
	if err != nil || created != 2 {
		t.Fatalf("包导入建库失败: created=%d err=%v", created, err)
	}
	libs, err := a.queryLibraries(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range libs {
		if l.Name == "包内隐藏库" {
			t.Error("包内 isSiteHidden=true 应重建为隐藏库")
		}
	}
	all, err := a.queryLibraries(true)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, l := range all {
		seen[l.Name] = l.SiteHidden
	}
	if !seen["包内隐藏库"] || seen["包内可见库"] {
		t.Errorf("包导入隐藏标记错误: %v", seen)
	}
}

func TestSiteHiddenDigestAndWatermark(t *testing.T) {
	a := newTestApp(t)
	visLib := shSeedLib(t, a)
	hidLib := shInsertLib(t, a, "周报隐藏库", 98, true)
	now := time.Now().UTC()
	for _, tc := range []struct {
		title string
		lib   int
	}{{"digest-vis", visLib}, {"digest-hid", hidLib}} {
		id := shInsertLink(t, a, tc.title, &tc.lib, 0)
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckStatus" = 'broken', "CheckFailedAt" = ? WHERE "Id" = ?`),
			isoTime(now.Add(-time.Hour)), id); err != nil {
			t.Fatal(err)
		}
	}
	text, total, err := a.buildWeeklyDigest(now, now.AddDate(0, 0, -7))
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || strings.Contains(text, "digest-hid") {
		t.Errorf("周报应排除隐藏库: total=%d text=%s", total, text)
	}
}

// Whole-site backup includes site-hidden libraries (data safety), unlike
// ordinary exports. Restore reruns Init (migrate+seed) — covered by
// TestSiteHiddenMigrationDefaults for the column-repair half.
func TestSiteHiddenWholeBackupIncludesHidden(t *testing.T) {
	a := newTestApp(t)
	a.baseDir = t.TempDir()
	hidLib := shInsertLib(t, a, "备份隐藏库", 99, true)
	shInsertLink(t, a, "backup-hid-link", &hidLib, 0)
	info, err := a.createBackup("")
	if err != nil {
		t.Fatalf("整站备份失败: %v", err)
	}
	cfg := &Config{}
	cfg.Database.Provider = "sqlite"
	cfg.Database.Path = "data/backups/" + info.Name
	db2, err := OpenDB(cfg, a.baseDir)
	if err != nil {
		t.Fatalf("打开备份副本失败: %v", err)
	}
	defer db2.Close()
	var n int
	if err := db2.sql.QueryRow(`SELECT COUNT(*) FROM "PublishLibraries" WHERE "Name" = '备份隐藏库' AND "IsSiteHidden" = ` + db2.True()).Scan(&n); err != nil || n != 1 {
		t.Errorf("整站备份应含隐藏库: n=%d err=%v", n, err)
	}
	if err := db2.sql.QueryRow(`SELECT COUNT(*) FROM "Links" WHERE "Title" = 'backup-hid-link'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("整站备份应含隐藏库链接: n=%d err=%v", n, err)
	}
}

// Seed must never assign NULL-library legacy links into a hidden/deleted
// library on restart (or backup-restore Init): they stay NULL and visible
// until a visible library exists.
func TestSiteHiddenSeedKeepsNullLinks(t *testing.T) {
	a := newTestApp(t)
	seedLib := shSeedLib(t, a)
	nullID := shInsertLink(t, a, "null-legacy", nil, 0)
	// First (only) library hidden, then a visible one appears after it:
	// assignment goes to the visible library, not the hidden first one.
	shSetHidden(t, a, seedLib, true)
	visLib := shInsertLib(t, a, "可见库", 99, false)
	if err := a.db.Init(func(string, ...any) {}); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	var libID *int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "LibraryId" FROM "Links" WHERE "Id" = ?`), nullID).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if libID == nil || *libID != visLib {
		t.Fatalf("NULL 链接应归入可见库 %d，实际 %v", visLib, libID)
	}
	// All hidden: a fresh NULL row stays NULL across Init and remains
	// visible in the admin list.
	shSetHidden(t, a, visLib, true)
	null2 := shInsertLink(t, a, "null-legacy-2", nil, 0)
	if err := a.db.Init(func(string, ...any) {}); err != nil {
		t.Fatalf("全部隐藏 Init 失败: %v", err)
	}
	libID = nil
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "LibraryId" FROM "Links" WHERE "Id" = ?`), null2).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if libID != nil {
		t.Fatalf("全部隐藏时 NULL 链接应保持 NULL，实际归入 %d", *libID)
	}
	admin, _, _, _, err := a.db.queryLinksClamped(LinkQuery{Page: 1, PageSize: 50}, false, adminMaxPageSize)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range admin {
		if it.ID == null2 {
			found = true
		}
	}
	if !found {
		t.Error("全部隐藏时 NULL 链接应在管理侧可见")
	}
}

// Direct-ID write guards: knowing a hidden library link's id must not let
// star/move/copy/batch-delete/dedupe/enrich/icon/analyze touch it.
func TestSiteHiddenDirectIDGuards(t *testing.T) {
	a := newTestApp(t)
	visLib := shSeedLib(t, a)
	hidLib := shInsertLib(t, a, "直达隐藏库", 95, true)
	hid := shInsertLink(t, a, "direct-hid", &hidLib, 0)
	// Duplicate URL inside the hidden library for the dedupe scan.
	dup := shInsertLink(t, a, "direct-hid", &hidLib, 0)
	_ = dup

	post := func(h http.HandlerFunc, target, body, idVal string) *httptest.ResponseRecorder {
		req := httptestNewJSON(t, "POST", target, body)
		if idVal != "" {
			req.SetPathValue("id", idVal)
		}
		return httptestRecord(h, req)
	}
	if rec := post(a.handleSetStarred, "/api/admin/links/"+itoa(hid)+"/starred", `{"starred":true}`, itoa(hid)); rec.Code != http.StatusNotFound {
		t.Errorf("隐藏库链接加星应 404，实际 %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(a.handleMoveLinks, "/api/admin/links/move", `{"ids":[`+itoa(hid)+`],"targetLibraryId":`+itoa(visLib)+`}`, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("移出隐藏库应 400，实际 %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(a.handleCopyLinks, "/api/admin/links/copy", `{"ids":[`+itoa(hid)+`],"targetLibraryId":`+itoa(visLib)+`}`, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("复制出隐藏库应 400，实际 %d %s", rec.Code, rec.Body.String())
	}
	rec := post(a.handleBatchDelete, "/api/admin/links/batch-delete", `{"ids":[`+itoa(hid)+`]}`, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"skippedSiteHidden":1`) {
		t.Errorf("批量删除应回告 skippedSiteHidden=1，实际 %d %s", rec.Code, rec.Body.String())
	}
	var deleted any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "IsDeleted" FROM "Links" WHERE "Id" = ?`), hid).Scan(&deleted); err != nil || scanBool(deleted) {
		t.Errorf("隐藏库链接不应被批量删除: deleted=%v err=%v", deleted, err)
	}
	rec = post(a.handleDedupe, "/api/admin/links/dedupe", `{"scope":"all","dryRun":true}`, "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "direct-hid") {
		t.Errorf("去重扫描不应泄露隐藏库标题，实际 %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(a.handleEnrich, "/api/admin/links/"+itoa(hid)+"/enrich", `{}`, itoa(hid)); rec.Code != http.StatusNotFound {
		t.Errorf("隐藏库链接单条补料应 404，实际 %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(a.handleRunIconBackfill, "/api/admin/link-icons/run", `{"ids":[`+itoa(hid)+`],"scope":"selected"}`, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("隐藏库链接补图标应无候选 400，实际 %d %s", rec.Code, rec.Body.String())
	}
	// AI analysis: configure a dummy LLM so the filter (not the config
	// check) decides; hidden + nonexistent + duplicate ids classify right.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "LlmConfigs" SET "ApiEndpoint" = 'https://example.invalid', "ApiKey" = 'dummy', "Model" = 'dummy', "IsConfigured" = ?`), a.db.BoolValue(true)); err != nil {
		t.Fatal(err)
	}
	rec = post(a.handleAnalyzeChecks, "/api/admin/checks/analyze", `{"ids":[`+itoa(hid)+`,`+itoa(hid)+`,999999]}`, "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "没有需要分析") {
		t.Errorf("AI 分析全隐藏/不存在应 400 无可分析，实际 %d %s", rec.Code, rec.Body.String())
	}
}

// All-hidden SSR: the manage dialog (only recovery path) still renders
// with the hidden row, and the all-visible channel pills are disabled.
func TestSiteHiddenAllHiddenDialogRenders(t *testing.T) {
	data := adminData{
		View:           "publish",
		ManageLibs:     []LibraryDto{{ID: 7, Name: "隐藏库", SiteHidden: true, LinkCount: 3}},
		ManageAllCount: 3, SiteHiddenLibCount: 1, SiteHiddenLinkCount: 3,
	}
	var out bytes.Buffer
	if err := adminTemplate.Execute(&out, data); err != nil {
		t.Fatalf("全部隐藏渲染失败: %v", err)
	}
	html := out.String()
	for _, want := range []string{"libOrderModal", "管理发布库", "已隐藏", "全部可见发布库"} {
		if !strings.Contains(html, want) {
			t.Errorf("全部隐藏弹窗应含 %q", want)
		}
	}
	if strings.Count(html, "disabled") < 2 {
		t.Error("无可见库时全部渠道 pill 应禁用")
	}
}
