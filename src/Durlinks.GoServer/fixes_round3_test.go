package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"
)

// Wrong captcha used to consume the account's password-failure quota before reserve():
// a script could lock an account with 11 wrong-captcha requests against a username, well
// below the IP-level overall rate limit.
func TestBadCaptchaCannotLockAccount(t *testing.T) {
	a := newTestApp(t)
	a.loginGuard = newLoginLimiter()
	a.loginIPGuard = newQueryLimiter(time.Hour, 1000)
	a.captchaGuard = newQueryLimiter(time.Hour, 1000)
	a.mfaGuard = newQueryLimiter(time.Hour, 1000)
	a.captcha = NewCaptchaStore()

	var last *http.Request
	for i := 0; i < 12; i++ {
		body := `{"username":"admin","password":"whatever","captchaId":"nope","captchaCode":"ZZZZ"}`
		req := httptest.NewRequest("POST", "/api/auth/login", strings.NewReader(body))
		last = req
		rec := httptest.NewRecorder()
		a.handleLogin(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("第 %d 次错验证码返回 %d，期望 400（%s）", i+1, rec.Code, rec.Body.String())
		}
	}
	key := clientIP(last) + "|admin"
	if blocked, _ := a.loginGuard.blocked(key); blocked {
		t.Fatal("错验证码不应占用账号的密码失败额度")
	}
}

// Duplicate URLs within the same batch are skipped; seen only takes effect after the whole batch commits.
// Before the fix, seen was written when entering pending; a SAVEPOINT rollback or Commit failure
// made later same-URL rows all look "already in the repository", showing the user
// "0 imported, N skipped" while losing all data.
func TestImportSeenAfterCommitAndBatchDedupe(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	mk := func(u string) *parsedLink {
		return &parsedLink{
			SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
			Title: "t", URL: u,
		}
	}
	links := []*parsedLink{
		mk("https://example.com/dup"),
		mk("https://example.com/dup"),
		mk("https://example.com/second"),
	}
	imported, skipped, failed := a.importParsedLinks(links, *libID, ImportManual, nil, nil)
	if imported != 2 || skipped != 1 || failed != 0 {
		t.Fatalf("首次导入 imported=%d skipped=%d failed=%d，期望 2/1/0", imported, skipped, failed)
	}
	imported2, skipped2, failed2 := a.importParsedLinks(links, *libID, ImportManual, nil, nil)
	if imported2 != 0 || skipped2 != 3 || failed2 != 0 {
		t.Fatalf("重复导入 imported=%d skipped=%d failed=%d，期望 0/3/0（提交成功后才登记 seen）", imported2, skipped2, failed2)
	}
}

// Exact match beats CIDR; at the same level, denylist wins; same level and same kind takes the longest prefix.
func TestCIDRRulePrecedence(t *testing.T) {
	rules := []SubmitIpRule{
		{IP: "10.0.0.0/8", Kind: IPRuleBlack, Note: "black-net"},
		{IP: "10.1.2.3", Kind: IPRuleWhite, Note: "white-exact"},
	}
	if kind, note := matchIPRules("10.1.2.3", rules); kind != IPRuleWhite || note != "white-exact" {
		t.Fatalf("精确条目应优先于网段，得到 kind=%d note=%q", kind, note)
	}
	rules = []SubmitIpRule{
		{IP: "10.0.0.0/8", Kind: IPRuleBlack, Note: "black-net"},
		{IP: "10.1.0.0/16", Kind: IPRuleWhite, Note: "white-net"},
	}
	if kind, note := matchIPRules("10.1.2.3", rules); kind != IPRuleBlack || note != "black-net" {
		t.Fatalf("同级黑名单应优先，得到 kind=%d note=%q", kind, note)
	}
	rules = []SubmitIpRule{
		{IP: "10.0.0.0/8", Kind: IPRuleWhite, Note: "short"},
		{IP: "10.1.0.0/16", Kind: IPRuleWhite, Note: "long"},
	}
	if kind, note := matchIPRules("10.1.2.3", rules); kind != IPRuleWhite || note != "long" {
		t.Fatalf("同级同色应取最长前缀，得到 kind=%d note=%q", kind, note)
	}
}

// IP ranking used to join rules only by exact equality, making CIDR allowlist entries invisible in the ranking.
func TestListIPStatsMarksCIDR(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	_, err = a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Submissions"
		("Ip","UserAgent","LibraryId","ItemCount","Status","Content","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"10.2.3.4", "", *libID, 1, BatchPending, "", a.db.now())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.setIPRule("10.2.0.0/16", IPRuleWhite, "office"); err != nil {
		t.Fatal(err)
	}
	stats, err := a.listIPStats(true, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 1 || stats[0].IP != "10.2.3.4" || stats[0].Kind != IPRuleWhite || stats[0].Note != "office" {
		t.Fatalf("CIDR 白名单应在排行里显示: %+v", stats)
	}
}

// Export packages must share the import template's structure: 14 columns including "附属链接",
// otherwise sub-link data is lost on a round trip.
func TestBuildLinksXLSXIncludesSubLinks(t *testing.T) {
	a := newTestApp(t)
	items := []LinkDto{{
		SortOrder: 1, Title: "t", URL: "https://example.com",
		SubLinks:  []SubLinkDto{{URL: "https://sub.example"}},
		CreatedAt: "2026-01-02T03:04:05.000Z",
	}}
	blob, err := a.buildLinksXLSX(items)
	if err != nil {
		t.Fatal(err)
	}
	f, err := excelize.OpenReader(bytes.NewReader(blob))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := f.GetRows("链接")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || len(rows[0]) != 14 {
		t.Fatalf("导出应为表头+1 行、14 列，实际 %d 行 × %d 列", len(rows), len(rows[0]))
	}
	if rows[0][5] != "附属链接" || rows[1][5] != "https://sub.example" {
		t.Fatalf("附属链接列不对: header=%q value=%q", rows[0][5], rows[1][5])
	}

	// Re-importing exported UTC times must not shift by 8 hours
	got := parseExcelTime(rows[1][13])
	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("添加时间往返后变成 %v，期望 %v", got, want)
	}
}

