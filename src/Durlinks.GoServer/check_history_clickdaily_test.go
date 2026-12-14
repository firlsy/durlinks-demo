package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// B round lane 1: CheckHistory recording + API, retention cleanup,
// ClickDaily upsert, weekly hot list (?hot=week) and clicks7d.

func historyCount(t *testing.T, a *App, linkID int) int {
	t.Helper()
	var n int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "CheckHistory" WHERE "LinkId" = ?`), linkID).Scan(&n); err != nil {
		t.Fatalf("数 CheckHistory 失败: %v", err)
	}
	return n
}

func insertHistoryRow(t *testing.T, a *App, linkID int, checkedAt time.Time, status string) {
	t.Helper()
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "CheckHistory"
		("LinkId","CheckedAt","Status","Source","HttpCode","Error","LatencyMs","TaskId")
		VALUES (?,?,?,?,?,?,?,?)`),
		linkID, isoTime(checkedAt), status, checkTaskSourceServer, 200, "", 12, nil); err != nil {
		t.Fatalf("插入 CheckHistory 失败: %v", err)
	}
}

func insertClickDaily(t *testing.T, a *App, linkID int, day time.Time, count int) {
	t.Helper()
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "ClickDaily" ("LinkId","Day","Count") VALUES (?,?,?)`),
		linkID, clickDay(day), count); err != nil {
		t.Fatalf("插入 ClickDaily 失败: %v", err)
	}
}

func insertSiteHiddenLibrary(t *testing.T, a *App, name string) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries"
		("Name","Description","VisibleOnWeb","VisibleOnClient","IsSiteHidden","SortOrder","IsDeleted","CreatedAt")
		VALUES (?,?,?,?,?,?,?,?)`),
		name, "", a.db.BoolValue(true), a.db.BoolValue(true), a.db.BoolValue(true), 98, a.db.BoolValue(false), isoTime(time.Now()))
	if err != nil {
		t.Fatalf("插入隐藏库失败: %v", err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

// The three B-round tables and their indexes exist after Init, and
// re-running migrate() (every restart) is a no-op, not an error.
func TestCheckHistoryMigrationTables(t *testing.T) {
	a := newTestApp(t)
	for _, table := range []string{"CheckHistory", "AuditLog", "ClickDaily"} {
		var n int
		if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil || n != 1 {
			t.Errorf("表 %s 应存在（n=%d err=%v）", table, n, err)
		}
	}
	for _, idx := range []string{
		"IX_CheckHistory_Link_Checked", "IX_CheckHistory_CheckedAt",
		"IX_AuditLog_CreatedAt", "IX_AuditLog_Actor_CreatedAt", "IX_AuditLog_Action_CreatedAt",
		"IX_ClickDaily_Day",
	} {
		var n int
		if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&n); err != nil || n != 1 {
			t.Errorf("索引 %s 应存在（n=%d err=%v）", idx, n, err)
		}
	}
	if err := a.db.migrate(); err != nil {
		t.Fatalf("重复 migrate 应无错: %v", err)
	}
}

// A verdict that lands on the link row appends a history row in the
// same transaction, with the task id and the error truncated to 500
// runes; a taskless probe stores NULL.
func TestCheckHistoryWrittenOnVerdictLand(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "hist", "https://example.com/hist", "", nil)

	a.storeCheckResultForURLTask(id, checkResult{Status: checkOK, HTTP: 200, LatencyMs: 42}, "https://example.com/hist", 77)
	longErr := strings.Repeat("错", 600)
	a.storeCheckResultForURL(id, checkResult{Status: checkBroken, HTTP: 404, Err: longErr, LatencyMs: 9}, "https://example.com/hist")

	if n := historyCount(t, a, id); n != 2 {
		t.Fatalf("应有 2 条历史，实际 %d", n)
	}
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT "Status","Source","HttpCode","Error","LatencyMs","TaskId","CheckedAt","Url","StreakAfter","HiddenAfter","Applied"
		FROM "CheckHistory" WHERE "LinkId" = ? ORDER BY "Id"`), id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type row struct {
		status, source, errText, checkedAt string
		httpCode, latency                  int
		taskID                             any
		url                                string
		streakAfter                        int
		hiddenAfter, applied               any
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.status, &r.source, &r.httpCode, &r.errText, &r.latency, &r.taskID, &r.checkedAt, &r.url, &r.streakAfter, &r.hiddenAfter, &r.applied); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	if len(got) != 2 || got[0].status != checkOK || got[0].source != checkTaskSourceServer ||
		got[0].httpCode != 200 || got[0].latency != 42 {
		t.Fatalf("第一条历史不对: %+v", got)
	}
	if taskID, ok := got[0].taskID.(int64); !ok || taskID != 77 {
		t.Errorf("第一条历史 TaskId 应为 77，实际 %v", got[0].taskID)
	}
	if got[1].taskID != nil {
		t.Errorf("无任务探针 TaskId 应为 NULL，实际 %v", got[1].taskID)
	}
	if n := len([]rune(got[1].errText)); n != 500 {
		t.Errorf("历史 Error 应截断到 500 字，实际 %d", n)
	}
	// The history CheckedAt is the exact stamp written to the link row.
	var linkChecked string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckedAt" FROM "Links" WHERE "Id" = ?`), id).Scan(&linkChecked); err != nil {
		t.Fatal(err)
	}
	if got[1].checkedAt != linkChecked {
		t.Errorf("历史 CheckedAt %q 应与链接行 %q 一致", got[1].checkedAt, linkChecked)
	}
	// Url/StreakAfter/HiddenAfter/Applied snapshot the probe and the
	// state it left: ok verdict streak 0, then broken streak 1, both
	// applied and visible.
	for i, r := range got {
		if r.url != "https://example.com/hist" || !scanBool(r.applied) || scanBool(r.hiddenAfter) {
			t.Errorf("第 %d 条历史 Url/Applied/HiddenAfter 不对: %+v", i, r)
		}
	}
	if got[0].streakAfter != 0 || got[1].streakAfter != 1 {
		t.Errorf("StreakAfter 应为 0/1，实际 %d/%d", got[0].streakAfter, got[1].streakAfter)
	}
}

