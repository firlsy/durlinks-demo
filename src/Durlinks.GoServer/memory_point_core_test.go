package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Memory point / internal note (E round, core path): Links.MemoryPoint is
// admin-only. The admin list carries it and the admin keyword search
// matches it; the public DTO always carries "" and the public keyword
// search must never hit it (a visitor must not be able to probe the
// note through result counts).

func mpCreate(t *testing.T, a *App, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	a.handleCreateLink(rec, httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(body)))
	return rec
}

func mpUpdate(t *testing.T, a *App, id int, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("PUT", fmt.Sprintf("/api/admin/links/%d", id), strings.NewReader(body))
	req.SetPathValue("id", fmt.Sprint(id))
	rec := httptest.NewRecorder()
	a.handleUpdateLink(rec, req)
	return rec
}

func mpStored(t *testing.T, a *App, id int) string {
	t.Helper()
	var mp string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "MemoryPoint" FROM "Links" WHERE "Id" = ?`), id).Scan(&mp); err != nil {
		t.Fatalf("读链接 #%d 记忆点失败: %v", id, err)
	}
	return mp
}

func mpQuery(t *testing.T, a *App, q string, public bool) []LinkDto {
	t.Helper()
	items, _, _, _, err := a.db.queryLinksClamped(LinkQuery{Q: q, Page: 1, PageSize: 50}, public, adminMaxPageSize)
	if err != nil {
		t.Fatalf("查询链接(q=%q public=%v)失败: %v", q, public, err)
	}
	return items
}

// Round trip: create with a memory point → admin list shows it, public
// list strips it to "", admin keyword search hits the note, public
// keyword search does not. Update: nil (field absent) keeps it, ""
// clears it.
func TestMemoryPointRoundTripAndVisibility(t *testing.T) {
	a := newTestApp(t)
	const note = "装机先看 mpsecret7f3a 那篇"
	rec := mpCreate(t, a, `{"title":"mp-link","url":"https://example.com/mp","linkType":"普通网址","memoryPoint":"`+note+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建带记忆点链接失败: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == 0 {
		t.Fatalf("创建响应解析失败: %v %s", err, rec.Body.String())
	}
	if got := mpStored(t, a, created.ID); got != note {
		t.Fatalf("落库记忆点 = %q, want %q", got, note)
	}

	admin := mpQuery(t, a, "", false)
	if len(admin) != 1 || admin[0].MemoryPoint != note {
		t.Fatalf("管理端列表记忆点 = %+v, want 一条且为 %q", admin, note)
	}
	pub := mpQuery(t, a, "", true)
	if len(pub) != 1 {
		t.Fatalf("公开列表应有一条,实际 %d 条", len(pub))
	}
	if pub[0].MemoryPoint != "" {
		t.Errorf("公开 DTO memoryPoint = %q, want 恒空", pub[0].MemoryPoint)
	}
	// The stripped value must also be what JSON serialization emits.
	raw, _ := json.Marshal(pub[0])
	if !strings.Contains(string(raw), `"memoryPoint":""`) || strings.Contains(string(raw), "mpsecret7f3a") {
		t.Errorf("公开 DTO JSON 泄漏记忆点: %s", raw)
	}

	if hits := mpQuery(t, a, "mpsecret7f3a", false); len(hits) != 1 || hits[0].ID != created.ID {
		t.Errorf("管理端按记忆点搜索应命中该链接,实际 %+v", hits)
	}
	if hits := mpQuery(t, a, "mpsecret7f3a", true); len(hits) != 0 {
		t.Errorf("公开搜索绝不能命中记忆点,实际命中 %d 条", len(hits))
	}

	// Update without the field (nil) leaves the note alone.
	if rec := mpUpdate(t, a, created.ID, `{"title":"mp-link-2"}`); rec.Code != http.StatusOK {
		t.Fatalf("不带记忆点更新失败: %d %s", rec.Code, rec.Body.String())
	}
	if got := mpStored(t, a, created.ID); got != note {
		t.Errorf("nil 更新后记忆点 = %q, want 不变 %q", got, note)
	}
	// Update with "" clears it (Remark convention).
	if rec := mpUpdate(t, a, created.ID, `{"memoryPoint":""}`); rec.Code != http.StatusOK {
		t.Fatalf("清空记忆点失败: %d %s", rec.Code, rec.Body.String())
	}
	if got := mpStored(t, a, created.ID); got != "" {
		t.Errorf("空串更新后记忆点 = %q, want 已清空", got)
	}
	if hits := mpQuery(t, a, "mpsecret7f3a", false); len(hits) != 0 {
		t.Errorf("清空后管理端搜索不应再命中,实际 %d 条", len(hits))
	}
}

