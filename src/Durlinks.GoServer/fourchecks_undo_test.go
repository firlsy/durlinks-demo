package main

// Four-checks 2026-12-19 #4/#5 regression tests: batch caps are
// enforced before the undo snapshot, and undo is field-level with
// per-field CAS guards instead of whole-row restore.

import (
	"fmt"
	"strings"
	"testing"
)

func fcExec(t *testing.T, a *App, query string, args ...any) {
	t.Helper()
	if _, err := a.db.sql.Exec(a.db.Rebind(query), args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func fcUndo(t *testing.T, a *App, token string) (int, map[string]any) {
	t.Helper()
	return callUndoHandler(t, a.handleUndo, undoReq("POST", "/api/admin/links/undo", fmt.Sprintf(`{"token":%q}`, token), 1))
}

// #4: over-limit batch hide/delete reject 400 before any snapshot
// work, and the seeded row in the oversized list is untouched.
func TestFourChecksBatchOverLimit400(t *testing.T) {
	a := newTestApp(t)
	id := seedLink(t, a, "开发工具", "Web", "甲", "https://a.example.com/")
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf(`{"ids":[%d`, id))
	for i := 0; i < maxBatchIDs; i++ {
		sb.WriteString(fmt.Sprintf(`,%d`, 100000+i))
	}
	sb.WriteString(`],"hidden":true}`)
	code, out := callUndoHandler(t, a.handleBatchHidden, undoReq("PATCH", "/api/admin/links/batch/hidden", sb.String(), 1))
	if code != 400 {
		t.Fatalf("超限批量隐藏应 400，得 %d %v", code, out)
	}
	if scanBool(undoLinkField(t, a, id, "IsHidden")) {
		t.Fatal("超限批量隐藏不应改动任何行")
	}

	sb.Reset()
	sb.WriteString(fmt.Sprintf(`{"ids":[%d`, id))
	for i := 0; i < maxBatchIDs; i++ {
		sb.WriteString(fmt.Sprintf(`,%d`, 100000+i))
	}
	sb.WriteString(`]}`)
	code, out = callUndoHandler(t, a.handleBatchDelete, undoReq("DELETE", "/api/admin/links/batch", sb.String(), 1))
	if code != 400 {
		t.Fatalf("超限批量删除应 400，得 %d %v", code, out)
	}
	if scanBool(undoLinkField(t, a, id, "IsDeleted")) {
		t.Fatal("超限批量删除不应改动任何行")
	}
}

// #5 field-level: starring after a hide is not the hide operation's
// field, so undoing the hide restores visibility and keeps the star.
func TestFourChecksUndoHideKeepsConcurrentStar(t *testing.T) {
	a := newTestApp(t)
	id := seedLink(t, a, "开发工具", "Web", "甲", "https://a.example.com/")
	_, out := callUndoHandler(t, a.handleBatchHidden, undoReq("PATCH", "/api/admin/links/batch/hidden", fmt.Sprintf(`{"ids":[%d],"hidden":true}`, id), 1))
	token := undoTokenOf(t, out)
	// Another admin stars it meanwhile.
	if code, out := callUndoHandler(t, a.handleBatchStarred, undoReq("POST", "/api/admin/links/batch/star", fmt.Sprintf(`{"ids":[%d],"starred":true}`, id), 2)); code != 200 {
		t.Fatalf("并发加星 %d %v", code, out)
	}
	code, out := fcUndo(t, a, token)
	if code != 200 || out["restored"] != float64(1) || out["skipped"] != float64(0) {
		t.Fatalf("撤销隐藏 %d %v", code, out)
	}
	if scanBool(undoLinkField(t, a, id, "IsHidden")) {
		t.Fatal("撤销后应恢复显示")
	}
	if !scanBool(undoLinkField(t, a, id, "IsStarred")) {
		t.Fatal("撤销隐藏不应覆盖并发加星")
	}
}

// #5 CAS skip: a field the operation owned changed meanwhile
// (someone unhid the row), so undo skips instead of writing.
func TestFourChecksUndoHideSkipsWhenFieldChanged(t *testing.T) {
	a := newTestApp(t)
	id := seedLink(t, a, "开发工具", "Web", "甲", "https://a.example.com/")
	_, out := callUndoHandler(t, a.handleBatchHidden, undoReq("PATCH", "/api/admin/links/batch/hidden", fmt.Sprintf(`{"ids":[%d],"hidden":true}`, id), 1))
	token := undoTokenOf(t, out)
	fcExec(t, a, `UPDATE "Links" SET "IsHidden" = ? WHERE "Id" = ?`, a.db.BoolValue(false), id)
	code, out := fcUndo(t, a, token)
	if code != 200 || out["restored"] != float64(0) || out["skipped"] != float64(1) {
		t.Fatalf("字段已变撤销应跳过 %d %v", code, out)
	}
}

// #5: SubmissionState is never written by non-delete undo. Star a
// pending submission, approve it, then undo the star: the approval
// stands, only the star fields roll back.
func TestFourChecksUndoStarAfterApprovalKeepsState(t *testing.T) {
	a := newTestApp(t)
	id := seedLink(t, a, "开发工具", "Web", "甲", "https://a.example.com/")
	fcExec(t, a, `UPDATE "Links" SET "SubmissionState" = ?, "IsHidden" = ? WHERE "Id" = ?`, SubmissionPending, a.db.BoolValue(true), id)
	_, out := callUndoHandler(t, a.handleBatchStarred, undoReq("POST", "/api/admin/links/batch/star", fmt.Sprintf(`{"ids":[%d],"starred":true}`, id), 1))
	token := undoTokenOf(t, out)
	// Approval lands meanwhile (state 1 -> 2, row becomes visible).
	fcExec(t, a, `UPDATE "Links" SET "SubmissionState" = ?, "IsHidden" = ? WHERE "Id" = ?`, SubmissionApproved, a.db.BoolValue(false), id)
	code, out := fcUndo(t, a, token)
	if code != 200 || out["restored"] != float64(1) {
		t.Fatalf("撤销加星 %d %v", code, out)
	}
	if got := undoLinkField(t, a, id, "SubmissionState"); fmt.Sprint(got) != fmt.Sprint(SubmissionApproved) {
		t.Fatalf("撤销不应把已审核投稿打回待审核，SubmissionState = %v", got)
	}
	if scanBool(undoLinkField(t, a, id, "IsStarred")) {
		t.Fatal("撤销后应取消精选")
	}
	if scanBool(undoLinkField(t, a, id, "IsHidden")) {
		t.Fatal("撤销加星不应改动隐藏状态")
	}
}

// #5: delete undo is the one path that may restore SubmissionState
// (pending -> rejected on delete, back to pending on undo).
func TestFourChecksUndoDeleteRestoresPending(t *testing.T) {
	a := newTestApp(t)
	id := seedLink(t, a, "开发工具", "Web", "甲", "https://a.example.com/")
	fcExec(t, a, `UPDATE "Links" SET "SubmissionState" = ?, "IsHidden" = ? WHERE "Id" = ?`, SubmissionPending, a.db.BoolValue(true), id)
	_, out := callUndoHandler(t, a.handleBatchDelete, undoReq("DELETE", "/api/admin/links/batch", fmt.Sprintf(`{"ids":[%d]}`, id), 1))
	token := undoTokenOf(t, out)
	if got := undoLinkField(t, a, id, "SubmissionState"); fmt.Sprint(got) != fmt.Sprint(SubmissionRejected) {
		t.Fatalf("删除待审核后应为已拒绝，SubmissionState = %v", got)
	}
	code, out := fcUndo(t, a, token)
	if code != 200 || out["restored"] != float64(1) {
		t.Fatalf("撤销删除 %d %v", code, out)
	}
	if scanBool(undoLinkField(t, a, id, "IsDeleted")) {
		t.Fatal("撤销删除后应恢复")
	}
	if got := undoLinkField(t, a, id, "SubmissionState"); fmt.Sprint(got) != fmt.Sprint(SubmissionPending) {
		t.Fatalf("撤销删除应恢复待审核，SubmissionState = %v", got)
	}
}

// #5 library guard: the row's library was site-hidden after the
// operation, so undo skips instead of writing behind the isolation.
func TestFourChecksUndoSkipsSiteHiddenLibrary(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatal(err)
	}
	id := seedLink(t, a, "开发工具", "Web", "甲", "https://a.example.com/")
	fcExec(t, a, `UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`, *libID, id)
	_, out := callUndoHandler(t, a.handleBatchHidden, undoReq("PATCH", "/api/admin/links/batch/hidden", fmt.Sprintf(`{"ids":[%d],"hidden":true}`, id), 1))
	token := undoTokenOf(t, out)
	fcExec(t, a, `UPDATE "PublishLibraries" SET "IsSiteHidden" = ? WHERE "Id" = ?`, a.db.BoolValue(true), *libID)
	code, out := fcUndo(t, a, token)
	if code != 200 || out["restored"] != float64(0) || out["skipped"] != float64(1) {
		t.Fatalf("库已全站隐藏撤销应跳过 %d %v", code, out)
	}
	if !scanBool(undoLinkField(t, a, id, "IsHidden")) {
		t.Fatal("跳过的行不应被改动")
	}
}

