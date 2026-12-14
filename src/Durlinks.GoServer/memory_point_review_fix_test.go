package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// E-round review fixes: replace preserves the note, write entries trim,
// startup verifies the column, enrich reports the draft only when it
// landed, and AI drafts clamp to 100 runes.

func mpSeedAutoHidden(t *testing.T, a *App, url, note string) int {
	t.Helper()
	rec := mpCreate(t, a, fmt.Sprintf(`{"title":"旧行","url":%q,"memoryPoint":%q}`, url, note))
	if rec.Code != http.StatusOK {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == 0 {
		t.Fatalf("创建响应解析失败: %v %s", err, rec.Body.String())
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = ?, "AutoHiddenAt" = ? WHERE "Id" = ?`),
		a.db.BoolValue(true), isoTime(time.Now().UTC()), created.ID); err != nil {
		t.Fatalf("种自动隐藏失败: %v", err)
	}
	return created.ID
}

// M1: a 409 replace whose payload carries no memoryPoint (nil) keeps
// the old row's note; an explicit empty string clears it.
func TestMemoryPointReplaceNilPreserves(t *testing.T) {
	a := newTestApp(t)
	id := mpSeedAutoHidden(t, a, "https://example.com/mp-keep", "人工要点")
	rec := mpCreate(t, a, fmt.Sprintf(
		`{"title":"新行","url":"https://example.com/mp-keep","replaceId":%d}`, id))
	if rec.Code != http.StatusOK {
		t.Fatalf("替换失败: %d %s", rec.Code, rec.Body.String())
	}
	if got := mpStored(t, a, id); got != "人工要点" {
		t.Errorf("nil 替换后记忆点 = %q, want 保留 人工要点", got)
	}

	id2 := mpSeedAutoHidden(t, a, "https://example.com/mp-clear", "待清要点")
	rec = mpCreate(t, a, fmt.Sprintf(
		`{"title":"新行","url":"https://example.com/mp-clear","memoryPoint":"","replaceId":%d}`, id2))
	if rec.Code != http.StatusOK {
		t.Fatalf("显式空串替换失败: %d %s", rec.Code, rec.Body.String())
	}
	if got := mpStored(t, a, id2); got != "" {
		t.Errorf("显式空串替换后记忆点 = %q, want 清空", got)
	}
}

// M1 (import side): a replace candidate without a note (bookmark/OPML/
// AI-JSON sources) preserves the old note through the replace endpoint.
func TestMemoryPointImportReplaceNilPreserves(t *testing.T) {
	a := newTestApp(t)
	waitIconJobIdle(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := testLink(t, a, "旧标题", "https://example.com/mp-import-dead", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ?, "MemoryPoint" = ? WHERE "Id" = ?`),
		*libID, "导入前的人工要点", id); err != nil {
		t.Fatalf("种记忆点失败: %v", err)
	}
	failLinkNTimes(t, a, id, 3)

	_, _, _, replaceable := a.importParsedLinks([]*parsedLink{
		{SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: "新标题", URL: "https://example.com/mp-import-dead"},
	}, *libID, ImportAI, nil, nil)
	if len(replaceable) != 1 {
		t.Fatalf("replaceable = %d 条, want 1", len(replaceable))
	}
	if replaceable[0].MemoryPoint != nil {
		t.Fatalf("无记忆点来源的候选 MemoryPoint = %v, want nil", *replaceable[0].MemoryPoint)
	}
	body, _ := json.Marshal(map[string]any{"items": replaceable})
	rec := httptest.NewRecorder()
	a.handleReplaceHiddenLinks(rec, httptest.NewRequest("POST", "/api/admin/import/replace-hidden", strings.NewReader(string(body))))
	if rec.Code != http.StatusOK {
		t.Fatalf("替换状态码 = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := mpStored(t, a, id); got != "导入前的人工要点" {
		t.Errorf("导入替换后记忆点 = %q, want 保留", got)
	}
}

// M3: create/update/import store the note trimmed; a whitespace-only
// note lands as "" so the fill-only AI draft can still fill it.
func TestMemoryPointWriteEntriesTrim(t *testing.T) {
	a := newTestApp(t)
	rec := mpCreate(t, a, `{"title":"mp-trim","url":"https://example.com/mp-trim","memoryPoint":"  首尾空格  "}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if got := mpStored(t, a, created.ID); got != "首尾空格" {
		t.Errorf("创建落库 = %q, want 首尾空格", got)
	}
	if rec := mpUpdate(t, a, created.ID, `{"memoryPoint":"   "}`); rec.Code != http.StatusOK {
		t.Fatalf("更新失败: %d %s", rec.Code, rec.Body.String())
	}
	if got := mpStored(t, a, created.ID); got != "" {
		t.Errorf("纯空格更新落库 = %q, want 空串", got)
	}
	// The now-empty column accepts the AI draft (no zombie value).
	filled, err := a.applyEnrichReport(created.ID, enrichResult{MemoryPoint: "AI 草稿"}, true)
	if err != nil || !filled {
		t.Fatalf("applyEnrichReport filled=%v err=%v, want true/nil", filled, err)
	}
	if got := mpStored(t, a, created.ID); got != "AI 草稿" {
		t.Errorf("AI 草稿落库 = %q, want AI 草稿", got)
	}

	note := "  导入空格  "
	pl := &parsedLink{Title: "x", URL: "https://example.com/x", MemoryPoint: &note}
	if err := validateParsedLink(pl, 1); err != nil {
		t.Fatalf("validateParsedLink 失败: %v", err)
	}
	if pl.MemoryPoint == nil || *pl.MemoryPoint != "导入空格" {
		t.Errorf("导入校验后记忆点 = %v, want 导入空格", pl.MemoryPoint)
	}
}

// M2: startup verification is silent when the column exists and warns
// loudly when it is missing.
func TestVerifyMemoryPointColumn(t *testing.T) {
	a := newTestApp(t)
	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	a.db.verifyMemoryPointColumn(logf)
	if len(logs) != 0 {
		t.Fatalf("列存在时不应告警, got %v", logs)
	}
	if _, err := a.db.sql.Exec(`ALTER TABLE "Links" DROP COLUMN "MemoryPoint"`); err != nil {
		t.Skipf("本引擎不支持 DROP COLUMN: %v", err)
	}
	a.db.verifyMemoryPointColumn(logf)
	if len(logs) != 1 || !strings.Contains(logs[0], "MemoryPoint") {
		t.Fatalf("列缺失应大声告警, got %v", logs)
	}
}

// L1: the enrich response carries the draft only when it filled the
// empty column; against an existing human note it stays empty.
func TestEnrichResponseMemoryPointOnlyWhenFilled(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "enrich-mp", "https://example.com/enrich-mp", "", nil)
	filled, err := a.applyEnrichReport(id, enrichResult{MemoryPoint: "第一条草稿"}, true)
	if err != nil || !filled {
		t.Fatalf("首次 filled=%v err=%v, want true/nil", filled, err)
	}
	if got := enrichResponse(enrichResult{MemoryPoint: "第一条草稿"}, filled)["memoryPoint"]; got != "第一条草稿" {
		t.Errorf("已填入时响应 memoryPoint = %v, want 草稿", got)
	}
	filled, err = a.applyEnrichReport(id, enrichResult{MemoryPoint: "第二条草稿"}, true)
	if err != nil || filled {
		t.Fatalf("已有要点时 filled=%v err=%v, want false/nil", filled, err)
	}
	if got := enrichResponse(enrichResult{MemoryPoint: "第二条草稿"}, filled)["memoryPoint"]; got != "" {
		t.Errorf("未填入时响应 memoryPoint = %v, want 空", got)
	}
	if got := mpStored(t, a, id); got != "第一条草稿" {
		t.Errorf("落库 = %q, want 第一条草稿不被覆盖", got)
	}
}

// L3: AI drafts clamp to 100 runes, well below the 500 column cap.
func TestMemoryPointDraftCap100(t *testing.T) {
	long := strings.Repeat("记", 300)
	if got := cleanMemoryPointDraft(long, "标题", "摘要"); utf8.RuneCountInString(got) != maxMemoryPointDraftRunes {
		t.Errorf("草稿钳制 = %d runes, want %d", utf8.RuneCountInString(got), maxMemoryPointDraftRunes)
	}
}
