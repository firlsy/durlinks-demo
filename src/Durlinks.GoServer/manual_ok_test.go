package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// 人工可用标记 (manual-ok): marking pins ok/manual and probe verdicts
// stop landing; clearing returns the row to unchecked.

type manualOkRow struct {
	status, source, manualBy string
	streak                   int
	hidden                   bool
	manualAt, autoHiddenAt   *string
	checkedAt, failedAt      *string
}

func readManualOkRow(t *testing.T, a *App, id int) manualOkRow {
	t.Helper()
	var r manualOkRow
	var hiddenRaw, manualAtRaw, autoHiddenRaw, checkedRaw, failedRaw any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckStatus","CheckSource","CheckFailStreak","IsHidden",
		"ManualOkAt",COALESCE("ManualOkBy",''),"AutoHiddenAt","CheckedAt","CheckFailedAt"
		FROM "Links" WHERE "Id" = ?`), id).
		Scan(&r.status, &r.source, &r.streak, &hiddenRaw, &manualAtRaw, &r.manualBy, &autoHiddenRaw, &checkedRaw, &failedRaw); err != nil {
		t.Fatalf("读链接 #%d 人工可用状态失败：%v", id, err)
	}
	r.hidden = scanBool(hiddenRaw)
	for _, pair := range []struct {
		raw any
		dst **string
	}{{manualAtRaw, &r.manualAt}, {autoHiddenRaw, &r.autoHiddenAt}, {checkedRaw, &r.checkedAt}, {failedRaw, &r.failedAt}} {
		if tm := scanTime(pair.raw); !tm.IsZero() {
			s := isoTime(tm)
			*pair.dst = &s
		}
	}
	return r
}

func callManualOk(t *testing.T, a *App, id int, body, username string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/admin/links/"+strconv.Itoa(id)+"/manual-ok", strings.NewReader(body))
	req.SetPathValue("id", strconv.Itoa(id))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey,
		&JWTClaims{UniqueName: username, Role: "Admin", NameID: "7"}))
	rec := httptest.NewRecorder()
	a.handleSetManualOk(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func callBatchManualOk(t *testing.T, a *App, body, username string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/admin/links/batch/manual-ok", strings.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey,
		&JWTClaims{UniqueName: username, Role: "Admin", NameID: "7"}))
	rec := httptest.NewRecorder()
	a.handleBatchManualOk(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func manualOkDefaultLib(t *testing.T, a *App, id int) int {
	t.Helper()
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败：%v", err)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), *libID, id); err != nil {
		t.Fatalf("设置发布库失败：%v", err)
	}
	return *libID
}

func TestManualOkMarkSurvivesProbeFailures(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "cf-walled", "https://example.com/cf", "", nil)
	manualOkDefaultLib(t, a, id)
	failLinkNTimes(t, a, id, 2)

	code, out := callManualOk(t, a, id, `{"manualOk":true}`, "alice")
	if code != http.StatusOK || out["manualOk"] != true || out["manualOkBy"] != "alice" {
		t.Fatalf("标记 code=%d out=%v", code, out)
	}
	r := readManualOkRow(t, a, id)
	if r.status != checkOK || r.source != checkSourceManual || r.streak != 0 || r.manualAt == nil || r.manualBy != "alice" || r.failedAt != nil {
		t.Fatalf("标记后状态 = %+v, want ok/manual/streak0/alice", r)
	}

	// Server failures (enough to auto-hide an unmarked row) and a
	// browser failure must not land: status/source/streak/hidden all
	// stay pinned, only CheckedAt is stamped.
	failLinkNTimes(t, a, id, 3)
	a.storeCheckResultSource(id, checkResult{Status: checkUnreachable, Err: "browser unreachable"}, checkTaskSourceBrowser)
	r = readManualOkRow(t, a, id)
	if r.status != checkOK || r.source != checkSourceManual || r.streak != 0 || r.hidden || r.autoHiddenAt != nil || r.checkedAt == nil {
		t.Fatalf("探针失败后状态 = %+v, want ok/manual/streak0/visible/checkedAt 已盖章", r)
	}
	// History: the 4 suppressed verdicts are Applied=false with
	// streakAfter=0; the 2 pre-mark failures applied normally.
	var unapplied, applied int
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Applied","StreakAfter" FROM "CheckHistory" WHERE "LinkId" = ? ORDER BY "Id"`), id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var appliedRaw any
		var streakAfter *int
		if err := rows.Scan(&appliedRaw, &streakAfter); err != nil {
			t.Fatal(err)
		}
		if scanBool(appliedRaw) {
			applied++
		} else {
			unapplied++
			if streakAfter == nil || *streakAfter != 0 {
				t.Errorf("未落地历史 streakAfter = %v, want 0", streakAfter)
			}
		}
	}
	if applied != 2 || unapplied != 4 {
		t.Errorf("历史 applied=%d unapplied=%d, want 2/4", applied, unapplied)
	}

	// Counts: the marked row is ok, never failed/browserFailed/grey.
	counts, err := a.checkCounts()
	if err != nil {
		t.Fatal(err)
	}
	if counts["ok"] != 1 || counts["failed"] != 0 || counts["browserFailed"] != 0 || counts["autohidden"] != 0 {
		t.Errorf("checkCounts = %v, want ok=1 其余异常计数 0", counts)
	}
	// Failed/autohidden re-check scopes never pick the marked row.
	for _, scope := range []string{"failed", "autohidden"} {
		targets, err := a.checkCandidates(nil, scope, 500, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tg := range targets {
			if tg.ID == id {
				t.Errorf("%s scope 候选不应含人工可用行 #%d", scope, id)
			}
		}
	}
	// Notification/AI samples exclude it too.
	if got := a.excludeManualOkIDs([]int{id, 424242}); len(got) != 1 || got[0] != 424242 {
		t.Errorf("excludeManualOkIDs = %v, want [424242]", got)
	}
}

