package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// setLinkCheck seeds a link row's check columns directly (bypassing the probe
// path) so tests can control the failure-streak start precisely.
func setLinkCheck(t *testing.T, a *App, id int, status string, failedAt time.Time) {
	t.Helper()
	var failed any
	if !failedAt.IsZero() {
		failed = isoTime(failedAt)
	}
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckStatus" = ?, "CheckFailedAt" = ?, "CheckedAt" = ? WHERE "Id" = ?`),
		status, failed, isoTime(failedAt), id); err != nil {
		t.Fatalf("设置链接 #%d 检测列失败：%v", id, err)
	}
}

func readLinkFailedAt(t *testing.T, a *App, id int) sql.NullString {
	t.Helper()
	var v sql.NullString
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckFailedAt" FROM "Links" WHERE "Id" = ?`), id).Scan(&v); err != nil {
		t.Fatalf("读链接 #%d CheckFailedAt 失败：%v", id, err)
	}
	return v
}

func TestCheckFailedAtTransitions(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "x", "https://example.com/x", "", nil)

	// Healthy -> broken: the streak starts now.
	a.storeCheckResultSource(id, checkResult{Status: checkBroken, HTTP: 404, Err: "HTTP 404"}, checkTaskSourceServer)
	first := readLinkFailedAt(t, a, id)
	if !first.Valid || first.String == "" {
		t.Fatalf("ok -> broken 后 CheckFailedAt 为空，want 当前时间")
	}
	// Still failing, different failed status: the streak start is kept, so a
	// re-probe does not re-count the link as "newly failed" next week.
	a.storeCheckResultSource(id, checkResult{Status: checkBlocked, HTTP: 403, Err: "HTTP 403"}, checkTaskSourceServer)
	if got := readLinkFailedAt(t, a, id); got != first {
		t.Errorf("broken -> blocked 后 CheckFailedAt = %q, want 保持 %q", got.String, first.String)
	}
	// A browser report on a server verdict keeps the verdict (and the streak):
	// the stamp branch only moves CheckedAt.
	a.storeCheckResultSource(id, checkResult{Status: checkOK}, checkTaskSourceBrowser)
	if got := readLinkFailedAt(t, a, id); got != first {
		t.Errorf("浏览器上报后 CheckFailedAt = %q, want 保持 %q", got.String, first.String)
	}
	// Healthy again: the streak ends.
	a.storeCheckResultSource(id, checkResult{Status: checkOK, HTTP: 200}, checkTaskSourceServer)
	if got := readLinkFailedAt(t, a, id); got.Valid {
		t.Errorf("broken -> ok 后 CheckFailedAt = %q, want NULL", got.String)
	}
	// A legacy row whose streak start is unknown starts it now on the next
	// failed verdict.
	a.storeCheckResultSource(id, checkResult{Status: checkUnreachable, Err: "x"}, checkTaskSourceBrowser)
	setLinkCheck(t, a, id, checkBroken, time.Time{})
	if got := readLinkFailedAt(t, a, id); got.Valid {
		t.Fatalf("种子 legacy 行失败：CheckFailedAt = %q, want NULL", got.String)
	}
	a.storeCheckResultSource(id, checkResult{Status: checkTimeout, Err: "timeout"}, checkTaskSourceServer)
	if got := readLinkFailedAt(t, a, id); !got.Valid || got.String == "" {
		t.Errorf("legacy 失效行再次探到失效后 CheckFailedAt 为空，want 当前时间")
	}
}

