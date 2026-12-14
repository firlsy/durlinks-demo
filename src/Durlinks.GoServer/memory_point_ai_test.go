package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

// E round, AI path: the model drafts a one-line memory point (admin-only
// "when would I reach for this link" hint). The draft must fill only an
// empty column/row, never overwrite a human's text, and an echo of the
// title/summary or verification/thank-you wording must be dropped.

func storedMemoryPoint(t *testing.T, a *App, id int) string {
	t.Helper()
	var s string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COALESCE("MemoryPoint",'') FROM "Links" WHERE "Id" = ?`), id).Scan(&s); err != nil {
		t.Fatalf("读记忆点失败: %v", err)
	}
	return s
}

// applyEnrich fills an empty memory point and then never touches it
// again — not even in overwriteSummary mode (single enrich / batch all),
// because the stored text may be the admin's own shorthand.
func TestApplyEnrichMemoryPointFillsEmptyOnly(t *testing.T) {
	a := newTestApp(t)
	id := createLinkViaAPI(t, a, "工具", "https://example.com/tool")

	if err := a.applyEnrich(id, enrichResult{Summary: "摘要", MemoryPoint: "适合查工具用法时用"}, false); err != nil {
		t.Fatalf("补料失败: %v", err)
	}
	if got := storedMemoryPoint(t, a, id); got != "适合查工具用法时用" {
		t.Fatalf("空记忆点应被草稿填上，实际 %q", got)
	}

	// A second draft must not replace it, even with overwriteSummary=true.
	if err := a.applyEnrich(id, enrichResult{Summary: "新摘要", MemoryPoint: "另一条草稿"}, true); err != nil {
		t.Fatalf("二次补料失败: %v", err)
	}
	if got := storedMemoryPoint(t, a, id); got != "适合查工具用法时用" {
		t.Errorf("已有记忆点被覆盖为 %q", got)
	}

	// A human-written value is equally untouchable.
	human := createLinkViaAPI(t, a, "人工", "https://example.com/human")
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "MemoryPoint" = ? WHERE "Id" = ?`), "装机时先看这个", human); err != nil {
		t.Fatal(err)
	}
	if err := a.applyEnrich(human, enrichResult{MemoryPoint: "AI 草稿"}, true); err != nil {
		t.Fatalf("补料失败: %v", err)
	}
	if got := storedMemoryPoint(t, a, human); got != "装机时先看这个" {
		t.Errorf("人工记忆点被覆盖为 %q", got)
	}
}

// The draft exit gate: echo of title/summary, verification and thank-you
// wording are dropped; overlong drafts clamp to maxMemoryPointDraftRunes
// (100, well below the column cap); whitespace collapses to one line.
func TestCleanMemoryPointDraft(t *testing.T) {
	title, summary := "Visual Studio Code", "微软出品的代码编辑器"
	cases := []struct {
		name  string
		draft string
		want  string
	}{
		{"正常草稿保留", "写代码或查插件时用", "写代码或查插件时用"},
		{"首尾空白与换行折叠", "  查插件\n时用  ", "查插件 时用"},
		{"复述标题清空", title, ""},
		{"复述标题大小写不同清空", "visual studio code", ""},
		{"复述摘要清空", summary, ""},
		{"复述摘要加句号清空", summary + "。", ""},
		{"验证文案清空", "安全验证通过后使用", ""},
		{"感谢文案清空", "感谢下载，安装时用", ""},
		{"英文感谢文案清空", "Thanks for downloading, use it later", ""},
		{"空草稿", "   ", ""},
	}
	for _, c := range cases {
		if got := cleanMemoryPointDraft(c.draft, title, summary); got != c.want {
			t.Errorf("%s: cleanMemoryPointDraft(%q) = %q, want %q", c.name, c.draft, got, c.want)
		}
	}

	long := strings.Repeat("记", linkCapMemoryPoint+50)
	if got := cleanMemoryPointDraft(long, title, summary); utf8.RuneCountInString(got) != maxMemoryPointDraftRunes {
		t.Errorf("超长草稿应钳到 %d runes，实际 %d", maxMemoryPointDraftRunes, utf8.RuneCountInString(got))
	}
	// clampEnrichResult is the write gate: an unclamped caller result is
	// still bounded and summary-echo-guarded there.
	r := clampEnrichResult(enrichResult{Summary: summary, MemoryPoint: summary})
	if r.MemoryPoint != "" {
		t.Errorf("clampEnrichResult 应清空摘要回声，实际 %q", r.MemoryPoint)
	}
	r = clampEnrichResult(enrichResult{MemoryPoint: long})
	if utf8.RuneCountInString(r.MemoryPoint) != maxMemoryPointDraftRunes {
		t.Errorf("clampEnrichResult 应钳长到 %d，实际 %d", maxMemoryPointDraftRunes, utf8.RuneCountInString(r.MemoryPoint))
	}
}