func TestManualOkClearAndIdempotency(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "mark-clear", "https://example.com/mc", "", nil)
	manualOkDefaultLib(t, a, id)

	if code, _ := callManualOk(t, a, id, `{}`, "alice"); code != http.StatusBadRequest {
		t.Fatalf("缺 manualOk 应 400, got %d", code)
	}
	if code, _ := callManualOk(t, a, id, `{"manualOk":true}`, "alice"); code != http.StatusOK {
		t.Fatalf("标记 code=%d", code)
	}
	first := readManualOkRow(t, a, id)
	// Repeat mark by someone else: unchanged, original time/by kept.
	code, out := callManualOk(t, a, id, `{"manualOk":true}`, "bob")
	if code != http.StatusOK || out["unchanged"] != true {
		t.Fatalf("重复标记 code=%d out=%v, want unchanged", code, out)
	}
	if r := readManualOkRow(t, a, id); r.manualBy != "alice" || *r.manualAt != *first.manualAt {
		t.Fatalf("重复标记不应刷新时间/标记人： %+v vs %+v", r, first)
	}

	// Clear returns to unchecked; the next probe lands again.
	if code, _ := callManualOk(t, a, id, `{"manualOk":false}`, "alice"); code != http.StatusOK {
		t.Fatalf("取消标记 code=%d", code)
	}
	if r := readManualOkRow(t, a, id); r.status != "" || r.source != "" || r.streak != 0 || r.manualAt != nil || r.manualBy != "" || r.checkedAt != nil {
		t.Fatalf("取消后状态 = %+v, want 未检测/无标记", r)
	}
	failLinkNTimes(t, a, id, 1)
	if r := readManualOkRow(t, a, id); r.status != checkBroken || r.streak != 1 {
		t.Fatalf("取消后探针应落地： %+v", r)
	}
	// Clearing an unmarked row must not wipe its probe verdict.
	code, out = callManualOk(t, a, id, `{"manualOk":false}`, "alice")
	if code != http.StatusOK || out["unchanged"] != true {
		t.Fatalf("取消未标记行 code=%d out=%v, want unchanged", code, out)
	}
	if r := readManualOkRow(t, a, id); r.status != checkBroken || r.streak != 1 {
		t.Fatalf("取消未标记行不应清探针结论： %+v", r)
	}
}

