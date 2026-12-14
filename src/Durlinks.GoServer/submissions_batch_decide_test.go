package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// seedTestBatch creates one pending batch with a single pending link and returns the batch id.
func seedTestBatch(t *testing.T, a *App, libID int, ip, title, url string) int {
	t.Helper()
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	sid, _, err := a.createSubmission(tx, ip, "test-agent", libID, 1, "[]")
	if err != nil {
		t.Fatalf("创建投稿失败: %v", err)
	}
	if _, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: title,
		URL: url, LibraryID: &libID,
		SubmissionID: &sid, SubmissionState: SubmissionPending,
	}); err != nil {
		t.Fatalf("创建投稿条目失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return sid
}

// The batch search matches code, IP, item title and item URL — and a literal %
// must not act as a wildcard.
func TestQuerySubmissionBatchesSearch(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	sid1 := seedTestBatch(t, a, *libID, "203.0.113.7", "猫咪导航站", "https://cats.example.com/")
	sid2 := seedTestBatch(t, a, *libID, "198.51.100.9", "狗狗资源库", "https://dogs.example.com/")
	_ = sid2

	cases := []struct {
		q    string
		want int
	}{
		{"203.0.113", 1},        // by IP prefix
		{"198.51.100.9", 1},     // by full IP
		{"猫咪", 1},               // by item title
		{"dogs.example.com", 1}, // by item URL
		{"不存在的关键词", 0},          // no match
		{"%", 0},                // literal %, must not match everything
		{"", 2},                 // empty q lists all
	}
	for _, c := range cases {
		items, total, _, err := a.querySubmissionBatches(-1, 1, 20, c.q)
		if err != nil {
			t.Fatalf("q=%q 查询失败: %v", c.q, err)
		}
		if total != c.want || len(items) != c.want {
			t.Fatalf("q=%q 应返回 %d 条，实际 total=%d items=%d", c.q, c.want, total, len(items))
		}
	}

	// Search by the generated batch code.
	batches, _, _, err := a.querySubmissionBatches(-1, 1, 20, "")
	if err != nil {
		t.Fatal(err)
	}
	var code1 string
	for _, b := range batches {
		if b.ID == sid1 {
			code1 = b.Code
		}
	}
	if code1 == "" {
		t.Fatal("未找到第一批投稿的编号")
	}
	if _, total, _, err := a.querySubmissionBatches(-1, 1, 20, code1); err != nil || total != 1 {
		t.Fatalf("按编号 %q 搜索应返回 1 条，实际 total=%d err=%v", code1, total, err)
	}
}

// The multi-batch decide endpoint approves several batches at once, reports a
// nonexistent id in failed and an already-decided id in already (P3-6/L3),
// and rejects empty / oversized selections.
func TestHandleAdminBatchDecide(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	sid1 := seedTestBatch(t, a, *libID, "203.0.113.7", "猫咪导航站", "https://cats.example.com/")
	sid2 := seedTestBatch(t, a, *libID, "198.51.100.9", "狗狗资源库", "https://dogs.example.com/")

	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/admin/submissions/batches/decide", strings.NewReader(body))
		rec := httptest.NewRecorder()
		a.handleAdminBatchDecide(rec, req)
		return rec
	}

	// Approve both, plus a nonexistent id: the good ones still go through, and the
	// unknown id is reported in failed (P3-6/L3: no longer a silent no-op).
	rec := call(fmt.Sprintf(`{"ids":[%d,%d,999999],"approve":true}`, sid1, sid2))
	if rec.Code != http.StatusOK {
		t.Fatalf("批量通过返回 %d（%s）", rec.Code, rec.Body.String())
	}
	var resp struct {
		Affected int   `json:"affected"`
		Failed   []int `json:"failed"`
		Already  []int `json:"already"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析返回失败: %v", err)
	}
	if resp.Affected != 2 {
		t.Fatalf("应通过 2 条，实际 affected=%d", resp.Affected)
	}
	if len(resp.Failed) != 1 || resp.Failed[0] != 999999 {
		t.Fatalf("不存在的 id 应进 failed=[999999]，实际 failed=%v", resp.Failed)
	}
	if len(resp.Already) != 0 {
		t.Fatalf("首次审核不应有 already，实际 already=%v", resp.Already)
	}
	// Deciding the same batches again: nothing new is affected, both ids land
	// in already instead of looking like a second success.
	rec = call(fmt.Sprintf(`{"ids":[%d,%d],"approve":true}`, sid1, sid2))
	if rec.Code != http.StatusOK {
		t.Fatalf("重复批量通过返回 %d（%s）", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析返回失败: %v", err)
	}
	if resp.Affected != 0 || len(resp.Already) != 2 || len(resp.Failed) != 0 {
		t.Fatalf("重复审核应 affected=0 already=[%d %d] failed=[]，实际 %+v", sid1, sid2, resp)
	}
	for _, sid := range []int{sid1, sid2} {
		var status int
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Status" FROM "Submissions" WHERE "Id" = ?`), sid).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != BatchApproved {
			t.Fatalf("批次 %d 审核后状态应为已通过，实际 %d", sid, status)
		}
	}

	// Empty selection and oversized selection are rejected outright.
	if rec := call(`{"ids":[],"approve":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("空选择应返回 400，实际 %d", rec.Code)
	}
	ids := make([]string, 0, 101)
	for i := 0; i < 101; i++ {
		ids = append(ids, "1")
	}
	if rec := call(`{"ids":[` + strings.Join(ids, ",") + `],"approve":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("超过 100 批应返回 400，实际 %d", rec.Code)
	}
}

