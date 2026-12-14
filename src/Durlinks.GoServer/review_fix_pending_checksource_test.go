package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Guard: no schema-stage index may reference a column that migrate() adds.
// Init runs schemaStatements() before migrate(), so on a legacy database
// (whose table predates the column) such an index fails startup outright
// on PostgreSQL — the 2026-12-11 IsStarred crash-loop, and the same bug
// class in IX_Links_LibraryId. The migrate-added column list is derived
// from db_migrate.go source so new columns are covered automatically.
func TestSchemaIndexesAvoidMigrateAddedColumns(t *testing.T) {
	src, err := os.ReadFile("db_migrate.go")
	if err != nil {
		t.Fatal(err)
	}
	addCol := regexp.MustCompile(`ALTER TABLE "(\w+)" ADD COLUMN "(\w+)"`)
	migrateCols := map[string]bool{}
	for _, m := range addCol.FindAllStringSubmatch(string(src), -1) {
		migrateCols[m[1]+"."+m[2]] = true
	}
	if !migrateCols["Links.LibraryId"] {
		t.Fatal("解析 db_migrate.go 未找到 Links.LibraryId，守卫失效")
	}
	idxRe := regexp.MustCompile(`CREATE (?:UNIQUE )?INDEX IF NOT EXISTS "[^"]+" ON "(\w+)" \(([^)]+)\)`)
	colRe := regexp.MustCompile(`"(\w+)"`)
	for _, pg := range []bool{false, true} {
		for _, stmt := range (&DB{pg: pg}).schemaStatements() {
			m := idxRe.FindStringSubmatch(stmt)
			if m == nil {
				continue
			}
			for _, c := range colRe.FindAllStringSubmatch(m[2], -1) {
				if migrateCols[m[1]+"."+c[1]] {
					t.Errorf("pg=%v schemaStatements 索引引用了 migrate 才加的列 %s.%s: %s", pg, m[1], c[1], stmt)
				}
			}
		}
	}
}

func insertPendingLink(t *testing.T, a *App, title, url string, libID int) int {
	t.Helper()
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: title,
		URL: url, LibraryID: &libID, IsHidden: true, SubmissionState: SubmissionPending,
	})
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return id
}

func secondLibrary(t *testing.T, a *App) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"目标库", "", a.db.BoolValue(true), a.db.BoolValue(true), 99, a.db.BoolValue(false), isoTime(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

// Pending submissions must not be moved or copied (copy would create a
// visible link bypassing review); they are skipped and reported.
func TestMoveCopySkipPendingSubmissions(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	target := secondLibrary(t, a)
	normal := testLink(t, a, "正常", "https://example.com/normal", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), *libID, normal); err != nil {
		t.Fatal(err)
	}
	pending := insertPendingLink(t, a, "待审核", "https://example.com/pending", *libID)

	post := func(handler func(http.ResponseWriter, *http.Request), path string, ids []int) (int, map[string]any) {
		body, _ := json.Marshal(map[string]any{"ids": ids, "targetLibraryId": target})
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest("POST", path, strings.NewReader(string(body))))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	libOf := func(id int) int {
		var lib int
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "LibraryId" FROM "Links" WHERE "Id" = ?`), id).Scan(&lib); err != nil {
			t.Fatal(err)
		}
		return lib
	}

	code, out := post(a.handleMoveLinks, "/api/admin/links/move", []int{normal, pending})
	if code != http.StatusOK || out["moved"] != float64(1) || out["skippedPending"] != float64(1) {
		t.Fatalf("move = %d %+v, want 200 moved=1 skippedPending=1", code, out)
	}
	if libOf(pending) != *libID {
		t.Errorf("待审核链接被移动了: LibraryId=%d want %d", libOf(pending), *libID)
	}
	if libOf(normal) != target {
		t.Errorf("正常链接未移动: LibraryId=%d want %d", libOf(normal), target)
	}

	code, out = post(a.handleCopyLinks, "/api/admin/links/copy", []int{normal, pending})
	if code != http.StatusOK || out["copied"] != float64(1) || out["skippedPending"] != float64(1) {
		t.Fatalf("copy = %d %+v, want 200 copied=1 skippedPending=1", code, out)
	}
	var copies int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "Title" = '待审核' AND "IsDeleted" = ` + a.db.False())).Scan(&copies); err != nil {
		t.Fatal(err)
	}
	if copies != 1 {
		t.Errorf("待审核链接被复制出 %d 份, want 只有原行 1 份", copies)
	}

	// All-pending selection reports skippedPending instead of a bare error.
	code, out = post(a.handleMoveLinks, "/api/admin/links/move", []int{pending})
	if code != http.StatusOK || out["moved"] != float64(0) || out["skippedPending"] != float64(1) {
		t.Fatalf("all-pending move = %d %+v, want 200 moved=0 skippedPending=1", code, out)
	}
	code, out = post(a.handleCopyLinks, "/api/admin/links/copy", []int{pending})
	if code != http.StatusOK || out["copied"] != float64(0) || out["skippedPending"] != float64(1) {
		t.Fatalf("all-pending copy = %d %+v, want 200 copied=0 skippedPending=1", code, out)
	}
}