func TestManualOkUnhidesAutoHiddenOnly(t *testing.T) {
	a := newTestApp(t)
	grey := testLink(t, a, "grey", "https://example.com/grey", "", nil)
	manualOkDefaultLib(t, a, grey)
	failLinkNTimes(t, a, grey, 3)
	if r := readManualOkRow(t, a, grey); !r.hidden || r.autoHiddenAt == nil {
		t.Fatalf("前置：灰链应自动隐藏 %+v", r)
	}
	if code, _ := callManualOk(t, a, grey, `{"manualOk":true}`, "alice"); code != http.StatusOK {
		t.Fatalf("标记灰链 code=%d", code)
	}
	if r := readManualOkRow(t, a, grey); r.hidden || r.autoHiddenAt != nil || r.status != checkOK {
		t.Fatalf("标记灰链应恢复显示： %+v", r)
	}

	manual := testLink(t, a, "manual-hidden", "https://example.com/mh", "", nil)
	manualOkDefaultLib(t, a, manual)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = ? WHERE "Id" = ?`), a.db.BoolValue(true), manual); err != nil {
		t.Fatal(err)
	}
	if code, _ := callManualOk(t, a, manual, `{"manualOk":true}`, "alice"); code != http.StatusOK {
		t.Fatalf("标记手动隐藏行 code=%d", code)
	}
	if r := readManualOkRow(t, a, manual); !r.hidden || r.autoHiddenAt != nil || r.status != checkOK || r.source != checkSourceManual {
		t.Fatalf("手动隐藏行标记后应仍隐藏： %+v", r)
	}
}

func callUpdateLinkManual(t *testing.T, a *App, id int, body, username string) int {
	t.Helper()
	req := httptest.NewRequest("PUT", "/api/admin/links/"+strconv.Itoa(id), strings.NewReader(body))
	req.SetPathValue("id", strconv.Itoa(id))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey,
		&JWTClaims{UniqueName: username, Role: "Admin", NameID: "7"}))
	rec := httptest.NewRecorder()
	a.handleUpdateLink(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("编辑链接 code=%d body=%s", rec.Code, rec.Body.String())
	}
	return rec.Code
}

func TestManualOkURLChangeClearsAndEditSwitch(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "url-change", "https://example.com/old", "", nil)
	manualOkDefaultLib(t, a, id)
	if code, _ := callManualOk(t, a, id, `{"manualOk":true}`, "alice"); code != http.StatusOK {
		t.Fatalf("标记 code=%d", code)
	}
	// URL change without the switch clears the mark with probe state.
	callUpdateLinkManual(t, a, id, `{"url":"https://example.com/new"}`, "alice")
	if r := readManualOkRow(t, a, id); r.manualAt != nil || r.manualBy != "" || r.status != "" || r.source != "" {
		t.Fatalf("改 URL 后标记应清除： %+v", r)
	}
	// URL change + explicit manualOk=true re-marks the new address.
	callUpdateLinkManual(t, a, id, `{"url":"https://example.com/newer","manualOk":true}`, "bob")
	if r := readManualOkRow(t, a, id); r.manualAt == nil || r.manualBy != "bob" || r.status != checkOK || r.source != checkSourceManual {
		t.Fatalf("改 URL+开关应重标： %+v", r)
	}
	// Title-only edit with the switch on keeps the original mark.
	first := readManualOkRow(t, a, id)
	callUpdateLinkManual(t, a, id, `{"title":"renamed","manualOk":true}`, "carol")
	if r := readManualOkRow(t, a, id); r.manualBy != "bob" || *r.manualAt != *first.manualAt {
		t.Fatalf("编辑开关重复开启不应刷新标记： %+v", r)
	}
	// Switch off via the form clears back to unchecked.
	callUpdateLinkManual(t, a, id, `{"manualOk":false}`, "bob")
	if r := readManualOkRow(t, a, id); r.manualAt != nil || r.status != "" || r.source != "" {
		t.Fatalf("编辑开关关闭应清标记： %+v", r)
	}
	// Switch off on a never-marked row with a real verdict: no wipe.
	a.storeCheckResultSource(id, checkResult{Status: checkOK, HTTP: 200}, checkTaskSourceServer)
	callUpdateLinkManual(t, a, id, `{"title":"renamed2","manualOk":false}`, "bob")
	if r := readManualOkRow(t, a, id); r.status != checkOK || r.source != checkTaskSourceServer {
		t.Fatalf("未标记行编辑开关关闭不应清探针结论： %+v", r)
	}
}

func TestManualOkEditSwitchUnhidesGreyDespiteHiddenEcho(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "grey-edit", "https://example.com/grey-edit", "", nil)
	manualOkDefaultLib(t, a, id)
	failLinkNTimes(t, a, id, 3)
	// The edit form echoes the grey row's current IsHidden=true; the
	// manual-ok switch turning on must still bring it back.
	callUpdateLinkManual(t, a, id, `{"isHidden":true,"manualOk":true}`, "alice")
	if r := readManualOkRow(t, a, id); r.hidden || r.autoHiddenAt != nil || r.status != checkOK || r.source != checkSourceManual {
		t.Fatalf("编辑开关标记灰链应恢复显示： %+v", r)
	}
	// Hiding the now-marked row by hand still works.
	callUpdateLinkManual(t, a, id, `{"isHidden":true,"manualOk":true}`, "alice")
	if r := readManualOkRow(t, a, id); !r.hidden || r.manualAt == nil {
		t.Fatalf("已标记行手动隐藏应生效且保留标记： %+v", r)
	}
}

func TestManualOkBatchIdempotentAndSiteHiddenSkip(t *testing.T) {
	a := newTestApp(t)
	one := testLink(t, a, "b1", "https://example.com/b1", "", nil)
	two := testLink(t, a, "b2", "https://example.com/b2", "", nil)
	manualOkDefaultLib(t, a, one)
	manualOkDefaultLib(t, a, two)
	hiddenLib := insertLibraryFlags(t, a, "全站隐藏库", true, true)
	three := testLink(t, a, "b3", "https://example.com/b3", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LibraryId" = ? WHERE "Id" = ?`), hiddenLib, three); err != nil {
		t.Fatal(err)
	}

	if code, _ := callBatchManualOk(t, a, `{"ids":[],"manualOk":true}`, "alice"); code != http.StatusBadRequest {
		t.Fatalf("空 ids 应 400, got %d", code)
	}
	if code, _ := callBatchManualOk(t, a, fmt.Sprintf(`{"ids":[%d]}`, one), "alice"); code != http.StatusBadRequest {
		t.Fatalf("缺 manualOk 应 400, got %d", code)
	}
	var many strings.Builder
	many.WriteString(`{"ids":[`)
	for i := 1; i <= 1001; i++ {
		if i > 1 {
			many.WriteString(",")
		}
		many.WriteString(strconv.Itoa(i))
	}
	many.WriteString(`],"manualOk":true}`)
	if code, _ := callBatchManualOk(t, a, many.String(), "alice"); code != http.StatusBadRequest {
		t.Fatalf("超 1000 应 400, got %d", code)
	}
	// Single mark in a site-hidden library 404s, like star.
	if code, _ := callManualOk(t, a, three, `{"manualOk":true}`, "alice"); code != http.StatusNotFound {
		t.Fatalf("全站隐藏库单条标记应 404, got %d", code)
	}

	body := fmt.Sprintf(`{"ids":[%d,%d,%d,999999],"manualOk":true}`, one, two, three)
	code, out := callBatchManualOk(t, a, body, "alice")
	if code != http.StatusOK || out["affected"] != float64(2) || out["unchanged"] != float64(0) || out["skippedSiteHidden"] != float64(1) {
		t.Fatalf("批量标记 code=%d out=%v, want affected2/unchanged0/skipped1", code, out)
	}
	// rows carries the post-state of eligible ids only: the
	// site-hidden skip and the missing id must not appear, or list
	// pages would flip them in place until the next refresh.
	rows, _ := out["rows"].([]any)
	if len(rows) != 2 {
		t.Fatalf("批量标记 rows=%v, want 2 条合格行", out["rows"])
	}
	for _, raw := range rows {
		row, _ := raw.(map[string]any)
		if row["id"] == float64(three) || row["id"] == float64(999999) ||
			row["manualOk"] != true || row["checkStatus"] != checkOK || row["manualOkBy"] != "alice" {
			t.Fatalf("批量标记 row=%v, want 合格行 ok/alice 且不含跳过/不存在", row)
		}
	}
	first := readManualOkRow(t, a, one)
	code, out = callBatchManualOk(t, a, body, "bob")
	if code != http.StatusOK || out["affected"] != float64(0) || out["unchanged"] != float64(2) || out["skippedSiteHidden"] != float64(1) {
		t.Fatalf("重复批量标记 code=%d out=%v, want affected0/unchanged2/skipped1", code, out)
	}
	if r := readManualOkRow(t, a, one); r.manualBy != "alice" || *r.manualAt != *first.manualAt {
		t.Fatalf("重复批量标记不应刷新： %+v", r)
	}
	if r := readManualOkRow(t, a, three); r.manualAt != nil {
		t.Fatalf("全站隐藏库行不应被标记： %+v", r)
	}
	code, out = callBatchManualOk(t, a, fmt.Sprintf(`{"ids":[%d,%d],"manualOk":false}`, one, two), "alice")
	if code != http.StatusOK || out["affected"] != float64(2) {
		t.Fatalf("批量取消 code=%d out=%v", code, out)
	}
	if r := readManualOkRow(t, a, one); r.manualAt != nil || r.status != "" {
		t.Fatalf("批量取消后应未检测： %+v", r)
	}
	// Clearing a never-marked row is unchanged and its row state
	// keeps the probe verdict, so the page does not flash 未检测.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckStatus" = 'broken' WHERE "Id" = ?`), one); err != nil {
		t.Fatal(err)
	}
	code, out = callBatchManualOk(t, a, fmt.Sprintf(`{"ids":[%d],"manualOk":false}`, one), "alice")
	rows, _ = out["rows"].([]any)
	if code != http.StatusOK || out["unchanged"] != float64(1) || len(rows) != 1 {
		t.Fatalf("未标记批量取消 code=%d out=%v, want unchanged1/rows1", code, out)
	}
	if row, _ := rows[0].(map[string]any); row["manualOk"] != false || row["checkStatus"] != "broken" {
		t.Fatalf("未标记批量取消 row=%v, want manualOk=false/checkStatus=broken", row)
	}
}