// #5 move undo: returns library+sort only while the row still sits
// where the move put it; a second move meanwhile makes it skip, and
// a since-hidden origin library also blocks the return.
func TestFourChecksUndoMoveGuards(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatal(err)
	}
	target := insertLibraryFlags(t, a, "目标库", true, false)
	other := insertLibraryFlags(t, a, "第三库", true, false)
	id := seedLink(t, a, "开发工具", "Web", "甲", "https://a.example.com/")
	fcExec(t, a, `UPDATE "Links" SET "LibraryId" = ?, "SortOrder" = 7 WHERE "Id" = ?`, *libID, id)

	_, out := callUndoHandler(t, a.handleMoveLinks, undoReq("POST", "/api/admin/links/move", fmt.Sprintf(`{"ids":[%d],"targetLibraryId":%d}`, id, target), 1))
	token := undoTokenOf(t, out)
	// Someone moves it on to a third library meanwhile.
	fcExec(t, a, `UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`, other, id)
	code, out := fcUndo(t, a, token)
	if code != 200 || out["restored"] != float64(0) || out["skipped"] != float64(1) {
		t.Fatalf("已被再次移动撤销应跳过 %d %v", code, out)
	}
	if got := undoLinkField(t, a, id, "LibraryId"); fmt.Sprint(got) != fmt.Sprint(other) {
		t.Fatalf("跳过后应留在第三库，LibraryId = %v", got)
	}

	// Move back to the default library, then site-hide the origin
	// of the next move: undo must not return the row into it.
	fcExec(t, a, `UPDATE "Links" SET "LibraryId" = ?, "SortOrder" = 7 WHERE "Id" = ?`, *libID, id)
	_, out = callUndoHandler(t, a.handleMoveLinks, undoReq("POST", "/api/admin/links/move", fmt.Sprintf(`{"ids":[%d],"targetLibraryId":%d}`, id, target), 1))
	token = undoTokenOf(t, out)
	fcExec(t, a, `UPDATE "PublishLibraries" SET "IsSiteHidden" = ? WHERE "Id" = ?`, a.db.BoolValue(true), *libID)
	code, out = fcUndo(t, a, token)
	if code != 200 || out["restored"] != float64(0) || out["skipped"] != float64(1) {
		t.Fatalf("原库已全站隐藏撤销移动应跳过 %d %v", code, out)
	}
	if got := undoLinkField(t, a, id, "LibraryId"); fmt.Sprint(got) != fmt.Sprint(target) {
		t.Fatalf("跳过后应留在目标库，LibraryId = %v", got)
	}
}