// Editing a pending submission must not change its library; naming the
// current library (review edit form) stays allowed.
func TestEditPendingCannotChangeLibrary(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	target := secondLibrary(t, a)
	pending := insertPendingLink(t, a, "待审核", "https://example.com/pending-edit", *libID)

	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("PUT", "/api/admin/links/"+strconv.Itoa(pending), strings.NewReader(body))
		req.SetPathValue("id", strconv.Itoa(pending))
		rec := httptest.NewRecorder()
		a.handleUpdateLink(rec, req)
		return rec
	}
	if rec := put(`{"libraryId":` + strconv.Itoa(target) + `}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("待审核改库应 400, got %d %s", rec.Code, rec.Body.String())
	}
	var lib int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "LibraryId" FROM "Links" WHERE "Id" = ?`), pending).Scan(&lib); err != nil {
		t.Fatal(err)
	}
	if lib != *libID {
		t.Errorf("待审核链接归属库被改: %d want %d", lib, *libID)
	}
	if rec := put(`{"libraryId":` + strconv.Itoa(*libID) + `,"title":"改名"}`); rec.Code != http.StatusOK {
		t.Fatalf("待审核同库编辑应 200, got %d %s", rec.Code, rec.Body.String())
	}
}

// Clearing probe state must clear CheckSource too: edit-URL, grey-link
// replace, and batch approval.
func TestClearCheckStateAlsoClearsCheckSource(t *testing.T) {
	a := newTestApp(t)
	sourceOf := func(id int) string {
		var src, status string
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckStatus", "CheckSource" FROM "Links" WHERE "Id" = ?`), id).Scan(&status, &src); err != nil {
			t.Fatal(err)
		}
		if status != "" {
			t.Errorf("链接 #%d CheckStatus=%q, want 已清空", id, status)
		}
		return src
	}
	dirty := func(id int) {
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckStatus" = 'broken', "CheckSource" = 'browser' WHERE "Id" = ?`), id); err != nil {
			t.Fatal(err)
		}
	}

	// Edit URL.
	id := testLink(t, a, "改址", "https://example.com/before", "", nil)
	dirty(id)
	req := httptest.NewRequest("PUT", "/api/admin/links/"+strconv.Itoa(id), strings.NewReader(`{"url":"https://example.com/after"}`))
	req.SetPathValue("id", strconv.Itoa(id))
	rec := httptest.NewRecorder()
	a.handleUpdateLink(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("改址失败: %d %s", rec.Code, rec.Body.String())
	}
	if src := sourceOf(id); src != "" {
		t.Errorf("改址后 CheckSource=%q, want 已清空", src)
	}

	// Grey-link replace (auto-hidden row overwritten in place).
	grey := testLink(t, a, "灰链", "https://example.com/grey", "", nil)
	failLinkNTimes(t, a, grey, 3)
	dirty(grey)
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.replaceLinkRow(tx, grey, replaceLinkInput{
		LinkType: "普通网址", GroupName: "未分类", Title: "灰链新", URL: "https://example.com/grey",
	}); err != nil {
		tx.Rollback()
		t.Fatalf("灰链替换失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if src := sourceOf(grey); src != "" {
		t.Errorf("灰链替换后 CheckSource=%q, want 已清空", src)
	}

	// Batch approval.
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	sid := seedTestBatch(t, a, *libID, "203.0.113.30", "批量通过", "https://batch-approve.example.com/")
	var pendingID int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "SubmissionId" = ?`), sid).Scan(&pendingID); err != nil {
		t.Fatal(err)
	}
	dirty(pendingID)
	if _, _, err := a.decideSubmissionBatch(sid, true, nil); err != nil {
		t.Fatalf("批量通过失败: %v", err)
	}
	if src := sourceOf(pendingID); src != "" {
		t.Errorf("批量通过后 CheckSource=%q, want 已清空", src)
	}
}
