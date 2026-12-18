package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// Four-checks group 7: the five adoptable fields (version/remark/
// extractCode/expireAt/subLinks) must flow from the model answer through
// linkInfo -> TaskItem -> submissionRecognizeItem (the archived shape),
// not stop at the prompt. Group 11 (tasks part): dry-run wording phrases
// replaceable as a subset of skipped duplicates.

// The prompt schema itself carries the five fields, so the model is
// actually asked for them.
func TestLinkInfoSchemaCarriesFiveFields(t *testing.T) {
	for _, key := range []string{`"version"`, `"remark"`, `"extractCode"`, `"expireAt"`, `"subLinks"`, `"title"`, `"url"`} {
		if !strings.Contains(linkInfoSchema, key) {
			t.Fatalf("识别提示词 schema 缺少 %s：%s", key, linkInfoSchema)
		}
	}
}

// A model answer with all five fields parses, clamps and lands in the
// recognition result the review dialog (and its archive) sees.
func TestParseLinkInfoFiveFieldsReachRecognitionResult(t *testing.T) {
	answer := "```json\n" + `{"title":"示例网盘资源","linkType":"网盘","groupName":"资源","platform":"Web",
		"tags":["网盘"],"summary":"一个网盘分享。","memoryPoint":"找资源时用",
		"version":"v2.1","remark":"解压密码见附属链接","extractCode":"ab12",
		"expireAt":"2030/01/02",
		"subLinks":[{"title":"备用链接","url":"https://mirror.example.com/share"},
		            "https://plain.example.com/sub",
		            {"title":"重复","url":"https://mirror.example.com/share"},
		            {"title":"危险协议","url":"javascript:alert(1)"},
		            {"title":"无地址","url":""}]}` + "\n```"
	info, err := parseLinkInfoJSON(answer)
	if err != nil {
		t.Fatalf("模型 JSON 解析失败: %v", err)
	}
	info = clampLinkInfo(info)
	if info.Version != "v2.1" || info.Remark != "解压密码见附属链接" || info.ExtractCode != "ab12" {
		t.Fatalf("version/remark/extractCode 未进 linkInfo: %+v", info)
	}
	if info.ExpireAt != "2030-01-02" {
		t.Fatalf("expireAt 应规范为 YYYY-MM-DD，实际 %q", info.ExpireAt)
	}
	if len(info.SubLinks) != 2 {
		t.Fatalf("subLinks 应去重并丢弃危险/空地址后剩 2 条，实际 %+v", info.SubLinks)
	}
	if info.SubLinks[0].URL != "https://mirror.example.com/share" ||
		info.SubLinks[0].Title == nil || *info.SubLinks[0].Title != "备用链接" {
		t.Fatalf("subLinks[0] 应含标题与 URL，实际 %+v", info.SubLinks[0])
	}
	if info.SubLinks[1].URL != "https://plain.example.com/sub" {
		t.Fatalf("纯字符串 subLinks 应被接受，实际 %+v", info.SubLinks[1])
	}

	// Through applyLinkInfo into the task row and the review shape.
	item := taskItemFallback("https://example.com/share")
	applyLinkInfo(&item, info)
	if item.Version != "v2.1" || item.Remark != "解压密码见附属链接" ||
		item.ExtractCode != "ab12" || item.ExpireAt != "2030-01-02" ||
		len(item.SubLinks) != 2 || item.SubLinks[0] != "https://mirror.example.com/share" {
		t.Fatalf("五字段未进 TaskItem: %+v", item)
	}
	recog := toSubmissionRecognizeItem(7, item)
	if !recog.HasInfo || recog.Version != "v2.1" || recog.ExtractCode != "ab12" ||
		recog.ExpireAt != "2030-01-02" || len(recog.SubLinks) != 2 {
		t.Fatalf("五字段未进识别结果: %+v", recog)
	}
	// The archive is this struct marshaled: the five keys must be in it.
	raw, err := json.Marshal(recog)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"version":"v2.1"`, `"extractCode":"ab12"`, `"expireAt":"2030-01-02"`, `"subLinks":[`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("存档 JSON 缺少 %s：%s", key, raw)
		}
	}

	// Manual values win: applyLinkInfo only fills empty fields.
	manual := taskItemFallback("https://example.com/share")
	manual.Version, manual.ExtractCode = "手工版", "手工码"
	manual.SubLinks = []string{"https://manual.example.com/sub"}
	applyLinkInfo(&manual, info)
	if manual.Version != "手工版" || manual.ExtractCode != "手工码" ||
		len(manual.SubLinks) != 1 || manual.SubLinks[0] != "https://manual.example.com/sub" {
		t.Fatalf("手工值应优先于 AI 草稿: %+v", manual)
	}
	if manual.Remark != "解压密码见附属链接" {
		t.Fatalf("空字段应由 AI 草稿填充: %+v", manual)
	}
}

// A non-date expireAt is model prose: dropped at clamp, never archived.
func TestClampLinkInfoDropsInvalidExpireAt(t *testing.T) {
	for _, bad := range []string{"30天后", "永久有效", "2030-13-40", "未知"} {
		info := clampLinkInfo(linkInfo{Title: "标题", ExpireAt: bad, Recognized: true})
		if info.ExpireAt != "" {
			t.Fatalf("非法 expireAt %q 应被丢弃，实际 %q", bad, info.ExpireAt)
		}
	}
	if info := clampLinkInfo(linkInfo{ExpireAt: "2030-01-02 23:59"}); info.ExpireAt != "2030-01-02 23:59" {
		t.Fatalf("带时间的合法 expireAt 应保留，实际 %q", info.ExpireAt)
	}
}

// recognitionHasInfo recognizes each of the five fields on its own,
// even when the title is just the bare URL.
func TestRecognitionHasInfoFiveFields(t *testing.T) {
	base := TaskItem{URL: "https://example.com/x", Title: "https://example.com/x"}
	if recognitionHasInfo(base) {
		t.Fatalf("空结果不应 hasInfo: %+v", base)
	}
	for name, mutate := range map[string]func(*TaskItem){
		"version":     func(it *TaskItem) { it.Version = "v1" },
		"remark":      func(it *TaskItem) { it.Remark = "备注" },
		"extractCode": func(it *TaskItem) { it.ExtractCode = "ab12" },
		"expireAt":    func(it *TaskItem) { it.ExpireAt = "2030-01-02" },
		"subLinks":    func(it *TaskItem) { it.SubLinks = []string{"https://example.com/sub"} },
	} {
		it := base
		mutate(&it)
		if !recognitionHasInfo(it) {
			t.Fatalf("仅识别出 %s 也应 hasInfo: %+v", name, it)
		}
	}
}

// Adoption writes the five checked fields to the row; an invalid
// expireAt adopts nothing for that field (submitted value stays, the
// approval itself still succeeds), and unusable sub-link URLs do not
// wipe the submitted sub-links.
func TestAdoptFiveFieldsPersistAndInvalidExpireSkipped(t *testing.T) {
	a := newTestApp(t)
	libID := defaultTestLibrary(t, a)
	field := func(id int, col string) string {
		var v *string
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "`+col+`" FROM "Links" WHERE "Id" = ?`), id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		if v == nil {
			return ""
		}
		return *v
	}
	subsOf := func(id int) []string {
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Url" FROM "LinkSubLinks" WHERE "LinkId" = ? ORDER BY "SortOrder"`), id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var u string
			if err := rows.Scan(&u); err != nil {
				t.Fatal(err)
			}
			out = append(out, u)
		}
		return out
	}
	approve := func(sid int, body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/admin/submissions/batches/%d/approve", sid), strings.NewReader(body))
		req.SetPathValue("id", strconv.Itoa(sid))
		rec := httptest.NewRecorder()
		a.handleAdminBatchDecision(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("采用通过返回 %d（%s）", rec.Code, rec.Body.String())
		}
	}

	// All five checked with valid values: everything lands.
	sid := seedTestBatchItems(t, a, libID, "203.0.113.9", []string{"https://five.example.com/"})
	detail, err := a.getSubmissionDetail(sid)
	if err != nil || detail == nil || len(detail.Items) != 1 {
		t.Fatalf("取投稿详情失败: %+v %v", detail, err)
	}
	id := detail.Items[0].ID
	approve(sid, fmt.Sprintf(`{"useAi":true,"items":[{"linkId":%d,`+
		`"fields":["version","remark","extractCode","expireAt","subLinks"],`+
		`"version":"v2.1","remark":"AI 备注","extractCode":"ab12","expireAt":"2030/01/02",`+
		`"subLinks":["https://mirror.example.com/share"]}]}`, id))
	for col, want := range map[string]string{
		"Version": "v2.1", "Remark": "AI 备注", "ExtractCode": "ab12", "ExpireAt": "2030-01-02",
	} {
		if got := field(id, col); got != want {
			t.Fatalf("采用后 %s 应为 %q，实际 %q", col, want, got)
		}
	}
	if got := subsOf(id); len(got) != 1 || got[0] != "https://mirror.example.com/share" {
		t.Fatalf("采用后附属链接应为 AI 值，实际 %v", got)
	}

	// Invalid expireAt + only-dangerous subLinks: those two fields adopt
	// nothing, the other checked field still lands, approval succeeds.
	sid2 := seedTestBatchItems(t, a, libID, "203.0.113.9", []string{"https://bad.example.com/"})
	detail2, err := a.getSubmissionDetail(sid2)
	if err != nil || detail2 == nil || len(detail2.Items) != 1 {
		t.Fatalf("取投稿详情失败: %+v %v", detail2, err)
	}
	id2 := detail2.Items[0].ID
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := a.replaceSubLinks(tx, id2, []SubLinkDto{{URL: "https://orig.example.com/sub"}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	approve(sid2, fmt.Sprintf(`{"useAi":true,"items":[{"linkId":%d,`+
		`"fields":["extractCode","expireAt","subLinks"],`+
		`"extractCode":"cd34","expireAt":"30天后","subLinks":["javascript:alert(1)"]}]}`, id2))
	if got := field(id2, "ExtractCode"); got != "cd34" {
		t.Fatalf("合法字段应照常采用，ExtractCode 实际 %q", got)
	}
	if got := field(id2, "ExpireAt"); got != "" {
		t.Fatalf("非法 expireAt 不应落库，实际 %q", got)
	}
	if got := subsOf(id2); len(got) != 1 || got[0] != "https://orig.example.com/sub" {
		t.Fatalf("全不可用的 AI 附属链接不应清空原附属链接，实际 %v", got)
	}
}

// Dry-run messages phrase replaceable as a subset of skipped duplicates
// （其中可替换自动隐藏 N 条，导入后另行确认）, never as a separate
// 将更新/替换 bucket; the replaceable fields stay in the payload.
func TestTaskDryRunMessageReplaceableSubset(t *testing.T) {
	a := newTestApp(t)
	libID := defaultTestLibrary(t, a)
	items := []TaskItem{{Title: "任务行", URL: "https://example.com/dry", LinkType: "普通网址", GroupName: "开发"}}
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "ImportTasks" ("LibraryId","Text","Status","ItemCount","DoneCount","ItemsJson","Message","CreatedAt","UpdatedAt") VALUES (?,?,?,?,?,?,?,?,?)`),
		libID, items[0].URL, taskReady, 1, 1, encodeTaskItems(items), "", a.db.now(), a.db.now())
	if err != nil {
		t.Fatal(err)
	}
	taskID64, _ := res.LastInsertId()
	taskID := int(taskID64)

	check := func(name string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 预演返回 %d（%s）", name, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s 预演响应解析失败: %v", name, err)
		}
		msg, _ := out["message"].(string)
		if !strings.Contains(msg, "其中可替换自动隐藏") || !strings.Contains(msg, "导入后另行确认") {
			t.Fatalf("%s 预演文案应为重复跳过子项语义，实际 %q", name, msg)
		}
		if strings.Contains(msg, "将更新/替换") {
			t.Fatalf("%s 预演文案不应再报将更新/替换，实际 %q", name, msg)
		}
		if _, ok := out["replaceableCount"]; !ok {
			t.Fatalf("%s 预演应保留 replaceableCount 字段: %v", name, out)
		}
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/admin/import/tasks/"+itoa(taskID)+"/import", strings.NewReader(`{"dryRun":true}`))
	req.SetPathValue("id", itoa(taskID))
	a.handleImportImportTask(rec, req)
	check("单任务", rec)

	rec = httptest.NewRecorder()
	a.handleBatchImportTasks(rec, httptest.NewRequest(http.MethodPost, "/api/admin/import/tasks/batch-import",
		strings.NewReader(`{"ids":[`+itoa(taskID)+`],"dryRun":true}`)))
	check("批量任务", rec)
}

// Numeric/bool model values in the five adoptable fields (and the
// other scalars) must not fail the whole row's parse; an
// object/array value drops just its own field.
func TestFourChecksParseLinkInfoFlexScalars(t *testing.T) {
	answer := `{"title":"示例网盘资源","linkType":"网盘","groupName":"资源","platform":"Web",
		"tags":["网盘",7],"summary":"一个网盘分享。","memoryPoint":"找资源时用",
		"version":2.1,"remark":{"note":"对象不是备注"},"extractCode":1234,
		"expireAt":20300102,
		"subLinks":[{"title":9,"url":"https://mirror.example.com/share"}]}`
	info, err := parseLinkInfoJSON(answer)
	if err != nil {
		t.Fatalf("数字字段导致整行解析失败: %v", err)
	}
	if info.Title != "示例网盘资源" || info.ExtractCode != "1234" || info.Version != "2.1" {
		t.Fatalf("数字提取码/版本号未转字符串: %+v", info)
	}
	if info.Remark != "" {
		t.Fatalf("对象型 remark 应只丢该字段，实际 %q", info.Remark)
	}
	if len(info.SubLinks) != 1 || info.SubLinks[0].Title == nil || *info.SubLinks[0].Title != "9" {
		t.Fatalf("subLinks 数字标题未容错解析: %+v", info.SubLinks)
	}
	info = clampLinkInfo(info)
	if info.ExpireAt != "" {
		t.Fatalf("数字 expireAt 不是日期应被丢弃，实际 %q", info.ExpireAt)
	}
	if info.ExtractCode != "1234" || info.Version != "2.1" {
		t.Fatalf("clamp 后数字字段丢失: %+v", info)
	}
}

// Placeholder prose in the five fields is blanked at the clamp exit;
// real content merely containing the same characters survives. A
// sub-link identical to the main link is dropped.
func TestFourChecksPlaceholderAndMainSubLink(t *testing.T) {
	info := clampLinkInfo(linkInfo{
		Title: "示例", Version: "未知", Remark: "暂无。", ExtractCode: "N/A",
	})
	if info.Version != "" || info.Remark != "" || info.ExtractCode != "" {
		t.Fatalf("占位词未清空: %+v", info)
	}
	info = clampLinkInfo(linkInfo{Title: "示例", Remark: "无广告，解压密码 1234"})
	if info.Remark == "" {
		t.Fatal("含「无」的真实备注被误清")
	}
	sub := func(u string) SubLinkDto { return SubLinkDto{URL: u} }
	info = dropMainURLSubLinks(linkInfo{SubLinks: []SubLinkDto{
		sub("https://Example.com/share/"), sub("https://mirror.example.com/share"),
	}}, "https://example.com/share")
	if len(info.SubLinks) != 1 || info.SubLinks[0].URL != "https://mirror.example.com/share" {
		t.Fatalf("与主链接相同的附属链接未去重: %+v", info.SubLinks)
	}
}