// Dropped verdicts record nothing (URL changed since dispatch,
// deleted or pending row). A browser verdict losing to a server
// verdict (stampOnly) records an Applied=false row instead: visible
// in history, but the server judgement on the link row is untouched.
func TestCheckHistoryNotWrittenWhenVerdictDropped(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "drop", "https://example.com/drop", "", nil)

	// URL mismatch.
	a.storeCheckResultForURLTask(id, checkResult{Status: checkBroken, HTTP: 404}, "https://example.com/other", 5)
	if n := historyCount(t, a, id); n != 0 {
		t.Fatalf("URL 不符不应记历史，实际 %d 条", n)
	}

	// Server verdict lands (1 row), browser verdict is stampOnly and
	// records a second, unapplied row.
	a.storeCheckResultForURL(id, checkResult{Status: checkOK, HTTP: 200}, "https://example.com/drop")
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := a.storeCheckResultTxForURLTask(tx, id,
		checkResult{Status: checkUnreachable, Err: "浏览器检测：无法访问"}, checkTaskSourceBrowser, "https://example.com/drop", 6); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := historyCount(t, a, id); n != 2 {
		t.Fatalf("浏览器弱结论应记一条未应用历史，实际共 %d 条", n)
	}
	var (
		hStatus, hSource, hURL string
		hStreak                int
		hHidden, hApplied      any
	)
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Status","Source","Url","StreakAfter","HiddenAfter","Applied"
		FROM "CheckHistory" WHERE "LinkId" = ? ORDER BY "Id" DESC LIMIT 1`), id).
		Scan(&hStatus, &hSource, &hURL, &hStreak, &hHidden, &hApplied); err != nil {
		t.Fatal(err)
	}
	if hStatus != checkUnreachable || hSource != checkTaskSourceBrowser ||
		hURL != "https://example.com/drop" || hStreak != 0 ||
		scanBool(hHidden) || scanBool(hApplied) {
		t.Errorf("未应用历史行不对: status=%q source=%q url=%q streak=%d hidden=%v applied=%v",
			hStatus, hSource, hURL, hStreak, hHidden, hApplied)
	}
	var status string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckStatus" FROM "Links" WHERE "Id" = ?`), id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != checkOK {
		t.Errorf("服务端结论应保留，实际 %q", status)
	}

	// Deleted and pending rows.
	deleted := testLink(t, a, "drop-del", "https://example.com/drop-del", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ? WHERE "Id" = ?`), a.db.BoolValue(true), deleted); err != nil {
		t.Fatal(err)
	}
	a.storeCheckResultForURL(deleted, checkResult{Status: checkOK, HTTP: 200}, "https://example.com/drop-del")
	if n := historyCount(t, a, deleted); n != 0 {
		t.Errorf("已删除链接不应记历史，实际 %d 条", n)
	}
	pending := testLink(t, a, "drop-pend", "https://example.com/drop-pend", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "SubmissionState" = 1 WHERE "Id" = ?`), pending); err != nil {
		t.Fatal(err)
	}
	a.storeCheckResultForURL(pending, checkResult{Status: checkOK, HTTP: 200}, "https://example.com/drop-pend")
	if n := historyCount(t, a, pending); n != 0 {
		t.Errorf("待审核链接不应记历史，实际 %d 条", n)
	}
}

