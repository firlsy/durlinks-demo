package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// httptestNewJSON builds an authenticated-style JSON request for a handler call.
func httptestNewJSON(t *testing.T, method, target, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func httptestRecord(h http.HandlerFunc, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func mustUnmarshal(t *testing.T, body []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(body, dst); err != nil {
		t.Fatalf("响应解析失败: %v (%s)", err, string(body))
	}
}

// The screenshot case: a pasted "https://www.kuakeq.com" used to come back with
// no title/summary at all. The page's own <title> and description must be picked
// up from the source and preferred over a bare domain.
func TestParsePageMetaPrefersSourceDescription(t *testing.T) {
	page := `<!doctype html><html><head>
	<meta charset="utf-8">
	<meta name="viewport" content="width=device-width, initial-scale=1">
	<meta name="description" content="夸克号专题专注免费分享夸克网盘资源，优质电影、剧集、动漫、4K电影。">
	<meta name="keywords" content="夸克网盘,影视资源,4K">
	<title>夸克号</title>
	</head><body><h1> 夸克号 · 资源聚合 </h1></body></html>`
	m := parsePageMeta(page)
	if m.Title != "夸克号" {
		t.Errorf("title = %q, want 夸克号", m.Title)
	}
	if !strings.Contains(m.Description, "夸克网盘资源") {
		t.Errorf("description = %q, want the meta description", m.Description)
	}
	if !strings.Contains(m.Keywords, "4K") {
		t.Errorf("keywords = %q", m.Keywords)
	}
	if !strings.Contains(m.Heading, "资源聚合") {
		t.Errorf("heading = %q", m.Heading)
	}
}

// og:* is the fallback when there is no plain description; entities must decode.
func TestParsePageMetaFallsBackToOpenGraph(t *testing.T) {
	page := `<html><head><meta property="og:title" content="A &amp; B">
	<meta property="og:description" content="分享 &quot;影视&quot; 资源">
	<meta property="og:site_name" content="示例站"></head></html>`
	m := parsePageMeta(page)
	if m.Title != "A & B" {
		t.Errorf("title = %q", m.Title)
	}
	if m.Description != `分享 "影视" 资源` {
		t.Errorf("description = %q", m.Description)
	}
	if m.SiteName != "示例站" {
		t.Errorf("siteName = %q", m.SiteName)
	}
}

func TestWeakTitleRecognizesBareDomain(t *testing.T) {
	if !weakTitle("kuakeq.com", "https://www.kuakeq.com") {
		t.Error("裸域名应视为弱标题")
	}
	if !weakTitle("www.kuakeq.com", "https://kuakeq.com/x") {
		t.Error("www 前缀域名应视为弱标题")
	}
	if weakTitle("夸克号", "https://www.kuakeq.com") {
		t.Error("真实标题不应被替换")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// withPageMetaStub replaces the outbound client so a test never touches the network.
func withPageMetaStub(t *testing.T, body string) {
	t.Helper()
	old := pageMetaClient
	pageMetaClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})}
	t.Cleanup(func() { pageMetaClient = old })
}

// submit → background recognition → edit → import → delete, all through the API.
func TestImportTaskLifecycle(t *testing.T) {
	withPageMetaStub(t, `<html><head><title>夸克号</title>
		<meta name="description" content="夸克网盘影视资源聚合。"></head></html>`)
	a := newTestApp(t)

	var libID int
	if err := a.db.sql.QueryRow(`SELECT "Id" FROM "PublishLibraries" ORDER BY "Id" LIMIT 1`).Scan(&libID); err != nil {
		t.Fatalf("读取默认发布库失败: %v", err)
	}

	// Submit a task: the handler must return immediately with a running task.
	req := httptestNewJSON(t, http.MethodPost, "/api/admin/import/tasks",
		`{"text":"https://www.kuakeq.com\n这一行不是链接","libraryId":`+itoa(libID)+`}`)
	rec := httptestRecord(a.handleCreateImportTask, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("提交任务失败: %d %s", rec.Code, rec.Body.String())
	}
	var created ImportTaskDto
	mustUnmarshal(t, rec.Body.Bytes(), &created)
	if created.ID <= 0 || created.ItemCount != 1 {
		t.Fatalf("任务创建异常: %+v", created)
	}

	// Wait for the background worker (no LLM → page metadata fills the row).
	deadline := time.Now().Add(15 * time.Second)
	var task *ImportTaskDto
	for time.Now().Before(deadline) {
		var err error
		task, err = a.loadTask(created.ID)
		if err != nil {
			t.Fatalf("读取任务失败: %v", err)
		}
		if task.Status != taskRunning {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if task.Status != taskReady {
		t.Fatalf("任务未完成: status=%s msg=%s", task.Status, task.Message)
	}
	if len(task.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(task.Items))
	}
	item := task.Items[0]
	if item.Title != "夸克号" {
		t.Errorf("title = %q, want the page <title>", item.Title)
	}
	if !strings.Contains(item.Summary, "夸克网盘") {
		t.Errorf("summary = %q, want the page description", item.Summary)
	}

	// Edit the row (as the preview modal does) and import the edited version.
	edited := item
	edited.Title = "夸克号（手动改名）"
	edited.Tags = []string{"影视"}
	req = httptestNewJSON(t, http.MethodPut, "/api/admin/import/tasks/"+itoa(task.ID),
		`{"items":[{"url":"`+item.URL+`","title":"`+edited.Title+`","linkType":"普通网址","groupName":"未分类","tags":["影视"]}]}`)
	req.SetPathValue("id", itoa(task.ID))
	rec = httptestRecord(a.handleUpdateImportTask, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("保存修改失败: %d %s", rec.Code, rec.Body.String())
	}

	req = httptestNewJSON(t, http.MethodPost, "/api/admin/import/tasks/"+itoa(task.ID)+"/import",
		`{"libraryId":`+itoa(libID)+`}`)
	req.SetPathValue("id", itoa(task.ID))
	rec = httptestRecord(a.handleImportImportTask, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("导入失败: %d %s", rec.Code, rec.Body.String())
	}
	var res struct {
		Imported int `json:"imported"`
	}
	mustUnmarshal(t, rec.Body.Bytes(), &res)
	if res.Imported != 1 {
		t.Fatalf("imported = %d, want 1", res.Imported)
	}

	var title string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title" FROM "Links" WHERE "LibraryId" = ?`), libID).Scan(&title); err != nil {
		t.Fatalf("读取导入结果失败: %v", err)
	}
	if title != "夸克号（手动改名）" {
		t.Errorf("title = %q, want the edited one", title)
	}
	var src int
	if err := a.db.sql.QueryRow(`SELECT "ImportSource" FROM "Links"`).Scan(&src); err != nil {
		t.Fatalf("读取来源失败: %v", err)
	}
	if ImportSource(src) != ImportAI {
		t.Errorf("ImportSource = %d, want AI", src)
	}

	after, err := a.loadTask(task.ID)
	if err != nil {
		t.Fatalf("读取任务失败: %v", err)
	}
	if after.Status != taskImported {
		t.Errorf("status = %s, want imported", after.Status)
	}

	// Delete the task: links must survive, the task must be gone.
	req = httptestNewJSON(t, http.MethodDelete, "/api/admin/import/tasks/"+itoa(task.ID), ``)
	req.SetPathValue("id", itoa(task.ID))
	rec = httptestRecord(a.handleDeleteImportTask, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("删除任务失败: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := a.loadTask(task.ID); err == nil {
		t.Error("任务删除后仍能读取")
	}
	var links int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links"`).Scan(&links); err != nil || links != 1 {
		t.Errorf("links = %d (err %v), want the imported one to remain", links, err)
	}
}

// The task center must render inside the console shell: a nav entry next to
// 发布管理, the list container admin.js fills, and the library source select the
// per-task import target is built from.
func TestAdminConsoleRendersTasksView(t *testing.T) {
	a := newTestApp(t)
	a.auth = NewAuth("test-secret-for-template-render")
	var username string
	var tokenVersion int
	if err := a.db.sql.QueryRow(`SELECT "Username","TokenVersion" FROM "Users" ORDER BY "Id" LIMIT 1`).Scan(&username, &tokenVersion); err != nil {
		t.Fatalf("读取用户名失败: %v", err)
	}
	token := a.auth.IssueToken(&User{ID: 1, Username: username, Role: RoleSuperAdmin, TokenVersion: tokenVersion})

	req := httptest.NewRequest(http.MethodGet, "/console?view=tasks", nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: token})
	rec := httptest.NewRecorder()
	a.handleConsole(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	for _, want := range []string{"任务中心", "识别任务", "taskList", "taskLibSource", "提交识别任务", "linkFootTask", "checkRunGreyBtn", "重检灰链"} {
		if !strings.Contains(html, want) {
			t.Errorf("页面缺少 %q", want)
		}
	}
}

// The publish toolbar's recognition-task button + modal must render on the
// publish page itself (not only on the tasks view): the modal is global, and
// the per-row library selector reads the global #taskLibSource.
func TestAdminConsoleRendersRecogTaskModal(t *testing.T) {
	a := newTestApp(t)
	a.auth = NewAuth("test-secret-for-template-render")
	var username string
	var tokenVersion int
	if err := a.db.sql.QueryRow(`SELECT "Username","TokenVersion" FROM "Users" ORDER BY "Id" LIMIT 1`).Scan(&username, &tokenVersion); err != nil {
		t.Fatalf("读取用户名失败: %v", err)
	}
	token := a.auth.IssueToken(&User{ID: 1, Username: username, Role: RoleSuperAdmin, TokenVersion: tokenVersion})

	req := httptest.NewRequest(http.MethodGet, "/console?view=publish", nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: token})
	rec := httptest.NewRecorder()
	a.handleConsole(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	for _, want := range []string{
		`onclick="openRecogTaskModal()"`, "识别任务",
		`id="recogTaskModal"`, `id="recogTaskList"`,
		`onclick="loadRecogTasks()"`, "打开任务中心",
		`id="taskLibSource"`, `id="recogTaskBtn"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("发布页缺少 %q", want)
		}
	}
	if got := strings.Count(html, `id="taskLibSource"`); got != 1 {
		t.Errorf("taskLibSource 应恰好出现 1 次，实际 %d 次", got)
	}
}

// Task center dispatch + row-level import + batch import: all three must land in
// the task's own library without going through the preview editor.
func TestBatchImportTasks(t *testing.T) {
	withPageMetaStub(t, `<html><head><title>示例站</title>
		<meta name="description" content="示例站简介，用于识别兜底。"></head></html>`)
	a := newTestApp(t)

	var libID int
	if err := a.db.sql.QueryRow(`SELECT "Id" FROM "PublishLibraries" ORDER BY "Id" LIMIT 1`).Scan(&libID); err != nil {
		t.Fatalf("读取默认发布库失败: %v", err)
	}

	mk := func(text string) *ImportTaskDto {
		req := httptestNewJSON(t, http.MethodPost, "/api/admin/import/tasks",
			`{"text":"`+text+`","libraryId":`+itoa(libID)+`}`)
		rec := httptestRecord(a.handleCreateImportTask, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("提交任务失败: %d %s", rec.Code, rec.Body.String())
		}
		var out ImportTaskDto
		mustUnmarshal(t, rec.Body.Bytes(), &out)
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			t2, err := a.loadTask(out.ID)
			if err != nil {
				t.Fatalf("读取任务失败: %v", err)
			}
			if t2.Status != taskRunning {
				return t2
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatalf("任务 #%d 未在 10s 内完成", out.ID)
		return nil
	}

	// Two tasks with distinct URLs so neither is deduplicated away.
	t1 := mk("https://example.com/a")
	t2 := mk("https://example.org/b")

	// Row-level 导入 uses the task's own library and stored rows (empty body).
	req := httptestNewJSON(t, http.MethodPost, "/api/admin/import/tasks/"+itoa(t1.ID)+"/import", `{}`)
	req.SetPathValue("id", itoa(t1.ID))
	rec := httptestRecord(a.handleImportImportTask, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("行内导入失败: %d %s", rec.Code, rec.Body.String())
	}
	var one struct {
		Imported int `json:"imported"`
	}
	mustUnmarshal(t, rec.Body.Bytes(), &one)
	if one.Imported != 1 {
		t.Fatalf("行内导入 imported = %d, want 1", one.Imported)
	}

	// Batch import: t2 is new, t1 is already imported and must be ignored.
	req = httptestNewJSON(t, http.MethodPost, "/api/admin/import/tasks/batch-import",
		`{"ids":[`+itoa(t1.ID)+`,`+itoa(t2.ID)+`]}`)
	rec = httptestRecord(a.handleBatchImportTasks, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("批量导入失败: %d %s", rec.Code, rec.Body.String())
	}
	var batch struct {
		Tasks    int    `json:"tasks"`
		Imported int    `json:"imported"`
		Ignored  int    `json:"ignored"`
		Message  string `json:"message"`
	}
	mustUnmarshal(t, rec.Body.Bytes(), &batch)
	if batch.Tasks != 1 || batch.Imported != 1 || batch.Ignored != 1 {
		t.Fatalf("批量导入结果异常: %+v", batch)
	}

	var links int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links" WHERE "LibraryId" = ?`, libID).Scan(&links); err != nil || links != 2 {
		t.Fatalf("links = %d (err %v), want 2", links, err)
	}
	for _, id := range []int{t1.ID, t2.ID} {
		task, err := a.loadTask(id)
		if err != nil {
			t.Fatalf("读取任务失败: %v", err)
		}
		if task.Status != taskImported {
			t.Errorf("任务 #%d status = %s, want imported", id, task.Status)
		}
	}

	// A task with no rows is skipped with an explicit "忽略" count, not imported silently.
	a.updateTaskProgress(t2.ID, taskReady, 0, "空任务", []TaskItem{})
	req = httptestNewJSON(t, http.MethodPost, "/api/admin/import/tasks/batch-import", `{"ids":[`+itoa(t2.ID)+`]}`)
	rec = httptestRecord(a.handleBatchImportTasks, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("空任务批量导入 status = %d, want 200", rec.Code)
	}
	var empty struct {
		Tasks   int `json:"tasks"`
		Ignored int `json:"ignored"`
	}
	mustUnmarshal(t, rec.Body.Bytes(), &empty)
	if empty.Tasks != 0 || empty.Ignored != 1 {
		t.Errorf("空任务结果异常: %+v", empty)
	}
}

// 取消导入：记录保留、离开导入队列，单条与批量导入都拒绝它；
// 重新识别是回来的路；已导入 / 识别中的任务不能取消。
func TestCancelImportTask(t *testing.T) {
	a := newTestApp(t)
	var libID int
	if err := a.db.sql.QueryRow(`SELECT "Id" FROM "PublishLibraries" ORDER BY "Id" LIMIT 1`).Scan(&libID); err != nil {
		t.Fatalf("读取默认发布库失败: %v", err)
	}
	insertTaskMsg := func(status, message string) int {
		t.Helper()
		res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "ImportTasks" ("LibraryId","Text","Status","ItemCount","DoneCount","ItemsJson","Message","CreatedAt","UpdatedAt") VALUES (?,?,?,?,?,?,?,?,?)`),
			libID, "https://example.com/cancel-"+status, status, 1, 0,
			`[{"url":"https://example.com/cancel-`+status+`","title":"取消测试","linkType":"普通网址","groupName":"未分类"}]`,
			message, isoTime(time.Now()), isoTime(time.Now()))
		if err != nil {
			t.Fatalf("插入任务失败: %v", err)
		}
		id, _ := res.LastInsertId()
		return int(id)
	}
	insertTask := func(status string) int {
		return insertTaskMsg(status, "")
	}
	// A cancelled task with no recognition rows (nothing to restore).
	insertTaskEmpty := func(status string) int {
		t.Helper()
		res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "ImportTasks" ("LibraryId","Text","Status","ItemCount","DoneCount","ItemsJson","Message","CreatedAt","UpdatedAt") VALUES (?,?,?,?,?,?,?,?,?)`),
			libID, "https://example.com/cancel-empty", status, 0, 0,
			`[]`, "", isoTime(time.Now()), isoTime(time.Now()))
		if err != nil {
			t.Fatalf("插入任务失败: %v", err)
		}
		id, _ := res.LastInsertId()
		return int(id)
	}
	call := func(h http.HandlerFunc, method, target string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptestNewJSON(t, method, target, `{}`)
		parts := strings.Split(strings.TrimPrefix(target, "/api/admin/import/tasks/"), "/")
		if len(parts) > 0 && parts[0] != "" {
			req.SetPathValue("id", parts[0])
		}
		return httptestRecord(h, req)
	}

	readyID := insertTask(taskReady)
	// Cancel a ready task: 200, status becomes cancelled, items kept.
	rec := call(a.handleCancelImportTask, http.MethodPost, "/api/admin/import/tasks/"+itoa(readyID)+"/cancel")
	if rec.Code != http.StatusOK {
		t.Fatalf("取消待导入任务失败: %d %s", rec.Code, rec.Body.String())
	}
	task, err := a.loadTask(readyID)
	if err != nil || task.Status != taskCancelled {
		t.Fatalf("取消后 status = %v (err %v), want cancelled", task.Status, err)
	}
	if len(task.Items) != 1 {
		t.Fatalf("取消不应丢弃识别结果，items = %d", len(task.Items))
	}
	if task.Message != "已取消导入" {
		t.Fatalf("取消后 message = %q, want “已取消导入”", task.Message)
	}
	// Cancelling again is a no-op success.
	rec = call(a.handleCancelImportTask, http.MethodPost, "/api/admin/import/tasks/"+itoa(readyID)+"/cancel")
	if rec.Code != http.StatusOK {
		t.Fatalf("重复取消失败: %d %s", rec.Code, rec.Body.String())
	}
	// Cancelling a failed task keeps the failure reason for diagnosis.
	failedID := insertTaskMsg(taskFailed, "识别失败：模型超时")
	rec = call(a.handleCancelImportTask, http.MethodPost, "/api/admin/import/tasks/"+itoa(failedID)+"/cancel")
	if rec.Code != http.StatusOK {
		t.Fatalf("取消失败任务失败: %d %s", rec.Code, rec.Body.String())
	}
	if task, _ := a.loadTask(failedID); task.Status != taskCancelled ||
		!strings.Contains(task.Message, "模型超时") || !strings.Contains(task.Message, "已取消导入") {
		t.Fatalf("取消失败任务应保留失败原因，message = %q", task.Message)
	}
	// Single import of a cancelled task is refused.
	rec = call(a.handleImportImportTask, http.MethodPost, "/api/admin/import/tasks/"+itoa(readyID)+"/import")
	if rec.Code != http.StatusConflict {
		t.Fatalf("导入已取消任务应 409，实际 %d %s", rec.Code, rec.Body.String())
	}
	// Batch import skips it: the other ready task still imports.
	otherID := insertTask(taskReady)
	req := httptestNewJSON(t, http.MethodPost, "/api/admin/import/tasks/batch-import",
		`{"ids":[`+itoa(readyID)+`,`+itoa(otherID)+`]}`)
	rec = httptestRecord(a.handleBatchImportTasks, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("批量导入失败: %d %s", rec.Code, rec.Body.String())
	}
	var batch struct {
		Tasks    int `json:"tasks"`
		Imported int `json:"imported"`
		Ignored  int `json:"ignored"`
	}
	mustUnmarshal(t, rec.Body.Bytes(), &batch)
	if batch.Tasks != 1 || batch.Imported != 1 || batch.Ignored != 1 {
		t.Fatalf("批量导入应导入 1 条、忽略 1 条（已取消），实际 %+v", batch)
	}
	if task, _ := a.loadTask(readyID); task.Status != taskCancelled {
		t.Fatalf("批量导入后已取消任务 status = %s", task.Status)
	}
	// List filter: status=cancelled only returns cancelled tasks.
	req = httptest.NewRequest(http.MethodGet, "/api/admin/import/tasks?status=cancelled", nil)
	rec = httptestRecord(a.handleListImportTasks, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("按已取消筛选失败: %d %s", rec.Code, rec.Body.String())
	}
	var page TaskPage
	mustUnmarshal(t, rec.Body.Bytes(), &page)
	if page.Total < 1 {
		t.Fatalf("已取消筛选应至少 1 条，实际 %+v", page)
	}
	for _, it := range page.Items {
		if it.Status != taskCancelled {
			t.Fatalf("已取消筛选混入了 %s 任务 #%d", it.Status, it.ID)
		}
	}
	if page.Counts[taskCancelled] < 1 {
		t.Fatalf("counts 缺少 cancelled：%v", page.Counts)
	}
	// Retry is the way back: with kept rows it restores to ready (same items),
	// it does not discard them and re-run recognition.
	rec = call(a.handleRetryImportTask, http.MethodPost, "/api/admin/import/tasks/"+itoa(readyID)+"/retry")
	if rec.Code != http.StatusOK {
		t.Fatalf("重新识别已取消任务失败: %d %s", rec.Code, rec.Body.String())
	}
	var restored struct {
		Started  bool `json:"started"`
		Restored bool `json:"restored"`
	}
	mustUnmarshal(t, rec.Body.Bytes(), &restored)
	if !restored.Started || !restored.Restored {
		t.Fatalf("重认已取消任务应恢复已有结果，实际 %+v", restored)
	}
	if task, _ := a.loadTask(readyID); task.Status != taskReady {
		t.Fatalf("重认后 status = %s, want ready", task.Status)
	} else if len(task.Items) != 1 || task.Items[0].Title != "取消测试" {
		t.Fatalf("重认不应丢弃已有识别结果，items = %+v", task.Items)
	}
	// A cancelled task with no rows has nothing to restore: retry re-runs
	// recognition instead of restoring an empty ready task.
	emptyID := insertTaskEmpty(taskCancelled)
	rec = call(a.handleRetryImportTask, http.MethodPost, "/api/admin/import/tasks/"+itoa(emptyID)+"/retry")
	if rec.Code != http.StatusOK {
		t.Fatalf("重新识别空结果已取消任务失败: %d %s", rec.Code, rec.Body.String())
	}
	if task, _ := a.loadTask(emptyID); task.Status == taskCancelled {
		t.Fatalf("重新识别后任务仍是已取消")
	}
	// An imported task cannot be cancelled.
	importedID := insertTask(taskImported)
	rec = call(a.handleCancelImportTask, http.MethodPost, "/api/admin/import/tasks/"+itoa(importedID)+"/cancel")
	if rec.Code != http.StatusConflict {
		t.Fatalf("取消已导入任务应 409，实际 %d %s", rec.Code, rec.Body.String())
	}
	// A running task cannot be cancelled either.
	runningID := insertTask(taskRunning)
	rec = call(a.handleCancelImportTask, http.MethodPost, "/api/admin/import/tasks/"+itoa(runningID)+"/cancel")
	if rec.Code != http.StatusConflict {
		t.Fatalf("取消识别中任务应 409，实际 %d %s", rec.Code, rec.Body.String())
	}
}

