package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func dictHas(t *testing.T, a *App, table, name string) bool {
	t.Helper()
	var n int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "`+table+`" WHERE "Name" = ?`), name).Scan(&n); err != nil {
		t.Fatalf("查询 %s 失败: %v", table, err)
	}
	return n > 0
}

// Values typed into the free-text category fields must land in the option
// dictionaries immediately: the dropdowns read only the dictionaries, so
// without this a new group was invisible until the next restart backfill.
func TestCreateLinkBackfillsCategoryDictionaries(t *testing.T) {
	a := newTestApp(t)
	body := `{"title":"t","url":"https://example.com/x","linkType":"GitHub 仓库","groupName":"新组A,新组B","platform":"Windows,Linux"}`
	rec := httptest.NewRecorder()
	a.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ID == 0 {
		t.Fatalf("响应解析失败: %v %s", err, rec.Body.String())
	}
	for _, c := range []struct{ table, name string }{
		{"LinkTypes", "GitHub 仓库"},
		{"Groups", "新组A"},
		{"Groups", "新组B"},
		{"Platforms", "Windows"},
		{"Platforms", "Linux"},
	} {
		if !dictHas(t, a, c.table, c.name) {
			t.Errorf("%s 未补入 %q", c.table, c.name)
		}
	}
}

func TestUpdateLinkBackfillsCategoryDictionaries(t *testing.T) {
	a := newTestApp(t)
	rec := httptest.NewRecorder()
	a.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links",
		strings.NewReader(`{"title":"t","url":"https://example.com/x","linkType":"普通网址"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	req := httptest.NewRequest("PUT", fmt.Sprintf("/api/admin/links/%d", created.ID),
		strings.NewReader(`{"linkType":"磁力","groupName":"影视资源","platform":"Android"}`))
	req.SetPathValue("id", fmt.Sprint(created.ID))
	upd := httptest.NewRecorder()
	a.handleUpdateLink(upd, req)
	if upd.Code != http.StatusOK {
		t.Fatalf("更新失败: %d %s", upd.Code, upd.Body.String())
	}
	for _, c := range []struct{ table, name string }{
		{"LinkTypes", "磁力"},
		{"Groups", "影视资源"},
		{"Platforms", "Android"},
	} {
		if !dictHas(t, a, c.table, c.name) {
			t.Errorf("%s 未补入 %q", c.table, c.name)
		}
	}
	// Repeated saves must stay idempotent (unique index + ON CONFLICT).
	req2 := httptest.NewRequest("PUT", fmt.Sprintf("/api/admin/links/%d", created.ID),
		strings.NewReader(`{"linkType":"磁力","groupName":"影视资源","platform":"Android"}`))
	req2.SetPathValue("id", fmt.Sprint(created.ID))
	again := httptest.NewRecorder()
	a.handleUpdateLink(again, req2)
	if again.Code != http.StatusOK {
		t.Fatalf("重复保存失败: %d %s", again.Code, again.Body.String())
	}
}

// Legacy installs could end up with a combined dictionary entry such as
// "音乐,歌单"; the dropdown then offered that as one bogus option. Startup must
// split it into atomic entries and drop the combined row.
func TestBackfillSplitsCombinedGroupAndPlatformOptions(t *testing.T) {
	a := newTestApp(t)
	if _, err := a.db.sql.Exec(`INSERT INTO "Groups" ("Name") VALUES ('音乐,歌单')`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(`INSERT INTO "Platforms" ("Name") VALUES ('Windows,Linux')`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(`INSERT INTO "Links" ("SortOrder","LinkType","GroupName","Title","Url","ImportSource","IsHidden","IsDeleted","LibraryId","CreatedAt")
		VALUES (1,'普通网址','音乐,歌单','t','https://example.com/g','0',0,0,1,'2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := a.db.backfillCategories(); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	for _, name := range []string{"音乐", "歌单"} {
		if !dictHas(t, a, "Groups", name) {
			t.Errorf("Groups 缺少拆分后的 %q", name)
		}
	}
	for _, name := range []string{"Windows", "Linux"} {
		if !dictHas(t, a, "Platforms", name) {
			t.Errorf("Platforms 缺少拆分后的 %q", name)
		}
	}
	if dictHas(t, a, "Groups", "音乐,歌单") {
		t.Error("Groups 仍保留逗号拼接的脏选项")
	}
	if dictHas(t, a, "Platforms", "Windows,Linux") {
		t.Error("Platforms 仍保留逗号拼接的脏选项")
	}
}
