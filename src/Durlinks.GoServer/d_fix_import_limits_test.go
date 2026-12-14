package main

// Regression tests for the D-round import/LLM/icon bounds: per-row
// collection caps, linear EqualFold dedup, streaming xlsx mapping,
// package entry/library limits + atomic library ensure, chunked IN
// queries with pending-submission exclusion, model-output clamping,
// bounded LLM throttle reservations, and the bounded icon queue.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"
)

func dFixBaseLink() *parsedLink {
	return &parsedLink{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "t", URL: "https://example.com/x",
	}
}

func TestValidateParsedLinkCollectionCaps(t *testing.T) {
	many := func(prefix string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("%s%d", prefix, i)
		}
		return out
	}
	atoms := func(n int) string { return strings.Join(many("a", n), ",") }

	cases := []struct {
		name   string
		mutate func(l *parsedLink)
		ok     bool
	}{
		{"baseline", func(l *parsedLink) {}, true},
		{"tags at cap", func(l *parsedLink) { l.Tags = many("t", maxImportTags) }, true},
		{"tags over cap", func(l *parsedLink) { l.Tags = many("t", maxImportTags+1) }, false},
		{"tag too long", func(l *parsedLink) { l.Tags = []string{strings.Repeat("标", maxImportTagRunes+1)} }, false},
		{"sublinks at cap", func(l *parsedLink) {
			for i := 0; i < maxImportSubLinks; i++ {
				l.SubLinks = append(l.SubLinks, struct {
					URL   string
					Title *string
				}{URL: fmt.Sprintf("https://example.com/s%d", i)})
			}
		}, true},
		{"sublinks over cap", func(l *parsedLink) {
			for i := 0; i < maxImportSubLinks+1; i++ {
				l.SubLinks = append(l.SubLinks, struct {
					URL   string
					Title *string
				}{URL: fmt.Sprintf("https://example.com/s%d", i)})
			}
		}, false},
		{"group atoms over cap", func(l *parsedLink) { l.GroupName = atoms(maxImportGroupAtoms + 1) }, false},
		{"platform atoms over cap", func(l *parsedLink) {
			p := atoms(maxImportPlatformAtoms + 1)
			l.Platform = &p
		}, false},
		{"url lines over cap", func(l *parsedLink) {
			lines := make([]string, maxImportURLLines+1)
			for i := range lines {
				lines[i] = "https://e.co/" + itoa(i)
			}
			l.URL = strings.Join(lines, "\n")
		}, false},
	}
	for _, c := range cases {
		l := dFixBaseLink()
		c.mutate(l)
		err := validateParsedLink(l, 2)
		if c.ok && err != nil {
			t.Errorf("%s: 应通过，实际 %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: 应拒绝，实际通过", c.name)
		}
	}
}

func TestFoldSetMatchesEqualFold(t *testing.T) {
	// İ/i must stay distinct (ToLower would merge), ſ/s and Kelvin K/k
	// must merge (ToLower would split): foldSet follows EqualFold exactly.
	s := newFoldSet(0)
	if !s.add("İ") || s.has("i") {
		t.Error("İ 与 i 不是 EqualFold 同名，不应合并")
	}
	if !s.add("ſ") || !s.has("s") || !s.has("S") {
		t.Error("ſ 应与 s/S 同名")
	}
	if !s.add("\u212a") || !s.has("k") {
		t.Error("Kelvin K 应与 k 同名")
	}
	got := dedupeFoldStrings([]string{"Web", "web", " WEB ", "İ", "i", ""}, 0)
	if len(got) != 3 {
		t.Errorf("dedupeFoldStrings = %v, want 3 项", got)
	}
}

