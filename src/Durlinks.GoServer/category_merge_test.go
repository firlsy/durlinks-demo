package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// seedLink inserts a link row directly (bypassing the HTTP layer) and returns its id.
func seedLink(t *testing.T, a *App, group, platform, title, url string) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links" ("SortOrder","LinkType","GroupName","Title","Url","Platform","ImportSource","IsHidden","IsDeleted","LibraryId","CreatedAt")
		VALUES (1,'普通网址',?,?,?,?, '0',0,0,1,'2026-01-01T00:00:00Z')`), group, title, url, platform)
	if err != nil {
		t.Fatalf("插入链接失败: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("取链接 id 失败: %v", err)
	}
	return int(id)
}

func seedDict(t *testing.T, a *App, table, name string) {
	t.Helper()
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "`+table+`" ("Name") VALUES (?)`), name); err != nil {
		t.Fatalf("插入 %s %q 失败: %v", table, name, err)
	}
}

func seedTag(t *testing.T, a *App, name string) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Tags" ("Name") VALUES (?)`), name)
	if err != nil {
		t.Fatalf("插入标签 %q 失败: %v", name, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("取标签 id 失败: %v", err)
	}
	return int(id)
}

func linkTag(t *testing.T, a *App, linkID, tagID int) {
	t.Helper()
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "LinkTags" ("LinkId","TagId") VALUES (?,?)`), linkID, tagID); err != nil {
		t.Fatalf("关联标签失败: %v", err)
	}
}

func linkGroup(t *testing.T, a *App, id int) string {
	t.Helper()
	var v string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "GroupName" FROM "Links" WHERE "Id" = ?`), id).Scan(&v); err != nil {
		t.Fatalf("读链接分组失败: %v", err)
	}
	return v
}

func countRows(t *testing.T, a *App, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := a.db.sql.QueryRow(a.db.Rebind(sql), args...).Scan(&n); err != nil {
		t.Fatalf("计数失败 (%s): %v", sql, err)
	}
	return n
}

// TestPickCaseKeeper covers the keeper rule: uppercase first letter wins; ties
// (or no uppercase first letter) go to the most-used entry; still tied, the
// smallest Id wins.
func TestPickCaseKeeper(t *testing.T) {
	tests := []struct {
		name    string
		members []dictEntry
		counts  map[string]int
		want    string
	}{
		{"uppercase first letter wins over higher count",
			[]dictEntry{{id: 1, name: "Web"}, {id: 2, name: "web"}},
			map[string]int{"Web": 1, "web": 100}, "Web"},
		{"no uppercase: most used wins",
			[]dictEntry{{id: 1, name: "web"}, {id: 2, name: "wEb"}},
			map[string]int{"web": 3, "wEb": 5}, "wEb"},
		{"tie on count: smallest id wins",
			[]dictEntry{{id: 2, name: "web"}, {id: 1, name: "wEb"}},
			map[string]int{"web": 3, "wEb": 3}, "wEb"},
		{"uppercase tie: most used among uppercase wins",
			[]dictEntry{{id: 1, name: "Web"}, {id: 2, name: "WEB"}},
			map[string]int{"Web": 2, "WEB": 5}, "WEB"},
		{"single member",
			[]dictEntry{{id: 7, name: "only"}},
			map[string]int{"only": 0}, "only"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := pickCaseKeeper(tc.members, tc.counts); got.name != tc.want {
				t.Errorf("pickCaseKeeper() = %q, want %q", got.name, tc.want)
			}
		})
	}
}