// enrichOne asks for memoryPoint and parses it; a draft echoing the
// title comes back empty.
func TestEnrichOneMemoryPointDraft(t *testing.T) {
	a := newTestApp(t)
	srv, prompt := mockRecognizeLLM(t, `{"tags":["工具"],"summary":"一个工具的摘要","memoryPoint":"适合查工具用法时用"}`)
	insertTestLlmConfig(t, a, srv.URL, "k")
	cfg, err := a.defaultLLMConfig()
	if err != nil || cfg == nil {
		t.Fatalf("取模型配置失败: %v", err)
	}

	res, err := a.enrichOne(context.Background(), cfg, "某工具", "https://example.com/tool", "")
	if err != nil {
		t.Fatalf("enrichOne 失败: %v", err)
	}
	if res.MemoryPoint != "适合查工具用法时用" {
		t.Errorf("MemoryPoint = %q", res.MemoryPoint)
	}
	if !strings.Contains(*prompt, "memoryPoint") || !strings.Contains(*prompt, "不要复述名称或摘要") {
		t.Errorf("提示词应要求一句话记忆点且不复述标题/摘要")
	}

	srv2, _ := mockRecognizeLLM(t, `{"tags":[],"summary":"摘要","memoryPoint":"某工具"}`)
	// Same config, pointed at the echo-answering mock.
	cfg2 := *cfg
	cfg2.ApiEndpoint = srv2.URL
	res, err = a.enrichOne(context.Background(), &cfg2, "某工具", "https://example.com/tool", "")
	if err != nil {
		t.Fatalf("enrichOne 失败: %v", err)
	}
	if res.MemoryPoint != "" {
		t.Errorf("复述标题的草稿应清空，实际 %q", res.MemoryPoint)
	}
}

// Recognition parses memoryPoint, echo-guards it against the final
// title/summary, and the synchronous parse endpoint returns it.
func TestRecognizeMemoryPointDraft(t *testing.T) {
	a := newTestApp(t)
	srv, prompt := mockRecognizeLLM(t, `{"title":"Ubuntu 24.04 ISO","linkType":"磁力","groupName":"系统镜像","platform":"Linux","tags":["Ubuntu"],"summary":"Ubuntu 24.04 安装镜像","memoryPoint":"装机或重装系统时用"}`)
	insertTestLlmConfig(t, a, srv.URL, "k")
	cfg, err := a.defaultLLMConfig()
	if err != nil || cfg == nil {
		t.Fatalf("取模型配置失败: %v", err)
	}

	info := a.recognizeLink(context.Background(), cfg, "magnet:?xt=urn:btih:0123456789abcdef&dn=Ubuntu-24.04.iso")
	if !info.Recognized || info.MemoryPoint != "装机或重装系统时用" {
		t.Fatalf("识别结果 = %+v", info)
	}
	if !strings.Contains(*prompt, "memoryPoint") {
		t.Errorf("识别提示词应包含 memoryPoint")
	}

	// Synchronous endpoint: the draft rides along in the row map.
	req := httptest.NewRequest(http.MethodPost, "/api/admin/import/links/parse",
		strings.NewReader(`{"text":"magnet:?xt=urn:btih:0123456789abcdef&dn=Ubuntu-24.04.iso"}`))
	rec := httptest.NewRecorder()
	a.handleParseLinks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("响应不是数组: %v (%s)", err, rec.Body.String())
	}
	if len(items) != 1 || items[0]["memoryPoint"] != "装机或重装系统时用" {
		t.Errorf("同步识别响应应带 memoryPoint 草稿，实际 %+v", items)
	}
}