// #5 copy undo: an edited, starred, moved or clicked copy is a live
// link and must survive the undo (skipped + counted).
func TestFourChecksUndoCopySkipsTouchedCopies(t *testing.T) {
	cases := []struct {
		name  string
		touch func(t *testing.T, a *App, copyID, otherLib int)
	}{
		{"edited title", func(t *testing.T, a *App, copyID, _ int) {
			fcExec(t, a, `UPDATE "Links" SET "Title" = ? WHERE "Id" = ?`, "改过的标题", copyID)
		}},
		{"starred", func(t *testing.T, a *App, copyID, _ int) {
			fcExec(t, a, `UPDATE "Links" SET "IsStarred" = ? WHERE "Id" = ?`, a.db.BoolValue(true), copyID)
		}},
		{"moved", func(t *testing.T, a *App, copyID, otherLib int) {
			fcExec(t, a, `UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`, otherLib, copyID)
		}},
		{"clicked", func(t *testing.T, a *App, copyID, _ int) {
			fcExec(t, a, `UPDATE "Links" SET "ClickCount" = 1 WHERE "Id" = ?`, copyID)
		}},
		{"tag removed", func(t *testing.T, a *App, copyID, _ int) {
			fcExec(t, a, `DELETE FROM "LinkTags" WHERE "LinkId" = ?`, copyID)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp(t)
			target := insertLibraryFlags(t, a, "目标库", true, false)
			other := insertLibraryFlags(t, a, "第三库", true, false)
			id := seedLink(t, a, "开发工具", "Web", "甲", "https://a.example.com/")
			// Give the source a tag so the copy has children.
			fcExec(t, a, `INSERT INTO "Tags" ("Name") VALUES (?) ON CONFLICT ("Name") DO NOTHING`, "标签甲")
			fcExec(t, a, `INSERT INTO "LinkTags" ("LinkId","TagId") SELECT ?, "Id" FROM "Tags" WHERE "Name" = ?`, id, "标签甲")
			_, out := callUndoHandler(t, a.handleCopyLinks, undoReq("POST", "/api/admin/links/copy", fmt.Sprintf(`{"ids":[%d],"targetLibraryId":%d}`, id, target), 1))
			token := undoTokenOf(t, out)
			var copyID int
			if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "LibraryId" = ? AND "IsDeleted" = `+a.db.False()), target).Scan(&copyID); err != nil {
				t.Fatalf("找副本失败: %v", err)
			}
			tc.touch(t, a, copyID, other)
			code, out := fcUndo(t, a, token)
			if code != 200 || out["restored"] != float64(0) || out["skipped"] != float64(1) {
				t.Fatalf("副本已被触碰撤销应跳过 %d %v", code, out)
			}
			if scanBool(undoLinkField(t, a, copyID, "IsDeleted")) {
				t.Fatal("已被触碰的副本不应被撤销删除")
			}
		})
	}
}

// #5 group rename undo is GroupName-only: a concurrent edit of the
// group after the rename makes the row skip; other fields (star)
// are never written by the rename undo.
func TestFourChecksUndoGroupRenameGuards(t *testing.T) {
	a := newTestApp(t)
	id := seedLink(t, a, "旧分组", "Web", "甲", "https://a.example.com/")
	fcExec(t, a, `INSERT INTO "Groups" ("Name") VALUES (?) ON CONFLICT ("Name") DO NOTHING`, "旧分组")
	req := undoReq("PUT", "/api/admin/categories/group", `{"oldName":"旧分组","newName":"新分组"}`, 1)
	req.SetPathValue("kind", "group")
	code, out := callUndoHandler(t, a.handleRenameCategory, req)
	if code != 200 {
		t.Fatalf("改分组 %d %v", code, out)
	}
	token := undoTokenOf(t, out)
	// Concurrent: star it (not the rename's field) — undo still
	// restores the group and keeps the star.
	fcExec(t, a, `UPDATE "Links" SET "IsStarred" = ? WHERE "Id" = ?`, a.db.BoolValue(true), id)
	code, out = fcUndo(t, a, token)
	if code != 200 || out["restored"] != float64(1) {
		t.Fatalf("撤销改名 %d %v", code, out)
	}
	if got := undoLinkField(t, a, id, "GroupName"); got != "旧分组" {
		t.Fatalf("撤销改名后 GroupName = %v", got)
	}
	if !scanBool(undoLinkField(t, a, id, "IsStarred")) {
		t.Fatal("撤销改名不应覆盖并发加星")
	}

	// Rename again, then someone edits the group to a third value:
	// undo skips.
	req = undoReq("PUT", "/api/admin/categories/group", `{"oldName":"旧分组","newName":"新分组"}`, 1)
	req.SetPathValue("kind", "group")
	code, out = callUndoHandler(t, a.handleRenameCategory, req)
	if code != 200 {
		t.Fatalf("再改分组 %d %v", code, out)
	}
	token = undoTokenOf(t, out)
	fcExec(t, a, `UPDATE "Links" SET "GroupName" = ? WHERE "Id" = ?`, "第三分组", id)
	code, out = fcUndo(t, a, token)
	if code != 200 || out["restored"] != float64(0) || out["skipped"] != float64(1) {
		t.Fatalf("分组已被编辑撤销应跳过 %d %v", code, out)
	}
	if got := undoLinkField(t, a, id, "GroupName"); got != "第三分组" {
		t.Fatalf("跳过后 GroupName = %v", got)
	}
}