// The 500-rune cap is enforced on create and update with an explicit
// 400 (never silent truncation); exactly 500 runes is accepted. Runes,
// not bytes: 501 Chinese characters must trip it.
func TestMemoryPointCap(t *testing.T) {
	a := newTestApp(t)
	over := strings.Repeat("忆", linkCapMemoryPoint+1)
	body, _ := json.Marshal(map[string]any{
		"title": "mp-cap", "url": "https://example.com/mp-cap", "memoryPoint": over,
	})
	rec := mpCreate(t, a, string(body))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("超限创建状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "记忆点/内部备注") || !strings.Contains(rec.Body.String(), "500") {
		t.Errorf("超限文案应点名记忆点/内部备注与 500 上限: %s", rec.Body.String())
	}

	exact := strings.Repeat("忆", linkCapMemoryPoint)
	body, _ = json.Marshal(map[string]any{
		"title": "mp-cap", "url": "https://example.com/mp-cap", "memoryPoint": exact,
	})
	rec = mpCreate(t, a, string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("恰好 500 字创建失败: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	upd, _ := json.Marshal(map[string]any{"memoryPoint": over})
	if rec := mpUpdate(t, a, created.ID, string(upd)); rec.Code != http.StatusBadRequest {
		t.Fatalf("超限更新状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if got := mpStored(t, a, created.ID); got != exact {
		t.Errorf("超限更新被拒后记忆点应保持原值,实际 %d 字", len([]rune(got)))
	}
}

// Review editing a pending submission can fill the memory point (the
// edit path is handleUpdateLink, which accepts pending rows), and
// approval keeps it.
func TestMemoryPointPendingReviewEdit(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links"
		("SortOrder","LinkType","GroupName","Title","Url","CreatedAt","ImportSource","IsHidden","IsDeleted","SubmissionState","PendingTags","LibraryId")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`),
		1, "普通网址", "未分类", "待审核投稿", "https://example.com/pending-mp", a.db.now(),
		int(ImportSubmission), a.db.BoolValue(true), a.db.BoolValue(false), SubmissionPending, "", *libID)
	if err != nil {
		t.Fatalf("种待审核行失败: %v", err)
	}
	id64, _ := res.LastInsertId()
	id := int(id64)

	if rec := mpUpdate(t, a, id, `{"memoryPoint":"审核时补的要点"}`); rec.Code != http.StatusOK {
		t.Fatalf("待审核行编辑记忆点失败: %d %s", rec.Code, rec.Body.String())
	}
	if got := mpStored(t, a, id); got != "审核时补的要点" {
		t.Fatalf("待审核行记忆点 = %q, want 审核时补的要点", got)
	}

	req := httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/%d/approve", id), nil)
	req.SetPathValue("id", fmt.Sprint(id))
	rec := httptest.NewRecorder()
	a.handleApproveSubmission(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("审核通过失败: %d %s", rec.Code, rec.Body.String())
	}
	if got := mpStored(t, a, id); got != "审核时补的要点" {
		t.Errorf("审核通过后记忆点 = %q, want 保留", got)
	}
}

// The 409 replace path carries the memory point too: an explicit new
// value overwrites the note. Nil preserves the old note and an
// explicit empty string clears it (review fix M1, tested in
// memory_point_review_fix_test.go) — unlike Remark, the personal note
// is not wiped by a replacement that simply carried none.
func TestMemoryPointReplaceAutoHidden(t *testing.T) {
	a := newTestApp(t)
	rec := mpCreate(t, a, `{"title":"旧行","url":"https://example.com/mp-dead","memoryPoint":"旧要点"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = ?, "AutoHiddenAt" = ? WHERE "Id" = ?`),
		a.db.BoolValue(true), isoTime(time.Now().UTC()), created.ID); err != nil {
		t.Fatalf("种自动隐藏失败: %v", err)
	}

	rec = mpCreate(t, a, fmt.Sprintf(
		`{"title":"新行","url":"https://example.com/mp-dead","memoryPoint":"新要点","replaceId":%d}`, created.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("替换失败: %d %s", rec.Code, rec.Body.String())
	}
	if got := mpStored(t, a, created.ID); got != "新要点" {
		t.Errorf("替换后记忆点 = %q, want 新要点", got)
	}
}

// Editing the memory point is audited by field name only: the detail
// names 记忆点 and never contains the note itself.
func TestMemoryPointAuditFieldNameOnly(t *testing.T) {
	a := newTestApp(t)
	rec := mpCreate(t, a, `{"title":"mp-audit","url":"https://example.com/mp-audit"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	const secret = "auditsecret9b1c"
	if rec := mpUpdate(t, a, created.ID, `{"memoryPoint":"`+secret+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("更新记忆点失败: %d %s", rec.Code, rec.Body.String())
	}
	rows, err := a.db.sql.Query(`SELECT "Detail" FROM "AuditLog"`)
	if err != nil {
		t.Fatalf("读审计日志失败: %v", err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var detail string
		if err := rows.Scan(&detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(detail, secret) {
			t.Errorf("审计详情泄漏记忆点内容: %s", detail)
		}
		if strings.Contains(detail, "记忆点") {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Errorf("审计详情应点名字段「记忆点」")
	}
}
