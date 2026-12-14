package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// containsFold 与 findFoldEntry 用同一条 "忽略大小写即同名" 规则
// (strings.EqualFold)。下面的 U+0130 用例是两条规则分歧的证据：
// ToLower("İ") = "i"，旧的 ToLower 键去重会把 "İ" 和 "i" 当成同一个名，
// 而 EqualFold("İ", "i") = false，与数据库侧 findFoldEntry 的判定一致。
func TestContainsFold(t *testing.T) {
	if !containsFold([]string{"Linux", "Go"}, "linux") {
		t.Error("containsFold([Linux Go], linux) 应为 true")
	}
	if !containsFold([]string{"Linux"}, "LINUX") {
		t.Error("containsFold([Linux], LINUX) 应为 true")
	}
	if containsFold([]string{"Linux"}, "macOS") {
		t.Error("containsFold([Linux], macOS) 应为 false")
	}
	if containsFold([]string{"İ"}, "i") {
		t.Error("containsFold([İ], i) 应为 false：U+0130 与 i 不是同名")
	}
	if containsFold([]string{"i"}, "İ") {
		t.Error("containsFold([i], İ) 应为 false：U+0130 与 i 不是同名")
	}
	if containsFold(nil, "x") || containsFold([]string{}, "x") {
		t.Error("空列表不应包含任何值")
	}
}

// clearCategoryFixtures removes seeded dictionaries/links so empty-scan
// assertions see exactly the fixture rows.
func clearCategoryFixtures(t *testing.T, a *App) {
	t.Helper()
	for _, table := range []string{"LinkTags", "Links", "Tags", "Groups", "Platforms", "LinkTypes"} {
		if _, err := a.db.sql.Exec(`DELETE FROM "` + table + `"`); err != nil {
			t.Fatalf("清空 %s 失败: %v", table, err)
		}
	}
}