func TestBuildWeeklyDigest(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	statuses := []string{checkBroken, checkBlocked, checkWarn, checkUnreachable, checkTimeout}
	// 25 newly failed links (2 days ago): the text lists 20, the total says 25.
	for i := 0; i < 25; i++ {
		id := testLink(t, a, "new", "https://example.com/n"+itoa(i), "", nil)
		setLinkCheck(t, a, id, statuses[i%len(statuses)], now.AddDate(0, 0, -2))
	}
	// Failed 5 days ago: inside the 7-day cap, outside a 3-day window.
	id5 := testLink(t, a, "five", "https://five.example.org/x", "", nil)
	setLinkCheck(t, a, id5, checkBroken, now.AddDate(0, 0, -5))
	// Failed 10 days ago: outside the 7-day cap, never listed.
	id10 := testLink(t, a, "ten", "https://ten.example.org/x", "", nil)
	setLinkCheck(t, a, id10, checkBroken, now.AddDate(0, 0, -10))
	// Inconsistent row (failed-at set but status healthy): excluded by the
	// failed-status condition.
	idOk := testLink(t, a, "ok", "https://ok.example.org/x", "", nil)
	setLinkCheck(t, a, idOk, checkOK, now.AddDate(0, 0, -1))
	// Deleted failed link: excluded.
	idDel := testLink(t, a, "del", "https://del.example.org/x", "", nil)
	setLinkCheck(t, a, idDel, checkBroken, now.AddDate(0, 0, -1))
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = 1 WHERE "Id" = ?`), idDel); err != nil {
		t.Fatalf("删除种子链接失败：%v", err)
	}

	text, total, err := a.buildWeeklyDigest(now, now.AddDate(0, 0, -10))
	if err != nil {
		t.Fatalf("buildWeeklyDigest 失败：%v", err)
	}
	if !strings.HasPrefix(text, "【DurLinks-demo】失效周汇总\n") {
		t.Errorf("汇总首行应为【DurLinks-demo】失效周汇总（邮件主题取首行），实际：\n%s", text)
	}
	if total != 26 {
		t.Errorf("total = %d, want 26（25 条 2 天前 + 1 条 5 天前）", total)
	}
	if !strings.Contains(text, "仅列前 20 条") {
		t.Errorf("超 20 条时应提示仅列前 20 条，实际：\n%s", text)
	}
	if strings.Count(text, "\n- ") != 20 {
		t.Errorf("应列 20 条，实际 %d 条：\n%s", strings.Count(text, "\n- "), text)
	}
	for _, want := range []string{"失效", "受限", "异常", "无法访问", "超时"} {
		if !strings.Contains(text, "→ "+want) {
			t.Errorf("汇总缺少失效原因 %q：\n%s", want, text)
		}
	}
	if strings.Contains(text, "ten.example.org") || strings.Contains(text, "ok.example.org") || strings.Contains(text, "del.example.org") {
		t.Errorf("10 天前 / 已恢复 / 已删除的链接不应出现在汇总里：\n%s", text)
	}
	// The 5-day-old failure IS counted (total 26) but falls outside the top
	// 20 by recency, so it is correctly cut off from the visible list.
	if strings.Contains(text, "five.example.org") {
		t.Errorf("5 天前的失效应被前 20 条截断，不应出现在正文里：\n%s", text)
	}

	// Narrow window (last 3 days): the 5-day-old failure drops out.
	text, total, err = a.buildWeeklyDigest(now, now.AddDate(0, 0, -3))
	if err != nil {
		t.Fatalf("buildWeeklyDigest 窄窗口失败：%v", err)
	}
	if total != 25 {
		t.Errorf("窄窗口 total = %d, want 25", total)
	}
	if strings.Contains(text, "five.example.org") {
		t.Errorf("窄窗口不应包含 5 天前的失效：\n%s", text)
	}

	// Empty window: the 4B message.
	text, total, err = a.buildWeeklyDigest(now, now)
	if err != nil {
		t.Fatalf("buildWeeklyDigest 空窗口失败：%v", err)
	}
	if total != 0 || !strings.Contains(text, "无新增失效") {
		t.Errorf("空窗口 total = %d, text = %q, want 0 / 无新增失效", total, text)
	}
}

// A crafted title with an embedded newline must not inject fake digest
// lines into the DingTalk / mail text: newlines are rendered as spaces.
func TestBuildWeeklyDigestNewlineTitle(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	id := testLink(t, a, "正常标题\n- 伪造条目（evil.com）→ 失效", "https://example.com/evil", "", nil)
	setLinkCheck(t, a, id, checkBroken, now.AddDate(0, 0, -1))
	text, total, err := a.buildWeeklyDigest(now, now.AddDate(0, 0, -7))
	if err != nil {
		t.Fatalf("buildWeeklyDigest 失败：%v", err)
	}
	if total != 1 {
		t.Fatalf("total = %d, want 1", total)
	}
	if strings.Count(text, "\n- ") != 1 {
		t.Errorf("换行标题应只渲染成一行，实际：\n%s", text)
	}
	if strings.Contains(text, "\n- 伪造条目") {
		t.Errorf("标题里的换行注入了伪造条目行：\n%s", text)
	}
	if !strings.Contains(text, "正常标题 - 伪造条目") {
		t.Errorf("换行应被替换为空格，实际：\n%s", text)
	}
}

func TestDigestDomain(t *testing.T) {
	if got := digestDomain("https://sub.example.com:8080/a/b?x=1"); got != "sub.example.com" {
		t.Errorf("digestDomain 带端口路径 = %q, want sub.example.com", got)
	}
	if got := digestDomain("not a url at all"); got != "not a url at all" {
		t.Errorf("digestDomain 非法 URL = %q, want 原文", got)
	}
}

func TestDigestDue(t *testing.T) {
	monday9 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	cfg := &NotifyConfig{DigestEnabled: true, DigestCron: "0 9 * * 1"}
	if fire, due := digestDue(cfg, monday9); !due || !fire.Equal(monday9) {
		t.Errorf("周一 9:00 未发送过时应触发，fire=%v due=%v", fire, due)
	}
	// One minute later, still due (catch-up): the 9:00 tick may have missed it.
	if _, due := digestDue(cfg, monday9.Add(time.Minute)); !due {
		t.Errorf("周一 9:01 未发送过时应补发")
	}
	// Already sent for this fire time: not due.
	fire := monday9
	cfg.DigestLastSentAt = &fire
	if _, due := digestDue(cfg, monday9.Add(time.Minute)); due {
		t.Errorf("已发送过本周触发点时不应重复推送")
	}
	// Last week sent, this Monday fires again.
	lastWeek := monday9.AddDate(0, 0, -7)
	cfg.DigestLastSentAt = &lastWeek
	if _, due := digestDue(cfg, monday9); !due {
		t.Errorf("上周已发送、本周一应再次触发")
	}
	// Disabled: never due.
	cfg.DigestEnabled = false
	if _, due := digestDue(cfg, monday9); due {
		t.Errorf("开关关闭时不应触发")
	}
	// Invalid cron: never due (and never panics).
	cfg.DigestEnabled = true
	cfg.DigestCron = "not a cron"
	if _, due := digestDue(cfg, monday9); due {
		t.Errorf("cron 非法时不应触发")
	}
	// Monthly cron whose fire time is 9 days back: still due — sparse
	// schedules get a catch-up window covering their interval (the
	// window ends at the fire time, so the content is not stale).
	cfg.DigestCron = "0 9 1 * *"
	cfg.DigestLastSentAt = nil
	if fire, due := digestDue(cfg, time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)); !due || !fire.Equal(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("月度触发 9 天后应仍可补发，fire=%v due=%v", fire, due)
	}
	// Yearly cron whose fire is 45 days back: beyond the catch-up cap,
	// skip rather than sending a stale digest.
	cfg.DigestCron = "0 9 1 1 *"
	if _, due := digestDue(cfg, time.Date(2026, 2, 15, 9, 0, 0, 0, time.UTC)); due {
		t.Errorf("触发点在 32 天前时不应补发过期汇总")
	}
}

func TestPrepareWeeklyDigest(t *testing.T) {
	a := newTestApp(t)
	// Fixed schedule: weekly Monday 9:00, watermark at last week's fire.
	// (A nil watermark only establishes itself now — see
	// TestPrepareWeeklyDigestNilWatermarkEstablishesOnly — and sub-daily
	// crons are rejected at save time.)
	monday := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	lastMonday := monday.AddDate(0, 0, -7)
	for i := 0; i < 2; i++ {
		id := testLink(t, a, "d", "https://example.com/d"+itoa(i), "", nil)
		setLinkCheck(t, a, id, checkBroken, monday.AddDate(0, 0, -1))
	}
	cfg, err := a.loadNotifyConfig()
	if err != nil {
		t.Fatalf("loadNotifyConfig 失败：%v", err)
	}
	cfg.DigestEnabled = true
	cfg.DigestCron = "0 9 * * 1"
	cfg.DingEnabled = true
	cfg.DingWebhook = "https://example.com/hook"
	cfg.DigestLastSentAt = &lastMonday
	if err := a.saveNotifyConfig(cfg); err != nil {
		t.Fatalf("saveNotifyConfig 失败：%v", err)
	}
	text, fire, _, due, err := a.prepareWeeklyDigest(monday.Add(time.Hour))
	if err != nil {
		t.Fatalf("prepareWeeklyDigest 失败：%v", err)
	}
	if !due {
		t.Fatalf("应触发汇总，due=false")
	}
	if !fire.Equal(monday) {
		t.Errorf("fire = %v, want 周一 9:00 %v", fire, monday)
	}
	if !strings.Contains(text, "新增失效 2 条") {
		t.Errorf("汇总文本不对：\n%s", text)
	}
	// Watermark advanced to the fire time: a second call is not due.
	cfg2, _ := a.loadNotifyConfig()
	if cfg2.DigestLastSentAt == nil || !cfg2.DigestLastSentAt.Equal(monday) {
		t.Fatalf("触发后水位未记录到触发点：%v", cfg2.DigestLastSentAt)
	}
	if _, _, _, due2, err := a.prepareWeeklyDigest(monday.Add(time.Hour)); err != nil || due2 {
		t.Errorf("第二次 prepareWeeklyDigest due=%v err=%v, want false/nil", due2, err)
	}
	// Disabled: not due, watermark untouched.
	cfg2.DigestEnabled = false
	if err := a.saveNotifyConfig(cfg2); err != nil {
		t.Fatalf("saveNotifyConfig 失败：%v", err)
	}
	if _, _, _, due3, _ := a.prepareWeeklyDigest(monday.AddDate(0, 0, 7)); due3 {
		t.Errorf("开关关闭时 prepareWeeklyDigest 不应触发")
	}
	// No channel: not due, but the watermark still advances past the
	// fire so re-enabling a channel later does not backfill.
	cfg2.DigestEnabled = true
	cfg2.DingEnabled = false
	cfg2.MailEnabled = false
	if err := a.saveNotifyConfig(cfg2); err != nil {
		t.Fatalf("saveNotifyConfig 失败：%v", err)
	}
	if _, _, _, due4, _ := a.prepareWeeklyDigest(monday.AddDate(0, 0, 7)); due4 {
		t.Errorf("无通知渠道时 prepareWeeklyDigest 不应触发")
	}
	cfg3, _ := a.loadNotifyConfig()
	if cfg3.DigestLastSentAt == nil || !cfg3.DigestLastSentAt.Equal(monday.AddDate(0, 0, 7)) {
		t.Errorf("无渠道时水位应推进到触发点，实际 %v", cfg3.DigestLastSentAt)
	}
}

// The digest window ends at the cron fire time, not at the tick time: a tick
// that runs hours late (server restarted after the fire time) still covers
// exactly (previous fire, this fire]. A failure that started after the fire
// time belongs to next week's digest, not this one.
func TestPrepareWeeklyDigestWindowEndsAtFire(t *testing.T) {
	a := newTestApp(t)
	monday := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	lastMonday := monday.AddDate(0, 0, -7)
	// Failed one hour before the fire: inside this week's window.
	idA := testLink(t, a, "before-fire", "https://a.example.org/x", "", nil)
	setLinkCheck(t, a, idA, checkBroken, monday.Add(-time.Hour))
	// Failed one hour after the fire (but before the late tick): next week.
	idB := testLink(t, a, "after-fire", "https://b.example.org/x", "", nil)
	setLinkCheck(t, a, idB, checkBroken, monday.Add(time.Hour))
	if err := a.saveNotifyConfig(&NotifyConfig{
		DigestEnabled: true, DigestCron: "0 9 * * 1",
		DingEnabled: true, DingWebhook: "https://example.com/hook",
		DigestLastSentAt: &lastMonday, Template: defaultNotifyTemplate,
	}); err != nil {
		t.Fatal(err)
	}
	// The tick runs 3 hours late.
	text, fire, _, due, err := a.prepareWeeklyDigest(monday.Add(3 * time.Hour))
	if err != nil {
		t.Fatalf("prepareWeeklyDigest 失败：%v", err)
	}
	if !due {
		t.Fatalf("应触发汇总，due=false")
	}
	if !fire.Equal(monday) {
		t.Errorf("fire = %v, want 周一 9:00 %v", fire, monday)
	}
	if !strings.Contains(text, "a.example.org") {
		t.Errorf("触发点前 1 小时失效的链接应在汇总里：\n%s", text)
	}
	if strings.Contains(text, "b.example.org") {
		t.Errorf("触发点后失效的链接应顺延到下周，不应在本周汇总里：\n%s", text)
	}
}

// markDigestDelivered records the fire time of a successful send without
// touching the watermark; a failed week leaves it unchanged.
func TestMarkDigestDelivered(t *testing.T) {
	a := newTestApp(t)
	lastMonday := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	fire := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	if err := a.saveNotifyConfig(&NotifyConfig{
		DigestEnabled: true, DigestCron: "0 9 * * 1",
		DigestLastSentAt: &lastMonday, Template: defaultNotifyTemplate,
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.markDigestDelivered(fire); err != nil {
		t.Fatalf("markDigestDelivered 失败：%v", err)
	}
	cfg, err := a.loadNotifyConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DigestLastDeliveredAt == nil || !cfg.DigestLastDeliveredAt.Equal(fire) {
		t.Errorf("送达时间 = %v, want %v", cfg.DigestLastDeliveredAt, fire)
	}
	if cfg.DigestLastSentAt == nil || !cfg.DigestLastSentAt.Equal(lastMonday) {
		t.Errorf("记录送达时间不应改动水位，实际 %v", cfg.DigestLastSentAt)
	}
}

func TestDigestSchemaColumns(t *testing.T) {
	findStmt := func(pg bool, table string) string {
		for _, s := range (&DB{pg: pg}).schemaStatements() {
			if strings.Contains(s, `CREATE TABLE IF NOT EXISTS "`+table+`"`) {
				return s
			}
		}
		return ""
	}
	pgNotify := findStmt(true, "NotifyConfigs")
	if pgNotify == "" {
		t.Fatal("PostgreSQL schema 里找不到 NotifyConfigs 建表语句")
	}
	for _, want := range []string{
		`"DigestEnabled" boolean NOT NULL`,
		`"DigestCron" text NOT NULL`,
		`"DigestLastSentAt" timestamp with time zone NULL`,
		`"DigestLastDeliveredAt" timestamp with time zone NULL`,
	} {
		if !strings.Contains(pgNotify, want) {
			t.Errorf("PostgreSQL NotifyConfigs 缺少 %s：\n%s", want, pgNotify)
		}
	}
	liteNotify := findStmt(false, "NotifyConfigs")
	if liteNotify == "" {
		t.Fatal("SQLite schema 里找不到 NotifyConfigs 建表语句")
	}
	for _, want := range []string{
		`"DigestEnabled" INTEGER NOT NULL`,
		`"DigestCron" TEXT NOT NULL`,
		`"DigestLastSentAt" TEXT NULL`,
		`"DigestLastDeliveredAt" TEXT NULL`,
	} {
		if !strings.Contains(liteNotify, want) {
			t.Errorf("SQLite NotifyConfigs 缺少 %s：\n%s", want, liteNotify)
		}
	}
	pgLinks := findStmt(true, "Links")
	if !strings.Contains(pgLinks, `"CheckFailedAt" timestamp with time zone NULL`) {
		t.Errorf("PostgreSQL Links 缺少 CheckFailedAt timestamptz：\n%s", pgLinks)
	}
	liteLinks := findStmt(false, "Links")
	if !strings.Contains(liteLinks, `"CheckFailedAt" TEXT NULL`) {
		t.Errorf("SQLite Links 缺少 CheckFailedAt TEXT：\n%s", liteLinks)
	}
}

func TestDigestMigrationBackfill(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "legacy", "https://legacy.example.org/x", "", nil)
	probed := time.Now().Add(-48 * time.Hour)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "CheckStatus" = 'broken', "CheckedAt" = ? WHERE "Id" = ?`),
		isoTime(probed), id); err != nil {
		t.Fatalf("种子 legacy 行失败：%v", err)
	}
	// migrate() is idempotent: re-running it backfills the streak start from
	// the last probe time for already-failed rows.
	if err := a.db.migrate(); err != nil {
		t.Fatalf("migrate 失败：%v", err)
	}
	got := readLinkFailedAt(t, a, id)
	if !got.Valid {
		t.Fatalf("回填后 CheckFailedAt 仍为空")
	}
	if got.String != isoTime(probed) {
		t.Errorf("回填 CheckFailedAt = %q, want %q", got.String, isoTime(probed))
	}
}

