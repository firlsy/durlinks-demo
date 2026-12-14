package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 编辑弹窗按 id 取单条：?id=xx 必须精确命中该条，
// 修复前 parseLinkQuery 不解析 id，永远返回列表第一条（编辑框张冠李戴）。
func TestParseLinkQueryByID(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for i := 0; i < 3; i++ {
		id, err := a.insertLink(tx, &Link{
			SortOrder: i, LinkType: "普通网址", GroupName: "未分类",
			Title: "第" + itoa(i) + "条", URL: "https://example.com/" + itoa(i), LibraryID: libID,
		})
		if err != nil {
			t.Fatalf("插入测试链接失败: %v", err)
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	target := ids[len(ids)-1]
	r := httptest.NewRequest("GET", "/api/admin/links?page=1&pageSize=1&id="+itoa(target), nil)
	q, err := parseLinkQuery(r)
	if err != nil {
		t.Fatalf("parseLinkQuery 返回错误: %v", err)
	}
	if q.ID != target {
		t.Fatalf("parseLinkQuery 未解析 id：got %d, want %d", q.ID, target)
	}
	items, _, err := a.db.queryLinks(q, false)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("按 id 查询应返回 1 条，实际 %d 条", len(items))
	}
	if items[0].ID != target {
		t.Fatalf("按 id 查询命中了别的链接：got %d, want %d", items[0].ID, target)
	}
}

// P3-1 (global review 2026-12-10): dedup groups by the FIRST URL — two
// rows whose first line is the same URL are duplicates even if the second
// row carries extra lines.
func TestDedupeGroupsByFirstURL(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.insertLink(tx, &Link{SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "单行", URL: "https://example.com/a", LibraryID: libID}); err != nil {
		t.Fatalf("插入单行链接失败: %v", err)
	}
	if _, err := a.insertLink(tx, &Link{SortOrder: 2, LinkType: "普通网址", GroupName: "未分类",
		Title: "多行", URL: "https://example.com/a\nhttps://example.com/b", LibraryID: libID}); err != nil {
		t.Fatalf("插入多行链接失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	body := `{"scope":"all","dryRun":true}`
	rec := httptest.NewRecorder()
	a.handleDedupe(rec, httptest.NewRequest("POST", "/api/admin/links/dedupe", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("去重状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var out DedupeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("去重响应解析失败：%v %s", err, rec.Body.String())
	}
	if out.Groups != 1 || out.Duplicates != 1 {
		t.Errorf("去重 groups=%d duplicates=%d, want 1/1（首行相同应识别为一组重复）", out.Groups, out.Duplicates)
	}
}

// P3-3 (global review 2026-12-10): moving a mixed selection must not
// re-sort rows that are already in the target library — only the rows
// actually moving get a new SortOrder, and moved counts only them.
func TestMoveSkipsRowsAlreadyInTarget(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"第二库", "", a.db.BoolValue(true), a.db.BoolValue(true), 2, a.db.BoolValue(false), isoTime(time.Now()))
	if err != nil {
		t.Fatalf("新建第二发布库失败：%v", err)
	}
	lib2, _ := res.LastInsertId()

	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	inTarget, err := a.insertLink(tx, &Link{SortOrder: 5, LinkType: "普通网址", GroupName: "未分类",
		Title: "已在目标库", URL: "https://example.com/in-target", LibraryID: libID})
	if err != nil {
		t.Fatalf("插入目标库内链接失败: %v", err)
	}
	other, err := a.insertLink(tx, &Link{SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "在别库", URL: "https://example.com/other", LibraryID: func() *int { v := int(lib2); return &v }()})
	if err != nil {
		t.Fatalf("插入别库链接失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]any{"ids": []int{inTarget, other}, "targetLibraryId": *libID})
	rec := httptest.NewRecorder()
	a.handleMoveLinks(rec, httptest.NewRequest("POST", "/api/admin/links/move", strings.NewReader(string(body))))
	if rec.Code != http.StatusOK {
		t.Fatalf("移动状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Moved int `json:"moved"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("移动响应解析失败：%v %s", err, rec.Body.String())
	}
	if out.Moved != 1 {
		t.Errorf("moved=%d, want 1（只移动了别库那条）", out.Moved)
	}
	var order int
	var lib int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "SortOrder", "LibraryId" FROM "Links" WHERE "Id" = ?`), inTarget).Scan(&order, &lib); err != nil {
		t.Fatal(err)
	}
	if order != 5 {
		t.Errorf("已在目标库的行 SortOrder=%d, want 5（不应被重排到末尾）", order)
	}
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "LibraryId" FROM "Links" WHERE "Id" = ?`), other).Scan(&lib); err != nil {
		t.Fatal(err)
	}
	if lib != *libID {
		t.Errorf("别库的行移动后 LibraryId=%d, want %d", lib, *libID)
	}
}