// The task center must expose the dispatch dialog, row-level 导入 and the bulk bar.
func TestAdminConsoleTasksToolbar(t *testing.T) {
	a := newTestApp(t)
	a.auth = NewAuth("test-secret-toolbar")
	var username string
	var tv int
	if err := a.db.sql.QueryRow(`SELECT "Username","TokenVersion" FROM "Users" ORDER BY "Id" LIMIT 1`).Scan(&username, &tv); err != nil {
		t.Fatalf("读取用户名失败: %v", err)
	}
	token := a.auth.IssueToken(&User{ID: 1, Username: username, Role: RoleSuperAdmin, TokenVersion: tv})
	req := httptest.NewRequest(http.MethodGet, "/console?view=tasks", nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: token})
	rec := httptest.NewRecorder()
	a.handleConsole(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	html := rec.Body.String()
	for _, want := range []string{"下发导入任务", "taskNewModal", "taskNewLib", "taskBulkBar", "批量导入"} {
		if !strings.Contains(html, want) {
			t.Errorf("页面缺少 %q", want)
		}
	}
	// The dispatch dialog defaults to the default library.
	var defID int
	if err := a.db.sql.QueryRow(`SELECT "Id" FROM "PublishLibraries" ORDER BY "SortOrder","Id" LIMIT 1`).Scan(&defID); err != nil {
		t.Fatalf("读取默认库失败: %v", err)
	}
	if !strings.Contains(html, `data-default-lib="`+itoa(defID)+`"`) {
		t.Errorf("下发弹窗未指向默认发布库 #%d", defID)
	}
}