// The save endpoint rejects an invalid digest cron (so a bad value can never
// be stored) and echoes the digest fields, including the computed next run.
func TestSaveNotifyDigestCronValidation(t *testing.T) {
	a := newTestApp(t)
	put := func(body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest("PUT", "/api/admin/notify", strings.NewReader(body))
		rec := httptest.NewRecorder()
		a.handleSaveNotifyConfig(rec, req)
		return rec.Code, rec.Body.String()
	}
	if code, body := put(`{"digestEnabled":true,"digestCron":"not a cron"}`); code != http.StatusBadRequest || !strings.Contains(body, "cron 表达式不正确") {
		t.Fatalf("非法 cron 应返回 400 并提示，实际 %d %s", code, body)
	}
	// Parses but can never fire (February 31): rejected too.
	if code, body := put(`{"digestEnabled":true,"digestCron":"0 0 31 2 *"}`); code != http.StatusBadRequest || !strings.Contains(body, "没有触发点") {
		t.Fatalf("不可能日期的 cron 应返回 400 并提示，实际 %d %s", code, body)
	}
	// Leap day can fire (in leap years): accepted.
	if code, body := put(`{"digestEnabled":true,"digestCron":"0 9 29 2 *"}`); code != http.StatusOK {
		t.Fatalf("闰日 cron 应返回 200，实际 %d %s", code, body)
	}
	code, body := put(`{"digestEnabled":true,"digestCron":"0 9 * * 1"}`)
	if code != http.StatusOK {
		t.Fatalf("合法 cron 应返回 200，实际 %d %s", code, body)
	}
	var dto NotifyConfigDto
	if err := json.Unmarshal([]byte(body), &dto); err != nil {
		t.Fatalf("解析保存响应失败：%v", err)
	}
	if !dto.DigestEnabled || dto.DigestCron != "0 9 * * 1" || dto.DigestNextRun == "" {
		t.Errorf("DTO 汇总字段不对：enabled=%v cron=%q nextRun=%q", dto.DigestEnabled, dto.DigestCron, dto.DigestNextRun)
	}
	// Empty cron means the default.
	if code, body := put(`{"digestEnabled":true,"digestCron":""}`); code != http.StatusOK {
		t.Fatalf("空 cron 应回落到默认值并返回 200，实际 %d %s", code, body)
	} else {
		var d2 NotifyConfigDto
		if err := json.Unmarshal([]byte(body), &d2); err != nil {
			t.Fatalf("解析保存响应失败：%v", err)
		}
		if d2.DigestCron != digestDefaultCron {
			t.Errorf("空 cron 应回落到 %q，实际 %q", digestDefaultCron, d2.DigestCron)
		}
	}
}