func TestMergeMultiValueKeepsTargetOnce(t *testing.T) {
	a := newTestApp(t)
	both := seedLink(t, a, "Unix,Web", "", "both", "https://example.com/both")
	only := seedLink(t, a, "Unix", "", "only", "https://example.com/only")
	ordered := seedLink(t, a, "Mac,Unix", "", "ordered", "https://example.com/ordered")
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	moved, err := a.mergeMultiValue(tx, "GroupName", "Unix", "Web")
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if moved != 3 {
		_ = tx.Rollback()
		t.Fatalf("moved = %d, want 3", moved)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := linkGroup(t, a, both); got != "Web" {
		t.Errorf("both: GroupName = %q, want %q", got, "Web")
	}
	if got := linkGroup(t, a, only); got != "Web" {
		t.Errorf("only: GroupName = %q, want %q", got, "Web")
	}
	// In-place replacement keeps the other values and their order.
	if got := linkGroup(t, a, ordered); got != "Mac,Web" {
		t.Errorf("ordered: GroupName = %q, want %q", got, "Mac,Web")
	}
}

func TestMergeTagSkipsExistingAssociation(t *testing.T) {
	a := newTestApp(t)
	aiID := seedTag(t, a, "AI")
	aiLowerID := seedTag(t, a, "ai")
	link := seedLink(t, a, "", "", "t", "https://example.com/x")
	linkTag(t, a, link, aiID)
	linkTag(t, a, link, aiLowerID)
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	moved, err := a.mergeTag(tx, "ai", "AI")
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if moved != 1 {
		_ = tx.Rollback()
		t.Fatalf("moved = %d, want 1", moved)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "LinkTags" WHERE "LinkId" = ?`, link); n != 1 {
		t.Errorf("关联数 = %d, want 1", n)
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "LinkTags" WHERE "LinkId" = ? AND "TagId" = ?`, link, aiID); n != 1 {
		t.Errorf("AI 关联数 = %d, want 1", n)
	}
	// mergeTag only moves associations; deleting the dictionary row is mergeCategoryTx's job.
	if !dictHas(t, a, "Tags", "ai") {
		t.Error("mergeTag 不应删除字典行")
	}
}

// mergeCategoryTx runs inside the caller's transaction: if a later step fails,
// rolling back must undo the earlier merges too.
func TestMergeCategoryTxAtomicRollback(t *testing.T) {
	a := newTestApp(t)
	for _, g := range []string{"Web", "Unix", "Mac"} {
		seedDict(t, a, "Groups", g)
	}
	u1 := seedLink(t, a, "Unix", "", "u1", "https://example.com/u1")
	u2 := seedLink(t, a, "Unix", "", "u2", "https://example.com/u2")
	m1 := seedLink(t, a, "Mac", "", "m1", "https://example.com/m1")
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	moved, err := a.mergeCategoryTx(tx, "group", "Unix", "Web")
	if err != nil || moved != 2 {
		_ = tx.Rollback()
		t.Fatalf("first merge: moved=%d err=%v", moved, err)
	}
	// A bogus kind fails the dictionary DELETE (empty table name): the whole
	// batch must roll back, not just the failing step.
	if _, err := a.mergeCategoryTx(tx, "bogus", "Mac", "Web"); err == nil {
		_ = tx.Rollback()
		t.Fatal("bogus kind 应当失败")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if !dictHas(t, a, "Groups", "Unix") || !dictHas(t, a, "Groups", "Mac") {
		t.Error("回滚后字典项应保留")
	}
	if got := linkGroup(t, a, u1); got != "Unix" {
		t.Errorf("回滚后 u1 分组 = %q, want Unix", got)
	}
	if got := linkGroup(t, a, u2); got != "Unix" {
		t.Errorf("回滚后 u2 分组 = %q, want Unix", got)
	}
	if got := linkGroup(t, a, m1); got != "Mac" {
		t.Errorf("回滚后 m1 分组 = %q, want Mac", got)
	}
}

func seedMergeGroups(t *testing.T) *App {
	t.Helper()
	a := newTestApp(t)
	for _, g := range []string{"Web", "Unix", "Mac"} {
		seedDict(t, a, "Groups", g)
	}
	seedLink(t, a, "Unix", "", "u1", "https://example.com/u1")
	seedLink(t, a, "Unix", "", "u2", "https://example.com/u2")
	seedLink(t, a, "Mac", "", "m1", "https://example.com/m1")
	seedLink(t, a, "Unix,Web", "", "both", "https://example.com/both")
	return a
}

func callMerge(t *testing.T, a *App, kind, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/admin/categories/"+kind+"/merge", strings.NewReader(body))
	req.SetPathValue("kind", kind)
	rec := httptest.NewRecorder()
	a.handleMergeCategory(rec, req)
	return rec
}

func TestHandleMergeCategory(t *testing.T) {
	t.Run("multi-source merges all and deletes sources", func(t *testing.T) {
		a := seedMergeGroups(t)
		rec := callMerge(t, a, "group", `{"to":"Web","sources":["Unix","Mac"]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("状态码 = %d: %s", rec.Code, rec.Body.String())
		}
		var out CategoryMergeResult
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("响应解析失败: %v", err)
		}
		if out.Moved != 4 {
			t.Errorf("Moved = %d, want 4", out.Moved)
		}
		if len(out.Details) != 2 {
			t.Fatalf("Details 长度 = %d, want 2", len(out.Details))
		}
		if dictHas(t, a, "Groups", "Unix") || dictHas(t, a, "Groups", "Mac") {
			t.Error("被合并项应已删除")
		}
		if !dictHas(t, a, "Groups", "Web") {
			t.Error("保留项应保留")
		}
		if n := countRows(t, a, `SELECT COUNT(*) FROM "Links" WHERE "GroupName" LIKE '%Unix%'`); n != 0 {
			t.Errorf("仍有 %d 条链接带 Unix", n)
		}
	})

	t.Run("legacy from is accepted as one source", func(t *testing.T) {
		a := seedMergeGroups(t)
		rec := callMerge(t, a, "group", `{"from":"Unix","to":"Web"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("状态码 = %d: %s", rec.Code, rec.Body.String())
		}
		var out CategoryMergeResult
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if out.Moved != 3 {
			t.Errorf("Moved = %d, want 3", out.Moved)
		}
	})

	t.Run("source equal to keeper is 400", func(t *testing.T) {
		a := seedMergeGroups(t)
		if rec := callMerge(t, a, "group", `{"to":"Web","sources":["Web"]}`); rec.Code != http.StatusBadRequest {
			t.Errorf("状态码 = %d, want 400", rec.Code)
		}
	})
	t.Run("duplicate sources is 400", func(t *testing.T) {
		a := seedMergeGroups(t)
		if rec := callMerge(t, a, "group", `{"to":"Web","sources":["Unix","Unix"]}`); rec.Code != http.StatusBadRequest {
			t.Errorf("状态码 = %d, want 400", rec.Code)
		}
	})
	t.Run("empty sources is 400", func(t *testing.T) {
		a := seedMergeGroups(t)
		if rec := callMerge(t, a, "group", `{"to":"Web","sources":[]}`); rec.Code != http.StatusBadRequest {
			t.Errorf("状态码 = %d, want 400", rec.Code)
		}
	})
	t.Run("more than 50 sources is 400", func(t *testing.T) {
		a := seedMergeGroups(t)
		names := make([]string, 0, 51)
		for i := 0; i < 51; i++ {
			names = append(names, fmt.Sprintf("s%02d", i))
		}
		body, _ := json.Marshal(map[string]any{"to": "Web", "sources": names})
		if rec := callMerge(t, a, "group", string(body)); rec.Code != http.StatusBadRequest {
			t.Errorf("状态码 = %d, want 400", rec.Code)
		}
	})
	t.Run("missing source is 404 and nothing changes", func(t *testing.T) {
		a := seedMergeGroups(t)
		if rec := callMerge(t, a, "group", `{"to":"Web","sources":["Nope"]}`); rec.Code != http.StatusNotFound {
			t.Errorf("状态码 = %d, want 404", rec.Code)
		}
		if !dictHas(t, a, "Groups", "Unix") {
			t.Error("404 时不应删除任何项")
		}
	})
	t.Run("missing keeper is 404", func(t *testing.T) {
		a := seedMergeGroups(t)
		if rec := callMerge(t, a, "group", `{"to":"Nope","sources":["Unix"]}`); rec.Code != http.StatusNotFound {
			t.Errorf("状态码 = %d, want 404", rec.Code)
		}
	})
}

func TestHandleMergeCaseDuplicates(t *testing.T) {
	a := newTestApp(t)
	webID := seedTag(t, a, "Web")
	webLowerID := seedTag(t, a, "web")
	webUpperID := seedTag(t, a, "WEB")
	seedTag(t, a, "AI")
	l1 := seedLink(t, a, "", "", "l1", "https://example.com/1")
	l2 := seedLink(t, a, "", "", "l2", "https://example.com/2")
	l3 := seedLink(t, a, "", "", "l3", "https://example.com/3")
	linkTag(t, a, l1, webID)
	linkTag(t, a, l2, webID)
	linkTag(t, a, l3, webID)
	linkTag(t, a, l1, webLowerID)
	req := httptest.NewRequest("POST", "/api/admin/categories/tag/merge-case-duplicates", nil)
	req.SetPathValue("kind", "tag")
	rec := httptest.NewRecorder()
	a.handleMergeCaseDuplicates(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var out CategoryCaseMergeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if out.MergedGroups != 1 {
		t.Errorf("MergedGroups = %d, want 1", out.MergedGroups)
	}
	if out.Moved != 1 {
		t.Errorf("Moved = %d, want 1", out.Moved)
	}
	if dictHas(t, a, "Tags", "web") || dictHas(t, a, "Tags", "WEB") {
		t.Error("重复项应已删除")
	}
	if !dictHas(t, a, "Tags", "Web") || !dictHas(t, a, "Tags", "AI") {
		t.Error("保留项与无关项应保留")
	}
	_ = webUpperID
}

// EqualFold-equal but ToLower-different names (long s ſ vs s) must still be
// merged by the second grouping pass.
func TestHandleMergeCaseDuplicatesFoldEdge(t *testing.T) {
	a := newTestApp(t)
	seedTag(t, a, "ſ")
	seedTag(t, a, "s")
	req := httptest.NewRequest("POST", "/api/admin/categories/tag/merge-case-duplicates", nil)
	req.SetPathValue("kind", "tag")
	rec := httptest.NewRecorder()
	a.handleMergeCaseDuplicates(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var out CategoryCaseMergeResult
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.MergedGroups != 1 {
		t.Errorf("MergedGroups = %d, want 1 (ſ/s 应归并)", out.MergedGroups)
	}
}

// P1-1 regression: saving a link with tag "ai" must reuse the existing "AI"
// dictionary row instead of inserting a second one.
func TestSaveLinkReusesCaseFoldTag(t *testing.T) {
	a := newTestApp(t)
	seedDict(t, a, "Tags", "AI")
	seedDict(t, a, "Groups", "Web")
	rec := httptest.NewRecorder()
	a.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links",
		strings.NewReader(`{"title":"t","url":"https://example.com/x","groupName":"web","tags":["ai","AI"]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == 0 {
		t.Fatalf("响应解析失败: %v %s", err, rec.Body.String())
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "Tags"`); n != 1 {
		t.Errorf("Tags 行数 = %d, want 1", n)
	}
	if dictHas(t, a, "Tags", "ai") {
		t.Error("不应新建 ai 标签行")
	}
	if dictHas(t, a, "Groups", "web") {
		t.Error("不应新建 web 分组")
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id" = lt."TagId" WHERE lt."LinkId" = ? AND tg."Name" = 'AI'`, created.ID); n != 1 {
		t.Errorf("AI 关联数 = %d, want 1", n)
	}
}

// P1-2: batch delete over the 1000 cap must be rejected, not silently truncated.
func TestBatchDeleteCategoriesOverLimitRejected(t *testing.T) {
	a := newTestApp(t)
	names := make([]string, 0, 1001)
	for i := 0; i < 1001; i++ {
		names = append(names, fmt.Sprintf("cat-%04d", i))
	}
	body, _ := json.Marshal(map[string]any{"names": names})
	req := httptest.NewRequest("POST", "/api/admin/categories/group/batch-delete", strings.NewReader(string(body)))
	req.SetPathValue("kind", "group")
	rec := httptest.NewRecorder()
	a.handleBatchDeleteCategories(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "1000") {
		t.Errorf("应提示 1000 上限: %s", rec.Body.String())
	}

	// Exactly 1000 is still accepted (names do not exist, so all are skipped).
	names = names[:1000]
	body, _ = json.Marshal(map[string]any{"names": names})
	req2 := httptest.NewRequest("POST", "/api/admin/categories/group/batch-delete", strings.NewReader(string(body)))
	req2.SetPathValue("kind", "group")
	rec2 := httptest.NewRecorder()
	a.handleBatchDeleteCategories(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("1000 项状态码 = %d, want 200: %s", rec2.Code, rec2.Body.String())
	}
}

func createLinkViaAPI(t *testing.T, a *App, title, url string) int {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"title": title, "url": url})
	rec := httptest.NewRecorder()
	a.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(string(body))))
	if rec.Code != http.StatusOK {
		t.Fatalf("创建链接失败: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ID == 0 {
		t.Fatalf("响应解析失败: %v %s", err, rec.Body.String())
	}
	return out.ID
}

func queryAdminLinks(t *testing.T, a *App, rawURL string) (total int, ids []int) {
	t.Helper()
	rec := httptest.NewRecorder()
	a.handleAdminLinks(rec, httptest.NewRequest("GET", rawURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s 失败: %d %s", rawURL, rec.Code, rec.Body.String())
	}
	var out struct {
		Total int `json:"total"`
		Items []struct {
			ID int `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	for _, it := range out.Items {
		ids = append(ids, it.ID)
	}
	return out.Total, ids
}

// P2-5: GET /api/admin/links?checkStatus=failed must actually filter.
func TestAdminLinksCheckStatusFilter(t *testing.T) {
	a := newTestApp(t)
	broken := createLinkViaAPI(t, a, "broken", "https://example.com/broken")
	okID := createLinkViaAPI(t, a, "ok", "https://example.com/ok")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckStatus" = 'broken' WHERE "Id" = ?`), broken); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckStatus" = 'ok' WHERE "Id" = ?`), okID); err != nil {
		t.Fatal(err)
	}
	total, ids := queryAdminLinks(t, a, "/api/admin/links?checkStatus=failed")
	if total != 1 || len(ids) != 1 || ids[0] != broken {
		t.Errorf("checkStatus=failed: total=%d ids=%v, want only %d", total, ids, broken)
	}
	total, ids = queryAdminLinks(t, a, "/api/admin/links?checkStatus=ok")
	if total != 1 || len(ids) != 1 || ids[0] != okID {
		t.Errorf("checkStatus=ok: total=%d ids=%v, want only %d", total, ids, okID)
	}
	// Unknown values are dropped, not treated as a filter.
	total, _ = queryAdminLinks(t, a, "/api/admin/links?checkStatus=nope")
	if total != 2 {
		t.Errorf("checkStatus=nope: total=%d, want 2", total)
	}
}

// P2-7: over-long free-text fields are rejected at save time (runes, not bytes).
func TestCreateLinkRejectsOverlongFields(t *testing.T) {
	a := newTestApp(t)
	body, _ := json.Marshal(map[string]any{
		"title": strings.Repeat("标", 201), "url": "https://example.com/x",
	})
	rec := httptest.NewRecorder()
	a.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(string(body))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("201 字标题状态码 = %d, want 400", rec.Code)
	}
	// Exactly 200 runes is accepted.
	body, _ = json.Marshal(map[string]any{
		"title": strings.Repeat("标", 200), "url": "https://example.com/x",
	})
	rec2 := httptest.NewRecorder()
	a.handleCreateLink(rec2, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(string(body))))
	if rec2.Code != http.StatusOK {
		t.Fatalf("200 字标题状态码 = %d, want 200: %s", rec2.Code, rec2.Body.String())
	}
}

