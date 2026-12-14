package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// seedPendingLink inserts a pending submission row with a PendingTags
// snapshot and returns its id.
func seedPendingLink(t *testing.T, a *App, batchID, libID int, pendingTags string) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links"
		("SortOrder","LinkType","GroupName","Title","Url","ImportSource","IsHidden","IsDeleted","LibraryId","SubmissionState","SubmissionId","PendingTags","CreatedAt")
		VALUES (1,'普通网址','未分类','pending','https://example.com/pending',2,1,0,?,?,?,?,'2026-01-01T00:00:00Z')`),
		libID, SubmissionPending, batchID, pendingTags)
	if err != nil {
		t.Fatalf("插入待审核链接失败: %v", err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

func seedBatch(t *testing.T, a *App, libID int) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Submissions"
		("Ip","UserAgent","LibraryId","ItemCount","Status","Content","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"8.8.8.8", "", libID, 1, BatchPending, "", a.db.now())
	if err != nil {
		t.Fatalf("插入投稿批次失败: %v", err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

func pendingTagsOf(t *testing.T, a *App, id int) string {
	t.Helper()
	var v string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COALESCE("PendingTags",'') FROM "Links" WHERE "Id" = ?`), id).Scan(&v); err != nil {
		t.Fatalf("读 PendingTags 失败: %v", err)
	}
	return v
}