func seedCategoryUsageLink(t *testing.T, a *App, suffix string, libraryID int, group, platform, linkType string, deleted bool, submissionState int, pendingTags string) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Links"
		("SortOrder","LinkType","GroupName","Title","Url","Platform","ImportSource","IsHidden","IsDeleted","SubmissionState","PendingTags","LibraryId","CreatedAt")
		VALUES (1,?,?,?,?,?,0,?,?,?,?,?,'2026-01-01T00:00:00Z')`),
		linkType, group, "link-"+suffix, "https://example.com/"+suffix, platform,
		a.db.BoolValue(false), a.db.BoolValue(deleted), submissionState, pendingTags, libraryID)
	if err != nil {
		t.Fatalf("插入链接 %s 失败: %v", suffix, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("取链接 id 失败: %v", err)
	}
	return int(id)
}

func callEmptyCategories(t *testing.T, a *App, kind string) CategoryEmptyResult {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/admin/categories/"+kind+"/empty", nil)
	req.SetPathValue("kind", kind)
	rec := httptest.NewRecorder()
	a.handleEmptyCategories(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("空检测 %s 返回 %d（%s）", kind, rec.Code, rec.Body.String())
	}
	var out CategoryEmptyResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析空检测 %s 响应失败: %v", kind, err)
	}
	return out
}

// Empty detection counts every undeleted link (2A): whole-site hidden
// libraries and pending submissions count as usage, soft-deleted links do
// not. All four kinds share the rule.
func TestHandleEmptyCategoriesCountsAllUndeletedLinks(t *testing.T) {
	a := newTestApp(t)
	clearCategoryFixtures(t, a)
	hiddenLib := shInsertLib(t, a, "全站隐藏库", 99, true)

	for _, name := range []string{"空分组", "在用分组", "隐藏库分组", "隐藏链接分组", "已删除分组", "待审核分组", "CaseGroup", "空格分组"} {
		seedDict(t, a, "Groups", name)
	}
	for _, name := range []string{"空平台", "在用平台", "隐藏库平台", "已删除平台", "待审核平台", "CasePlatform"} {
		seedDict(t, a, "Platforms", name)
	}
	for _, name := range []string{"空形式", "在用形式", "隐藏库形式", "已删除形式", "待审核形式", "空格形式"} {
		seedDict(t, a, "LinkTypes", name)
	}
	tagIDs := map[string]int{}
	for _, name := range []string{"空标签", "在用标签", "隐藏库标签", "隐藏链接标签", "已删除标签", "待审核标签"} {
		tagIDs[name] = seedTag(t, a, name)
	}

	visible := seedCategoryUsageLink(t, a, "visible", 1, "在用分组", "在用平台", "在用形式", false, 0, "")
	linkTag(t, a, visible, tagIDs["在用标签"])
	hidden := seedCategoryUsageLink(t, a, "hidden-lib", hiddenLib, "隐藏库分组", "隐藏库平台", "隐藏库形式", false, 0, "")
	linkTag(t, a, hidden, tagIDs["隐藏库标签"])
	deleted := seedCategoryUsageLink(t, a, "deleted", 1, "已删除分组", "已删除平台", "已删除形式", true, 0, "")
	linkTag(t, a, deleted, tagIDs["已删除标签"])
	pending := seedCategoryUsageLink(t, a, "pending", 1, "待审核分组", "待审核平台", "待审核形式", false, SubmissionPending, `["待审核标签"]`)
	// The same pending link also carrying the tag formally (admin edited the
	// submission) is still one referencing link, not two.
	linkTag(t, a, pending, tagIDs["待审核标签"])
	// A hidden (IsHidden) link still counts as usage.
	hiddenLink := seedCategoryUsageLink(t, a, "hidden-link", 1, "隐藏链接分组", "", "", false, 0, "")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = ? WHERE "Id" = ?`), a.db.BoolValue(true), hiddenLink); err != nil {
		t.Fatal(err)
	}
	linkTag(t, a, hiddenLink, tagIDs["隐藏链接标签"])
	// Case-variant and space-padded atoms still count as usage.
	seedCategoryUsageLink(t, a, "case-space", 1, "其他, casegroup, 空格分组", "Other, caseplatform", " 空格形式 ", false, 0, "")

	for _, tc := range []struct {
		kind  string
		total int
		empty []string
	}{
		{"group", 8, []string{"已删除分组", "空分组"}},
		{"platform", 6, []string{"已删除平台", "空平台"}},
		{"tag", 6, []string{"已删除标签", "空标签"}},
		{"type", 6, []string{"空形式", "已删除形式"}},
	} {
		out := callEmptyCategories(t, a, tc.kind)
		if out.Kind != tc.kind || out.Total != tc.total || out.EmptyCount != len(tc.empty) || !slices.Equal(out.Empty, tc.empty) {
			t.Errorf("空检测 %s = %+v, want total %d empty %v", tc.kind, out, tc.total, tc.empty)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/admin/categories/bogus/empty", nil)
	req.SetPathValue("kind", "bogus")
	rec := httptest.NewRecorder()
	a.handleEmptyCategories(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("非法类别状态码 = %d, want 400（%s）", rec.Code, rec.Body.String())
	}
}

func callBatchDeleteCategories(t *testing.T, a *App, kind string, names []string) CategoryBatchDeleteResult {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"names": names})
	req := httptest.NewRequest(http.MethodPost, "/api/admin/categories/"+kind+"/batch-delete", strings.NewReader(string(body)))
	req.SetPathValue("kind", kind)
	rec := httptest.NewRecorder()
	a.handleBatchDeleteCategories(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("批量删除 %s 返回 %d（%s）", kind, rec.Code, rec.Body.String())
	}
	var out CategoryBatchDeleteResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析批量删除响应失败: %v", err)
	}
	return out
}

func callDeleteCategory(t *testing.T, a *App, kind, name string, force bool) *httptest.ResponseRecorder {
	t.Helper()
	target := "/api/admin/categories/" + kind + "?name=" + url.QueryEscape(name)
	if force {
		target += "&force=1"
	}
	req := httptest.NewRequest(http.MethodDelete, target, nil)
	req.SetPathValue("kind", kind)
	rec := httptest.NewRecorder()
	a.handleDeleteCategory(rec, req)
	return rec
}

