package main

// Regression tests for the D-round four-check backend findings, route A
// (link/import/category locks and caps) plus the frontend-support items
// (browser-source IsDead, browserFailed count, autoHiddenAt on check
// rows, structured dedupe pendingSkipped).

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"
)

func backendACall(t *testing.T, h http.HandlerFunc, method, path, body string, pathValues map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range pathValues {
		req.SetPathValue(k, v)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func manyTags(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("tag%d", i)
	}
	return out
}

// Item 1: editing a concurrently deleted link is 404, not 500; a normal
// edit moving libraries still works under the library->link lock order.
func TestBackendAEditDeletedLink404AndMove(t *testing.T) {
	a := newTestApp(t)
	link := seedLink(t, a, "Web", "", "t", "https://example.com/t")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = 1 WHERE "Id" = ?`), link); err != nil {
		t.Fatal(err)
	}
	rec := backendACall(t, a.handleUpdateLink, "PUT", fmt.Sprintf("/api/admin/links/%d", link),
		`{"title":"x"}`, map[string]string{"id": fmt.Sprint(link)})
	if rec.Code != http.StatusNotFound {
		t.Errorf("编辑已删链接状态码 = %d, want 404: %s", rec.Code, rec.Body.String())
	}

	// Move to a second library + retag in one edit.
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries"
		("Name","VisibleOnWeb","VisibleOnClient","IsSiteHidden","SortOrder","IsDeleted","CreatedAt")
		VALUES ('second',1,1,0,50,0,?)`), a.db.now())
	if err != nil {
		t.Fatal(err)
	}
	lib2, _ := res.LastInsertId()
	link2 := seedLink(t, a, "Web", "", "t2", "https://example.com/t2")
	body, _ := json.Marshal(map[string]any{"libraryId": lib2, "tags": []string{"Moved"}})
	rec = backendACall(t, a.handleUpdateLink, "PUT", fmt.Sprintf("/api/admin/links/%d", link2),
		string(body), map[string]string{"id": fmt.Sprint(link2)})
	if rec.Code != http.StatusOK {
		t.Fatalf("移动编辑状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "Links" WHERE "Id" = ? AND "LibraryId" = ?`, link2, lib2); n != 1 {
		t.Error("链接未移动到目标库")
	}
}