// 1C: approving a batch with useAi adopts the given AI titles/tags for the
// matching pending links only — a payload entry naming a link from another
// batch is ignored, and an entry with no title/tags changes nothing.
func TestHandleAdminBatchDecisionAdoptAI(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	sidA := seedTestBatch(t, a, *libID, "203.0.113.7", "投稿原标题一", "https://a1.example.com/")
	sidB := seedTestBatch(t, a, *libID, "198.51.100.9", "投稿原标题B", "https://b1.example.com/")

	// A second pending link in batch A (seedTestBatch creates one).
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.insertLink(tx, &Link{
		SortOrder: 2, LinkType: "普通网址", GroupName: "未分类", Title: "投稿原标题二",
		URL: "https://a2.example.com/", LibraryID: libID,
		SubmissionID: &sidA, SubmissionState: SubmissionPending,
	}); err != nil {
		tx.Rollback()
		t.Fatalf("创建第二条投稿条目失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	linkIDs := func(sid int) []int {
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "SubmissionId" = ? ORDER BY "Id"`), sid)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []int
		for rows.Next() {
			var id int
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		return ids
	}
	idsA := linkIDs(sidA)
	idsB := linkIDs(sidB)
	if len(idsA) != 2 || len(idsB) != 1 {
		t.Fatalf("A 批应有 2 条、B 批应有 1 条，实际 A=%v B=%v", idsA, idsB)
	}
	titleOf := func(id int) string {
		var title string
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title" FROM "Links" WHERE "Id" = ?`), id).Scan(&title); err != nil {
			t.Fatal(err)
		}
		return title
	}
	tagsOf := func(id int) []string {
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT t."Name" FROM "LinkTags" lt JOIN "Tags" t ON t."Id" = lt."TagId" WHERE lt."LinkId" = ? ORDER BY t."Name"`), id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var tags []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			tags = append(tags, name)
		}
		return tags
	}

	// Approve A with adoption: A1 gets an AI title + tags, A2's entry carries
	// nothing (stays as submitted), and B1's entry must be ignored.
	body := fmt.Sprintf(`{"useAi":true,"items":[
		{"linkId":%d,"title":"AI 标题一","tags":["AI标签1","AI标签2"]},
		{"linkId":%d,"title":"","tags":[]},
		{"linkId":%d,"title":"不应采用","tags":["不应采用"]}]}`, idsA[0], idsA[1], idsB[0])
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/batches/%d/approve", sidA), strings.NewReader(body))
	req.SetPathValue("id", strconv.Itoa(sidA))
	rec := httptest.NewRecorder()
	a.handleAdminBatchDecision(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("采用 AI 通过返回 %d（%s）", rec.Code, rec.Body.String())
	}
	var resp struct {
		Affected int `json:"affected"`
		Adopted  int `json:"adopted"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析返回失败: %v", err)
	}
	if resp.Affected != 2 || resp.Adopted != 1 {
		t.Fatalf("应 affected=2 adopted=1，实际 %+v", resp)
	}
	if got := titleOf(idsA[0]); got != "AI 标题一" {
		t.Fatalf("A1 标题应被 AI 标题替换，实际 %q", got)
	}
	if got := tagsOf(idsA[0]); len(got) != 2 || got[0] != "AI标签1" || got[1] != "AI标签2" {
		t.Fatalf("A1 标签应为 AI 标签，实际 %v", got)
	}
	if got := titleOf(idsA[1]); got != "投稿原标题二" {
		t.Fatalf("A2 无 AI 内容时标题应保持原文案，实际 %q", got)
	}
	if got := titleOf(idsB[0]); got != "投稿原标题B" {
		t.Fatalf("B1 不在 A 批，标题不应被改动，实际 %q", got)
	}

	// Plain approval without a body (old callers) still works and reports adopted=0.
	req = httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/batches/%d/approve", sidB), nil)
	req.SetPathValue("id", strconv.Itoa(sidB))
	rec = httptest.NewRecorder()
	a.handleAdminBatchDecision(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("无 body 通过返回 %d（%s）", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析返回失败: %v", err)
	}
	if resp.Affected != 1 || resp.Adopted != 0 {
		t.Fatalf("无 body 通过应 affected=1 adopted=0，实际 %+v", resp)
	}
	if got := titleOf(idsB[0]); got != "投稿原标题B" {
		t.Fatalf("无 body 通过后标题应保持原文案，实际 %q", got)
	}
}