// insertTestTask inserts an ImportTasks row directly (no background recognition),
// so list tests can cover every status deterministically.
func insertTestTask(t *testing.T, a *App, libID int, status, text, itemsJSON, message string) int {
	t.Helper()
	now := isoTime(time.Now())
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "ImportTasks"
		("LibraryId","Text","Status","ItemCount","DoneCount","ItemsJson","Message","CreatedAt","UpdatedAt")
		VALUES (?,?,?,?,?,?,?,?,?)`),
		libID, text, status, 1, 1, itemsJSON, message, now, now)
	if err != nil {
		t.Fatalf("插入测试任务失败: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("读取任务 Id 失败: %v", err)
	}
	return int(id)
}

func listTasks(t *testing.T, a *App, query string) TaskPage {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/admin/import/tasks"+query, nil)
	rec := httptestRecord(a.handleListImportTasks, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d: %s", query, rec.Code, rec.Body.String())
	}
	var page TaskPage
	mustUnmarshal(t, rec.Body.Bytes(), &page)
	return page
}

func TestListImportTasksPagingFiltering(t *testing.T) {
	a := newTestApp(t)
	var libID int
	if err := a.db.sql.QueryRow(`SELECT "Id" FROM "PublishLibraries" ORDER BY "Id" LIMIT 1`).Scan(&libID); err != nil {
		t.Fatalf("读取默认发布库失败: %v", err)
	}
	// 25 tasks across all four statuses; titles carry a searchable marker.
	statuses := []string{}
	for i := 0; i < 10; i++ {
		statuses = append(statuses, taskReady)
	}
	for i := 0; i < 5; i++ {
		statuses = append(statuses, taskRunning)
	}
	for i := 0; i < 5; i++ {
		statuses = append(statuses, taskFailed)
	}
	for i := 0; i < 5; i++ {
		statuses = append(statuses, taskImported)
	}
	for i, st := range statuses {
		n := itoa(i + 1)
		items := `[{"url":"https://example.com/task-` + n + `","title":"任务标题` + n + `"}]`
		insertTestTask(t, a, libID, st, "https://example.com/task-"+n, items, "消息"+n)
	}

	// Default page: 20 rows of 25, global counts.
	p := listTasks(t, a, "")
	if p.Total != 25 || p.Page != 1 || p.PageSize != 20 || len(p.Items) != 20 {
		t.Fatalf("默认页异常: total=%d page=%d size=%d rows=%d", p.Total, p.Page, p.PageSize, len(p.Items))
	}
	for k, v := range map[string]int{"total": 25, taskReady: 10, taskRunning: 5, taskFailed: 5, taskImported: 5} {
		if p.Counts[k] != v {
			t.Errorf("counts[%s] = %d, want %d", k, p.Counts[k], v)
		}
	}
	// Newest first: the last seeded task is first.
	if p.Items[0].Text != "https://example.com/task-25" {
		t.Errorf("首行 = %q, want task-25 (倒序)", p.Items[0].Text)
	}

	// Page 2 holds the remaining 5; an out-of-range page clamps to it.
	p2 := listTasks(t, a, "?page=2")
	if p2.Page != 2 || len(p2.Items) != 5 {
		t.Errorf("第 2 页: page=%d rows=%d, want 2/5", p2.Page, len(p2.Items))
	}
	p99 := listTasks(t, a, "?page=99")
	if p99.Page != 2 || len(p99.Items) != 5 {
		t.Errorf("超范围页: page=%d rows=%d, want 2/5", p99.Page, len(p99.Items))
	}

	// pageSize clamps to the 100 cap.
	pBig := listTasks(t, a, "?pageSize=200")
	if pBig.PageSize != 100 || len(pBig.Items) != 25 {
		t.Errorf("pageSize=200: size=%d rows=%d, want 100/25", pBig.PageSize, len(pBig.Items))
	}

	// Status filter: only failed rows, counts stay global.
	pf := listTasks(t, a, "?status=failed")
	if pf.Total != 5 || len(pf.Items) != 5 {
		t.Errorf("failed 筛选: total=%d rows=%d, want 5/5", pf.Total, len(pf.Items))
	}
	for _, it := range pf.Items {
		if it.Status != taskFailed {
			t.Errorf("筛选出非 failed 行: %s", it.Status)
		}
	}
	if pf.Counts["total"] != 25 {
		t.Errorf("筛选后 counts.total = %d, want 25 (全局计数)", pf.Counts["total"])
	}

	// Unknown status is a 400, like the checks list.
	req := httptest.NewRequest(http.MethodGet, "/api/admin/import/tasks?status=bogus", nil)
	if rec := httptestRecord(a.handleListImportTasks, req); rec.Code != http.StatusBadRequest {
		t.Errorf("未知状态 status = %d, want 400", rec.Code)
	}

	// q searches the recognized rows and the pasted text.
	pq := listTasks(t, a, "?q=%E4%BB%BB%E5%8A%A1%E6%A0%87%E9%A2%983")
	if pq.Total != 1 || pq.Items[0].Text != "https://example.com/task-3" {
		t.Errorf("q=任务标题3: total=%d, want 1 (task-3)", pq.Total)
	}
	pq2 := listTasks(t, a, "?q=task-7")
	if pq2.Total != 1 {
		t.Errorf("q=task-7: total=%d, want 1", pq2.Total)
	}
	// LIKE wildcards in q are escaped, not patterns: no row contains "100%".
	pq3 := listTasks(t, a, "?q=100%25")
	if pq3.Total != 0 {
		t.Errorf("q=100%%: total=%d, want 0 (通配符应被转义)", pq3.Total)
	}
}

func TestApplyTaskDefaultLibrary(t *testing.T) {
	a := newTestApp(t)
	var lib1 int
	if err := a.db.sql.QueryRow(`SELECT "Id" FROM "PublishLibraries" ORDER BY "Id" LIMIT 1`).Scan(&lib1); err != nil {
		t.Fatalf("读取默认发布库失败: %v", err)
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries"
		("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","CreatedAt")
		VALUES (?,?,?,?,?,?,?)`),
		"第二库", "", 1, 1, 1, 0, isoTime(time.Now()))
	if err != nil {
		t.Fatalf("插入第二库失败: %v", err)
	}
	lib2id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("读取第二库 Id 失败: %v", err)
	}
	lib2 := int(lib2id)

	ready := insertTestTask(t, a, lib1, taskReady, "https://example.com/ready", `[]`, "识别完成")
	running := insertTestTask(t, a, lib1, taskRunning, "https://example.com/running", `[]`, "识别中…")
	failed := insertTestTask(t, a, lib1, taskFailed, "https://example.com/failed", `[]`, "没有可识别的链接")
	imported := insertTestTask(t, a, lib1, taskImported, "https://example.com/imported", `[]`, "已导入 1 条")
	overridden := insertTestTask(t, a, lib1, taskReady, "https://example.com/overridden", `[]`, "识别完成")

	// Point everything at lib2 except the explicitly overridden row.
	req := httptestNewJSON(t, http.MethodPost, "/api/admin/import/tasks/apply-default-library",
		`{"libraryId":`+itoa(lib2)+`,"excludeIds":[`+itoa(overridden)+`]}`)
	rec := httptestRecord(a.handleApplyTaskDefaultLibrary, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("apply-default-library status = %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Updated   int `json:"updated"`
		LibraryID int `json:"libraryId"`
	}
	mustUnmarshal(t, rec.Body.Bytes(), &out)
	if out.Updated != 3 || out.LibraryID != lib2 {
		t.Fatalf("结果异常: %+v, want updated=3 libraryId=%d", out, lib2)
	}
	for id, want := range map[int]int{ready: lib2, running: lib2, failed: lib2, imported: lib1, overridden: lib1} {
		task, err := a.loadTask(id)
		if err != nil {
			t.Fatalf("读取任务 #%d 失败: %v", id, err)
		}
		if task.LibraryID != want {
			t.Errorf("任务 #%d libraryId = %d, want %d", id, task.LibraryID, want)
		}
	}

	// Unknown library and missing libraryId are both 400.
	for _, body := range []string{`{"libraryId":99999}`, `{"libraryId":0}`, `{}`} {
		req = httptestNewJSON(t, http.MethodPost, "/api/admin/import/tasks/apply-default-library", body)
		if rec := httptestRecord(a.handleApplyTaskDefaultLibrary, req); rec.Code != http.StatusBadRequest {
			t.Errorf("body %s status = %d, want 400", body, rec.Code)
		}
	}
}