// The test endpoint returns the built digest as "preview" even when the
// channel fails, and never touches the watermark.
func TestHandleTestDigestPreviewOnFailure(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	id := testLink(t, a, "预览链接", "https://preview.example.org/x", "", nil)
	setLinkCheck(t, a, id, checkBroken, now.AddDate(0, 0, -1))
	if err := a.saveNotifyConfig(&NotifyConfig{
		MailEnabled: true, SmtpHost: "invalid.example", SmtpPort: 587,
		MailTo: "admin@example.com", Template: defaultNotifyTemplate,
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/admin/notify/digest/test", nil)
	rec := httptest.NewRecorder()
	a.handleTestDigest(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("渠道不可用时应返回 502，实际 %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Message string `json:"message"`
		Count   int    `json:"count"`
		Preview string `json:"preview"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析测试响应失败：%v", err)
	}
	if out.Count != 1 || !strings.Contains(out.Preview, "预览链接") || !strings.Contains(out.Preview, "preview.example.org") {
		t.Errorf("失败时也应返回 preview（count=%d）：\n%s", out.Count, out.Preview)
	}
	cfg, _ := a.loadNotifyConfig()
	if cfg.DigestLastSentAt != nil {
		t.Errorf("测试发送不应改动水位，实际 %v", cfg.DigestLastSentAt)
	}
}
