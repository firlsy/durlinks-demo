package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func undoReq(method, path, body string, actorID int) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	claims := &JWTClaims{NameID: fmt.Sprint(actorID), UniqueName: "admin"}
	return req.WithContext(context.WithValue(req.Context(), claimsKey, claims))
}

func callUndoHandler(t *testing.T, handler func(http.ResponseWriter, *http.Request), req *http.Request) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	handler(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func undoTokenOf(t *testing.T, out map[string]any) string {
	t.Helper()
	u, ok := out["undo"].(map[string]any)
	if !ok || u["token"] == nil {
		t.Fatalf("响应缺少 undo token: %v", out)
	}
	return u["token"].(string)
}

func undoLinkField(t *testing.T, a *App, id int, col string) any {
	t.Helper()
	var v any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "`+col+`" FROM "Links" WHERE "Id" = ?`), id).Scan(&v); err != nil {
		t.Fatalf("读 %s 失败: %v", col, err)
	}
	return v
}

func TestUndoBatchDeleteRestores(t *testing.T) {
	a := newTestApp(t)
	id1 := seedLink(t, a, "开发工具", "Web", "甲", "https://a.example.com/")
	id2 := seedLink(t, a, "开发工具", "Web", "乙", "https://b.example.com/")
	code, out := callUndoHandler(t, a.handleBatchDelete, undoReq("DELETE", "/api/admin/links/batch", fmt.Sprintf(`{"ids":[%d,%d]}`, id1, id2), 1))
	if code != 200 {
		t.Fatalf("批量删除 %d %v", code, out)
	}
	token := undoTokenOf(t, out)
	if !scanBool(undoLinkField(t, a, id1, "IsDeleted")) {
		t.Fatal("删除后应为软删")
	}
	code, out = callUndoHandler(t, a.handleUndo, undoReq("POST", "/api/admin/links/undo", fmt.Sprintf(`{"token":%q}`, token), 1))
	if code != 200 || out["restored"] != float64(2) {
		t.Fatalf("撤销 %d %v", code, out)
	}
	if scanBool(undoLinkField(t, a, id1, "IsDeleted")) || scanBool(undoLinkField(t, a, id2, "IsDeleted")) {
		t.Fatal("撤销后应恢复")
	}
	// Single use.
	code, _ = callUndoHandler(t, a.handleUndo, undoReq("POST", "/api/admin/links/undo", fmt.Sprintf(`{"token":%q}`, token), 1))
	if code != http.StatusGone {
		t.Fatalf("重复撤销应 410，得 %d", code)
	}
}

func TestUndoOtherActorAndExpiry(t *testing.T) {
	a := newTestApp(t)
	id := seedLink(t, a, "开发工具", "Web", "甲", "https://a.example.com/")
	_, out := callUndoHandler(t, a.handleBatchHidden, undoReq("PATCH", "/api/admin/links/batch/hidden", fmt.Sprintf(`{"ids":[%d],"hidden":true}`, id), 1))
	token := undoTokenOf(t, out)
	code, _ := callUndoHandler(t, a.handleUndo, undoReq("POST", "/api/admin/links/undo", fmt.Sprintf(`{"token":%q}`, token), 2))
	if code != http.StatusForbidden {
		t.Fatalf("他人撤销应 403，得 %d", code)
	}
	// Expire it manually.
	s := a.undos()
	s.mu.Lock()
	for _, e := range s.tokens {
		e.expires = time.Now().Add(-time.Second)
	}
	s.mu.Unlock()
	// The forbidden attempt must not burn the owner's token; the
	// manual expiry above is what makes it 410 now.
	code, _ = callUndoHandler(t, a.handleUndo, undoReq("POST", "/api/admin/links/undo", fmt.Sprintf(`{"token":%q}`, token), 1))
	if code != http.StatusGone {
		t.Fatalf("过期/已用应 410，得 %d", code)
	}
}

func TestUndoStarMoveCopyGroupRename(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatal(err)
	}
	other := insertLibraryFlags(t, a, "目标库", true, false)
	id := seedLink(t, a, "旧分组", "Web", "甲", "https://a.example.com/")
	// Put it in the default library with a known sort order.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ?, "SortOrder" = 42 WHERE "Id" = ?`), *libID, id); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Groups" ("Name") VALUES (?) ON CONFLICT ("Name") DO NOTHING`), "旧分组"); err != nil {
		t.Fatal(err)
	}

	// Star then undo.
	_, out := callUndoHandler(t, a.handleBatchStarred, undoReq("POST", "/api/admin/links/batch/star", fmt.Sprintf(`{"ids":[%d],"starred":true}`, id), 1))
	token := undoTokenOf(t, out)
	if !scanBool(undoLinkField(t, a, id, "IsStarred")) {
		t.Fatal("应已精选")
	}
	callUndoHandler(t, a.handleUndo, undoReq("POST", "/api/admin/links/undo", fmt.Sprintf(`{"token":%q}`, token), 1))
	if scanBool(undoLinkField(t, a, id, "IsStarred")) {
		t.Fatal("撤销后应取消精选")
	}

	// Move then undo: back to original library + sort order.
	_, out = callUndoHandler(t, a.handleMoveLinks, undoReq("POST", "/api/admin/links/move", fmt.Sprintf(`{"ids":[%d],"targetLibraryId":%d}`, id, other), 1))
	token = undoTokenOf(t, out)
	callUndoHandler(t, a.handleUndo, undoReq("POST", "/api/admin/links/undo", fmt.Sprintf(`{"token":%q}`, token), 1))
	if got := undoLinkField(t, a, id, "LibraryId"); fmt.Sprint(got) != fmt.Sprint(*libID) {
		t.Fatalf("撤销移动后库 = %v，期望 %d", got, *libID)
	}
	if got := undoLinkField(t, a, id, "SortOrder"); fmt.Sprint(got) != "42" {
		t.Fatalf("撤销移动后 SortOrder = %v，期望 42", got)
	}

	// Copy then undo: copy soft-deleted, original untouched.
	_, out = callUndoHandler(t, a.handleCopyLinks, undoReq("POST", "/api/admin/links/copy", fmt.Sprintf(`{"ids":[%d],"targetLibraryId":%d}`, id, other), 1))
	token = undoTokenOf(t, out)
	var copies int
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "LibraryId" = ? AND "IsDeleted" = `+a.db.False()), other).Scan(&copies)
	if copies != 1 {
		t.Fatalf("复制后目标库应 1 条，得 %d", copies)
	}
	callUndoHandler(t, a.handleUndo, undoReq("POST", "/api/admin/links/undo", fmt.Sprintf(`{"token":%q}`, token), 1))
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "LibraryId" = ? AND "IsDeleted" = `+a.db.False()), other).Scan(&copies)
	if copies != 0 {
		t.Fatalf("撤销复制后目标库应 0 条，得 %d", copies)
	}
	if scanBool(undoLinkField(t, a, id, "IsDeleted")) {
		t.Fatal("原链接不应被删")
	}

	// Group rename then undo.
	req := undoReq("PUT", "/api/admin/categories/group", `{"oldName":"旧分组","newName":"新分组"}`, 1)
	req.SetPathValue("kind", "group")
	code, out := callUndoHandler(t, a.handleRenameCategory, req)
	if code != 200 {
		t.Fatalf("改分组 %d %v", code, out)
	}
	token = undoTokenOf(t, out)
	if got := undoLinkField(t, a, id, "GroupName"); got != "新分组" {
		t.Fatalf("改名后 GroupName = %v", got)
	}
	callUndoHandler(t, a.handleUndo, undoReq("POST", "/api/admin/links/undo", fmt.Sprintf(`{"token":%q}`, token), 1))
	if got := undoLinkField(t, a, id, "GroupName"); got != "旧分组" {
		t.Fatalf("撤销改名后 GroupName = %v", got)
	}
}

func TestUndoConflictSkips(t *testing.T) {
	a := newTestApp(t)
	id := seedLink(t, a, "开发工具", "Web", "甲", "https://a.example.com/")
	_, out := callUndoHandler(t, a.handleBatchHidden, undoReq("PATCH", "/api/admin/links/batch/hidden", fmt.Sprintf(`{"ids":[%d],"hidden":true}`, id), 1))
	token := undoTokenOf(t, out)
	// Someone else deletes it meanwhile: undo must skip, not resurrect.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ? WHERE "Id" = ?`), a.db.BoolValue(true), id); err != nil {
		t.Fatal(err)
	}
	code, out := callUndoHandler(t, a.handleUndo, undoReq("POST", "/api/admin/links/undo", fmt.Sprintf(`{"token":%q}`, token), 1))
	if code != 200 || out["skipped"] != float64(1) || out["restored"] != float64(0) {
		t.Fatalf("冲突撤销 %d %v", code, out)
	}
	if !scanBool(undoLinkField(t, a, id, "IsDeleted")) {
		t.Fatal("冲突行不应被复活")
	}
}