func TestManualOkPublicDTOAndCheckRow(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "public", "https://example.com/pub", "", nil)
	manualOkDefaultLib(t, a, id)
	if code, _ := callManualOk(t, a, id, `{"manualOk":true}`, "alice"); code != http.StatusOK {
		t.Fatalf("标记 code=%d", code)
	}
	items, _, err := a.db.queryLinks(LinkQuery{Page: 1, PageSize: 10}, true)
	if err != nil {
		t.Fatal(err)
	}
	var found *LinkDto
	for i := range items {
		if items[i].ID == id {
			found = &items[i]
		}
	}
	if found == nil {
		t.Fatalf("前台列表应含标记行（检测可用）")
	}
	if found.CheckStatus != checkOK || found.ManualOkAt != nil || found.ManualOkBy != "" || found.CheckSource != "" {
		t.Fatalf("公开 DTO = status %q source %q manualAt %v by %q, want ok/空/空/空",
			found.CheckStatus, found.CheckSource, found.ManualOkAt, found.ManualOkBy)
	}
	blob, _ := json.Marshal(found)
	if strings.Contains(string(blob), "alice") || strings.Contains(string(blob), "manual") && !strings.Contains(string(blob), `"manualOkAt":null`) {
		t.Fatalf("公开 JSON 不应暴露标记人： %s", blob)
	}
	adminItems, _, err := a.db.queryLinks(LinkQuery{Page: 1, PageSize: 10}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range adminItems {
		if it.ID == id && (it.ManualOkAt == nil || it.ManualOkBy != "alice" || it.CheckSource != checkSourceManual) {
			t.Fatalf("管理 DTO 应带标记： %+v", it)
		}
	}
	// Checks table row carries the mark too.
	req := httptest.NewRequest("GET", "/api/admin/checks?page=1&pageSize=10", nil)
	rec := httptest.NewRecorder()
	a.handleListChecks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("检测列表 code=%d body=%s", rec.Code, rec.Body.String())
	}
	var page CheckPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	seen := false
	for _, it := range page.Items {
		if it.ID == id {
			seen = true
			if it.ManualOkAt == nil || it.ManualOkBy != "alice" || it.Source != checkSourceManual || it.Status != checkOK {
				t.Fatalf("检测行应带标记： %+v", it)
			}
		}
	}
	if !seen {
		t.Fatalf("检测列表应含标记行")
	}
}