func TestCreateLinkRejectsOverlongLinkType(t *testing.T) {
	a := newTestApp(t)
	body, _ := json.Marshal(map[string]any{
		"title": "t", "url": "https://example.com/x", "linkType": strings.Repeat("形", 201),
	})
	rec := httptest.NewRecorder()
	a.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(string(body))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("201 字链接形式状态码 = %d, want 400", rec.Code)
	}
	// Exactly 200 runes is accepted.
	body, _ = json.Marshal(map[string]any{
		"title": "t", "url": "https://example.com/x", "linkType": strings.Repeat("形", 200),
	})
	rec2 := httptest.NewRecorder()
	a.handleCreateLink(rec2, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(string(body))))
	if rec2.Code != http.StatusOK {
		t.Fatalf("200 字链接形式状态码 = %d, want 200: %s", rec2.Code, rec2.Body.String())
	}
}

func TestUpdateLinkRejectsOverlongSummary(t *testing.T) {
	a := newTestApp(t)
	id := createLinkViaAPI(t, a, "t", "https://example.com/x")
	body, _ := json.Marshal(map[string]any{"summary": strings.Repeat("摘", 2001)})
	req := httptest.NewRequest("PUT", fmt.Sprintf("/api/admin/links/%d", id), strings.NewReader(string(body)))
	req.SetPathValue("id", fmt.Sprint(id))
	rec := httptest.NewRecorder()
	a.handleUpdateLink(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("2001 字摘要状态码 = %d, want 400", rec.Code)
	}
}