// seedReadyImportTask inserts a ready recognition task with two rows.
func seedReadyImportTask(t *testing.T, a *App) (*ImportTaskDto, int, []TaskItem) {
	t.Helper()
	var libID int
	if err := a.db.sql.QueryRow(`SELECT "Id" FROM "PublishLibraries" ORDER BY "Id" LIMIT 1`).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	items := []TaskItem{
		{URL: "https://example.com/import-a", Title: "A", LinkType: "普通网址", GroupName: "未分类", Tags: []string{}, SubLinks: []string{}},
		{URL: "https://example.com/import-b", Title: "B", LinkType: "普通网址", GroupName: "未分类", Tags: []string{}, SubLinks: []string{}},
	}
	now := isoTime(time.Now())
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "ImportTasks"
		("LibraryId","Text","Status","ItemCount","DoneCount","ItemsJson","Message","CreatedAt","UpdatedAt")
		VALUES (?,?,?,?,?,?,?,?,?)`),
		libID, "https://example.com/import-a\nhttps://example.com/import-b", taskReady,
		len(items), len(items), encodeTaskItems(items), "", now, now)
	if err != nil {
		t.Fatal(err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	task, err := a.loadTask(int(id64))
	if err != nil {
		t.Fatal(err)
	}
	return task, libID, items
}

// Two concurrent imports of one task: exactly one claims it and writes the
// links; the other is refused before writing anything.
func TestImportTaskConcurrentDoubleImport(t *testing.T) {
	a := newTestApp(t)
	task, libID, items := seedReadyImportTask(t, a)
	start := make(chan struct{})
	type outcome struct {
		imported int
		err      error
	}
	results := make(chan outcome, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			imp, _, _, _, _, _, _, _, err := a.importTaskRows(task, libID, items)
			results <- outcome{imp, err}
		}()
	}
	close(start)
	successes, refused := 0, 0
	for i := 0; i < 2; i++ {
		o := <-results
		if o.err == nil {
			successes++
			if o.imported != 2 {
				t.Errorf("成功导入 imported=%d, want 2", o.imported)
			}
		} else if errors.Is(o.err, errTaskStateChanged) {
			refused++
		} else {
			t.Errorf("并发导入 err=%v, want nil 或 errTaskStateChanged", o.err)
		}
	}
	if successes != 1 || refused != 1 {
		t.Fatalf("successes=%d refused=%d, want 1/1", successes, refused)
	}
	var links int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links"`).Scan(&links); err != nil || links != 2 {
		t.Fatalf("links=%d err=%v, want 2（不得重复入链）", links, err)
	}
	after, _ := a.loadTask(task.ID)
	if after.Status != taskImported {
		t.Fatalf("status=%q, want imported", after.Status)
	}
}