// GET /api/admin/links/{id}/check-history: newest first, paged,
// camelCase fields; missing link 404; soft-deleted and site-hidden
// library links still answer.
func TestCheckHistoryAPI(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := insertClickLink(t, a, "hist-api", libID, 0, false, 0, false)
	now := time.Now()
	for i := 0; i < 5; i++ {
		insertHistoryRow(t, a, id, now.Add(-time.Duration(i)*time.Hour), checkOK)
	}

	get := func(linkID int, query string) (int, CheckHistoryPagedResult, string) {
		req := httptest.NewRequest("GET", "/api/admin/links/"+itoa(linkID)+"/check-history"+query, nil)
		req.SetPathValue("id", itoa(linkID))
		rec := httptest.NewRecorder()
		a.handleAdminLinkCheckHistory(rec, req)
		var out CheckHistoryPagedResult
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out, rec.Body.String()
	}

	code, page1, raw := get(id, "?page=1&pageSize=2")
	if code != http.StatusOK || page1.Total != 5 || page1.TotalPages != 3 || len(page1.Items) != 2 {
		t.Fatalf("第一页不对: code=%d %+v", code, page1)
	}
	if !(page1.Items[0].CheckedAt > page1.Items[1].CheckedAt) {
		t.Errorf("历史应按 CheckedAt DESC: %q !> %q", page1.Items[0].CheckedAt, page1.Items[1].CheckedAt)
	}
	for _, field := range []string{`"checkedAt"`, `"status"`, `"source"`, `"httpCode"`, `"error"`, `"latencyMs"`, `"taskId"`} {
		if !strings.Contains(raw, field) {
			t.Errorf("响应应含 camelCase 字段 %s: %s", field, raw)
		}
	}
	if page1.Items[0].TaskID != nil {
		t.Errorf("taskId 应为 null，实际 %v", page1.Items[0].TaskID)
	}
	_, page3, _ := get(id, "?page=3&pageSize=2")
	if len(page3.Items) != 1 || page3.Page != 3 {
		t.Errorf("第三页应有 1 条: %+v", page3)
	}
	// Out-of-range page clamps to the last page.
	_, clamped, _ := get(id, "?page=99&pageSize=2")
	if clamped.Page != 3 || len(clamped.Items) != 1 {
		t.Errorf("越界页应钳制到末页: %+v", clamped)
	}
	if code, _, _ := get(999999, ""); code != http.StatusNotFound {
		t.Errorf("不存在的链接应 404，实际 %d", code)
	}

	// Soft-deleted link: history survives until retention expiry.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ? WHERE "Id" = ?`), a.db.BoolValue(true), id); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := get(id, ""); code != http.StatusOK || out.Total != 5 {
		t.Errorf("软删除链接历史应可查: code=%d total=%d", code, out.Total)
	}

	// Site-hidden library link: admin can still query its history.
	hiddenLib := insertSiteHiddenLibrary(t, a, "hist-hidden-lib")
	hiddenLink := insertClickLink(t, a, "hist-hidden", &hiddenLib, 0, false, 0, false)
	insertHistoryRow(t, a, hiddenLink, now, checkBroken)
	if code, out, _ := get(hiddenLink, ""); code != http.StatusOK || out.Total != 1 {
		t.Errorf("隐藏库链接历史应可查: code=%d total=%d", code, out.Total)
	}
}

