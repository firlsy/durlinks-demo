package main

import (
	"net/http/httptest"
	"testing"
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
	q := parseLinkQuery(r)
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