// A recognition draft that echoes the summary is dropped in clampLinkInfo,
// and the source fallbacks (failed model call) never fabricate one.
func TestRecognizeMemoryPointEchoAndFallback(t *testing.T) {
	info := clampLinkInfo(linkInfo{
		Title: "标题", Summary: "一句话摘要", MemoryPoint: "一句话摘要", Recognized: true,
	})
	if info.MemoryPoint != "" {
		t.Errorf("摘要回声应清空，实际 %q", info.MemoryPoint)
	}
	info = clampLinkInfo(linkInfo{
		Title: "标题", Summary: "一句话摘要",
		MemoryPoint: strings.Repeat("记", linkCapMemoryPoint+10), Recognized: true,
	})
	if utf8.RuneCountInString(info.MemoryPoint) != maxMemoryPointDraftRunes {
		t.Errorf("识别草稿应钳到 %d runes，实际 %d", maxMemoryPointDraftRunes, utf8.RuneCountInString(info.MemoryPoint))
	}
}

// Task rows: the draft fills only an empty memory point (manual edit
// wins), the clamp bounds length without echo-clearing human text, and
// the import conversion carries the value into parsedLink.
func TestTaskItemMemoryPoint(t *testing.T) {
	item := TaskItem{Title: "标题", MemoryPoint: "人工写的记忆点"}
	applyLinkInfo(&item, linkInfo{Title: "标题", Summary: "摘要", MemoryPoint: "AI 草稿", Recognized: true})
	if item.MemoryPoint != "人工写的记忆点" {
		t.Errorf("手工编辑应优先，实际 %q", item.MemoryPoint)
	}

	item = TaskItem{Title: "标题"}
	applyLinkInfo(&item, linkInfo{Title: "标题", Summary: "摘要", MemoryPoint: "AI 草稿", Recognized: true})
	if item.MemoryPoint != "AI 草稿" {
		t.Errorf("空记忆点应填入草稿，实际 %q", item.MemoryPoint)
	}

	// Human text equal to the title survives the task clamp (length only).
	item = TaskItem{Title: "标题", MemoryPoint: "标题"}
	clampTaskItem(&item)
	if item.MemoryPoint != "标题" {
		t.Errorf("任务钳制不应回声清空人工文本，实际 %q", item.MemoryPoint)
	}
	item = TaskItem{MemoryPoint: strings.Repeat("记", linkCapMemoryPoint+5)}
	clampTaskItemCaps(&item, maxImportTags, maxImportTagRunes)
	if utf8.RuneCountInString(item.MemoryPoint) != linkCapMemoryPoint {
		t.Errorf("任务记忆点应钳到 %d runes，实际 %d", linkCapMemoryPoint, utf8.RuneCountInString(item.MemoryPoint))
	}

	pl := parsedLinkFromTaskItem(TaskItem{
		Title: "标题", URL: "https://example.com/x", MemoryPoint: "查资料时用",
	})
	if pl == nil || pl.MemoryPoint == nil || *pl.MemoryPoint != "查资料时用" {
		t.Errorf("任务导入转换应带记忆点，实际 %+v", pl)
	}
	pl = parsedLinkFromTaskItem(TaskItem{Title: "标题", URL: "https://example.com/x"})
	if pl == nil || pl.MemoryPoint != nil {
		t.Errorf("空记忆点应为 nil，实际 %+v", pl)
	}

	// JSON round-trip (ItemsJson persistence / edit save) keeps the field.
	raw := encodeTaskItems([]TaskItem{{Title: "标题", MemoryPoint: "查资料时用"}})
	var back []TaskItem
	if !decodeTaskItems(raw, &back) || len(back) != 1 || back[0].MemoryPoint != "查资料时用" {
		t.Errorf("任务行 JSON 往返丢失记忆点: %s -> %+v", raw, back)
	}
	if !strings.Contains(raw, `"memoryPoint":"查资料时用"`) {
		t.Errorf("ItemsJson 应含 memoryPoint 字段: %s", raw)
	}
}