// Retention: CheckHistory >90d, AuditLog >180d, ClickDaily >400d are
// swept (batched past one batch); younger rows stay.
func TestCheckHistoryRetentionCleanup(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "retention", "https://example.com/retention", "", nil)
	now := time.Now()

	insertHistoryRow(t, a, id, now.AddDate(0, 0, -91), checkOK)
	insertHistoryRow(t, a, id, now.AddDate(0, 0, -89), checkOK)
	// More than one delete batch of expired rows.
	for i := 0; i < retentionDeleteBatch+5; i++ {
		insertHistoryRow(t, a, id, now.AddDate(0, 0, -100), checkBroken)
	}
	for _, days := range []int{-181, -179} {
		if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "AuditLog"
			("Actor","ActorId","Action","TargetType","TargetId","Detail","Ip","CreatedAt")
			VALUES (?,?,?,?,?,?,?,?)`),
			"admin", 1, "link.update", "link", itoa(id), "", "127.0.0.1", isoTime(now.AddDate(0, 0, days))); err != nil {
			t.Fatalf("插入 AuditLog 失败: %v", err)
		}
	}
	insertClickDaily(t, a, id, now.AddDate(0, 0, -401), 3)
	insertClickDaily(t, a, id, now.AddDate(0, 0, -399), 4)

	a.cleanupRetentionTables(now)

	if n := historyCount(t, a, id); n != 1 {
		t.Errorf("清理后 CheckHistory 应只剩 89 天前 1 条，实际 %d", n)
	}
	var auditN int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "AuditLog"`).Scan(&auditN); err != nil {
		t.Fatal(err)
	}
	if auditN != 1 {
		t.Errorf("清理后 AuditLog 应只剩 179 天前 1 条，实际 %d", auditN)
	}
	var dailyN, dailySum int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*), COALESCE(SUM("Count"),0) FROM "ClickDaily" WHERE "LinkId" = ?`), id).
		Scan(&dailyN, &dailySum); err != nil {
		t.Fatal(err)
	}
	if dailyN != 1 || dailySum != 4 {
		t.Errorf("清理后 ClickDaily 应只剩 399 天前 1 行(4)，实际 %d 行 sum=%d", dailyN, dailySum)
	}
}

// The click beacon upserts today's ClickDaily row (accumulating), and
// only for clicks that actually counted.
func TestClickDailyUpsertAccumulates(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := insertClickLink(t, a, "daily", libID, 0, false, 0, false)
	hidden := insertClickLink(t, a, "daily-hidden", libID, 0, true, 0, false)

	post := func(linkID int) {
		req := httptest.NewRequest("POST", "/api/links/"+itoa(linkID)+"/click", nil)
		req.SetPathValue("id", itoa(linkID))
		rec := httptest.NewRecorder()
		a.handleLinkClick(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("点击信标应 204，实际 %d", rec.Code)
		}
	}
	post(id)
	post(id)
	post(hidden)

	var day string
	var count int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Day","Count" FROM "ClickDaily" WHERE "LinkId" = ?`), id).Scan(&day, &count); err != nil {
		t.Fatalf("读 ClickDaily 失败: %v", err)
	}
	if day != clickDay(time.Now()) || count != 2 {
		t.Errorf("ClickDaily 应为今天/2，实际 %s/%d", day, count)
	}
	var hiddenRows int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "ClickDaily" WHERE "LinkId" = ?`), hidden).Scan(&hiddenRows); err != nil {
		t.Fatal(err)
	}
	if hiddenRows != 0 {
		t.Errorf("未计数的点击不应写 ClickDaily，实际 %d 行", hiddenRows)
	}

	// Direct upserts: same day accumulates, another day is its own row.
	if err := a.recordClickDaily(id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := a.recordClickDaily(id, time.Now().AddDate(0, 0, -1)); err != nil {
		t.Fatal(err)
	}
	var rows, sum int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*), COALESCE(SUM("Count"),0) FROM "ClickDaily" WHERE "LinkId" = ?`), id).
		Scan(&rows, &sum); err != nil {
		t.Fatal(err)
	}
	if rows != 2 || sum != 4 {
		t.Errorf("ClickDaily 应为 2 行 sum=4，实际 %d 行 sum=%d", rows, sum)
	}
}