func TestMapXlsxRowTagCapsAndDedup(t *testing.T) {
	var tags []string
	for i := 0; i < maxImportTags+1; i++ {
		tags = append(tags, fmt.Sprintf("tag%d", i))
	}
	_, err := mapXlsxRow(xlsxRow{
		"名称": "t", "链接": "https://example.com", "标签": strings.Join(tags, ";"),
	}, 2, 1, nil)
	if err == nil {
		t.Fatal("标签超上限应报错")
	}
	pl, err := mapXlsxRow(xlsxRow{
		"名称": "t", "链接": "https://example.com", "标签": "Web;web;ſ;s;İ;i",
	}, 2, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(pl.Tags) != 4 {
		t.Errorf("Tags = %v, want [Web ſ İ i]（web/s 去重，İ/i 不合并）", pl.Tags)
	}
}

func TestParseXlsxLinksStreamsKnownColumnsOnly(t *testing.T) {
	f := excelize.NewFile()
	sheet := f.GetSheetName(0)
	rows := [][]string{
		{"名称", "链接", "无关列", "名称", "标签"},
		{"甲", "https://example.com/a", strings.Repeat("x", 5000), "重复表头不应胜出", "Web;web"},
		{"", "", "只有无关列有数据", "", ""},
		{"乙", "https://example.com/b", "y", "也不应胜出", ""},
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
	parsed, err := parseXlsxLinks(bytes.NewReader(blob), &warnings, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 2 {
		t.Fatalf("parsed = %d 条, want 2（只有无关列的行应跳过）", len(parsed))
	}
	if parsed[0].Title != "甲" || len(parsed[0].Tags) != 1 {
		t.Errorf("首行 = %+v, want 标题甲且标签去重为 1", parsed[0])
	}
	// Cancellation aborts the stream instead of parsing to the end.
	if _, err := parseXlsxLinks(bytes.NewReader(blob), &warnings, func() bool { return true }); !errors.Is(err, errImportCancelled) {
		t.Errorf("取消应返回 errImportCancelled, got %v", err)
	}
}

func TestImportParsedLinksRejectsOverCapRow(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatal(err)
	}
	bad := dFixBaseLink()
	for i := 0; i < maxImportTags+1; i++ {
		bad.Tags = append(bad.Tags, fmt.Sprintf("tag%d", i))
	}
	good := dFixBaseLink()
	good.URL = "https://example.com/good"
	imported, _, failed, _ := a.importParsedLinks([]*parsedLink{bad, good}, *libID, ImportManual, nil, nil)
	if imported != 1 || failed != 1 {
		t.Fatalf("imported=%d failed=%d, want 1/1", imported, failed)
	}
}

func TestReadPackageZipBounds(t *testing.T) {
	// Ignored entries over their cap are rejected by declared size.
	blob := makePackageZip(t, map[string][]byte{
		"links.xlsx": []byte("x"),
		"README.txt": make([]byte, maxPackageIgnoredBytes+1),
	})
	if _, _, err := readPackageZip(blob); err == nil {
		t.Error("超大 README 应拒绝")
	}
	// libraries.json over its cap is rejected.
	blob = makePackageZip(t, map[string][]byte{
		"links.xlsx":     []byte("x"),
		"libraries.json": make([]byte, maxPackageLibrariesBytes+1),
	})
	if _, _, err := readPackageZip(blob); err == nil {
		t.Error("超大 libraries.json 应拒绝")
	}
	// Entry count cap fires before the allowlist walk.
	var entries []struct {
		name string
		data []byte
	}
	for i := 0; i < maxPackageEntries+1; i++ {
		entries = append(entries, struct {
			name string
			data []byte
		}{fmt.Sprintf("f%d.txt", i), []byte("x")})
	}
	if _, _, err := readPackageZip(makePackageZipList(t, entries)); err == nil ||
		!strings.Contains(err.Error(), "条目过多") {
		t.Errorf("条目过多应拒绝, got %v", err)
	}
	// Normal ignored entries are accepted and not returned.
	xlsx, libs, err := readPackageZip(makePackageZip(t, map[string][]byte{
		"links.xlsx": []byte("x"), "stats.json": []byte("{}"), "README.txt": []byte("hi"),
	}))
	if err != nil || string(xlsx) != "x" || libs != nil {
		t.Errorf("正常包: xlsx=%q libs=%v err=%v", xlsx, libs, err)
	}
}

func TestEnsurePackageLibrariesAtomic(t *testing.T) {
	a := newTestApp(t)
	// Invalid entry anywhere in the list: nothing is created.
	blob := packageLibrariesJSON(t, []LibraryDto{
		{Name: "好库甲", VisibleOnWeb: true},
		{Name: strings.Repeat("名", 101)},
	})
	if _, err := a.ensurePackageLibraries(blob); !errors.Is(err, errPackageInvalid) {
		t.Fatalf("无效库名应报 errPackageInvalid, got %v", err)
	}
	if libraryExists(t, a, "好库甲") {
		t.Fatal("校验失败时不应创建任何库")
	}
	// Count cap.
	manyLibs := make([]LibraryDto, maxPackageLibraries+1)
	for i := range manyLibs {
		manyLibs[i].Name = fmt.Sprintf("库%d", i)
	}
	if _, err := a.ensurePackageLibraries(packageLibrariesJSON(t, manyLibs)); !errors.Is(err, errPackageInvalid) {
		t.Fatalf("库个数超上限应拒绝, got %v", err)
	}
	// Duplicates inside the package (fold-equal) create once; count exact.
	created, err := a.ensurePackageLibraries(packageLibrariesJSON(t, []LibraryDto{
		{Name: "Web 库", VisibleOnWeb: true},
		{Name: "web 库", VisibleOnWeb: true},
		{Name: "另一个库", VisibleOnWeb: true},
	}))
	if err != nil || created != 2 {
		t.Fatalf("created=%d err=%v, want 2", created, err)
	}
	// Re-ensure is a no-op.
	created, err = a.ensurePackageLibraries(packageLibrariesJSON(t, []LibraryDto{{Name: "WEB 库"}}))
	if err != nil || created != 0 {
		t.Fatalf("重复 ensure created=%d err=%v, want 0", created, err)
	}
	// Mid-transaction DB failure rolls back earlier inserts.
	if _, err := a.db.sql.Exec(`CREATE TRIGGER d_fix_boom BEFORE INSERT ON "PublishLibraries"
		WHEN NEW."Name" = 'boom' BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatal(err)
	}
	_, err = a.ensurePackageLibraries(packageLibrariesJSON(t, []LibraryDto{
		{Name: "回滚甲"}, {Name: "boom"}, {Name: "回滚乙"},
	}))
	if err == nil {
		t.Fatal("触发器应使 ensure 失败")
	}
	if libraryExists(t, a, "回滚甲") || libraryExists(t, a, "回滚乙") {
		t.Fatal("事务失败应整体回滚")
	}
}

func TestChunkInts(t *testing.T) {
	ids := make([]int, 1201)
	for i := range ids {
		ids[i] = i + 1
	}
	chunks := chunkInts(ids, maxINChunk)
	if len(chunks) != 3 || len(chunks[0]) != 500 || len(chunks[2]) != 201 {
		t.Fatalf("chunks 形状错误: %d 块", len(chunks))
	}
	if got := chunkInts(ids, 100000); len(got[0]) != maxINChunk {
		t.Error("chunk 大小应钳制到 maxINChunk")
	}
	if chunkInts(nil, maxINChunk) != nil {
		t.Error("空输入应返回 nil")
	}
}

func TestClampEnrichResult(t *testing.T) {
	r := clampEnrichResult(enrichResult{
		Tags:    []string{"Web", "web", strings.Repeat("标", 80), "a", "b", "c", "d"},
		Summary: "  " + strings.Repeat("摘", linkCapSummary+10) + "  ",
	})
	if len(r.Tags) != maxEnrichTags {
		t.Fatalf("Tags = %v, want %d 个", r.Tags, maxEnrichTags)
	}
	for _, tag := range r.Tags {
		if len([]rune(tag)) > maxEnrichTagRunes {
			t.Errorf("标签 %q 超长", tag)
		}
	}
	if len([]rune(r.Summary)) != linkCapSummary {
		t.Errorf("Summary 长度 = %d, want %d", len([]rune(r.Summary)), linkCapSummary)
	}
}

func dFixInsertLink(t *testing.T, a *App, libID *int, url string, submissionState int) int {
	t.Helper()
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "t", URL: url, LibraryID: libID, SubmissionState: submissionState,
	})
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestApplyEnrichExcludesPending(t *testing.T) {
	a := newTestApp(t)
	libID, _ := a.db.resolveLibraryID(nil)
	pending := dFixInsertLink(t, a, libID, "https://example.com/pending", SubmissionPending)
	if err := a.applyEnrich(pending, enrichResult{Tags: []string{"x"}, Summary: "s"}, true); err == nil {
		t.Fatal("待审核行不应被 enrich 写入")
	}
	var summary string
	var tagCount int
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT COALESCE("Summary",'') FROM "Links" WHERE "Id" = ?`), pending).Scan(&summary)
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "LinkTags" WHERE "LinkId" = ?`), pending).Scan(&tagCount)
	if summary != "" || tagCount != 0 {
		t.Errorf("待审核行被改动: summary=%q tags=%d", summary, tagCount)
	}
	// Normal row still enriches, with fold dedup across spellings.
	normal := dFixInsertLink(t, a, libID, "https://example.com/normal", 0)
	if err := a.applyEnrich(normal, enrichResult{Tags: []string{"ſ", "s", "Web"}, Summary: "摘要"}, true); err != nil {
		t.Fatal(err)
	}
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "LinkTags" WHERE "LinkId" = ?`), normal).Scan(&tagCount)
	if tagCount != 2 {
		t.Errorf("正常行标签数 = %d, want 2（ſ/s 合并）", tagCount)
	}
}

