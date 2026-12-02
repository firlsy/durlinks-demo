package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	for _, want := range []string{"任务中心", "识别任务", "taskList", "taskLibSource", "提交识别任务", "linkFootTask"} {
		if !strings.Contains(html, want) {
			t.Errorf("页面缺少 %q", want)
		}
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