func TestManualOkAudit(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "audit", "https://example.com/audit", "", nil)
	manualOkDefaultLib(t, a, id)
	if code, _ := callManualOk(t, a, id, `{"manualOk":true}`, "alice"); code != http.StatusOK {
		t.Fatalf("标记 code=%d", code)
	}
	if code, _ := callBatchManualOk(t, a, fmt.Sprintf(`{"ids":[%d],"manualOk":false}`, id), "bob"); code != http.StatusOK {
		t.Fatalf("批量取消 code=%d", code)
	}
	rows := auditRows(t, a)
	var mark, clear *auditRow
	for i := range rows {
		switch rows[i].Action {
		case auditLinkManualOk:
			mark = &rows[i]
		case auditLinkManualOkClr:
			clear = &rows[i]
		}
	}
	if mark == nil || mark.Actor != "alice" || mark.TargetID != strconv.Itoa(id) {
		t.Fatalf("标记审计 = %+v", mark)
	}
	if clear == nil || clear.Actor != "bob" || !strings.Contains(clear.Detail, "ids="+strconv.Itoa(id)) {
		t.Fatalf("批量取消审计 = %+v", clear)
	}
}

func TestManualOkPendingMarkSurvivesApproval(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败：%v", err)
	}
	batchID := seedBatch(t, a, *libID)
	id := seedPendingLink(t, a, batchID, *libID, "[]")
	// Pending rows may be marked (like starring); marking must not
	// unhide the unreviewed row.
	if code, _ := callManualOk(t, a, id, `{"manualOk":true}`, "alice"); code != http.StatusOK {
		t.Fatalf("标记待审核行 code=%d", code)
	}
	if r := readManualOkRow(t, a, id); !r.hidden || r.status != checkOK || r.source != checkSourceManual {
		t.Fatalf("待审核标记后应仍隐藏且 ok/manual： %+v", r)
	}
	req := httptest.NewRequest("POST", "/api/admin/submissions/"+strconv.Itoa(id)+"/approve", nil)
	req.SetPathValue("id", strconv.Itoa(id))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey,
		&JWTClaims{UniqueName: "alice", Role: "Admin", NameID: "7"}))
	rec := httptest.NewRecorder()
	a.handleApproveSubmission(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("审核通过 code=%d body=%s", rec.Code, rec.Body.String())
	}
	if r := readManualOkRow(t, a, id); r.hidden || r.manualAt == nil || r.manualBy != "alice" || r.status != checkOK || r.source != checkSourceManual {
		t.Fatalf("审核通过后标记应保留： %+v", r)
	}
}