func callCategory(t *testing.T, a *App, method, kind, path, body string, h http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.SetPathValue("kind", kind)
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

// H4: merging a tag rewrites pending snapshots, so approval cannot
// resurrect the source tag.
func TestTagMergeRewritesPendingTags(t *testing.T) {
	a := newTestApp(t)
	seedTag(t, a, "AI")
	aiLower := seedTag(t, a, "ai")
	formal := seedLink(t, a, "", "", "formal", "https://example.com/formal")
	linkTag(t, a, formal, aiLower)
	batchID := seedBatch(t, a, 1)
	pending := seedPendingLink(t, a, batchID, 1, `["ai","Other"]`)

	rec := callMerge(t, a, "tag", `{"from":"ai","to":"AI"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("合并状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	if got := pendingTagsOf(t, a, pending); got != `["AI","Other"]` {
		t.Errorf("PendingTags = %s, want [\"AI\",\"Other\"]", got)
	}
	// Approval applies the rewritten snapshot: AI only, no ai revival.
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/%d/approve", pending), strings.NewReader(`{}`))
	req.SetPathValue("id", fmt.Sprint(pending))
	rec = httptest.NewRecorder()
	a.handleApproveSubmission(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("审核状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	if dictHas(t, a, "Tags", "ai") {
		t.Error("审核后源标签 ai 被复活")
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id" = lt."TagId" WHERE lt."LinkId" = ? AND tg."Name" = 'AI'`, pending); n != 1 {
		t.Errorf("AI 关联数 = %d, want 1", n)
	}
}

// H4: renaming a tag rewrites pending snapshots (variant spellings too).
func TestTagRenameRewritesPendingTags(t *testing.T) {
	a := newTestApp(t)
	seedTag(t, a, "Web")
	batchID := seedBatch(t, a, 1)
	pending := seedPendingLink(t, a, batchID, 1, `[" web ","Other"]`)

	rec := callCategory(t, a, "PUT", "tag", "/api/admin/categories/tag",
		`{"oldName":"web","newName":"Frontend"}`, a.handleRenameCategory)
	if rec.Code != http.StatusOK {
		t.Fatalf("重命名状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	if got := pendingTagsOf(t, a, pending); got != `["Frontend","Other"]` {
		t.Errorf("PendingTags = %s, want [\"Frontend\",\"Other\"]", got)
	}
	if dictHas(t, a, "Tags", "Web") || !dictHas(t, a, "Tags", "Frontend") {
		t.Error("字典应只有 Frontend")
	}
}

// H4: normalizing tags rewrites pending snapshots (canonical rename and
// noise removal alike).
func TestNormalizeTagsRewritesPendingTags(t *testing.T) {
	a := newTestApp(t)
	seedTag(t, a, "debianproject（spi）")
	batchID := seedBatch(t, a, 1)
	pending := seedPendingLink(t, a, batchID, 1, `["debianproject（spi）","Keep"]`)

	req := httptest.NewRequest("POST", "/api/admin/categories/tags/normalize", nil)
	rec := httptest.NewRecorder()
	a.handleNormalizeTags(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("规范化状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	if got := pendingTagsOf(t, a, pending); got != `["Debian","Keep"]` {
		t.Errorf("PendingTags = %s, want [\"Debian\",\"Keep\"]", got)
	}
}

// H4/H5: variant spellings on links migrate with merge and rename;
// soft-deleted rows are rewritten but never counted in moved.
func TestCategoryVariantMigration(t *testing.T) {
	a := newTestApp(t)
	for _, g := range []string{"Web", "Frontend"} {
		seedDict(t, a, "Groups", g)
	}
	variant := seedLink(t, a, " web ,Mac", "", "v", "https://example.com/v")
	both := seedLink(t, a, "WEB,Frontend", "", "both", "https://example.com/both")
	deleted := seedLink(t, a, "Web", "", "del", "https://example.com/del")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = 1 WHERE "Id" = ?`), deleted); err != nil {
		t.Fatal(err)
	}

	rec := callMerge(t, a, "group", `{"from":"web","to":"Frontend"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("合并状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var out CategoryMergeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Moved != 2 {
		t.Errorf("Moved = %d, want 2（软删除不计）", out.Moved)
	}
	if got := linkGroup(t, a, variant); got != "Frontend,Mac" {
		t.Errorf("variant GroupName = %q, want Frontend,Mac", got)
	}
	if got := linkGroup(t, a, both); got != "Frontend" {
		t.Errorf("both GroupName = %q, want Frontend", got)
	}
	if got := linkGroup(t, a, deleted); got != "Frontend" {
		t.Errorf("deleted GroupName = %q, want Frontend（变体不残留）", got)
	}
	if dictHas(t, a, "Groups", "Web") {
		t.Error("字典 Web 应已删除")
	}
}

// H5: a link holding two sources counts once in the merge total.
func TestMergeMovedCountsDistinctLinks(t *testing.T) {
	a := newTestApp(t)
	for _, g := range []string{"Web", "Unix", "Mac"} {
		seedDict(t, a, "Groups", g)
	}
	seedLink(t, a, "Unix,Mac", "", "both", "https://example.com/both")
	seedLink(t, a, "Unix", "", "only", "https://example.com/only")

	rec := callMerge(t, a, "group", `{"to":"Web","sources":["Unix","Mac"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("合并状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var out CategoryMergeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Moved != 2 {
		t.Errorf("Moved = %d, want 2（双源链接只计一次）", out.Moved)
	}
}

// H5: case-duplicate sweep also converges padded spellings and counts
// distinct links.
func TestMergeCaseDuplicatesPaddedVariants(t *testing.T) {
	a := newTestApp(t)
	seedDict(t, a, "Groups", "Web")
	seedDict(t, a, "Groups", " web ")
	link := seedLink(t, a, " web ", "", "v", "https://example.com/v")

	rec := callCategory(t, a, "POST", "group", "/api/admin/categories/group/merge-case-duplicates", ``, a.handleMergeCaseDuplicates)
	if rec.Code != http.StatusOK {
		t.Fatalf("大小写合并状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	if dictHas(t, a, "Groups", " web ") {
		t.Error("带空格的字典变体应已删除")
	}
	if got := linkGroup(t, a, link); got != "Web" {
		t.Errorf("GroupName = %q, want Web", got)
	}
}

// H6: deleting a library rejects its pending submissions and settles
// their batches instead of leaving them pending forever.
func TestDeleteLibraryRejectsPendingSubmissions(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "deleter", RoleSuperAdmin)
	// Second library so the delete is allowed.
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries"
		("Name","VisibleOnWeb","VisibleOnClient","IsSiteHidden","SortOrder","IsDeleted","CreatedAt")
		VALUES ('doomed',1,1,0,99,0,?)`), a.db.now())
	if err != nil {
		t.Fatal(err)
	}
	lib64, _ := res.LastInsertId()
	libID := int(lib64)
	batchID := seedBatch(t, a, libID)
	pending := seedPendingLink(t, a, batchID, libID, `["x"]`)

	req := httptest.NewRequest("POST", fmt.Sprintf("/api/admin/libraries/%d/delete", libID),
		strings.NewReader(`{"password":"long-enough-123"}`))
	req.SetPathValue("id", fmt.Sprint(libID))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "deleter", Role: "SuperAdmin"}))
	rec := httptest.NewRecorder()
	a.handleDeleteLibrary(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("删库状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var state int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "SubmissionState" FROM "Links" WHERE "Id" = ?`), pending).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != SubmissionRejected {
		t.Errorf("待审核行状态 = %d, want %d（已拒绝）", state, SubmissionRejected)
	}
	var batchStatus int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Status" FROM "Submissions" WHERE "Id" = ?`), batchID).Scan(&batchStatus); err != nil {
		t.Fatal(err)
	}
	if batchStatus != BatchRejected {
		t.Errorf("批次状态 = %d, want %d（已拒绝，不再 pending）", batchStatus, BatchRejected)
	}
}

