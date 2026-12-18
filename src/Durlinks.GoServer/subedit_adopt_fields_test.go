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

// Per-field adopt checkboxes: approval applies only the checked AI fields,
// unchecked fields keep the submitted values — for both the batch approve
// and (via the shared applyAdoptedAIQ) the single-entry approve.
func TestAdoptCheckedFieldsOnly(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	seed := func(title, url string) (int, int) {
		tx, err := a.db.sql.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		sid, _, err := a.createSubmission(tx, "203.0.113.9", "test-agent", *libID, 1, "[]")
		if err != nil {
			t.Fatal(err)
		}
		summary, remark, platform := "原摘要", "原备注", "原平台"
		id, err := a.insertLink(tx, &Link{
			SortOrder: 1, LinkType: "普通网址", GroupName: "原分组", Title: title,
			URL: url, LibraryID: libID, Summary: &summary, Remark: &remark, Platform: &platform,
			SubmissionID: &sid, SubmissionState: SubmissionPending,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(a.db.Rebind(`UPDATE "Links" SET "PendingTags" = ? WHERE "Id" = ?`), `["原标签"]`, id); err != nil {
			t.Fatal(err)
		}
		if err := a.replaceSubLinks(tx, id, []SubLinkDto{{URL: "https://orig.example.com/sub"}}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return sid, id
	}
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
	tagsOf := func(id int) []string {
		rows, err := a.db.sql.Query(a.db.Rebind(`SELECT t."Name" FROM "LinkTags" lt JOIN "Tags" t ON t."Id" = lt."TagId" WHERE lt."LinkId" = ? ORDER BY t."Name"`), id)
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
	aiValues := `"title":"AI 标题","linkType":"下载直链","groupName":"AI分组","platform":"Linux","version":"v2","summary":"AI 摘要","remark":"AI 备注","memoryPoint":"AI 记忆点","extractCode":"abcd","expireAt":"2030-01-01","tags":["AI标签"],"subLinks":["https://ai.example.com/sub"]`

	// Only title+tags checked: everything else keeps submitted values,
	// even though the payload carries AI values for them.
	sid1, id1 := seed("原标题", "https://one.example.com/")
	body := fmt.Sprintf(`{"useAi":true,"items":[{"linkId":%d,"fields":["title","tags"],%s}]}`, id1, aiValues)
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/batches/%d/approve", sid1), strings.NewReader(body))
	req.SetPathValue("id", strconv.Itoa(sid1))
	rec := httptest.NewRecorder()
	a.handleAdminBatchDecision(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("按字段采用通过返回 %d（%s）", rec.Code, rec.Body.String())
	}
	var resp struct{ Affected, Adopted int }
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Affected != 1 || resp.Adopted != 1 {
		t.Fatalf("应 affected=1 adopted=1，实际 %+v err=%v", resp, err)
	}
	if got := field(id1, "Title"); got != "AI 标题" {
		t.Fatalf("勾选的标题应采用 AI，实际 %q", got)
	}
	if got := tagsOf(id1); len(got) != 1 || got[0] != "AI标签" {
		t.Fatalf("勾选的标签应采用 AI，实际 %v", got)
	}
	for col, want := range map[string]string{
		"LinkType": "普通网址", "GroupName": "原分组", "Platform": "原平台",
		"Summary": "原摘要", "Remark": "原备注", "MemoryPoint": "", "Version": "",
		"ExtractCode": "", "ExpireAt": "",
	} {
		if got := field(id1, col); got != want {
			t.Fatalf("未勾选的 %s 应保留原值 %q，实际 %q", col, want, got)
		}
	}
	if got := subsOf(id1); len(got) != 1 || got[0] != "https://orig.example.com/sub" {
		t.Fatalf("未勾选附属链接应保留原值，实际 %v", got)
	}

	// All fields checked (single-entry approve): every AI value lands.
	_, id2 := seed("原标题二", "https://two.example.com/")
	body = fmt.Sprintf(`{"useAi":true,"items":[{"linkId":%d,"fields":["title","summary","linkType","groupName","platform","version","tags","remark","memoryPoint","extractCode","expireAt","subLinks"],%s}]}`, id2, aiValues)
	req = httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/%d/approve", id2), strings.NewReader(body))
	req.SetPathValue("id", strconv.Itoa(id2))
	rec = httptest.NewRecorder()
	a.handleApproveSubmission(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("单条全字段采用返回 %d（%s）", rec.Code, rec.Body.String())
	}
	for col, want := range map[string]string{
		"Title": "AI 标题", "LinkType": "下载直链", "GroupName": "AI分组", "Platform": "Linux",
		"Version": "v2", "Summary": "AI 摘要", "Remark": "AI 备注", "MemoryPoint": "AI 记忆点",
		"ExtractCode": "abcd", "ExpireAt": "2030-01-01",
	} {
		if got := field(id2, col); got != want {
			t.Fatalf("全勾选时 %s 应为 %q，实际 %q", col, want, got)
		}
	}
	if got := tagsOf(id2); len(got) != 1 || got[0] != "AI标签" {
		t.Fatalf("全勾选标签应为 AI 标签，实际 %v", got)
	}
	if got := subsOf(id2); len(got) != 1 || got[0] != "https://ai.example.com/sub" {
		t.Fatalf("全勾选附属链接应为 AI 值，实际 %v", got)
	}
	// Adopted group/platform entered the category dictionaries.
	for table, name := range map[string]string{"Groups": "AI分组", "Platforms": "Linux"} {
		var n int
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "`+table+`" WHERE "Name" = ?`), name).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s 应含采用的 %q，count=%d err=%v", table, name, n, err)
		}
	}

	// No field checked: adopted=0, submitted values win.
	sid3, id3 := seed("原标题三", "https://three.example.com/")
	body = fmt.Sprintf(`{"useAi":true,"items":[{"linkId":%d,"fields":[],%s}]}`, id3, aiValues)
	req = httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/batches/%d/approve", sid3), strings.NewReader(body))
	req.SetPathValue("id", strconv.Itoa(sid3))
	rec = httptest.NewRecorder()
	a.handleAdminBatchDecision(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("零勾选通过返回 %d（%s）", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Adopted != 0 {
		t.Fatalf("零勾选应 adopted=0，实际 %+v err=%v", resp, err)
	}
	if got := field(id3, "Title"); got != "原标题三" {
		t.Fatalf("零勾选标题应保留原值，实际 %q", got)
	}
}