func TestManualOkPackageRoundTrip(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super-mo", RoleSuperAdmin)
	id := testLink(t, a, "pkg", "https://example.com/pkg-mo", "", nil)
	manualOkDefaultLib(t, a, id)
	if code, _ := callManualOk(t, a, id, `{"manualOk":true}`, "alice"); code != http.StatusOK {
		t.Fatalf("标记 code=%d", code)
	}
	marked := readManualOkRow(t, a, id)

	// Ordinary Excel export: no manual columns, no operator name.
	items, err := a.collectAllLinks(100, nil)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := a.buildLinksXLSX(items)
	if err != nil {
		t.Fatal(err)
	}
	parsed, failures, err := parseXlsxLinksReport(bytes.NewReader(blob), nil, nil)
	if err != nil || len(failures) != 0 || len(parsed) != 1 || parsed[0].ManualOkAt != nil {
		t.Fatalf("普通导出不应带标记： err=%v failures=%v parsed=%+v", err, failures, parsed)
	}
	if bytes.Contains(blob, []byte("alice")) {
		t.Fatalf("普通导出不应含标记人")
	}

	// Exact-duplicate import skip must not touch the existing mark.
	libID, _ := a.db.resolveLibraryID(nil)
	report := a.importParsedLinksReport([]*parsedLink{{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: "dup",
		URL: "https://example.com/pkg-mo", URLs: []string{"https://example.com/pkg-mo"},
	}}, *libID, ImportManual, nil, nil)
	if report.Skipped != 1 {
		t.Fatalf("同 URL 导入应跳过： %+v", report)
	}
	if r := readManualOkRow(t, a, id); r.manualAt == nil || *r.manualAt != *marked.manualAt || r.manualBy != "alice" {
		t.Fatalf("重复跳过不应触碰既有标记： %+v", r)
	}

	// Package export carries stats + readme + columns.
	req := httptest.NewRequest("POST", "/api/admin/export/package",
		strings.NewReader(`{"password":"long-enough-123"}`))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey,
		&JWTClaims{UniqueName: "super-mo", Role: "SuperAdmin"}))
	rec := httptest.NewRecorder()
	a.handleExportPackage(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("导出数据包 code=%d body=%s", rec.Code, rec.Body.String())
	}
	zipBytes := rec.Body.Bytes()
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string][]byte{}
	for _, entry := range zr.File {
		rc, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(rc); err != nil {
			t.Fatal(err)
		}
		rc.Close()
		entries[entry.Name] = buf.Bytes()
	}
	if !strings.Contains(string(entries["README.txt"]), "人工可用") {
		t.Errorf("包内 README 应说明人工可用列：\n%s", entries["README.txt"])
	}
	var stats map[string]int
	if err := json.Unmarshal(entries["stats.json"], &stats); err != nil {
		t.Fatal(err)
	}
	if stats["manualOk"] != 1 {
		t.Errorf("stats manualOk = %d, want 1", stats["manualOk"])
	}
	parsed, failures, err = parseXlsxLinksReport(bytes.NewReader(entries["links.xlsx"]), nil, nil)
	if err != nil || len(failures) != 0 || len(parsed) != 1 || parsed[0].ManualOkAt == nil || parsed[0].ManualOkBy != "alice" {
		t.Fatalf("包内 links.xlsx 应带标记： err=%v failures=%v parsed=%+v", err, failures, parsed)
	}

	// Restore into a fresh install: mark + ok/manual verdict return.
	b := newTestApp(t)
	insertTestUser(t, b, "super-mo2", RoleSuperAdmin)
	code, res, _ := callImportPackage(t, b,
		newImportPackageRequest(t, zipBytes, "super-mo2", "SuperAdmin", "long-enough-123", ""))
	if code != http.StatusOK || res.Imported != 1 || res.Failed != 0 {
		t.Fatalf("恢复导入 code=%d res=%+v", code, res)
	}
	var restoredID int
	if err := b.db.sql.QueryRow(b.db.Rebind(`SELECT "Id" FROM "Links" WHERE "Url" = ?`), "https://example.com/pkg-mo").Scan(&restoredID); err != nil {
		t.Fatal(err)
	}
	if r := readManualOkRow(t, b, restoredID); r.manualAt == nil || r.manualBy != "alice" || r.status != checkOK || r.source != checkSourceManual || r.streak != 0 {
		t.Fatalf("恢复后标记 = %+v, want alice/ok/manual", r)
	}
	// And the restored mark still suppresses probe verdicts.
	failLinkNTimes(t, b, restoredID, 3)
	if r := readManualOkRow(t, b, restoredID); r.status != checkOK || r.hidden {
		t.Fatalf("恢复的标记应继续压制探针： %+v", r)
	}
}

// M1/L1 regression: the shared editor must only send manualOk when the
// switch was actually toggled relative to the loaded value — echoing
// manualOk=true on every save would re-mark a changed URL and defeat
// the backend's URL-change clear. The row also stays visible in
// submission-review edits (pending rows may be vouched for).
func TestManualOkEditFormOnlySendsToggledSwitch(t *testing.T) {
	js, err := adminAssets.ReadFile("webadmin/static/admin.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"lfManualOkInitial = !!l.manualOkAt;",
		"document.getElementById('lfManualOkRow').style.display = '';",
		"if (mokChecked !== lfManualOkInitial) payload.manualOk = mokChecked;",
	} {
		if !strings.Contains(string(js), want) {
			t.Errorf("admin.js 缺少 %q", want)
		}
	}
	if strings.Contains(string(js), "lfManualOkRow').style.display = subEdit ? 'none' : '';") {
		t.Errorf("投稿审核编辑不应再隐藏人工可用开关")
	}
}