// The iteration count comes from the database; an abnormally large value would max out CPU on a single login.
func TestVerifyPasswordRejectsHugeIterations(t *testing.T) {
	huge := fmt.Sprintf("%s$%d$YWJj$YWJj", passwordAlgo, pbkdf2MaxIterations+1)
	if ok, _ := VerifyPassword("anything", huge); ok {
		t.Fatal("超过上限的迭代次数应直接判为无效哈希")
	}
	const pwd = "still-works-123"
	if ok, _ := VerifyPassword(pwd, HashPassword(pwd)); !ok {
		t.Fatal("正常哈希仍应校验通过")
	}
}

// Admin-created accounts can't have 1-character passwords either: the threshold must match "change password".
func TestCreateUserRejectsShortPassword(t *testing.T) {
	a := newTestApp(t)
	do := func(pwd string) int {
		body := fmt.Sprintf(`{"username":"tester","password":%q}`, pwd)
		req := httptest.NewRequest("POST", "/api/admin/users", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin"}))
		rec := httptest.NewRecorder()
		a.handleCreateUser(rec, req)
		return rec.Code
	}
	if code := do("1"); code != http.StatusBadRequest {
		t.Fatalf("1 位密码应返回 400，实际 %d", code)
	}
	if code := do("long-enough-123"); code != http.StatusOK {
		t.Fatalf("合法密码应返回 200，实际 %d", code)
	}
}

// Review and status recalculation share one transaction; the list preview comes from a single subquery instead of N+1.
func TestBatchDecisionSyncsStatusAndPreview(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Submissions"
		("Ip","UserAgent","LibraryId","ItemCount","Status","Content","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"1.2.3.4", "", *libID, 1, BatchPending, "", a.db.now())
	if err != nil {
		t.Fatal(err)
	}
	sid64, _ := res.LastInsertId()
	sid := int(sid64)

	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: "预览标题",
		URL: "https://example.com/preview", LibraryID: libID,
		SubmissionID: &sid, SubmissionState: SubmissionPending,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	items, total, err := a.querySubmissionBatches(-1, 1, 20)
	if err != nil || total != 1 || len(items) != 1 || items[0].Preview != "预览标题" {
		t.Fatalf("预览应随列表一次返回: total=%d items=%+v err=%v", total, items, err)
	}

	req := httptest.NewRequest("POST", fmt.Sprintf("/api/admin/submissions/batches/%d/approve", sid), nil)
	req.SetPathValue("id", strconv.Itoa(sid))
	rec := httptest.NewRecorder()
	a.handleAdminBatchDecision(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("审核返回 %d（%s）", rec.Code, rec.Body.String())
	}
	var status int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Status" FROM "Submissions" WHERE "Id" = ?`), sid).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != BatchApproved {
		t.Fatalf("审核后批次状态应同步为已通过，实际 %d", status)
	}
}

// When concurrent writes hit the same IP / same config row, check-then-insert hits the unique constraint; upsert doesn't.
func TestUpsertIPRuleAndNotifyConfig(t *testing.T) {
	a := newTestApp(t)
	for i := 0; i < 2; i++ {
		if err := a.setIPRule("1.2.3.4", IPRuleWhite, "note"+strconv.Itoa(i)); err != nil {
			t.Fatalf("第 %d 次写 IP 规则失败: %v", i+1, err)
		}
	}
	var n int
	var note string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*), MAX("Note") FROM "SubmitIpRules" WHERE "Ip" = ?`), "1.2.3.4").Scan(&n, &note); err != nil {
		t.Fatal(err)
	}
	if n != 1 || note != "note1" {
		t.Fatalf("upsert 后应只有一条且为最新备注，得到 n=%d note=%q", n, note)
	}

	for i := 0; i < 2; i++ {
		cfg := &NotifyConfig{
			DingEnabled: true, DingWebhook: "https://example.com/hook" + strconv.Itoa(i),
			Template: defaultNotifyTemplate,
		}
		if err := a.saveNotifyConfig(cfg); err != nil {
			t.Fatalf("第 %d 次保存通知配置失败: %v", i+1, err)
		}
	}
	var hook string
	if err := a.db.sql.QueryRow(`SELECT "DingWebhook" FROM "NotifyConfigs" WHERE "Id" = 1`).Scan(&hook); err != nil {
		t.Fatal(err)
	}
	if hook != "https://example.com/hook1" {
		t.Fatalf("通知配置应更新为最后一次写入，实际 %q", hook)
	}
}