// ?hot=week ranks by the last-7-days ClickDaily sum (today and 6 days
// ago included, 7 days ago not), excludes stale-only / hidden /
// site-hidden-library links, and leaves ?hot=1 cumulative ranking and
// the public DTO stripping intact. Admin items carry clicks7d.
func TestHotWeekOrderingAndExclusions(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	now := time.Now()
	// A: week sum 5 (today 3 + 6d ago 2), huge cumulative.
	linkA := insertClickLink(t, a, "week-a", libID, 100, false, 0, false)
	insertClickDaily(t, a, linkA, now, 3)
	insertClickDaily(t, a, linkA, now.AddDate(0, 0, -6), 2)
	// B: week sum 9, small cumulative.
	linkB := insertClickLink(t, a, "week-b", libID, 9, false, 0, false)
	insertClickDaily(t, a, linkB, now, 9)
	// C: clicks only 7+ days ago — outside the window.
	linkC := insertClickLink(t, a, "week-stale", libID, 50, false, 0, false)
	insertClickDaily(t, a, linkC, now.AddDate(0, 0, -7), 50)
	// D: week clicks but in a site-hidden library.
	hiddenLib := insertSiteHiddenLibrary(t, a, "week-hidden-lib")
	linkD := insertClickLink(t, a, "week-hiddenlib", &hiddenLib, 70, false, 0, false)
	insertClickDaily(t, a, linkD, now, 70)
	// E: hidden link with week clicks.
	linkE := insertClickLink(t, a, "week-hidden", libID, 60, true, 0, false)
	insertClickDaily(t, a, linkE, now, 60)
	// H: pending submission with week clicks.
	linkH := insertClickLink(t, a, "week-pending", libID, 55, false, 1, false)
	insertClickDaily(t, a, linkH, now, 55)
	// F/G: tie at week sum 4; the more recently clicked wins.
	linkF := insertClickLink(t, a, "week-tie-old", libID, 4, false, 0, false)
	insertClickDaily(t, a, linkF, now.AddDate(0, 0, -2), 4)
	linkG := insertClickLink(t, a, "week-tie-new", libID, 4, false, 0, false)
	insertClickDaily(t, a, linkG, now, 4)
	for linkID, at := range map[int]time.Time{linkF: now.Add(-48 * time.Hour), linkG: now.Add(-time.Hour)} {
		if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "LastClickedAt" = ? WHERE "Id" = ?`), isoTime(at), linkID); err != nil {
			t.Fatal(err)
		}
	}

	items, total, _, _, err := a.db.queryLinksClamped(LinkQuery{HotWeek: true, Page: 1, PageSize: 20}, true, publicMaxPageSize)
	if err != nil {
		t.Fatalf("近7天热门公开查询失败: %v", err)
	}
	want := []int{linkB, linkA, linkG, linkF}
	if total != len(want) || len(items) != len(want) {
		t.Fatalf("近7天热门应为 %v，实际 total=%d items=%v", want, total, items)
	}
	for i, id := range want {
		if items[i].ID != id {
			t.Fatalf("近7天热门顺序应为 %v，实际第 %d 位是 #%d", want, i, items[i].ID)
		}
		// Public DTO strips click counts, clicks7d included.
		if items[i].ClickCount != 0 || items[i].Clicks7d != 0 || items[i].LastClickedAt != nil {
			t.Errorf("公开 DTO 不应带点击数: %+v", items[i])
		}
	}

	// Admin list carries clicks7d, and the admin hot-week list matches
	// the public one: site-hidden library, hidden and pending links
	// are all excluded (unlike the general admin list). COUNT and
	// items agree (both go through the cd7 JOIN) and order matches.
	adminItems, adminTotal, _, _, err := a.db.queryLinksClamped(LinkQuery{HotWeek: true, Page: 1, PageSize: 20}, false, adminMaxPageSize)
	if err != nil {
		t.Fatalf("近7天热门管理端查询失败: %v", err)
	}
	if adminTotal != len(want) || len(adminItems) != len(want) {
		t.Fatalf("管理端近7天热门应为 %d 条（隐藏库/隐藏/待审核均排除），实际 total=%d items=%v", len(want), adminTotal, adminItems)
	}
	clicks7d := map[int]int{}
	for i, it := range adminItems {
		clicks7d[it.ID] = it.Clicks7d
		if it.ID != want[i] {
			t.Errorf("管理端近7天热门顺序应与前台一致 %v，第 %d 位是 #%d", want, i, it.ID)
		}
		if it.ID == linkD || it.ID == linkE || it.ID == linkH {
			t.Errorf("管理端近7天热门不应含隐藏库/隐藏/待审核链接 #%d", it.ID)
		}
	}
	if clicks7d[linkB] != 9 || clicks7d[linkA] != 5 || clicks7d[linkG] != 4 {
		t.Errorf("管理端 clicks7d 不对: %v", clicks7d)
	}

	// Cumulative hot list is unchanged: A (100) still leads, stale C in.
	hotItems, _, _, _, err := a.db.queryLinksClamped(LinkQuery{HotOnly: true, Page: 1, PageSize: 20}, true, publicMaxPageSize)
	if err != nil {
		t.Fatalf("累计热门查询失败: %v", err)
	}
	if len(hotItems) == 0 || hotItems[0].ID != linkA {
		t.Fatalf("累计热门第一应为 week-a，实际 %v", hotItems)
	}
	foundStale := false
	for _, it := range hotItems {
		if it.ID == linkC {
			foundStale = true
		}
		if it.ID == linkD || it.ID == linkE {
			t.Errorf("累计热门不应含隐藏库/隐藏链接 #%d", it.ID)
		}
	}
	if !foundStale {
		t.Errorf("累计热门应含只有旧点击的链接")
	}
}

// hot=week parses in the shared parser, featured wins over it, and the
// SSR page renders the hot switch (.Hot=true) with weekly contents;
// the RSS hot feed accepts ?hot=week with the same contents.
func TestHotWeekParseSSRAndRSS(t *testing.T) {
	q, err := parseLinkQuery(httptest.NewRequest("GET", "/api/links?hot=week", nil))
	if err != nil || !q.HotWeek || q.HotOnly {
		t.Fatalf("hot=week 应解析为 HotWeek: %+v err=%v", q, err)
	}
	q, err = parseLinkQuery(httptest.NewRequest("GET", "/api/links?featured=1&hot=week", nil))
	if err != nil || !q.StarredOnly || q.HotWeek || q.HotOnly {
		t.Fatalf("精选应压过 hot=week: %+v err=%v", q, err)
	}
	q, err = parseLinkQuery(httptest.NewRequest("GET", "/api/links?hot=1", nil))
	if err != nil || !q.HotOnly || q.HotWeek {
		t.Fatalf("hot=1 应仍为累计热门: %+v err=%v", q, err)
	}

	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	now := time.Now()
	week := insertClickLink(t, a, "ssr-week-hot", libID, 5, false, 0, false)
	insertClickDaily(t, a, week, now, 5)
	stale := insertClickLink(t, a, "ssr-week-stale", libID, 50, false, 0, false)
	insertClickDaily(t, a, stale, now.AddDate(0, 0, -10), 50)
	starred := insertClickLink(t, a, "ssr-week-starred", libID, 0, false, 0, false)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsStarred" = ?, "StarredAt" = ? WHERE "Id" = ?`),
		a.db.BoolValue(true), isoTime(now), starred); err != nil {
		t.Fatal(err)
	}

	get := func(rawurl string) string {
		req := httptest.NewRequest("GET", rawurl, nil)
		rec := httptest.NewRecorder()
		a.handleWebIndex(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 应 200，实际 %d %s", rawurl, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	page := get("/?hot=week")
	// SSR renders the current hot mode directly (no JS needed): the
	// switch's week item is on, the search form carries hot=week, the
	// count label and RSS discovery link name the last-7-days list.
	if !strings.Contains(page, `class="hot-switch"`) ||
		!strings.Contains(page, `class="hot-switch-item on" data-hot="week"`) ||
		!strings.Contains(page, `name="hot" value="week"`) ||
		!strings.Contains(page, "近7天热门") ||
		!strings.Contains(page, `href="/rss.xml?hot=week"`) {
		t.Fatalf("hot=week 页面应 SSR 直出近7天热门状态")
	}
	if strings.Contains(page, "本周热门") {
		t.Fatalf("hot=week 页面不应再出现「本周热门」文案")
	}
	hotPage := get("/?hot=1")
	if !strings.Contains(hotPage, `class="hot-switch-item on" data-hot="1"`) ||
		!strings.Contains(hotPage, `name="hot" value="1"`) {
		t.Fatalf("hot=1 页面应 SSR 直出累计热门状态")
	}
	if !strings.Contains(page, "ssr-week-hot") || strings.Contains(page, "ssr-week-stale") {
		t.Fatalf("hot=week 页面应只含近7天有点击的链接")
	}
	featuredPage := get("/?featured=1&hot=week")
	if strings.Contains(featuredPage, `class="hot-switch"`) || !strings.Contains(featuredPage, "ssr-week-starred") {
		t.Fatalf("精选+hot=week 应走精选且无热门切换区")
	}

	rss := func(rawurl string) string {
		req := httptest.NewRequest("GET", rawurl, nil)
		rec := httptest.NewRecorder()
		a.handleRSS(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 应 200，实际 %d %s", rawurl, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	feed := rss("/rss.xml?hot=week")
	if !strings.Contains(feed, "ssr-week-hot") || strings.Contains(feed, "ssr-week-stale") {
		t.Fatalf("RSS hot=week 应只含近7天有点击的链接")
	}
	if !strings.Contains(feed, "/rss.xml?hot=week") {
		t.Fatalf("RSS hot=week self 链接应指向自身")
	}
	featuredFeed := rss("/rss.xml?featured=1&hot=week")
	if !strings.Contains(featuredFeed, "ssr-week-starred") || strings.Contains(featuredFeed, "ssr-week-hot") {
		t.Fatalf("RSS 精选应压过 hot=week")
	}
}

// History is best-effort: with CheckHistory dropped, a verdict still
// lands on the link row, and a browser-report-style batch transaction
// (several verdicts, incl. an unapplied stampOnly one) still commits
// whole. The startup verification warns loudly about the missing
// table without refusing to start.
func TestCheckHistoryMissingTableVerdictStillLands(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "nohist", "https://example.com/nohist", "", nil)
	other := testLink(t, a, "nohist2", "https://example.com/nohist2", "", nil)

	// Healthy database: verification is silent.
	var warnings []string
	a.db.verifyBRoundTables(func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	if len(warnings) != 0 {
		t.Fatalf("三表齐全时启动校验不应告警: %v", warnings)
	}

	if _, err := a.db.sql.Exec(`DROP TABLE "CheckHistory"`); err != nil {
		t.Fatal(err)
	}
	warnings = nil
	a.db.verifyBRoundTables(func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	if len(warnings) != 1 || !strings.Contains(warnings[0], "CheckHistory") {
		t.Fatalf("缺表时启动校验应大声告警 CheckHistory，实际 %v", warnings)
	}

	// Standalone verdict lands despite the missing history table.
	a.storeCheckResultForURL(id, checkResult{Status: checkOK, HTTP: 200}, "https://example.com/nohist")
	var status string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckStatus" FROM "Links" WHERE "Id" = ?`), id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != checkOK {
		t.Fatalf("历史表缺失时结论仍应落地，实际 %q", status)
	}

	// One caller transaction, like the browser report batch: an
	// unapplied browser verdict for id (server verdict stands) plus a
	// landing browser verdict for other. Neither history failure may
	// poison the batch.
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := a.storeCheckResultTxForURLTask(tx, id,
		checkResult{Status: checkUnreachable, Err: "浏览器检测：无法访问"}, checkTaskSourceBrowser, "https://example.com/nohist", 9); err != nil {
		tx.Rollback()
		t.Fatalf("stampOnly 不应因历史表缺失失败: %v", err)
	}
	if err := a.storeCheckResultTxForURLTask(tx, other,
		checkResult{Status: checkOK}, checkTaskSourceBrowser, "https://example.com/nohist2", 9); err != nil {
		tx.Rollback()
		t.Fatalf("批内结论不应因历史表缺失失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("整批事务应提交成功: %v", err)
	}
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckStatus" FROM "Links" WHERE "Id" = ?`), other).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != checkOK {
		t.Errorf("批内第二条结论应落地，实际 %q", status)
	}
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckStatus" FROM "Links" WHERE "Id" = ?`), id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != checkOK {
		t.Errorf("服务端结论应保留，实际 %q", status)
	}
}

// ClickDaily day buckets are pinned to Asia/Shanghai: 16:30 UTC is
// already the next day in CST, whatever the host timezone is.
func TestClickDayPinnedToShanghai(t *testing.T) {
	utc1630 := time.Date(2026, 12, 15, 16, 30, 0, 0, time.UTC)
	if got := clickDay(utc1630); got != "2026-12-16" {
		t.Errorf("UTC 16:30 应为 CST 次日 2026-12-16，实际 %s", got)
	}
	utc1559 := time.Date(2026, 12, 15, 15, 59, 0, 0, time.UTC)
	if got := clickDay(utc1559); got != "2026-12-15" {
		t.Errorf("UTC 15:59 应为 CST 当日 2026-12-15，实际 %s", got)
	}
	start, end := clickWeekRange(utc1630)
	if start != "2026-12-10" || end != "2026-12-16" {
		t.Errorf("近7天窗口应为 [2026-12-10, 2026-12-16]，实际 [%s, %s]", start, end)
	}
	// A time already in another zone converts, not relabels.
	ny := time.Date(2026, 12, 15, 20, 0, 0, 0, time.FixedZone("EST", -5*3600))
	if got := clickDay(ny); got != "2026-12-16" {
		t.Errorf("EST 12-15 20:00 应为 CST 2026-12-16，实际 %s", got)
	}
}

// The click beacon counts ClickCount and ClickDaily atomically: with
// ClickDaily dropped the whole click rolls back (no cumulative count
// either), still answering the uniform 204.
func TestClickBeaconRollsBackWhenDailyFails(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := insertClickLink(t, a, "daily-rollback", libID, 7, false, 0, false)
	if _, err := a.db.sql.Exec(`DROP TABLE "ClickDaily"`); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/links/"+itoa(id)+"/click", nil)
	req.SetPathValue("id", itoa(id))
	rec := httptest.NewRecorder()
	a.handleLinkClick(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("点击信标应仍 204，实际 %d", rec.Code)
	}
	var count int
	var last any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "ClickCount","LastClickedAt" FROM "Links" WHERE "Id" = ?`), id).Scan(&count, &last); err != nil {
		t.Fatal(err)
	}
	if count != 7 || last != nil {
		t.Errorf("每日表失败应整笔回滚：ClickCount 应仍为 7 且无 LastClickedAt，实际 %d/%v", count, last)
	}
}