// P2-2: edge branches of the 1C adoption — reject ignores useAi, title-only
// and tags-only adoption, long-title truncation, duplicate linkId (last
// wins), weak (bare-domain) titles skipped, and a link decided before the
// batch approval is skipped.
func TestHandleAdminBatchDecisionAdoptAIEdge(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	titleOf := func(id int) string {
		var title string
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title" FROM "Links" WHERE "Id" = ?`), id).Scan(&title); err != nil {
			t.Fatal(err)
		}
		return title
	}
	tagsOf := func(id int) []string {
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT t."Name" FROM "LinkTags" lt JOIN "Tags" t ON t."Id" = lt."TagId" WHERE lt."LinkId" = ? ORDER BY t."Name"`), id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var tags []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			tags = append(tags, name)
		}
		return tags
	}
	pendingTagsOf := func(id int) string {
		var tags string
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COALESCE("PendingTags",'') FROM "Links" WHERE "Id" = ?`), id).Scan(&tags); err != nil {
			t.Fatal(err)
		}
		return tags
	}
	isDeleted := func(id int) bool {
		var d bool
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "IsDeleted" FROM "Links" WHERE "Id" = ?`), id).Scan(&d); err != nil {
			t.Fatal(err)
		}
		return d
	}

	// One batch with five pending links, one per branch.
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	sid, _, err := a.createSubmission(tx, "203.0.113.7", "test-agent", *libID, 1, "[]")
	if err != nil {
		tx.Rollback()
		t.Fatalf("创建投稿失败: %v", err)
	}
	seeds := []struct {
		title, url, pendingTags string
	}{
		{"标题一", "https://t1.example.com/", `["旧标签"]`}, // title-only adopt
		{"标题二", "https://t2.example.com/", ""},        // tags-only adopt
		{"标题三", "https://t3.example.com/", ""},        // long-title truncation
		{"标题四", "https://t4.example.com/", ""},        // duplicate linkId
		{"标题五", "https://t5.example.com/", ""},        // weak title skipped
	}
	var ids []int
	for i, s := range seeds {
		id, err := a.insertLink(tx, &Link{
			SortOrder: i + 1, LinkType: "普通网址", GroupName: "未分类", Title: s.title,
			URL: s.url, LibraryID: libID, PendingTags: s.pendingTags,
			SubmissionID: &sid, SubmissionState: SubmissionPending,
		})
		if err != nil {
			tx.Rollback()
			t.Fatalf("创建投稿条目失败: %v", err)
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	longTitle := strings.Repeat("长", 250)
	body := fmt.Sprintf(`{"useAi":true,"items":[
		{"linkId":%d,"title":"AI 标题一","tags":[]},
		{"linkId":%d,"title":"","tags":["AI标签2"]},
		{"linkId":%d,"title":%q,"tags":[]},
		{"linkId":%d,"title":"旧 AI 标题","tags":[]},
		{"linkId":%d,"title":"新 AI 标题","tags":[]},
		{"linkId":%d,"title":"t5.example.com","tags":["AI标签5"]}]}`,
		ids[0], ids[1], ids[2], longTitle, ids[3], ids[3], ids[4])
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/batches/%d/approve", sid), strings.NewReader(body))
	req.SetPathValue("id", strconv.Itoa(sid))
	rec := httptest.NewRecorder()
	a.handleAdminBatchDecision(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("边缘分支通过返回 %d（%s）", rec.Code, rec.Body.String())
	}
	var resp struct {
		Affected int `json:"affected"`
		Adopted  int `json:"adopted"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析返回失败: %v", err)
	}
	if resp.Affected != 5 || resp.Adopted != 5 {
		t.Fatalf("应 affected=5 adopted=5，实际 %+v", resp)
	}
	// Title-only: AI title applied, the submitted PendingTags still applied.
	if got := titleOf(ids[0]); got != "AI 标题一" {
		t.Fatalf("标题一应被 AI 标题替换，实际 %q", got)
	}
	if got := tagsOf(ids[0]); len(got) != 1 || got[0] != "旧标签" {
		t.Fatalf("标题一只采用标题时投稿标签应保留，实际 %v", got)
	}
	if got := pendingTagsOf(ids[0]); got != "" {
		t.Fatalf("标题一通过后 PendingTags 应清空，实际 %q", got)
	}
	// Tags-only: title stays, AI tags replace (and PendingTags is cleared).
	if got := titleOf(ids[1]); got != "标题二" {
		t.Fatalf("标题二只采用标签时标题应保持原文案，实际 %q", got)
	}
	if got := tagsOf(ids[1]); len(got) != 1 || got[0] != "AI标签2" {
		t.Fatalf("标题二标签应为 AI 标签，实际 %v", got)
	}
	if got := pendingTagsOf(ids[1]); got != "" {
		t.Fatalf("标题二通过后 PendingTags 应清空，实际 %q", got)
	}
	// Long title: truncated to 200 runes + "…" (the shared truncateRunes shape).
	if got := titleOf(ids[2]); utf8.RuneCountInString(got) != 201 || !strings.HasSuffix(got, "…") || !strings.HasPrefix(got, strings.Repeat("长", 200)) {
		t.Fatalf("超长标题应截断为 200 runes + …，实际 %d runes %q", utf8.RuneCountInString(got), got)
	}
	// Duplicate linkId: last entry wins.
	if got := titleOf(ids[3]); got != "新 AI 标题" {
		t.Fatalf("重复 linkId 应以后一条为准，实际 %q", got)
	}
	// Weak (bare-domain) title: skipped, but its tags are still adopted.
	if got := titleOf(ids[4]); got != "标题五" {
		t.Fatalf("裸域名弱标题不应覆盖投稿原标题，实际 %q", got)
	}
	if got := tagsOf(ids[4]); len(got) != 1 || got[0] != "AI标签5" {
		t.Fatalf("弱标题条目的标签仍应采用，实际 %v", got)
	}

	// Reject with a useAi body: adoption is ignored, adopted=0, the link is
	// soft-deleted with its original title.
	sidR := seedTestBatch(t, a, *libID, "203.0.113.8", "待拒标题", "https://r.example.com/")
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "SubmissionId" = ?`), sidR)
	if err != nil {
		t.Fatal(err)
	}
	var rid int
	for rows.Next() {
		if err := rows.Scan(&rid); err != nil {
			t.Fatal(err)
		}
	}
	rows.Close()
	body = fmt.Sprintf(`{"useAi":true,"items":[{"linkId":%d,"title":"AI 标题","tags":["AI标签"]}]}`, rid)
	req = httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/batches/%d/reject", sidR), strings.NewReader(body))
	req.SetPathValue("id", strconv.Itoa(sidR))
	rec = httptest.NewRecorder()
	a.handleAdminBatchDecision(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("带 useAi 拒绝返回 %d（%s）", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析返回失败: %v", err)
	}
	if resp.Affected != 1 || resp.Adopted != 0 {
		t.Fatalf("带 useAi 拒绝应 affected=1 adopted=0，实际 %+v", resp)
	}
	if got := titleOf(rid); got != "待拒标题" {
		t.Fatalf("拒绝时标题不应被改动，实际 %q", got)
	}
	if !isDeleted(rid) {
		t.Fatal("拒绝后链接应被软删除")
	}

	// A link decided singly before the batch approval is skipped by adoption.
	sidP := seedTestBatch(t, a, *libID, "203.0.113.9", "预决标题一", "https://p1.example.com/")
	tx, err = a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	pid2, err := a.insertLink(tx, &Link{
		SortOrder: 2, LinkType: "普通网址", GroupName: "未分类", Title: "预决标题二",
		URL: "https://p2.example.com/", LibraryID: libID,
		SubmissionID: &sidP, SubmissionState: SubmissionPending,
	})
	if err != nil {
		tx.Rollback()
		t.Fatalf("创建第二条投稿条目失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rows, err = a.db.sql.Query(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "SubmissionId" = ? ORDER BY "Id"`), sidP)
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		pids = append(pids, id)
	}
	rows.Close()
	_ = pid2
	// Single-entry approve for the first link (row-level approve path).
	req = httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/%d/approve", pids[0]), nil)
	req.SetPathValue("id", strconv.Itoa(pids[0]))
	rec = httptest.NewRecorder()
	a.handleApproveSubmission(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("单条通过返回 %d（%s）", rec.Code, rec.Body.String())
	}
	// Batch approve with adoption for both: only the still-pending one adopts.
	body = fmt.Sprintf(`{"useAi":true,"items":[
		{"linkId":%d,"title":"AI 预决一","tags":[]},
		{"linkId":%d,"title":"AI 预决二","tags":[]}]}`, pids[0], pids[1])
	req = httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/batches/%d/approve", sidP), strings.NewReader(body))
	req.SetPathValue("id", strconv.Itoa(sidP))
	rec = httptest.NewRecorder()
	a.handleAdminBatchDecision(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("部分已决批次通过返回 %d（%s）", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析返回失败: %v", err)
	}
	if resp.Affected != 1 || resp.Adopted != 1 {
		t.Fatalf("部分已决批次应 affected=1 adopted=1，实际 %+v", resp)
	}
	if got := titleOf(pids[0]); got != "预决标题一" {
		t.Fatalf("已单条通过的链接标题不应被批量采用改动，实际 %q", got)
	}
	if got := titleOf(pids[1]); got != "AI 预决二" {
		t.Fatalf("仍待审核的链接标题应被采用，实际 %q", got)
	}
}