// Cancel racing import: whichever wins, a cancelled task must never have
// its links written, and an imported task must not end up cancelled.
func TestImportTaskCancelRaceInvariant(t *testing.T) {
	a := newTestApp(t)
	task, libID, items := seedReadyImportTask(t, a)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, _, _, _, _, _, _, _, _ = a.importTaskRows(task, libID, items)
	}()
	go func() {
		defer wg.Done()
		<-start
		req := httptestNewJSON(t, http.MethodPost, "/api/admin/import/tasks/"+itoa(task.ID)+"/cancel", "")
		req.SetPathValue("id", itoa(task.ID))
		httptestRecord(a.handleCancelImportTask, req)
	}()
	close(start)
	wg.Wait()
	after, _ := a.loadTask(task.ID)
	var links int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links"`).Scan(&links); err != nil {
		t.Fatal(err)
	}
	switch after.Status {
	case taskImported:
		if links != 2 {
			t.Fatalf("导入获胜但 links=%d, want 2", links)
		}
	case taskCancelled:
		if links != 0 {
			t.Fatalf("取消获胜但 links=%d, want 0（取消后不得入链）", links)
		}
	default:
		t.Fatalf("竞态后 status=%q, want imported 或 cancelled", after.Status)
	}
}

// Concurrent creates get distinct ids, each matching its own row (the
// MAX(Id) fallback could hand back another task's id on Postgres).
func TestCreateImportTaskConcurrentDistinctIDs(t *testing.T) {
	withPageMetaStub(t, `<html><head><title>示例</title></head></html>`)
	a := newTestApp(t)
	var libID int
	if err := a.db.sql.QueryRow(`SELECT "Id" FROM "PublishLibraries" ORDER BY "Id" LIMIT 1`).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	const n = 8
	start := make(chan struct{})
	created := make(chan *ImportTaskDto, n)
	for i := 0; i < n; i++ {
		i := i
		go func() {
			<-start
			url := "https://example.com/create-" + itoa(i)
			created <- a.createTask(url, libID, []string{url})
		}()
	}
	close(start)
	seen := map[int]bool{}
	for i := 0; i < n; i++ {
		task := <-created
		if task == nil || task.ID <= 0 {
			t.Fatalf("创建任务失败：%+v", task)
		}
		if seen[task.ID] {
			t.Fatalf("并发创建拿到重复 id %d", task.ID)
		}
		seen[task.ID] = true
		stored, err := a.loadTask(task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.Text != task.Text {
			t.Fatalf("任务 #%d 文本 = %q, want 自己提交的 %q", task.ID, stored.Text, task.Text)
		}
	}
}