func TestRunBatchEnrichChunkedIDsExcludePending(t *testing.T) {
	a := newTestApp(t)
	a.cfg.BatchEnrich.MinIntervalMs = 1
	libID, _ := a.db.resolveLibraryID(nil)
	pending := dFixInsertLink(t, a, libID, "https://example.com/p", SubmissionPending)
	normal := dFixInsertLink(t, a, libID, "https://example.com/n", 0)
	// >500 explicit ids exercises the chunked IN query.
	ids := []int{pending, normal}
	for i := 0; i < 1200; i++ {
		ids = append(ids, 100000+i)
	}
	ctx, started := globalBatch.start("missing")
	if !started {
		globalBatch.update(func(s *BatchEnrichStatus) { s.Running = false })
		t.Skip("已有批量补料任务在运行")
	}
	a.runBatchEnrich(ctx, &LlmConfig{}, "missing", 100, 2, 0, ids)
	s := globalBatch.snapshot()
	if s.Total != 1 {
		t.Fatalf("候选 Total = %d, want 1（待审核与不存在 id 排除）", s.Total)
	}
	globalBatch.update(func(s *BatchEnrichStatus) { s.Running = false })
}

func TestApplyLinkInfoClampsModelOutput(t *testing.T) {
	item := TaskItem{URL: "https://example.com", Tags: []string{}, SubLinks: []string{}}
	var tags []string
	for i := 0; i < 10; i++ {
		tags = append(tags, fmt.Sprintf("tag%d", i))
	}
	applyLinkInfo(&item, linkInfo{
		Title: strings.Repeat("题", 300), LinkType: strings.Repeat("类", 300),
		GroupName: strings.Join(tags, ","), Platform: strings.Join(tags, ","),
		Summary: strings.Repeat("摘", 3000), Tags: tags, Recognized: true,
	})
	if len([]rune(item.Title)) != linkCapTitle || len([]rune(item.Summary)) != linkCapSummary {
		t.Errorf("标题/摘要未钳制: %d/%d", len([]rune(item.Title)), len([]rune(item.Summary)))
	}
	if len(item.Tags) != maxRecognizeTags {
		t.Errorf("Tags = %v, want %d 个", item.Tags, maxRecognizeTags)
	}
	// Edited drafts get the looser import caps, still bounded.
	var subs []string
	for i := 0; i < 30; i++ {
		subs = append(subs, fmt.Sprintf("https://example.com/s%d", i))
	}
	out := normalizeTaskItems([]TaskItem{{
		Title: "t", URL: "https://example.com", Tags: tags, SubLinks: subs,
	}})
	if len(out) != 1 || len(out[0].SubLinks) != maxImportSubLinks {
		t.Fatalf("normalize 后附属链接 = %v, want %d 条", out, maxImportSubLinks)
	}
}