// M2: a marked row's failed probe counts as 有效 in the server task
// counters (and therefore the completion message / notification
// 异常 count), matching the check-list chips and the filtered
// failure samples. Done still counts every probed target.
func TestManualOkServerTaskCountsMarkedFailureAsOk(t *testing.T) {
	a := newTestApp(t)
	marked := testLink(t, a, "marked", "https://example.com/marked-count", "", nil)
	plain := testLink(t, a, "plain", "https://example.com/plain-count", "", nil)
	manualOkDefaultLib(t, a, marked)
	manualOkDefaultLib(t, a, plain)
	if code, _ := callManualOk(t, a, marked, `{"manualOk":true}`, "alice"); code != http.StatusOK {
		t.Fatalf("标记 code=%d", code)
	}
	task, err := a.submitCheckTask("selected", "server", "manual", []int{marked, plain}, false)
	if err != nil {
		t.Fatal(err)
	}
	r := &checkTaskRun{a: a, task: task, ctl: &checkTaskCtl{}}
	r.setPending([]checkTarget{{ID: marked}, {ID: plain}})
	for _, id := range []int{marked, plain} {
		a.storeCheckResultSource(id, checkResult{Status: checkBlocked, HTTP: 403}, checkTaskSourceServer)
		if err := r.recordResult(id, checkResult{Status: checkBlocked, HTTP: 403}); err != nil {
			t.Fatal(err)
		}
	}
	c := r.counters()
	if c.done != 2 || c.ok != 1 || c.failed != 1 || c.unsupported != 0 {
		t.Fatalf("任务计数 = %+v, want done2 ok1 failed1 unsupported0", c)
	}
	if len(r.failedIDs) != 1 || r.failedIDs[0] != plain {
		t.Fatalf("failedIDs = %v, want [%d]（标记行不进异常样本）", r.failedIDs, plain)
	}
	if msg := r.doneMessage(); !strings.Contains(msg, "有效 1，异常 1") {
		t.Fatalf("完成文案 = %q, want 有效 1，异常 1", msg)
	}
	stored, err := a.loadCheckTask(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Done != 2 || stored.Ok != 1 || stored.Failed != 1 {
		t.Fatalf("落库计数 done=%d ok=%d failed=%d, want 2/1/1", stored.Done, stored.Ok, stored.Failed)
	}
}

// M2, browser path: same counter rule for browser-reported verdicts.
func TestManualOkBrowserTaskCountsMarkedFailureAsOk(t *testing.T) {
	a := newTestApp(t)
	marked := testLink(t, a, "marked-b", "https://example.com/marked-browser", "", nil)
	plain := testLink(t, a, "plain-b", "https://example.com/plain-browser", "", nil)
	manualOkDefaultLib(t, a, marked)
	manualOkDefaultLib(t, a, plain)
	if code, _ := callManualOk(t, a, marked, `{"manualOk":true}`, "alice"); code != http.StatusOK {
		t.Fatalf("标记 code=%d", code)
	}
	_, dto := submitCheckRun(t, a, fmt.Sprintf(`{"scope":"selected","ids":[%d,%d],"source":"browser"}`, marked, plain))
	mustBrowserClaim(t, a, dto.ID, "tab-A")
	resp := mustBrowserReport(t, a, dto.ID, "tab-A", fmt.Sprintf(`{"claimedBy":"tab-A","results":[
		{"linkId":%d,"result":"unreachable","latencyMs":45},
		{"linkId":%d,"result":"unreachable","latencyMs":50}]}`, marked, plain))
	if resp.Task.Done != 2 || resp.Task.Ok != 1 || resp.Task.Failed != 1 || resp.Task.Unsupported != 0 {
		t.Fatalf("浏览器任务计数 done=%d ok=%d failed=%d unsupported=%d, want 2/1/1/0",
			resp.Task.Done, resp.Task.Ok, resp.Task.Failed, resp.Task.Unsupported)
	}
	if !strings.Contains(resp.Task.Message, "有效 1，异常 1") {
		t.Fatalf("浏览器任务完成文案 = %q, want 有效 1，异常 1", resp.Task.Message)
	}
}

// M3: copying a marked link carries the endorsement to the copy
// (same URL, same ManualOkAt/By, pinned ok/manual).
func TestManualOkCopyCarriesMark(t *testing.T) {
	a := newTestApp(t)
	src := testLink(t, a, "copy-src", "https://example.com/copy-marked", "", nil)
	libID := manualOkDefaultLib(t, a, src)
	if code, _ := callManualOk(t, a, src, `{"manualOk":true}`, "alice"); code != http.StatusOK {
		t.Fatalf("标记 code=%d", code)
	}
	before := readManualOkRow(t, a, src)
	req := httptest.NewRequest("POST", "/api/admin/links/copy",
		strings.NewReader(fmt.Sprintf(`{"ids":[%d],"targetLibraryId":%d}`, src, libID)))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey,
		&JWTClaims{UniqueName: "alice", Role: "Admin", NameID: "7"}))
	rec := httptest.NewRecorder()
	a.handleCopyLinks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("复制 code=%d body=%s", rec.Code, rec.Body.String())
	}
	var copyID int
	if err := a.db.sql.QueryRow(a.db.Rebind(
		`SELECT MAX("Id") FROM "Links" WHERE "Url" = ? AND "Id" <> ?`),
		"https://example.com/copy-marked", src).Scan(&copyID); err != nil || copyID == 0 {
		t.Fatalf("找不到副本：id=%d err=%v", copyID, err)
	}
	r := readManualOkRow(t, a, copyID)
	if r.manualAt == nil || *r.manualAt != *before.manualAt || r.manualBy != "alice" ||
		r.status != checkOK || r.source != checkSourceManual {
		t.Fatalf("副本标记 = %+v, want 与源行相同的 alice 背书 + ok/manual", r)
	}
	failLinkNTimes(t, a, copyID, 3)
	if r := readManualOkRow(t, a, copyID); r.status != checkOK || r.hidden {
		t.Fatalf("副本标记应压制探针： %+v", r)
	}
}