// Cleanup rechecks usage at delete time under the same scope: items used by
// undeleted links (including pending tag snapshots) are skipped, items used
// only by soft-deleted links delete cleanly with no orphan associations.
func TestEmptyCategoryCleanupRechecksUsage(t *testing.T) {
	a := newTestApp(t)
	clearCategoryFixtures(t, a)

	for _, name := range []string{"空分组A", "空分组B", "在用分组", "已删除分组", "已删除单删分组"} {
		seedDict(t, a, "Groups", name)
	}
	seedTag(t, a, "空标签")
	pendingTag := seedTag(t, a, "待审核标签")
	deletedTag := seedTag(t, a, "已删除标签")

	seedCategoryUsageLink(t, a, "used", 1, "在用分组", "", "", false, 0, "")
	deleted := seedCategoryUsageLink(t, a, "deleted-only", 1, "已删除分组,已删除单删分组", "", "", true, 0, "")
	linkTag(t, a, deleted, deletedTag)
	pendingOnly := seedCategoryUsageLink(t, a, "pending-only", 1, "", "", "", false, SubmissionPending, `["待审核标签"]`)
	linkTag(t, a, pendingOnly, pendingTag)

	out := callBatchDeleteCategories(t, a, "group", []string{"空分组A", "在用分组", "已删除分组", "不存在分组"})
	if !slices.Contains(out.Deleted, "空分组A") || !slices.Contains(out.Deleted, "已删除分组") ||
		!slices.Contains(out.Skipped, "在用分组") || !slices.Contains(out.Skipped, "不存在分组") {
		t.Fatalf("分组批量删除 = %+v, want deleted 空分组A/已删除分组, skipped 在用分组/不存在分组", out)
	}

	// Became used after the scan: the delete-time recheck must skip it.
	seedCategoryUsageLink(t, a, "became-used", 1, "空分组B", "", "", false, 0, "")
	out = callBatchDeleteCategories(t, a, "group", []string{"空分组B"})
	if len(out.Deleted) != 0 || !slices.Contains(out.Skipped, "空分组B") {
		t.Fatalf("变在用后批量删除 = %+v, want skipped 空分组B", out)
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "Groups" WHERE "Name" = '空分组B'`); n != 1 {
		t.Fatalf("空分组B 应保留，实际行数 %d", n)
	}

	out = callBatchDeleteCategories(t, a, "tag", []string{"空标签", "待审核标签", "已删除标签"})
	if !slices.Contains(out.Deleted, "空标签") || !slices.Contains(out.Deleted, "已删除标签") ||
		!slices.Contains(out.Skipped, "待审核标签") {
		t.Fatalf("标签批量删除 = %+v, want deleted 空标签/已删除标签, skipped 待审核标签", out)
	}
	if n := countRows(t, a, fmt.Sprintf(`SELECT COUNT(*) FROM "LinkTags" WHERE "TagId" = %d`, deletedTag)); n != 0 {
		t.Fatalf("已删除标签的关联应一并清除，实际剩 %d", n)
	}

	// Single delete follows the same scope.
	if rec := callDeleteCategory(t, a, "group", "已删除单删分组", false); rec.Code != http.StatusNoContent {
		t.Fatalf("单删仅已删除链接引用的分组返回 %d（%s）", rec.Code, rec.Body.String())
	}
	rec := callDeleteCategory(t, a, "tag", "待审核标签", false)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"inUse":1`) {
		t.Fatalf("单删待审核标签返回 %d（%s）, want 409 inUse 1", rec.Code, rec.Body.String())
	}
	if rec := callDeleteCategory(t, a, "tag", "待审核标签", true); rec.Code != http.StatusNoContent {
		t.Fatalf("强制删除待审核标签返回 %d（%s）", rec.Code, rec.Body.String())
	}
	// The submission snapshot is submission data: it stays, and approval
	// recreates the tag from it.
	if n := countRows(t, a, `SELECT COUNT(*) FROM "Links" WHERE "PendingTags" LIKE '%待审核标签%'`); n != 1 {
		t.Fatalf("PendingTags 快照应保留，实际命中 %d", n)
	}
}