func TestApplyTaskDefaultLibraryChunkedExclude(t *testing.T) {
	a := newTestApp(t)
	lib1, _ := a.db.resolveLibraryID(nil)
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"目标库", nil, a.db.BoolValue(true), a.db.BoolValue(true), 99, a.db.BoolValue(false), a.db.now())
	if err != nil {
		t.Fatal(err)
	}
	lib2id, _ := res.LastInsertId()
	// 600 ready tasks; exclude 550 of them (> maxINChunk).
	var taskIDs []int
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 600; i++ {
		r, err := tx.Exec(a.db.Rebind(`INSERT INTO "ImportTasks" ("LibraryId","Text","Status","ItemCount","DoneCount","ItemsJson","Message","CreatedAt","UpdatedAt") VALUES (?,?,?,?,?,?,?,?,?)`),
			*lib1, "https://example.com", taskReady, 1, 1, "[]", "", a.db.now(), a.db.now())
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		id, _ := r.LastInsertId()
		taskIDs = append(taskIDs, int(id))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"libraryId": lib2id, "excludeIds": taskIDs[:550]})
	req := httptestNewJSON(t, "POST", "/api/admin/import/tasks/apply-default-library", string(body))
	rec := httptestRecord(a.handleApplyTaskDefaultLibrary, req)
	if rec.Code != 200 {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var moved, stayed int
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "ImportTasks" WHERE "LibraryId" = ?`), lib2id).Scan(&moved)
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "ImportTasks" WHERE "LibraryId" = ?`), *lib1).Scan(&stayed)
	if moved != 50 || stayed != 550 {
		t.Fatalf("moved=%d stayed=%d, want 50/550", moved, stayed)
	}
}