// Item 3: create / edit / review-edit share the collection caps with
// deduped counting and explicit 400.
func TestBackendACollectionCapsFormPaths(t *testing.T) {
	a := newTestApp(t)

	// Create: 51 distinct tags -> 400.
	body, _ := json.Marshal(map[string]any{
		"title": "x", "url": "https://example.com/x", "tags": manyTags(maxImportTags + 1),
	})
	rec := backendACall(t, a.handleCreateLink, "POST", "/api/admin/links", string(body), nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("建链标签超限状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	// Create: 60 copies of one tag dedupe to 1 -> OK.
	dupTags := make([]string, 60)
	for i := range dupTags {
		dupTags[i] = "Same"
	}
	body, _ = json.Marshal(map[string]any{
		"title": "y", "url": "https://example.com/y", "tags": dupTags,
	})
	rec = backendACall(t, a.handleCreateLink, "POST", "/api/admin/links", string(body), nil)
	if rec.Code != http.StatusOK {
		t.Errorf("建链重复标签去重后应通过，状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	// Create: 21 distinct sub-links -> 400; 21 group atoms -> 400.
	subs := make([]map[string]any, maxImportSubLinks+1)
	for i := range subs {
		subs[i] = map[string]any{"url": fmt.Sprintf("https://example.com/s%d", i)}
	}
	body, _ = json.Marshal(map[string]any{
		"title": "z", "url": "https://example.com/z", "subLinks": subs,
	})
	rec = backendACall(t, a.handleCreateLink, "POST", "/api/admin/links", string(body), nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("建链附属链接超限状态码 = %d, want 400", rec.Code)
	}
	atoms := make([]string, maxImportGroupAtoms+1)
	for i := range atoms {
		atoms[i] = fmt.Sprintf("g%d", i)
	}
	body, _ = json.Marshal(map[string]any{
		"title": "w", "url": "https://example.com/w", "groupName": strings.Join(atoms, ","),
	})
	rec = backendACall(t, a.handleCreateLink, "POST", "/api/admin/links", string(body), nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("建链分组原子超限状态码 = %d, want 400", rec.Code)
	}

	// Edit: over-cap tags -> 400.
	link := seedLink(t, a, "Web", "", "e", "https://example.com/e")
	body, _ = json.Marshal(map[string]any{"tags": manyTags(maxImportTags + 1)})
	rec = backendACall(t, a.handleUpdateLink, "PUT", fmt.Sprintf("/api/admin/links/%d", link),
		string(body), map[string]string{"id": fmt.Sprint(link)})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("编辑标签超限状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	// Review-edit (pending submission): over-cap URL lines -> 400.
	batchID := seedBatch(t, a, 1)
	pending := seedPendingLink(t, a, batchID, 1, `["x"]`)
	lines := make([]string, maxImportURLLines+1)
	for i := range lines {
		lines[i] = fmt.Sprintf("https://example.com/u%d", i)
	}
	body, _ = json.Marshal(map[string]any{"url": strings.Join(lines, "\n")})
	rec = backendACall(t, a.handleUpdateLink, "PUT", fmt.Sprintf("/api/admin/links/%d", pending),
		string(body), map[string]string{"id": fmt.Sprint(pending)})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("审核编辑 URL 行超限状态码 = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// Item 3: Excel per-row skip + report; strict parse still rejects.
func TestBackendAExcelPerRowSkipReport(t *testing.T) {
	f := excelize.NewFile()
	sheet := f.GetSheetName(0)
	rows := [][]string{
		{"名称", "链接", "标签"},
		{"甲", "https://example.com/a", "Web"},
		{"坏行", "https://example.com/bad", strings.Join(manyTags(maxImportTags+1), ";")},
		{"乙", "https://example.com/b", ""},
	}
	for r, row := range rows {
		for c, v := range row {
			cell, _ := excelize.CoordinatesToCellName(c+1, r+1)
			if err := f.SetCellValue(sheet, cell, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		t.Fatal(err)
	}
	blob := buf.Bytes()

	var warnings []string
	parsed, failures, err := parseXlsxLinksReport(bytes.NewReader(blob), &warnings, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 2 || len(failures) != 1 {
		t.Fatalf("parsed=%d failures=%d, want 2/1", len(parsed), len(failures))
	}
	if failures[0].Row != 3 || failures[0].Title != "坏行" || !strings.Contains(failures[0].Reason, "标签") {
		t.Errorf("failure = %+v, want 第3行坏行标签超限", failures[0])
	}
	if _, err := parseXlsxLinks(bytes.NewReader(blob), &warnings, nil); err == nil {
		t.Error("严格解析应整文件拒绝")
	}

	// Pipeline report carries failure reasons with row identity.
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatal(err)
	}
	bad := dFixBaseLink()
	bad.Title = "危险"
	bad.URL = "javascript:alert(1)"
	good := dFixBaseLink()
	good.URL = "https://example.com/good"
	report := a.importParsedLinksReport([]*parsedLink{bad, good}, *libID, ImportManual, nil, nil)
	if report.Imported != 1 || report.Failed != 1 || len(report.Failures) != 1 {
		t.Fatalf("report = %+v, want imported1 failed1 failures1", report)
	}
	if report.Failures[0].Title != "危险" || report.Failures[0].Row != 1 {
		t.Errorf("pipeline failure = %+v", report.Failures[0])
	}
}

// Item 7: a library hidden mid-import stops the import; the batch that
// discovers it and every remaining row fail, nothing more is inserted.
func TestBackendAImportStopsWhenLibraryHiddenMidway(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatal(err)
	}
	links := make([]*parsedLink, 501)
	for i := range links {
		l := dFixBaseLink()
		l.Title = fmt.Sprintf("l%d", i)
		l.URL = fmt.Sprintf("https://example.com/mid%d", i)
		links[i] = l
	}
	progress := func(processed, imported, skipped, failed int) {
		if processed >= 500 {
			_, _ = a.db.sql.Exec(a.db.Rebind(`UPDATE "PublishLibraries" SET "IsSiteHidden" = 1 WHERE "Id" = ?`), *libID)
		}
	}
	report := a.importParsedLinksReport(links, *libID, ImportManual, progress, nil)
	if report.Imported != 500 || report.Failed != 1 {
		t.Fatalf("imported=%d failed=%d, want 500/1", report.Imported, report.Failed)
	}
	if len(report.Failures) != 1 || !strings.Contains(report.Failures[0].Reason, "全站隐藏") {
		t.Errorf("failures = %+v, want 全站隐藏原因", report.Failures)
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "Links" WHERE "LibraryId" = ? AND "IsDeleted" = 0`, *libID); n != 500 {
		t.Errorf("库内链接 = %d, want 500（隐藏后未再插入）", n)
	}
}

// Items 2/12: replace-hidden skip classification + candidate pre-check.
func TestBackendAReplaceHiddenSkipClassification(t *testing.T) {
	a := newTestApp(t)
	visible := seedLink(t, a, "Web", "", "alive", "https://example.com/alive")
	items := []ReplaceLinkItem{
		{ExistingID: 999999, Title: "gone", URL: "https://example.com/gone"},
		{ExistingID: visible, Title: "alive", URL: "https://example.com/alive"},
		{ExistingID: visible, Title: "toomany", URL: "https://example.com/alive", Tags: manyTags(maxImportTags + 1)},
	}
	body, _ := json.Marshal(map[string]any{"items": items})
	rec := backendACall(t, a.handleReplaceHiddenLinks, "POST", "/api/admin/import/replace-hidden", string(body), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Replaced       int            `json:"replaced"`
		SkippedReasons map[string]int `json:"skippedReasons"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Replaced != 0 || out.SkippedReasons["notFound"] != 1 ||
		out.SkippedReasons["recovered"] != 1 || out.SkippedReasons["overLimit"] != 1 {
		t.Errorf("out = %+v, want notFound/recovered/overLimit 各 1", out)
	}

	// Candidate generation annotates an unreplaceable row.
	pl := dFixBaseLink()
	pl.Tags = manyTags(maxImportTags + 1)
	item := replaceLinkItemFromParsed(1, "old", pl)
	if item.SkipReason == "" {
		t.Error("超限候选应标注 skipReason")
	}
	pl.Tags = []string{"ok"}
	if item := replaceLinkItemFromParsed(1, "old", pl); item.SkipReason != "" {
		t.Errorf("正常候选 skipReason = %q, want 空", item.SkipReason)
	}
}

// Item 6: rename colliding with a variant row; findFoldEntry padding.
func TestBackendACategoryRenameVariantCollision(t *testing.T) {
	a := newTestApp(t)
	seedDict(t, a, "Groups", "Web")
	seedDict(t, a, "Groups", "web")
	link := seedLink(t, a, "web", "", "v", "https://example.com/v")
	rec := callCategory(t, a, "PUT", "group", "/api/admin/categories/group",
		`{"oldName":"Web","newName":"web"}`, a.handleRenameCategory)
	if rec.Code != http.StatusOK {
		t.Fatalf("变体重命名状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	if dictHas(t, a, "Groups", "Web") || !dictHas(t, a, "Groups", "web") {
		t.Error("字典应只剩 web")
	}
	if got := linkGroup(t, a, link); got != "web" {
		t.Errorf("GroupName = %q, want web", got)
	}

	// Tag variant rename merges associations into the exact-spelling keeper.
	webTag := seedTag(t, a, "Web")
	webLower := seedTag(t, a, "web")
	l1 := seedLink(t, a, "", "", "t1", "https://example.com/t1")
	l2 := seedLink(t, a, "", "", "t2", "https://example.com/t2")
	linkTag(t, a, l1, webTag)
	linkTag(t, a, l2, webLower)
	rec = callCategory(t, a, "PUT", "tag", "/api/admin/categories/tag",
		`{"oldName":"web","newName":"Web"}`, a.handleRenameCategory)
	if rec.Code != http.StatusOK {
		t.Fatalf("标签变体重命名状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	if dictHas(t, a, "Tags", "web") || !dictHas(t, a, "Tags", "Web") {
		t.Error("标签字典应只剩 Web")
	}
	if n := countRows(t, a, `SELECT COUNT(*) FROM "LinkTags" WHERE "TagId" = ?`, webTag); n != 2 {
		t.Errorf("Web 关联 = %d, want 2", n)
	}

	// findFoldEntry matches padded legacy rows via sameCategoryName.
	seedDict(t, a, "Platforms", " Mac ")
	id, name, err := findFoldEntry(a.db.sql, "Platforms", "mac", 0)
	if err != nil || id == 0 || name != " Mac " {
		t.Errorf("findFoldEntry = (%d,%q,%v), want padded Mac", id, name, err)
	}
}

// Item 6: normalize also cleans snapshot-only noise/synonym tags.
func TestBackendANormalizeSnapshotOnlyTags(t *testing.T) {
	a := newTestApp(t)
	seedTag(t, a, "aarch64")
	batchID := seedBatch(t, a, 1)
	pending := seedPendingLink(t, a, batchID, 1, `["arm64","下载","Keep","amd64"]`)
	req := httptest.NewRequest("POST", "/api/admin/categories/tags/normalize", nil)
	rec := httptest.NewRecorder()
	a.handleNormalizeTags(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	// arm64 -> aarch64 (dictionary spelling), 下载 noise dropped,
	// amd64 -> x86_64 (canonical, not yet in dictionary).
	if got := pendingTagsOf(t, a, pending); got != `["aarch64","Keep","x86_64"]` {
		t.Errorf("PendingTags = %s, want [aarch64 Keep x86_64]", got)
	}
}

// Item 6: merge keeper variant cleanup + case-merge Details dedup.
func TestBackendAMergeKeeperVariantAndDetailsDedup(t *testing.T) {
	a := newTestApp(t)
	for _, g := range []string{"Web", "web", "Unix"} {
		seedDict(t, a, "Groups", g)
	}
	seedLink(t, a, "Unix", "", "u", "https://example.com/u")
	seedLink(t, a, "web", "", "w1", "https://example.com/w1")
	seedLink(t, a, "Web", "", "w2", "https://example.com/w2")
	rec := callMerge(t, a, "group", `{"from":"Unix","to":"Web"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("合并状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	if dictHas(t, a, "Groups", "web") {
		t.Error("保留项变体 web 应被清理")
	}
	var out CategoryMergeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Moved != 2 {
		t.Errorf("Moved = %d, want 2（Unix + web，已是 Web 的不计）", out.Moved)
	}
	detailSum := 0
	for _, d := range out.Details {
		detailSum += d.Moved
	}
	if detailSum != out.Moved {
		t.Errorf("Details 合计 = %d, want %d", detailSum, out.Moved)
	}

	// Case-duplicate sweep: a link holding two variants counts once.
	b := newTestApp(t)
	for _, g := range []string{"Web", "web", "WEB"} {
		seedDict(t, b, "Groups", g)
	}
	seedLink(t, b, "web,WEB", "", "both", "https://example.com/both")
	seedLink(t, b, "Web", "", "keeper", "https://example.com/keeper")
	seedLink(t, b, "web", "", "only", "https://example.com/only")
	rec = callCategory(t, b, "POST", "group", "/api/admin/categories/group/merge-case-duplicates", ``, b.handleMergeCaseDuplicates)
	if rec.Code != http.StatusOK {
		t.Fatalf("大小写合并状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var caseOut CategoryCaseMergeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &caseOut); err != nil {
		t.Fatal(err)
	}
	if caseOut.Moved != 2 {
		t.Errorf("Moved = %d, want 2", caseOut.Moved)
	}
	detailSum = 0
	for _, d := range caseOut.Details {
		detailSum += d.Moved
	}
	if detailSum != 2 {
		t.Errorf("Details 合计 = %d, want 2（双变体链接只计一次）", detailSum)
	}
}

// Item 2: applyEnrich refuses deleted rows.
func TestBackendAApplyEnrichDeleted(t *testing.T) {
	a := newTestApp(t)
	link := seedLink(t, a, "Web", "", "d", "https://example.com/d")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = 1 WHERE "Id" = ?`), link); err != nil {
		t.Fatal(err)
	}
	err := a.applyEnrich(link, enrichResult{Tags: []string{"X"}, Summary: "s"}, true)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("applyEnrich 已删行 err = %v, want ErrNoRows", err)
	}
}

// Item 12: allocation/input clamps.
func TestBackendAClamps(t *testing.T) {
	// dedupeFoldStrings cap + normalizeTags huge input.
	raw := make([]string, 100000)
	for i := range raw {
		raw[i] = fmt.Sprintf("tag%d", i)
	}
	if got := dedupeFoldStrings(raw, 5); len(got) != 5 {
		t.Errorf("dedupeFoldStrings = %d, want 5", len(got))
	}
	if got := normalizeTags(raw, 4); len(got) > 4 {
		t.Errorf("normalizeTags = %v, want ≤4", got)
	}

	it := TaskItem{
		RawText: strings.Repeat("x", 10000),
		Tags:    raw,
	}
	lines := make([]string, 60)
	for i := range lines {
		lines[i] = fmt.Sprintf("https://example.com/%d", i)
	}
	it.URL = strings.Join(lines, "\n")
	clampTaskItem(&it)
	if n := len([]rune(it.RawText)); n > maxTaskRawTextRunes {
		t.Errorf("RawText = %d runes, want ≤%d", n, maxTaskRawTextRunes)
	}
	if n := len(splitLines(it.URL)); n > maxImportURLLines {
		t.Errorf("URL lines = %d, want ≤%d", n, maxImportURLLines)
	}
	if len(it.URL) > linkCapURLBytes {
		t.Errorf("URL bytes = %d, want ≤%d", len(it.URL), linkCapURLBytes)
	}
	if len(it.Tags) > maxRecognizeTags {
		t.Errorf("Tags = %d, want ≤%d", len(it.Tags), maxRecognizeTags)
	}

	// Synchronous recognize clamp reuses the task clamp.
	atoms := make([]string, 30)
	for i := range atoms {
		atoms[i] = fmt.Sprintf("g%d", i)
	}
	info := clampLinkInfo(linkInfo{
		Title: strings.Repeat("题", 500), GroupName: strings.Join(atoms, ","),
		Summary: strings.Repeat("摘", 5000), Tags: manyTags(50),
	})
	if n := len([]rune(info.Title)); n > linkCapTitle {
		t.Errorf("info.Title = %d runes", n)
	}
	if n := len(splitMultiValue(info.GroupName)); n > maxImportGroupAtoms {
		t.Errorf("info.GroupName atoms = %d", n)
	}
	if n := len([]rune(info.Summary)); n > linkCapSummary {
		t.Errorf("info.Summary = %d runes", n)
	}
	if len(info.Tags) > maxRecognizeTags {
		t.Errorf("info.Tags = %d", len(info.Tags))
	}
}

// Frontend support 1: browser-source failure does not grey the card.
func TestBackendAWebIsDeadExcludesBrowser(t *testing.T) {
	browser := toLinkView(LinkDto{CheckStatus: "broken", CheckStatusLabel: "已失效", CheckSource: "browser"}, langZhCN)
	if browser.IsDead {
		t.Error("browser 失败不应置灰")
	}
	if browser.CheckStatus != "broken" {
		t.Error("CheckStatus 本身应保留展示")
	}
	server := toLinkView(LinkDto{CheckStatus: "broken", CheckSource: "server"}, langZhCN)
	if !server.IsDead {
		t.Error("server 失败应置灰")
	}

	// fillCheckSources loads the source the public DTO strips.
	a := newTestApp(t)
	link := seedLink(t, a, "Web", "", "b", "https://example.com/b")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckStatus" = 'broken', "CheckSource" = 'browser' WHERE "Id" = ?`), link); err != nil {
		t.Fatal(err)
	}
	items := []LinkDto{{ID: link, CheckStatus: "broken"}}
	a.fillCheckSources(items)
	if items[0].CheckSource != "browser" || toLinkView(items[0], langZhCN).IsDead {
		t.Errorf("fillCheckSources = %q, IsDead 应为 false", items[0].CheckSource)
	}
}

// Frontend support 2+3: browserFailed count and autoHiddenAt on rows.
func TestBackendACheckCountsBrowserFailedAndAutoHiddenAt(t *testing.T) {
	a := newTestApp(t)
	mk := func(title, status, source string, autoHidden bool) int {
		id := seedLink(t, a, "Web", "", title, "https://example.com/"+title)
		q := `UPDATE "Links" SET "CheckStatus" = ?, "CheckSource" = ?`
		args := []any{status, source}
		if autoHidden {
			q += `, "AutoHiddenAt" = '2026-01-02T03:04:05Z', "IsHidden" = 1`
		}
		q += ` WHERE "Id" = ?`
		args = append(args, id)
		if _, err := a.db.sql.Exec(a.db.Rebind(q), args...); err != nil {
			t.Fatal(err)
		}
		return id
	}
	mk("browserbad", "broken", "browser", false)
	mk("serverbad", "timeout", "server", false)
	mk("browserok", "ok", "browser", false)
	grey := mk("grey", "broken", "server", true)

	counts, err := a.checkCounts()
	if err != nil {
		t.Fatal(err)
	}
	if counts["failed"] != 3 || counts["browserFailed"] != 1 {
		t.Errorf("counts = %v, want failed=3 browserFailed=1", counts)
	}

	rec := backendACall(t, a.handleListChecks, "GET", "/api/admin/checks?pageSize=50", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var page CheckPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range page.Items {
		if it.ID == grey {
			found = true
			if it.AutoHiddenAt == nil || *it.AutoHiddenAt == "" {
				t.Error("灰链行 autoHiddenAt 应带出")
			}
		} else if it.AutoHiddenAt != nil {
			t.Errorf("非灰链行 %d autoHiddenAt = %v, want nil", it.ID, *it.AutoHiddenAt)
		}
	}
	if !found {
		t.Error("检测列表未包含灰链行")
	}
	if page.Counts["browserFailed"] != 1 {
		t.Errorf("page counts browserFailed = %d, want 1", page.Counts["browserFailed"])
	}
}

// Frontend support 4: structured pendingSkipped on dedupe.
func TestBackendADedupePendingSkippedField(t *testing.T) {
	a := newTestApp(t)
	seedLink(t, a, "Web", "", "a", "https://example.com/dup")
	seedLink(t, a, "Web", "", "b", "https://example.com/dup")
	batchID := seedBatch(t, a, 1)
	pending := seedPendingLink(t, a, batchID, 1, `["x"]`)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "Url" = 'https://example.com/dup' WHERE "Id" = ?`), pending); err != nil {
		t.Fatal(err)
	}
	rec := backendACall(t, a.handleDedupe, "POST", "/api/admin/links/dedupe",
		`{"scope":"library","libraryId":1,"dryRun":true}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var out DedupeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.PendingSkipped != 1 {
		t.Errorf("pendingSkipped = %d, want 1", out.PendingSkipped)
	}
	if !strings.Contains(out.Message, "待审核") {
		t.Errorf("message 应保留兼容文案: %q", out.Message)
	}
}