// Single-entry adoption (1C extension): approve with a useAi body adopts the
// AI title/tags for that one link; weak (bare-domain) titles are skipped but
// their tags still adopt; reject ignores the body; no body means plain
// approval with the submitted text.
func TestHandleApproveSubmissionAdoptAI(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	titleOf := func(id int) string {
		var title string
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title" FROM "Links" WHERE "Id" = ?`), id).Scan(&title); err != nil {
			t.Fatal(err)
		}
		return title
	}
	tagsOf := func(id int) []string {
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT t."Name" FROM "LinkTags" lt JOIN "Tags" t ON t."Id" = lt."TagId" WHERE lt."LinkId" = ? ORDER BY t."Name"`), id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var tags []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			tags = append(tags, name)
		}
		return tags
	}
	pendingTagsOf := func(id int) string {
		var tags string
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COALESCE("PendingTags",'') FROM "Links" WHERE "Id" = ?`), id).Scan(&tags); err != nil {
			t.Fatal(err)
		}
		return tags
	}
	isDeleted := func(id int) bool {
		var d bool
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "IsDeleted" FROM "Links" WHERE "Id" = ?`), id).Scan(&d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	decideSingle := func(id int, approve bool, body string) (int, int) {
		var rdr *strings.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		action := "approve"
		if !approve {
			action = "reject"
		}
		var req *http.Request
		if rdr != nil {
			req = httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/%d/%s", id, action), rdr)
		} else {
			req = httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/%d/%s", id, action), nil)
		}
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		if approve {
			a.handleApproveSubmission(rec, req)
		} else {
			a.handleRejectSubmission(rec, req)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("单条%s返回 %d（%s）", action, rec.Code, rec.Body.String())
		}
		var resp struct {
			State   int `json:"state"`
			Adopted int `json:"adopted"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析返回失败: %v", err)
		}
		return resp.State, resp.Adopted
	}

	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	sid, _, err := a.createSubmission(tx, "203.0.113.10", "test-agent", *libID, 1, "[]")
	if err != nil {
		tx.Rollback()
		t.Fatalf("创建投稿失败: %v", err)
	}
	seeds := []struct {
		title, url, pendingTags string
	}{
		{"原标题一", "https://s1.example.com/", `["旧标签"]`}, // full adopt
		{"原标题二", "https://s2.example.com/", ""},        // weak title + tags
		{"原标题三", "https://s3.example.com/", ""},        // plain approve
	}
	var ids []int
	for i, s := range seeds {
		id, err := a.insertLink(tx, &Link{
			SortOrder: i + 1, LinkType: "普通网址", GroupName: "未分类", Title: s.title,
			URL: s.url, LibraryID: libID, PendingTags: s.pendingTags,
			SubmissionID: &sid, SubmissionState: SubmissionPending,
		})
		if err != nil {
			tx.Rollback()
			t.Fatalf("创建投稿条目失败: %v", err)
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Full adoption on a single approve.
	state, adopted := decideSingle(ids[0], true,
		fmt.Sprintf(`{"useAi":true,"items":[{"linkId":%d,"title":"AI 单条标题","tags":["AI单条"]}]}`, ids[0]))
	if state != SubmissionApproved || adopted != 1 {
		t.Fatalf("单条采用通过应 state=2 adopted=1，实际 state=%d adopted=%d", state, adopted)
	}
	if got := titleOf(ids[0]); got != "AI 单条标题" {
		t.Fatalf("单条采用后标题应为 AI 标题，实际 %q", got)
	}
	if got := tagsOf(ids[0]); len(got) != 1 || got[0] != "AI单条" {
		t.Fatalf("单条采用后标签应为 AI 标签，实际 %v", got)
	}
	if got := pendingTagsOf(ids[0]); got != "" {
		t.Fatalf("单条采用通过后 PendingTags 应清空，实际 %q", got)
	}
	// Weak title: skipped, tags still adopted.
	state, adopted = decideSingle(ids[1], true,
		fmt.Sprintf(`{"useAi":true,"items":[{"linkId":%d,"title":"s2.example.com","tags":["AI标签2"]}]}`, ids[1]))
	if state != SubmissionApproved || adopted != 1 {
		t.Fatalf("弱标题单条通过应 state=2 adopted=1，实际 state=%d adopted=%d", state, adopted)
	}
	if got := titleOf(ids[1]); got != "原标题二" {
		t.Fatalf("裸域名弱标题不应覆盖投稿原标题，实际 %q", got)
	}
	if got := tagsOf(ids[1]); len(got) != 1 || got[0] != "AI标签2" {
		t.Fatalf("弱标题条目的标签仍应采用，实际 %v", got)
	}
	// No body: plain approval, adopted=0.
	state, adopted = decideSingle(ids[2], true, "")
	if state != SubmissionApproved || adopted != 0 {
		t.Fatalf("无 body 单条通过应 state=2 adopted=0，实际 state=%d adopted=%d", state, adopted)
	}
	if got := titleOf(ids[2]); got != "原标题三" {
		t.Fatalf("无 body 单条通过标题应保持原文案，实际 %q", got)
	}
	// Reject with a useAi body: adoption is ignored.
	sidR := seedTestBatch(t, a, *libID, "203.0.113.11", "待拒标题", "https://sr.example.com/")
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "SubmissionId" = ?`), sidR)
	if err != nil {
		t.Fatal(err)
	}
	var rid int
	for rows.Next() {
		if err := rows.Scan(&rid); err != nil {
			t.Fatal(err)
		}
	}
	rows.Close()
	state, adopted = decideSingle(rid, false,
		fmt.Sprintf(`{"useAi":true,"items":[{"linkId":%d,"title":"AI 标题","tags":["AI标签"]}]}`, rid))
	if state != SubmissionRejected || adopted != 0 {
		t.Fatalf("带 useAi 单条拒绝应 state=3 adopted=0，实际 state=%d adopted=%d", state, adopted)
	}
	if got := titleOf(rid); got != "待拒标题" {
		t.Fatalf("单条拒绝时标题不应被改动，实际 %q", got)
	}
	if !isDeleted(rid) {
		t.Fatal("单条拒绝后链接应被软删除")
	}
}

// Narrow single-adopt logic L3: the single endpoint's missing branches —
// overlong title truncation, 409 on an already-decided link with useAi,
// duplicate linkId (last wins).
func TestHandleApproveSubmissionAdoptAIEdge(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	titleOf := func(id int) string {
		var title string
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Title" FROM "Links" WHERE "Id" = ?`), id).Scan(&title); err != nil {
			t.Fatal(err)
		}
		return title
	}
	approveRaw := func(id int, body string) int {
		req := httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/%d/approve", id), strings.NewReader(body))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleApproveSubmission(rec, req)
		return rec.Code
	}
	seed := func(title, url string) int {
		sid := seedTestBatch(t, a, *libID, "203.0.113.24", title, url)
		var id int
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "SubmissionId" = ?`), sid).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Overlong AI title is truncated to the 200-rune cap (plus the "…" the
	// shared helper appends), not stored whole and not rejected.
	longID := seed("超长标题", "https://long.example.com/")
	longTitle := strings.Repeat("长", 250)
	if code := approveRaw(longID, fmt.Sprintf(`{"useAi":true,"items":[{"linkId":%d,"title":%q,"tags":[]}]}`, longID, longTitle)); code != http.StatusOK {
		t.Fatalf("超长标题单条通过应 200，实际 %d", code)
	}
	if got := titleOf(longID); utf8.RuneCountInString(got) != 201 || !strings.HasPrefix(got, strings.Repeat("长", 200)) {
		t.Errorf("超长标题应截断为 201 runes（200 + …），实际 %d runes: %q", utf8.RuneCountInString(got), got)
	}

	// Duplicate linkId: last one wins, counted once.
	dupID := seed("重复ID", "https://dup.example.com/")
	if code := approveRaw(dupID, fmt.Sprintf(`{"useAi":true,"items":[{"linkId":%d,"title":"第一个","tags":[]},{"linkId":%d,"title":"第二个","tags":[]}]}`, dupID, dupID)); code != http.StatusOK {
		t.Fatalf("重复 linkId 单条通过应 200，实际 %d", code)
	}
	if got := titleOf(dupID); got != "第二个" {
		t.Errorf("重复 linkId 应以最后一条为准，实际 %q", got)
	}

	// Already-decided link with a useAi body: 409, adoption not applied.
	if code := approveRaw(dupID, fmt.Sprintf(`{"useAi":true,"items":[{"linkId":%d,"title":"事后改名","tags":[]}]}`, dupID)); code != http.StatusConflict {
		t.Errorf("已决条目带 useAi 通过应 409，实际 %d", code)
	}
	if got := titleOf(dupID); got != "第二个" {
		t.Errorf("409 后标题不应变化，实际 %q", got)
	}
}

// M1 (global logic 2026-12-10): approval clears any probe state the row
// accumulated — a freshly approved link starts clean, so one later failure
// cannot re-hide it. Covers both the single-entry and the batch path.
func TestApprovalClearsProbeState(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	dirty := func(id int) {
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckStatus" = ?, "CheckHttp" = 403,
			"CheckError" = 'blocked', "CheckLatency" = 120, "CheckedAt" = ?, "CheckFailedAt" = ?,
			"CheckFailStreak" = 3, "CheckAi" = 'ai', "CheckAiAt" = ? WHERE "Id" = ?`),
			checkBroken, isoTime(time.Now()), isoTime(time.Now()), isoTime(time.Now()), id); err != nil {
			t.Fatalf("设置探测脏状态失败: %v", err)
		}
	}
	clean := func(id int) {
		var status, failedAt, checkedAt, ai, aiAt sql.NullString
		var streak int
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckStatus", "CheckFailStreak",
			"CheckFailedAt", "CheckedAt", "CheckAi", "CheckAiAt" FROM "Links" WHERE "Id" = ?`), id).
			Scan(&status, &streak, &failedAt, &checkedAt, &ai, &aiAt); err != nil {
			t.Fatal(err)
		}
		if status.String != "" || streak != 0 || failedAt.Valid || checkedAt.Valid || ai.String != "" || aiAt.Valid {
			t.Errorf("通过后探测状态应清空，实际 status=%q streak=%d failedAt=%v checkedAt=%v ai=%q aiAt=%v",
				status.String, streak, failedAt.Valid, checkedAt.Valid, ai.String, aiAt.Valid)
		}
	}
	linkIDOf := func(sid int) int {
		var id int
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "SubmissionId" = ?`), sid).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Single-entry approve.
	sid := seedTestBatch(t, a, *libID, "203.0.113.20", "单条标题", "https://single.example.com/")
	id := linkIDOf(sid)
	dirty(id)
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/%d/approve", id), nil)
	req.SetPathValue("id", strconv.Itoa(id))
	rec := httptest.NewRecorder()
	a.handleApproveSubmission(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("单条通过返回 %d（%s）", rec.Code, rec.Body.String())
	}
	clean(id)

	// Batch approve.
	sid = seedTestBatch(t, a, *libID, "203.0.113.21", "批量标题", "https://batch.example.com/")
	id = linkIDOf(sid)
	dirty(id)
	req = httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/batches/%d/approve", sid), nil)
	req.SetPathValue("id", strconv.Itoa(sid))
	rec = httptest.NewRecorder()
	a.handleAdminBatchDecision(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("整批通过返回 %d（%s）", rec.Code, rec.Body.String())
	}
	clean(id)
}