// H6/item6: editing a pending submission's tags syncs the snapshot, and
// a later approval applies the manual tags (not the submitted ones).
func TestEditPendingTagsThenApproveKeepsManualTags(t *testing.T) {
	a := newTestApp(t)
	batchID := seedBatch(t, a, 1)
	pending := seedPendingLink(t, a, batchID, 1, `["Submitted"]`)

	body, _ := json.Marshal(map[string]any{"tags": []string{"Manual"}})
	req := httptest.NewRequest("PUT", fmt.Sprintf("/api/admin/links/%d", pending), strings.NewReader(string(body)))
	req.SetPathValue("id", fmt.Sprint(pending))
	rec := httptest.NewRecorder()
	a.handleUpdateLink(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("编辑状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	if got := pendingTagsOf(t, a, pending); got != `["Manual"]` {
		t.Fatalf("PendingTags = %s, want [\"Manual\"]", got)
	}
	req = httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/%d/approve", pending), strings.NewReader(`{}`))
	req.SetPathValue("id", fmt.Sprint(pending))
	rec = httptest.NewRecorder()
	a.handleApproveSubmission(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("审核状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "LinkTags" lt JOIN "Tags" tg ON tg."Id" = lt."TagId" WHERE lt."LinkId" = ? AND tg."Name" = 'Manual'`, pending); n != 1 {
		t.Errorf("Manual 关联数 = %d, want 1", n)
	}
	if dictHas(t, a, "Tags", "Submitted") {
		t.Error("投稿原标签不应被审核复活")
	}
	// Editing after approval with a stale pending form must not flip
	// the row back: the update pins the original SubmissionState, and
	// a second review is a conflict.
	req = httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/%d/reject", pending), strings.NewReader(`{}`))
	req.SetPathValue("id", fmt.Sprint(pending))
	rec = httptest.NewRecorder()
	a.handleRejectSubmission(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("重复审核状态码 = %d, want 409", rec.Code)
	}
}

// H6: moving a link into a site-hidden library is rejected at write
// time (target locked and rechecked), and tags-only edits in a hidden
// library are rejected for non-pending rows.
func TestHiddenLibraryWriteGuards(t *testing.T) {
	a := newTestApp(t)
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries"
		("Name","VisibleOnWeb","VisibleOnClient","IsSiteHidden","SortOrder","IsDeleted","CreatedAt")
		VALUES ('hidden-lib',1,1,1,98,0,?)`), a.db.now())
	if err != nil {
		t.Fatal(err)
	}
	hidden64, _ := res.LastInsertId()
	hiddenID := int(hidden64)
	link := seedLink(t, a, "Web", "", "t", "https://example.com/t")

	body, _ := json.Marshal(map[string]any{"libraryId": hiddenID})
	req := httptest.NewRequest("PUT", fmt.Sprintf("/api/admin/links/%d", link), strings.NewReader(string(body)))
	req.SetPathValue("id", fmt.Sprint(link))
	rec := httptest.NewRecorder()
	a.handleUpdateLink(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("移入隐藏库状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	// Put the row in the hidden library directly, then a tags-only edit
	// must be rejected (404: the row is not on any admin surface).
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), hiddenID, link); err != nil {
		t.Fatal(err)
	}
	body, _ = json.Marshal(map[string]any{"tags": []string{"x"}})
	req = httptest.NewRequest("PUT", fmt.Sprintf("/api/admin/links/%d", link), strings.NewReader(string(body)))
	req.SetPathValue("id", fmt.Sprint(link))
	rec = httptest.NewRecorder()
	a.handleUpdateLink(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("隐藏库内标签编辑状态码 = %d, want 404: %s", rec.Code, rec.Body.String())
	}
}