// Legacy dirty dictionary rows (padded / over-long / empty names) appear in
// empty detection verbatim and must delete exactly the row named; a padded
// row whose clean spelling is in use is the same logical item and is not
// reported empty.
func TestEmptyCategoryDirtyNames(t *testing.T) {
	a := newTestApp(t)
	clearCategoryFixtures(t, a)
	seedDict(t, a, "Groups", " 脏空分组 ")
	seedDict(t, a, "Groups", "Web")
	seedDict(t, a, "Groups", " Web ")
	seedDict(t, a, "Groups", "")
	longTag := strings.Repeat("长", 201)
	seedTag(t, a, longTag)
	seedCategoryUsageLink(t, a, "web", 1, "Web", "", "", false, 0, "")

	out := callEmptyCategories(t, a, "group")
	if !slices.Contains(out.Empty, " 脏空分组 ") || !slices.Contains(out.Empty, "") ||
		slices.Contains(out.Empty, "Web") || slices.Contains(out.Empty, " Web ") {
		t.Fatalf("脏名空检测 = %+v, want empty 含 脏空分组/空名, 不含 Web/空格Web", out)
	}
	res := callBatchDeleteCategories(t, a, "group", []string{" 脏空分组 ", ""})
	if len(res.Deleted) != 2 || len(res.Skipped) != 0 {
		t.Fatalf("脏名批量删除 = %+v, want deleted 2 skipped 0", res)
	}
	if dictHas(t, a, "Groups", " 脏空分组 ") || dictHas(t, a, "Groups", "") {
		t.Error("脏行应已删除")
	}
	if !dictHas(t, a, "Groups", "Web") || !dictHas(t, a, "Groups", " Web ") {
		t.Error("在用的 Web 与其空格变体不应被误删")
	}
	res = callBatchDeleteCategories(t, a, "tag", []string{longTag})
	if len(res.Deleted) != 1 {
		t.Fatalf("超长标签批量删除 = %+v, want deleted 1", res)
	}
}

// Case variants are one logical item across empty detection and single
// delete: deleting the unused spelling while the other is in use conflicts.
func TestDeleteCategoryCaseVariantInUse(t *testing.T) {
	a := newTestApp(t)
	clearCategoryFixtures(t, a)
	seedTag(t, a, "Web")
	webTag := seedTag(t, a, "web")
	link := seedCategoryUsageLink(t, a, "web", 1, "", "", "", false, 0, "")
	linkTag(t, a, link, webTag)
	if rec := callDeleteCategory(t, a, "tag", "Web", false); rec.Code != http.StatusConflict {
		t.Fatalf("单删大小写变体在用标签返回 %d（%s）, want 409", rec.Code, rec.Body.String())
	}
}

// Deleting an empty item must stick across restarts: startup backfill reads
// undeleted links only, and built-in link types seed on first startup only.
func TestEmptyCategoryDeleteDoesNotReviveOnRestart(t *testing.T) {
	a := newTestApp(t)
	clearCategoryFixtures(t, a)
	seedCategoryUsageLink(t, a, "deleted-only", 1, "已删除分组", "已删除平台", "已删除形式", true, 0, "")
	if err := a.db.backfillCategories(); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	for _, tc := range []struct{ table, name string }{
		{"Groups", "已删除分组"},
		{"Platforms", "已删除平台"},
		{"LinkTypes", "已删除形式"},
		{"LinkTypes", "磁力"},
	} {
		if dictHas(t, a, tc.table, tc.name) {
			t.Errorf("%s 不应回填/复活 %q", tc.table, tc.name)
		}
	}
	// Full Init on an existing install must not revive built-ins either.
	if err := a.db.Init(func(string, ...any) {}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if dictHas(t, a, "LinkTypes", "磁力") {
		t.Error("重启 Init 不应复活已删除的内置链接形式")
	}
}