func resetLLMThrottle() {
	llmThrottle.mu.Lock()
	llmThrottle.lastAt = time.Time{}
	llmThrottle.waiters = nil
	llmThrottle.mu.Unlock()
}

func TestThrottleLLMBoundedReservation(t *testing.T) {
	resetLLMThrottle()
	defer resetLLMThrottle()
	a := &App{cfg: &Config{}}
	a.cfg.BatchEnrich.MinIntervalMs = 10
	// A reservation far in the future must refuse new callers immediately
	// instead of stacking another interval on top.
	llmThrottle.mu.Lock()
	llmThrottle.lastAt = time.Now().Add(30 * time.Second)
	llmThrottle.mu.Unlock()
	start := time.Now()
	if err := a.throttleLLM(context.Background()); !errors.Is(err, errLLMThrottleBusy) {
		t.Fatalf("超窗预留应返回 errLLMThrottleBusy, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("拒绝应立即返回，不应等待")
	}
	// Queue-count bound.
	resetLLMThrottle()
	llmThrottle.mu.Lock()
	llmThrottle.lastAt = time.Now()
	for i := 0; i < maxLLMThrottleQueue; i++ {
		llmThrottle.waiters = append(llmThrottle.waiters, &llmThrottleWaiter{slot: time.Now(), wake: make(chan struct{}, 1)})
	}
	llmThrottle.mu.Unlock()
	if err := a.throttleLLM(context.Background()); !errors.Is(err, errLLMThrottleBusy) {
		t.Fatalf("队列满应返回 errLLMThrottleBusy, got %v", err)
	}
}

func TestThrottleLLMCancelReleasesSlot(t *testing.T) {
	resetLLMThrottle()
	defer resetLLMThrottle()
	a := &App{cfg: &Config{}}
	a.cfg.BatchEnrich.MinIntervalMs = 300
	start := time.Now()
	if err := a.throttleLLM(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Second caller reserves +300ms and cancels; third reserves +600ms and
	// must be pulled earlier to ~+300ms when the second releases.
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- a.throttleLLM(ctx2) }()
	time.Sleep(30 * time.Millisecond) // let caller 2 reserve first
	done3 := make(chan error, 1)
	go func() { done3 <- a.throttleLLM(context.Background()) }()
	time.Sleep(30 * time.Millisecond) // let caller 3 reserve
	cancel2()
	if err := <-done2; !errors.Is(err, context.Canceled) {
		t.Fatalf("取消者应返回 context.Canceled, got %v", err)
	}
	if err := <-done3; err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 480*time.Millisecond {
		t.Fatalf("后续预留未前移: 等了 %v（未释放时约 600ms）", elapsed)
	}
}

func TestIconPendingQueueBounded(t *testing.T) {
	iconPendingMu.Lock()
	savedPending, savedIDs, savedDropped := iconPending, iconPendingIDs, iconPendingDropped
	iconPending, iconPendingIDs, iconPendingDropped = nil, map[int]bool{}, 0
	iconPendingMu.Unlock()
	defer func() {
		iconPendingMu.Lock()
		iconPending, iconPendingIDs, iconPendingDropped = savedPending, savedIDs, savedDropped
		iconPendingMu.Unlock()
	}()
	targets := make([]iconTarget, iconPendingMax)
	for i := range targets {
		targets[i] = iconTarget{ID: i + 1, URL: "https://example.com"}
	}
	if dropped := enqueueIcons(targets); dropped != 0 {
		t.Fatalf("上限内不应丢弃, dropped=%d", dropped)
	}
	extra := []iconTarget{{ID: iconPendingMax + 1}, {ID: iconPendingMax + 2}, {ID: 1}}
	if dropped := enqueueIcons(extra); dropped != 2 {
		t.Fatalf("超限丢弃 = %d, want 2（重复 id 不算丢弃）", dropped)
	}
	if iconPendingLen() != iconPendingMax || iconPendingDroppedCount() != 2 {
		t.Fatalf("队列长 %d 累计丢弃 %d", iconPendingLen(), iconPendingDroppedCount())
	}
}

func TestIconExplicitIDsExcludePending(t *testing.T) {
	a := newTestApp(t)
	libID, _ := a.db.resolveLibraryID(nil)
	pending := dFixInsertLink(t, a, libID, "https://example.com/p", SubmissionPending)
	normal := dFixInsertLink(t, a, libID, "https://example.com/n", 0)
	targets, err := a.iconCandidates([]int{pending, normal, normal}, "selected", 100, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].ID != normal {
		t.Fatalf("targets = %+v, want 只有正常行", targets)
	}
	items, err := a.linkIconsByIDs([]int{pending, normal})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != normal {
		t.Fatalf("items = %+v, want 只有正常行", items)
	}
	// parseIDList caps while parsing.
	var sb strings.Builder
	for i := 1; i <= iconLookupMax+50; i++ {
		if i > 1 {
			sb.WriteByte(',')
		}
		sb.WriteString(itoa(i))
	}
	req := httptest.NewRequest("GET", "/api/admin/link-icons?ids="+sb.String(), nil)
	if got := parseIDList(req); len(got) != iconLookupMax {
		t.Fatalf("parseIDList = %d 个, want %d", len(got), iconLookupMax)
	}
}