// L2: inconsistent marked rows (mark set, status left failed /
// unchecked / unsupported) count once, as ok, in checkCounts, the
// grouped aggregate and the in-memory page grouping; the grouped
// preview ordering does not float them up as failures.
func TestManualOkCountsInconsistentMarkedRowsAsOk(t *testing.T) {
	a := newTestApp(t)
	markedBroken := testLink(t, a, "mb", "https://example.com/mb", checkBroken, nil)
	markedUnchecked := testLink(t, a, "mu", "https://example.com/mu", "", nil)
	markedUnsupported := testLink(t, a, "ms", "magnet:?xt=urn:btih:ms", checkUnsupported, nil)
	plainFailed := testLink(t, a, "pf", "https://example.com/pf", checkBroken, nil)
	for _, id := range []int{markedBroken, markedUnchecked, markedUnsupported, plainFailed} {
		manualOkDefaultLib(t, a, id)
	}
	for _, id := range []int{markedBroken, markedUnchecked, markedUnsupported} {
		if _, err := a.db.sql.Exec(a.db.Rebind(
			`UPDATE "Links" SET "ManualOkAt" = ?, "ManualOkBy" = 'alice' WHERE "Id" = ?`),
			a.db.now(), id); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := a.checkCounts()
	if err != nil {
		t.Fatal(err)
	}
	if counts["total"] != 4 || counts["ok"] != 3 || counts["failed"] != 1 ||
		counts["unchecked"] != 0 || counts["unsupported"] != 0 {
		t.Fatalf("checkCounts = %v, want total4 ok3 failed1 unchecked0 unsupported0", counts)
	}
	if sum := counts["ok"] + counts["failed"] + counts["unchecked"] + counts["unsupported"]; sum != counts["total"] {
		t.Fatalf("四桶求和 %d != total %d", sum, counts["total"])
	}
	where := `l."IsDeleted" = ` + a.db.False() + ` AND l."SubmissionState" <> 1 AND ` + a.db.siteVisibleLinkCond("l")
	groups, err := a.checkGrouped(where, nil, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 {
		t.Fatalf("groups = %d, want 1", len(groups))
	}
	g := groups[0]
	if g.Total != 4 || g.OK != 3 || g.Failed != 1 || g.Unchecked != 0 || g.Unsupported != 0 {
		t.Fatalf("分组计数 = %+v, want total4 ok3 failed1 unchecked0 unsupported0", g)
	}
	if len(g.Items) == 0 || g.Items[0].ID != plainFailed {
		t.Fatalf("分组预览首行应为未标记异常行 #%d, got %+v", plainFailed, g.Items)
	}
	page := groupCheckRows(g.Items)
	if len(page) != 1 || page[0].OK != 3 || page[0].Failed != 1 ||
		page[0].Unchecked != 0 || page[0].Unsupported != 0 || page[0].Total != 4 {
		t.Fatalf("页内分组计数 = %+v, want total4 ok3 failed1", page)
	}
}

// L1 backend half: the review-edit save (PUT with manualOk toggled on)
// marks a pending row, and approval keeps the mark.
func TestManualOkPendingReviewEditSwitch(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败：%v", err)
	}
	batchID := seedBatch(t, a, *libID)
	id := seedPendingLink(t, a, batchID, *libID, "[]")
	callUpdateLinkManual(t, a, id, `{"manualOk":true}`, "alice")
	if r := readManualOkRow(t, a, id); !r.hidden || r.manualAt == nil || r.manualBy != "alice" ||
		r.status != checkOK || r.source != checkSourceManual {
		t.Fatalf("审核编辑开关标记后 = %+v, want 仍隐藏 + alice 背书", r)
	}
	req := httptest.NewRequest("POST", "/api/admin/submissions/"+strconv.Itoa(id)+"/approve", nil)
	req.SetPathValue("id", strconv.Itoa(id))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey,
		&JWTClaims{UniqueName: "alice", Role: "Admin", NameID: "7"}))
	rec := httptest.NewRecorder()
	a.handleApproveSubmission(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("审核通过 code=%d body=%s", rec.Code, rec.Body.String())
	}
	if r := readManualOkRow(t, a, id); r.hidden || r.manualAt == nil || r.status != checkOK {
		t.Fatalf("通过后标记应保留： %+v", r)
	}
}
