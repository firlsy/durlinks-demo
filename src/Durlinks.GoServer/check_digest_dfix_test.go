package main

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// D-fix C/B regressions: probe write-back bound to the probed URL and row
// state, browser weak verdicts not driving streak/auto-hide/digest, digest
// watermark/window/partial-delivery rules, checkCounts pending exclusion.

type checkRowState struct {
	status, source string
	streak         int
	hidden         bool
	autoHidden     sql.NullString
	failedAt       sql.NullString
	checkedAt      sql.NullString
}

func readCheckRowState(t *testing.T, a *App, id int) checkRowState {
	t.Helper()
	var st checkRowState
	var hiddenRaw any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "CheckStatus","CheckSource","CheckFailStreak","IsHidden","AutoHiddenAt","CheckFailedAt","CheckedAt" FROM "Links" WHERE "Id" = ?`), id).
		Scan(&st.status, &st.source, &st.streak, &hiddenRaw, &st.autoHidden, &st.failedAt, &st.checkedAt); err != nil {
		t.Fatalf("读链接 #%d 检测状态失败：%v", id, err)
	}
	st.hidden = scanBool(hiddenRaw)
	return st
}

func updateLinkSQL(t *testing.T, a *App, query string, args ...any) {
	t.Helper()
	if _, err := a.db.sql.Exec(a.db.Rebind(query), args...); err != nil {
		t.Fatalf("更新链接失败：%v", err)
	}
}

// A verdict describes the URL captured at dispatch: if the row's URL
// changed, was deleted, or turned pending while the probe ran, the old
// verdict must not land (not even CheckedAt).
func TestStoreCheckResultBoundToProbedURLAndState(t *testing.T) {
	a := newTestApp(t)

	// URL changed after dispatch.
	id := testLink(t, a, "moved", "https://example.com/old", "", nil)
	updateLinkSQL(t, a, `UPDATE "Links" SET "Url" = ? WHERE "Id" = ?`, "https://example.com/new", id)
	a.storeCheckResultForURL(id, checkResult{Status: checkBroken, HTTP: 404}, "https://example.com/old")
	if st := readCheckRowState(t, a, id); st.status != "" || st.checkedAt.Valid || st.streak != 0 {
		t.Errorf("URL 已变更时旧结论落了库：%+v, want 未检测/未打戳/streak 0", st)
	}
	// Same URL modulo case/trailing slash (normalizeURLKey) still lands.
	a.storeCheckResultForURL(id, checkResult{Status: checkOK, HTTP: 200}, "https://EXAMPLE.com/new/")
	if st := readCheckRowState(t, a, id); st.status != checkOK || !st.checkedAt.Valid {
		t.Errorf("等价 URL 的结论未落库：%+v, want ok", st)
	}

	// Multi-line Url binds to the first URL only.
	multi := testLink(t, a, "multi", "https://example.com/main\nhttps://example.com/mirror", "", nil)
	a.storeCheckResultForURL(multi, checkResult{Status: checkBroken, HTTP: 404}, "https://example.com/mirror")
	if st := readCheckRowState(t, a, multi); st.status != "" {
		t.Errorf("镜像行 URL 的结论落了库：%+v, want 未检测", st)
	}
	a.storeCheckResultForURL(multi, checkResult{Status: checkBroken, HTTP: 404}, "https://example.com/main")
	if st := readCheckRowState(t, a, multi); st.status != checkBroken || st.streak != 1 {
		t.Errorf("首行 URL 的结论未落库：%+v, want broken/streak 1", st)
	}

	// Deleted after dispatch.
	del := testLink(t, a, "del", "https://example.com/del", "", nil)
	updateLinkSQL(t, a, `UPDATE "Links" SET "IsDeleted" = ? WHERE "Id" = ?`, a.db.BoolValue(true), del)
	a.storeCheckResultForURL(del, checkResult{Status: checkBroken, HTTP: 404}, "https://example.com/del")
	if st := readCheckRowState(t, a, del); st.status != "" || st.checkedAt.Valid {
		t.Errorf("已删除行落了结论：%+v", st)
	}

	// Turned pending after dispatch (also via the unbound legacy entry).
	pend := testLink(t, a, "pend", "https://example.com/pend", "", nil)
	updateLinkSQL(t, a, `UPDATE "Links" SET "SubmissionState" = 1 WHERE "Id" = ?`, pend)
	a.storeCheckResultForURL(pend, checkResult{Status: checkBroken, HTTP: 404}, "https://example.com/pend")
	a.storeCheckResultSource(pend, checkResult{Status: checkBroken, HTTP: 404}, checkTaskSourceBrowser)
	if st := readCheckRowState(t, a, pend); st.status != "" || st.checkedAt.Valid || st.streak != 0 {
		t.Errorf("待审核行落了结论：%+v", st)
	}

	// Manual hide is never touched by a probe, healthy or failing.
	manual := testLink(t, a, "manual", "https://example.com/manual", "", nil)
	updateLinkSQL(t, a, `UPDATE "Links" SET "IsHidden" = ? WHERE "Id" = ?`, a.db.BoolValue(true), manual)
	a.storeCheckResultForURL(manual, checkResult{Status: checkOK, HTTP: 200}, "https://example.com/manual")
	if st := readCheckRowState(t, a, manual); !st.hidden || st.autoHidden.Valid {
		t.Errorf("服务端有效探测动了手动隐藏：%+v", st)
	}
	for i := 0; i < 3; i++ {
		a.storeCheckResultForURL(manual, checkResult{Status: checkBroken, HTTP: 404}, "https://example.com/manual")
	}
	if st := readCheckRowState(t, a, manual); !st.hidden || st.autoHidden.Valid {
		t.Errorf("手动隐藏被打上自动隐藏标记：%+v", st)
	}
}

// Browser report path: the URL captured at claim binds the verdict; a URL
// change before the report drops the verdict but the task still counts
// the probe it ran.
func TestBrowserReportVerdictBoundToClaimedURL(t *testing.T) {
	a := newTestApp(t)
	ids := testCheckLinks(t, a, 1)
	_, dto := submitCheckRun(t, a, `{"scope":"selected","ids":[`+itoa(ids[0])+`],"source":"browser"}`)
	mustBrowserClaim(t, a, dto.ID, "tab-A")
	updateLinkSQL(t, a, `UPDATE "Links" SET "Url" = ? WHERE "Id" = ?`, "https://example.com/changed", ids[0])
	resp, err := a.reportBrowserCheckResults(dto.ID, "tab-A",
		[]browserCheckResultItem{{LinkID: ids[0], Result: "unreachable", LatencyMs: 5}})
	if err != nil {
		t.Fatalf("上报失败：%v", err)
	}
	if resp.Accepted != 1 || !resp.Done {
		t.Fatalf("上报 accepted=%d done=%v, want 1/true（进度照常计数）", resp.Accepted, resp.Done)
	}
	if st := readCheckRowState(t, a, ids[0]); st.status != "" || st.checkedAt.Valid || st.streak != 0 {
		t.Errorf("认领后改 URL，旧浏览器结论仍落库：%+v", st)
	}
	task, _ := a.loadCheckTask(dto.ID)
	if task.Done != 1 || task.Failed != 1 {
		t.Errorf("任务计数 done=%d failed=%d, want 1/1", task.Done, task.Failed)
	}
}

// Browser weak verdicts: display state updates, streak / auto-hide /
// CheckFailedAt never move; mixed sources do not add up.
func TestBrowserVerdictDoesNotDriveStreakOrAutoHide(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "weak", "https://example.com/weak", "", nil)
	for i := 0; i < 3; i++ {
		a.storeCheckResultSource(id, checkResult{Status: checkUnreachable, Err: "浏览器检测：无法访问"}, checkTaskSourceBrowser)
	}
	st := readCheckRowState(t, a, id)
	if st.status != checkUnreachable || st.source != checkTaskSourceBrowser || !st.checkedAt.Valid {
		t.Errorf("浏览器结论未展示落库：%+v", st)
	}
	if st.streak != 0 || st.hidden || st.autoHidden.Valid || st.failedAt.Valid {
		t.Errorf("3 次浏览器失败驱动了 streak/隐藏/FailedAt：%+v, want 全不动", st)
	}
	// Browser failure is not a digest "newly failed" either — not even
	// with a legacy CheckFailedAt left on the row.
	if _, total, err := a.buildWeeklyDigest(time.Now(), time.Now().AddDate(0, 0, -7)); err != nil || total != 0 {
		t.Errorf("浏览器失败进了周汇总：total=%d err=%v, want 0", total, err)
	}
	updateLinkSQL(t, a, `UPDATE "Links" SET "CheckFailedAt" = ? WHERE "Id" = ?`, isoTime(time.Now().Add(-time.Hour)), id)
	if _, total, err := a.buildWeeklyDigest(time.Now(), time.Now().AddDate(0, 0, -7)); err != nil || total != 0 {
		t.Errorf("带存量 FailedAt 的浏览器失败进了周汇总：total=%d err=%v, want 0", total, err)
	}
	updateLinkSQL(t, a, `UPDATE "Links" SET "CheckFailedAt" = NULL WHERE "Id" = ?`, id)

	// Mixed: browser failure + 2 server failures does not hide; the 3rd
	// server failure does.
	a.storeCheckResultSource(id, checkResult{Status: checkBroken, HTTP: 404}, checkTaskSourceServer)
	a.storeCheckResultSource(id, checkResult{Status: checkBroken, HTTP: 404}, checkTaskSourceServer)
	if st := readCheckRowState(t, a, id); st.streak != 2 || st.hidden || !st.failedAt.Valid {
		t.Errorf("浏览器+2 次服务端失败后：%+v, want streak 2/未隐藏/FailedAt 已设", st)
	}
	a.storeCheckResultSource(id, checkResult{Status: checkBroken, HTTP: 404}, checkTaskSourceServer)
	if st := readCheckRowState(t, a, id); st.streak != 3 || !st.hidden || !st.autoHidden.Valid {
		t.Errorf("第 3 次服务端失败后：%+v, want streak 3/已自动隐藏", st)
	}
}

// A browser ok overwriting a browser failure preserves a pre-existing
// (server/legacy) streak and FailedAt instead of clearing them.
func TestBrowserOKPreservesStreakAndFailedAt(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "keep", "https://example.com/keep", "", nil)
	failedAt := time.Now().Add(-48 * time.Hour)
	updateLinkSQL(t, a, `UPDATE "Links" SET "CheckStatus" = ?, "CheckSource" = 'browser', "CheckFailStreak" = 2, "CheckFailedAt" = ? WHERE "Id" = ?`,
		checkUnreachable, isoTime(failedAt), id)
	a.storeCheckResultSource(id, checkResult{Status: checkOK}, checkTaskSourceBrowser)
	st := readCheckRowState(t, a, id)
	if st.status != checkOK || st.streak != 2 || !st.failedAt.Valid || st.failedAt.String != isoTime(failedAt) {
		t.Errorf("浏览器 ok 后：%+v, want ok/streak 2/FailedAt 保持", st)
	}
	// The preserved streak still counts for the next server failure, and
	// its FailedAt starts at that server failure (not backdated).
	a.storeCheckResultSource(id, checkResult{Status: checkBroken, HTTP: 404}, checkTaskSourceServer)
	st = readCheckRowState(t, a, id)
	if st.streak != 3 || !st.hidden || !st.failedAt.Valid || st.failedAt.String == isoTime(failedAt) {
		t.Errorf("服务端失败后：%+v, want streak 3/隐藏/FailedAt 为本次", st)
	}
}

// checkCounts excludes pending submissions from every bucket, like the
// check list and the probe candidates.
func TestCheckCountsExcludesPending(t *testing.T) {
	a := newTestApp(t)
	testLink(t, a, "ok", "https://example.com/ok", checkOK, nil)
	testLink(t, a, "bad", "https://example.com/bad", checkBroken, nil)
	testLink(t, a, "new", "https://example.com/new", "", nil)
	testLink(t, a, "magnet", "magnet:?xt=urn:btih:x", checkUnsupported, nil)
	grey := testLink(t, a, "grey", "https://example.com/grey", checkBroken, nil)
	updateLinkSQL(t, a, `UPDATE "Links" SET "IsHidden" = ?, "AutoHiddenAt" = ? WHERE "Id" = ?`,
		a.db.BoolValue(true), isoTime(time.Now()), grey)
	for _, status := range []string{checkOK, checkBroken, "", checkUnsupported} {
		pid := testLink(t, a, "pending", "https://example.com/p-"+status, status, nil)
		updateLinkSQL(t, a, `UPDATE "Links" SET "SubmissionState" = 1, "AutoHiddenAt" = ? WHERE "Id" = ?`,
			isoTime(time.Now()), pid)
	}
	counts, err := a.checkCounts()
	if err != nil {
		t.Fatalf("checkCounts 失败：%v", err)
	}
	want := map[string]int{"total": 5, "ok": 1, "failed": 2, "unchecked": 1, "unsupported": 1, "autohidden": 1}
	for k, v := range want {
		if counts[k] != v {
			t.Errorf("counts[%q] = %d, want %d（待审核不应计入）counts=%v", k, counts[k], v, counts)
		}
	}
}

// Legacy config with no watermark: first due fire only establishes the
// watermark; the next fire's digest does not backfill earlier failures.
func TestPrepareWeeklyDigestNilWatermarkEstablishesOnly(t *testing.T) {
	a := newTestApp(t)
	monday := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	id := testLink(t, a, "before", "https://before.example.org/x", "", nil)
	setLinkCheck(t, a, id, checkBroken, monday.AddDate(0, 0, -1))
	if err := a.saveNotifyConfig(&NotifyConfig{
		DigestEnabled: true, DigestCron: "0 9 * * 1",
		DingEnabled: true, DingWebhook: "https://example.com/hook",
		Template: defaultNotifyTemplate,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, due, err := a.prepareWeeklyDigest(monday.Add(time.Hour)); err != nil || due {
		t.Fatalf("首次触发 due=%v err=%v, want 只立水位不发送", due, err)
	}
	cfg, _ := a.loadNotifyConfig()
	if cfg.DigestLastSentAt == nil || !cfg.DigestLastSentAt.Equal(monday) {
		t.Fatalf("水位 = %v, want 触发点 %v", cfg.DigestLastSentAt, monday)
	}
	text, _, _, due, err := a.prepareWeeklyDigest(monday.AddDate(0, 0, 7))
	if err != nil || !due {
		t.Fatalf("下个触发点 due=%v err=%v, want 发送", due, err)
	}
	if !strings.Contains(text, "无新增失效") || strings.Contains(text, "before.example.org") {
		t.Errorf("首次汇总补发了启用前失效：\n%s", text)
	}
}

// Saving (re-)enable / cron change advances the watermark to now; an
// unchanged save leaves it; sub-daily crons are rejected, sparse ones
// allowed.
func TestSaveNotifyDigestWatermarkAndInterval(t *testing.T) {
	a := newTestApp(t)
	put := func(body string) (int, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		a.handleSaveNotifyConfig(rec, httptest.NewRequest("PUT", "/api/admin/notify", strings.NewReader(body)))
		return rec.Code, rec.Body.String()
	}
	old := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	if err := a.saveNotifyConfig(&NotifyConfig{
		DigestEnabled: false, DigestCron: "0 9 * * 1", DigestLastSentAt: &old,
		Template: defaultNotifyTemplate,
	}); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-time.Second)
	if code, body := put(`{"digestEnabled":true,"digestCron":"0 9 * * 1"}`); code != http.StatusOK {
		t.Fatalf("启用保存 %d %s", code, body)
	}
	cfg, _ := a.loadNotifyConfig()
	if cfg.DigestLastSentAt == nil || cfg.DigestLastSentAt.Before(before) {
		t.Fatalf("关→开后水位 = %v, want 推进到当前时刻", cfg.DigestLastSentAt)
	}
	// Unchanged save: watermark untouched.
	mark := *cfg.DigestLastSentAt
	if code, body := put(`{"digestEnabled":true,"digestCron":"0 9 * * 1"}`); code != http.StatusOK {
		t.Fatalf("重复保存 %d %s", code, body)
	}
	cfg, _ = a.loadNotifyConfig()
	if !cfg.DigestLastSentAt.Equal(mark) {
		t.Errorf("未改配置保存动了水位：%v -> %v", mark, cfg.DigestLastSentAt)
	}
	// Cron change while enabled: watermark re-advances from a stale value.
	cfg.DigestLastSentAt = &old
	if err := a.saveNotifyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if code, body := put(`{"digestEnabled":true,"digestCron":"0 9 * * *"}`); code != http.StatusOK {
		t.Fatalf("改 cron 保存 %d %s", code, body)
	}
	cfg, _ = a.loadNotifyConfig()
	if cfg.DigestLastSentAt == nil || cfg.DigestLastSentAt.Before(before) {
		t.Errorf("改 cron 后水位 = %v, want 推进到当前时刻", cfg.DigestLastSentAt)
	}
	// Disable keeps the watermark; re-enable advances it again.
	cfg.DigestLastSentAt = &old
	if err := a.saveNotifyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if code, _ := put(`{"digestEnabled":false,"digestCron":"0 9 * * *"}`); code != http.StatusOK {
		t.Fatalf("关闭保存 %d", code)
	}
	cfg, _ = a.loadNotifyConfig()
	if !cfg.DigestLastSentAt.Equal(old) {
		t.Errorf("关闭时水位被动了：%v", cfg.DigestLastSentAt)
	}
	if code, _ := put(`{"digestEnabled":true,"digestCron":"0 9 * * *"}`); code != http.StatusOK {
		t.Fatalf("重新启用保存 %d", code)
	}
	cfg, _ = a.loadNotifyConfig()
	if cfg.DigestLastSentAt == nil || cfg.DigestLastSentAt.Before(before) {
		t.Errorf("重新启用后水位 = %v, want 推进到当前时刻", cfg.DigestLastSentAt)
	}

	// Sub-daily intervals rejected; daily/monthly/leap-day allowed.
	for _, cron := range []string{"* * * * *", "0 9,21 * * *", "*/30 9 * * *", "0 */6 * * *"} {
		if code, body := put(`{"digestEnabled":true,"digestCron":"` + cron + `"}`); code != http.StatusBadRequest || !strings.Contains(body, "小于 1 天") {
			t.Errorf("cron %q 应 400 拒绝（间隔<1天），实际 %d %s", cron, code, body)
		}
	}
	for _, cron := range []string{"0 9 * * *", "0 9 1 * *", "0 9 29 2 *", "0 9 * * 1,4"} {
		if code, body := put(`{"digestEnabled":true,"digestCron":"` + cron + `"}`); code != http.StatusOK {
			t.Errorf("cron %q 应允许，实际 %d %s", cron, code, body)
		}
	}
}

// Monthly schedule: window follows the actual interval (not truncated to
// 7 days), capped at 31 days for sparser schedules.
func TestDigestMonthlyWindowFollowsInterval(t *testing.T) {
	a := newTestApp(t)
	nov1 := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	dec1 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	// Failed mid-November: >7 days before the Dec fire, inside the month.
	id := testLink(t, a, "mid", "https://mid.example.org/x", "", nil)
	setLinkCheck(t, a, id, checkBroken, time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC))
	// Failed before the watermark: excluded.
	idOld := testLink(t, a, "old", "https://old.example.org/x", "", nil)
	setLinkCheck(t, a, idOld, checkBroken, time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC))
	if err := a.saveNotifyConfig(&NotifyConfig{
		DigestEnabled: true, DigestCron: "0 9 1 * *",
		DingEnabled: true, DingWebhook: "https://example.com/hook",
		DigestLastSentAt: &nov1, Template: defaultNotifyTemplate,
	}); err != nil {
		t.Fatal(err)
	}
	text, fire, _, due, err := a.prepareWeeklyDigest(dec1.Add(time.Hour))
	if err != nil || !due || !fire.Equal(dec1) {
		t.Fatalf("月度触发 due=%v fire=%v err=%v", due, fire, err)
	}
	if !strings.Contains(text, "mid.example.org") {
		t.Errorf("月度窗口截断了 7 天前的失效：\n%s", text)
	}
	if strings.Contains(text, "old.example.org") {
		t.Errorf("水位前的失效不应出现：\n%s", text)
	}

	// Window helper: weekly 7d, monthly = actual month, yearly capped 31d.
	weekly, _ := parseCronExpr("0 9 * * 1")
	if w := digestWindowForFire(weekly, time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)); w != 7*24*time.Hour {
		t.Errorf("周窗口 = %v, want 7d", w)
	}
	monthly, _ := parseCronExpr("0 9 1 * *")
	if w := digestWindowForFire(monthly, dec1); w != 30*24*time.Hour {
		t.Errorf("月窗口 = %v, want 30d", w)
	}
	yearly, _ := parseCronExpr("0 9 1 1 *")
	if w := digestWindowForFire(yearly, time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)); w != digestMaxWindowDays*24*time.Hour {
		t.Errorf("年窗口 = %v, want 封顶 %dd", w, digestMaxWindowDays)
	}
}

// Partial channel success counts as delivered; total failure does not;
// delivered time never moves backwards.
func TestDigestPartialDeliveryAndMonotonicDelivered(t *testing.T) {
	cfg := &NotifyConfig{DingEnabled: true, MailEnabled: true}
	okDing := func(*NotifyConfig, string) error { return nil }
	badMail := func(*NotifyConfig, string, string) error { return errors.New("smtp down") }
	delivered, errs := dispatchDigestWith(cfg, "text", okDing, badMail)
	if !delivered || len(errs) != 1 {
		t.Errorf("双渠道一成一败 delivered=%v errs=%v, want true/1", delivered, errs)
	}
	badDing := func(*NotifyConfig, string) error { return errors.New("hook down") }
	delivered, errs = dispatchDigestWith(cfg, "text", badDing, badMail)
	if delivered || len(errs) != 2 {
		t.Errorf("双渠道全败 delivered=%v errs=%v, want false/2", delivered, errs)
	}
	delivered, errs = dispatchDigestWith(&NotifyConfig{DingEnabled: true}, "text", okDing, badMail)
	if !delivered || len(errs) != 0 {
		t.Errorf("单渠道成功 delivered=%v errs=%v, want true/0", delivered, errs)
	}

	a := newTestApp(t)
	newer := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	older := newer.AddDate(0, 0, -7)
	if err := a.saveNotifyConfig(&NotifyConfig{Template: defaultNotifyTemplate}); err != nil {
		t.Fatal(err)
	}
	if err := a.markDigestDelivered(newer); err != nil {
		t.Fatal(err)
	}
	if err := a.markDigestDelivered(older); err != nil {
		t.Fatal(err)
	}
	got, _ := a.loadNotifyConfig()
	if got.DigestLastDeliveredAt == nil || !got.DigestLastDeliveredAt.Equal(newer) {
		t.Errorf("送达时间倒退了：%v, want %v", got.DigestLastDeliveredAt, newer)
	}
}