// M2 (global logic 2026-12-10): a pending submission must never be
// published by flipping its hide flag — the single toggle refuses it, the
// batch toggle skips it and reports the skip, and the public list excludes
// it even if the flag was flipped by mistake.
func TestPendingRowHideProtection(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	sid := seedTestBatch(t, a, *libID, "203.0.113.22", "待审标题", "https://pending.example.com/")
	var id int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "SubmissionId" = ?`), sid).Scan(&id); err != nil {
		t.Fatal(err)
	}
	// The real submission path creates pending rows hidden (handlers_submit.go);
	// the test seed leaves IsHidden false, so set it here to match production.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = ? WHERE "Id" = ?`), a.db.BoolValue(true), id); err != nil {
		t.Fatal(err)
	}
	hidden := func() bool {
		var v any
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "IsHidden" FROM "Links" WHERE "Id" = ?`), id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return scanBool(v)
	}
	if !hidden() {
		t.Fatal("待审核行初始应为隐藏")
	}

	// Single toggle: 400, flag unchanged.
	body, _ := json.Marshal(map[string]any{"hidden": false})
	req := httptest.NewRequest("PATCH", fmt.Sprintf("/api/admin/links/%d/hidden", id), strings.NewReader(string(body)))
	req.SetPathValue("id", strconv.Itoa(id))
	rec := httptest.NewRecorder()
	a.handleSetHidden(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("单条隐藏开关应 400，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if !hidden() {
		t.Error("单条隐藏开关被拒后 IsHidden 不应变化")
	}

	// Batch toggle: skipped, reported, flag unchanged.
	body, _ = json.Marshal(map[string]any{"ids": []int{id}, "hidden": false})
	rec = httptest.NewRecorder()
	a.handleBatchHidden(rec, httptest.NewRequest("PATCH", "/api/admin/links/batch/hidden", strings.NewReader(string(body))))
	if rec.Code != http.StatusOK {
		t.Fatalf("批量隐藏开关应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	var bout struct {
		Affected       int `json:"affected"`
		SkippedPending int `json:"skippedPending"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &bout); err != nil {
		t.Fatalf("批量隐藏响应解析失败：%v", err)
	}
	if bout.Affected != 0 || bout.SkippedPending != 1 {
		t.Errorf("批量隐藏 affected=%d skippedPending=%d, want 0/1", bout.Affected, bout.SkippedPending)
	}
	if !hidden() {
		t.Error("批量隐藏开关跳过后 IsHidden 不应变化")
	}

	// Public list: 0 rows — and still 0 even if the flag is flipped by
	// mistake (defense in depth).
	_, total, _, _, err := a.db.queryLinksClamped(LinkQuery{Page: 1, PageSize: 20}, true, publicMaxPageSize)
	if err != nil || total != 0 {
		t.Fatalf("前台列表应 0 条，实际 total=%d err=%v", total, err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = ? WHERE "Id" = ?`), a.db.BoolValue(false), id); err != nil {
		t.Fatal(err)
	}
	_, total, _, _, err = a.db.queryLinksClamped(LinkQuery{Page: 1, PageSize: 20}, true, publicMaxPageSize)
	if err != nil || total != 0 {
		t.Fatalf("误翻 IsHidden 后前台列表仍应 0 条，实际 total=%d err=%v", total, err)
	}
}

// L3 (global logic 2026-12-10): editing a pending row's tags in the
// publish list must survive approval — the PendingTags snapshot is kept in
// sync by the edit, so applyPendingMetaQ applies the admin's tags, not the
// submitted ones.
func TestPendingTagEditSurvivesApproval(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	sid := seedTestBatch(t, a, *libID, "203.0.113.23", "标签标题", "https://tags.example.com/")
	var id int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "SubmissionId" = ?`), sid).Scan(&id); err != nil {
		t.Fatal(err)
	}
	// The submitted tags, as the submission path would store them.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "PendingTags" = ? WHERE "Id" = ?`), `["投稿标签"]`, id); err != nil {
		t.Fatal(err)
	}
	readTags := func() []string {
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT t."Name" FROM "Tags" t JOIN "LinkTags" lt ON lt."TagId" = t."Id" WHERE lt."LinkId" = ? ORDER BY t."Name"`), id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			out = append(out, n)
		}
		return out
	}

	// Admin edits the tags in the publish list before approving.
	body, _ := json.Marshal(map[string]any{"tags": []string{"管理员改的"}})
	req := httptest.NewRequest("PUT", fmt.Sprintf("/api/admin/links/%d", id), strings.NewReader(string(body)))
	req.SetPathValue("id", strconv.Itoa(id))
	rec := httptest.NewRecorder()
	a.handleUpdateLink(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("编辑标签返回 %d（%s）", rec.Code, rec.Body.String())
	}
	if got := readTags(); len(got) != 1 || got[0] != "管理员改的" {
		t.Fatalf("编辑后标签 = %v, want [管理员改的]", got)
	}

	// Approve — the edited tags must win over the submitted snapshot.
	req = httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/%d/approve", id), nil)
	req.SetPathValue("id", strconv.Itoa(id))
	rec = httptest.NewRecorder()
	a.handleApproveSubmission(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("通过返回 %d（%s）", rec.Code, rec.Body.String())
	}
	if got := readTags(); len(got) != 1 || got[0] != "管理员改的" {
		t.Errorf("通过后标签 = %v, want [管理员改的]（投稿快照不应覆盖管理员的编辑）", got)
	}
}

// List params follow the check-list rules (L2): unknown state → 400, size
// over the cap clamps instead of resetting, page clamps to the last page.
func TestHandleAdminSubmissionBatchesParams(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	seedTestBatch(t, a, *libID, "203.0.113.7", "猫咪导航站", "https://cats.example.com/")
	seedTestBatch(t, a, *libID, "198.51.100.9", "狗狗资源库", "https://dogs.example.com/")

	call := func(rawurl string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest("GET", rawurl, nil)
		rec := httptest.NewRecorder()
		a.handleAdminSubmissionBatches(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	if code, _ := call("/api/admin/submissions/batches?state=9"); code != http.StatusBadRequest {
		t.Errorf("state=9 应返回 400，实际 %d", code)
	}
	if code, _ := call("/api/admin/submissions/batches?state=abc"); code != http.StatusBadRequest {
		t.Errorf("state=abc 应返回 400，实际 %d", code)
	}
	if code, out := call("/api/admin/submissions/batches?state=-1"); code != http.StatusOK || out["total"] != float64(2) {
		t.Errorf("state=-1 应返回全部 2 批，实际 %d %+v", code, out)
	}
	if code, out := call("/api/admin/submissions/batches?size=500"); code != http.StatusOK || out["pageSize"] != float64(200) {
		t.Errorf("size=500 应钳制到 200，实际 %d %+v", code, out)
	}
	if code, out := call("/api/admin/submissions/batches?pageSize=500"); code != http.StatusOK || out["pageSize"] != float64(200) {
		t.Errorf("pageSize=500 应钳制到 200，实际 %d %+v", code, out)
	}
	if code, out := call("/api/admin/submissions/batches?page=9999"); code != http.StatusOK || out["page"] != float64(1) || out["total"] != float64(2) {
		t.Errorf("page=9999 应钳制到第 1 页，实际 %d %+v", code, out)
	}
	// Query-level clamp: page 99 of a 2-row list is page 1, not an empty page.
	if _, total, page, err := a.querySubmissionBatches(-1, 99, 20, ""); err != nil || total != 2 || page != 1 {
		t.Errorf("querySubmissionBatches(-1, 99, 20) 应返回 total=2 page=1，实际 total=%d page=%d err=%v", total, page, err)
	}
}

// TestPendingLinkTagsFromPendingTags: the admin link list (which feeds the
// edit form) must surface a pending submission's PendingTags snapshot as
// Tags — the tags are not in LinkTags until approval, and an edit form that
// opened empty would wipe the snapshot on save. After approval the same
// query returns the real LinkTags, and the public query never sees the
// pending row at all.
func TestPendingLinkTagsFromPendingTags(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	sid, _, err := a.createSubmission(tx, "203.0.113.9", "test-agent", *libID, 1, "[]")
	if err != nil {
		t.Fatalf("创建投稿失败: %v", err)
	}
	linkID, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "下载直链", GroupName: "未分类",
		Title: "https://example.com/app.exe", URL: "https://example.com/app.exe",
		LibraryID: &*libID, SubmissionID: &sid, SubmissionState: SubmissionPending,
		PendingTags: `["微信","Windows"]`,
	})
	if err != nil {
		t.Fatalf("创建投稿条目失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	adminItems, total, err := a.db.queryLinks(LinkQuery{ID: linkID, Page: 1, PageSize: 1}, false)
	if err != nil || total != 1 || len(adminItems) != 1 {
		t.Fatalf("admin 查询待审核行失败: total=%d items=%d err=%v", total, len(adminItems), err)
	}
	if got := adminItems[0].Tags; len(got) != 2 || got[0] != "微信" || got[1] != "Windows" {
		t.Fatalf("待审核行 Tags 应来自 PendingTags，实际 %v", got)
	}

	publicItems, publicTotal, err := a.db.queryLinks(LinkQuery{ID: linkID, Page: 1, PageSize: 1}, true)
	if err != nil || publicTotal != 0 || len(publicItems) != 0 {
		t.Fatalf("公开查询不应返回待审核行: total=%d items=%d err=%v", publicTotal, len(publicItems), err)
	}

	if _, _, err := a.decideSubmissionBatch(sid, true, nil); err != nil {
		t.Fatalf("通过投稿失败: %v", err)
	}
	approvedItems, total, err := a.db.queryLinks(LinkQuery{ID: linkID, Page: 1, PageSize: 1}, false)
	if err != nil || total != 1 || len(approvedItems) != 1 {
		t.Fatalf("admin 查询已通过行失败: total=%d items=%d err=%v", total, len(approvedItems), err)
	}
	got := approvedItems[0].Tags
	if len(got) != 2 || !((got[0] == "微信" && got[1] == "Windows") || (got[0] == "Windows" && got[1] == "微信")) {
		t.Fatalf("已通过行 Tags 应来自 LinkTags，实际 %v", got)
	}
}
