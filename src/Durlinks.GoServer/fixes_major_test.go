package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// M-011: notify webhooks may only point to the public internet; loopback / private /
// link-local / ULA addresses are all rejected.
func TestValidatePublicHTTPURLRejectsInternalTargets(t *testing.T) {
	for _, raw := range []string{
		"http://8.8.8.8/hook",
		"https://127.0.0.1/hook",
		"https://localhost/hook",
		"https://192.168.1.10/hook",
		"https://10.0.0.1/hook",
		"https://169.254.169.254/latest/meta-data/",
		"https://[::1]/hook",
		"https://[fd00::1]/hook",
		"ftp://8.8.8.8/hook",
	} {
		if _, err := validatePublicHTTPURL(raw); err == nil {
			t.Errorf("%s 应被拒绝，实际通过", raw)
		}
	}
	if got, err := validatePublicHTTPURL("https://8.8.8.8/hook"); err != nil || got != "https://8.8.8.8/hook" {
		t.Fatalf("公网 https 地址应通过，got=%q err=%v", got, err)
	}

	// Block it when saving the notify config, not only when the test notification exposes the error.
	a := newTestApp(t)
	body := `{"dingEnabled":true,"dingWebhook":"http://127.0.0.1:8080/hook"}`
	req := httptest.NewRequest("PUT", "/api/admin/notify", strings.NewReader(body))
	rec := httptest.NewRecorder()
	a.handleSaveNotifyConfig(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("私网 webhook 应返回 400，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// M-011 follow-up: an https entry must not downgrade to http via a 302 and send the signing secret in cleartext.
func TestSafePublicHTTPRedirectRejectsDowngradeAndPrivate(t *testing.T) {
	parse := func(raw string) *url.URL {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	cases := []string{
		"http://8.8.8.8/hook",
		"https://127.0.0.1/hook",
		"https://169.254.169.254/hook",
	}
	for _, raw := range cases {
		req := &http.Request{URL: parse(raw)}
		if err := safePublicHTTPRedirect(req, nil); err == nil {
			t.Errorf("重定向到 %s 应被拒绝", raw)
		}
	}
	req := &http.Request{URL: parse("https://8.8.8.8/hook")}
	if err := safePublicHTTPRedirect(req, nil); err != nil {
		t.Fatalf("公网 https 重定向应通过: %v", err)
	}
}

func TestSendDingRejectsPrivateWebhook(t *testing.T) {
	for _, hook := range []string{"http://127.0.0.1:8080/hook", "https://10.1.2.3/hook"} {
		err := sendDing(&NotifyConfig{DingWebhook: hook}, "test")
		if err == nil || !strings.Contains(err.Error(), "被拒绝") {
			t.Fatalf("私网 webhook %s 应在发出请求前被拒绝，实际 err=%v", hook, err)
		}
	}
}

// M-001: the initial password is only written to a 0600 file; the log keeps just a path hint.
func TestInitialPasswordWrittenToFile(t *testing.T) {
	a := newTestApp(t)
	const pwd = "initial-password-for-test"
	p := a.db.writeInitialPassword(pwd)
	if p == "" {
		t.Fatal("初始口令文件路径为空")
	}
	body, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("读取初始口令文件失败: %v", err)
	}
	if !strings.Contains(string(body), pwd) {
		t.Fatal("初始口令文件里没有口令")
	}
	// On Unix mode bits are the actual protection; on Windows restrictPrivatePath writes
	// an NTFS DACL instead, so 0600 would be meaningless there.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("初始口令文件权限为 %o，期望 600", perm)
		}
	}
}

// M-012: logout must bump TokenVersion+1 in the DB and clear the same-named cookie.
func TestLogoutRevokesTokenAndClearsCookie(t *testing.T) {
	a := newTestApp(t)
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Users"
		("Username","PasswordHash","Role","MfaEnabled","TokenVersion","CreatedAt")
		VALUES (?,?,?,?,?,?)`),
		"logout-user", HashPassword("long-enough-123"), int(RoleAdmin),
		a.db.BoolValue(false), 4, a.db.now())
	if err != nil {
		t.Fatal(err)
	}
	logoutID, _ := res.LastInsertId()

	req := httptest.NewRequest("POST", "/api/auth/logout", nil)
	req = req.WithContext(context.WithValue(req.Context(), claimsKey,
		&JWTClaims{NameID: strconv.FormatInt(logoutID, 10), UniqueName: "logout-user", TokenVersion: 4}))
	rec := httptest.NewRecorder()
	a.handleLogout(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("登出返回 %d（%s）", rec.Code, rec.Body.String())
	}
	var cleared bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == authCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("登出响应没有清除认证 cookie")
	}
	var version int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "TokenVersion" FROM "Users" WHERE "Username" = ?`), "logout-user").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 5 {
		t.Fatalf("登出后 TokenVersion=%d，期望 5（旧 Bearer 必须失效）", version)
	}
}

// M-012 follow-up: GET no longer clears the cookie, and the logout endpoint must not sit on the read-only port.
func TestGetConsoleLogoutIsRedirectOnly(t *testing.T) {
	a := &App{}
	rec := httptest.NewRecorder()
	a.handleConsoleLogout(rec, httptest.NewRequest("GET", "/console/logout", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/" {
		t.Fatalf("GET /console/logout 应只跳转，code=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("GET /console/logout 不应清除 cookie")
	}
}

func TestLogoutRouteOnlyOnAdminPort(t *testing.T) {
	a := &App{}
	pub := httptest.NewRecorder()
	a.apiRoutes(false).ServeHTTP(pub, httptest.NewRequest("POST", "/api/auth/logout", nil))
	if pub.Code != http.StatusNotFound {
		t.Fatalf("用户端不应暴露登出接口，实际 %d", pub.Code)
	}
	admin := httptest.NewRecorder()
	a.apiRoutes(true).ServeHTTP(admin, httptest.NewRequest("POST", "/api/auth/logout", nil))
	if admin.Code != http.StatusOK {
		t.Fatalf("管理端应注册登出接口，实际 %d", admin.Code)
	}
}

// M-002: proxy headers only take effect on trusted sources; the cookie Secure decision must not blindly trust X-Forwarded-Proto either.
func TestRealClientIPProxyTrustBoundary(t *testing.T) {
	cases := []struct {
		name    string
		behind  bool
		trusted []string
		remote  string
		realIP  string
		forward string
		want    string
	}{
		{"未开启反代", false, nil, "203.0.113.5:1234", "1.2.3.4", "", "203.0.113.5"},
		{"未知代理", true, nil, "203.0.113.5:1234", "1.2.3.4", "5.6.7.8", "203.0.113.5"},
		{"本地代理默认可信", true, nil, "127.0.0.1:1234", "1.2.3.4", "", "1.2.3.4"},
		{"显式网段可信", true, []string{"10.0.0.0/8"}, "10.1.2.3:1234", "", "5.6.7.8, 9.9.9.9", "5.6.7.8"},
	}
	for _, c := range cases {
		cfg := &Config{}
		cfg.Security.BehindProxy = c.behind
		cfg.Security.TrustedProxies = c.trusted
		a := &App{cfg: cfg}
		req := httptest.NewRequest("POST", "/api/submit", nil)
		req.RemoteAddr = c.remote
		if c.realIP != "" {
			req.Header.Set("X-Real-IP", c.realIP)
		}
		if c.forward != "" {
			req.Header.Set("X-Forwarded-For", c.forward)
		}
		if got := a.realClientIP(req); got != c.want {
			t.Errorf("%s: realClientIP=%q want %q", c.name, got, c.want)
		}
	}
}

func TestCookieSecureRequiresTrustedProxy(t *testing.T) {
	cfg := &Config{}
	cfg.Security.BehindProxy = true
	a := &App{cfg: cfg}
	req := httptest.NewRequest("POST", "/api/auth/logout", nil)
	req.RemoteAddr = net.JoinHostPort("203.0.113.9", "1234")
	req.Header.Set("X-Forwarded-Proto", "https")
	if a.cookieSecure(req) {
		t.Fatal("未知来源不能靠伪造 X-Forwarded-Proto 让 cookie 变 Secure")
	}
	cfg.Security.TrustedProxies = []string{"203.0.113.0/24"}
	if !a.cookieSecure(req) {
		t.Fatal("可信代理的 X-Forwarded-Proto 应被采纳")
	}
	cfg.Security.BehindProxy = false
	if a.cookieSecure(req) {
		t.Fatal("未开启 BehindProxy 时不应信任任何代理头")
	}
}

// M-003: multi-line URLs must be sanitized line by line; checking only the first colon of the whole string isn't enough.
func TestSanitizeMultilineURL(t *testing.T) {
	got, err := sanitizeMultilineURL("  https://a.example/x  \r\n\n http://b.example/y ")
	if err != nil || got != "https://a.example/x\nhttp://b.example/y" {
		t.Fatalf("合法多行 URL 消毒结果 got=%q err=%v", got, err)
	}
	for _, raw := range []string{
		"https://a.example\njavascript:alert(1)",
		"https://a.example\ndata:text/html,x",
		"java\tscript:alert(1)",
	} {
		if _, err := sanitizeMultilineURL(raw); err == nil {
			t.Errorf("%q 应被拒绝", raw)
		}
	}
}

// M-003: dirty links must be rejected wholesale at Excel import time, not left for the rendering side to guard against after persisting.
func TestImportRejectsUnsafeURLs(t *testing.T) {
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
	badMain := mk("https://ok.example\njavascript:alert(1)")
	imported, skipped, failed, _ := a.importParsedLinks([]*parsedLink{badMain}, *libID, ImportManual, nil, nil)
	if imported != 0 || skipped != 0 || failed != 1 {
		t.Fatalf("多行危险 URL: imported=%d skipped=%d failed=%d，期望 0/0/1", imported, skipped, failed)
	}

	badSub := mk("https://ok.example/sub")
	badSub.SubLinks = append(badSub.SubLinks, struct {
		URL   string
		Title *string
	}{URL: "data:text/html,<script>alert(1)</script>"})
	imported, skipped, failed, _ = a.importParsedLinks([]*parsedLink{badSub}, *libID, ImportManual, nil, nil)
	if imported != 0 || skipped != 0 || failed != 1 {
		t.Fatalf("危险附属链接: imported=%d skipped=%d failed=%d，期望 0/0/1", imported, skipped, failed)
	}
}

// M-003 follow-up: admin create / edit / JSON import all use the same line-by-line sanitization.
func TestCreateLinkRejectsUnsafeLineAndStoresAllSafeLines(t *testing.T) {
	a := newTestApp(t)
	bad := httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(
		`{"title":"t","url":"https://a.example\njavascript:alert(1)"}`))
	badRec := httptest.NewRecorder()
	a.handleCreateLink(badRec, bad)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("多行里的危险协议应返回 400，实际 %d（%s）", badRec.Code, badRec.Body.String())
	}

	good := httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(
		`{"title":"t","url":"https://a.example/1\nhttps://a.example/2"}`))
	goodRec := httptest.NewRecorder()
	a.handleCreateLink(goodRec, good)
	if goodRec.Code != http.StatusOK {
		t.Fatalf("合法多行 URL 应创建成功，实际 %d（%s）", goodRec.Code, goodRec.Body.String())
	}
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "LinkUrls"`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("应逐行写入 2 条 LinkUrls，实际 %d", n)
	}
}

func TestJSONImportStoresEveryRawTextLine(t *testing.T) {
	a := newTestApp(t)
	body, err := json.Marshal([]LinkInfoDto{{
		Title: "t", RawText: "https://a.example/1\nhttps://a.example/2",
	}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/admin/import/links", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	a.handleImportLinks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("JSON 导入返回 %d（%s）", rec.Code, rec.Body.String())
	}
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "LinkUrls"`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("RawText 多行应逐行入库，实际 LinkUrls=%d", n)
	}
}

func TestUpdateLinkRejectsUnsafeLine(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "t", URL: "https://example.com/old", LibraryID: libID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("PUT", "/api/admin/links/1", strings.NewReader(
		`{"url":"https://ok.example\njavascript:alert(1)"}`))
	req.SetPathValue("id", strconv.Itoa(id))
	rec := httptest.NewRecorder()
	a.handleUpdateLink(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("编辑时多行里的危险协议应返回 400，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// M-007: filters must likewise treat % / _ as literals, beyond the unit assertions on escapeLike.
func TestQueryLinksEscapesGroupWildcard(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "a%b",
		Title: "t", URL: "https://example.com/group", LibraryID: libID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		group string
		want  int
	}{
		{"a%b", 1},
		{"a", 0},
		{"%", 0},
	} {
		_, total, _, _, err := a.db.queryLinksClamped(LinkQuery{Group: tc.group}, false, 20)
		if err != nil {
			t.Fatalf("筛选 %q 失败: %v", tc.group, err)
		}
		if total != tc.want {
			t.Errorf("筛选分组 %q 命中 %d 条，期望 %d", tc.group, total, tc.want)
		}
	}
}

// M-007: % / _ in category names are literal atoms, never LIKE wildcards.
// Usage counting splits multi-value fields in Go, so wildcard characters in
// a name cannot match other atoms.
func TestCategoryLinkCountsMultiValueAtoms(t *testing.T) {
	if got := escapeLike(`a\%_b`); got != `a\\\%\_b` {
		t.Fatalf("escapeLike = %q", got)
	}
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	platform := "win,a%b_c,linux"
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "t", URL: "https://example.com/wildcard", Platform: &platform, LibraryID: libID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"a%b_c", true},
		{"a", false},
		{"b_c", false},
		{"win", true},
		{"%", false},
		{"_", false},
	} {
		counts, err := a.categoryLinkCounts("platform")
		if err != nil {
			t.Fatalf("统计平台用量失败: %v", err)
		}
		if got := categoryUsageCount(counts, tc.name) > 0; got != tc.want {
			t.Errorf("platform %q in use = %v, want %v (counts %v)", tc.name, got, tc.want, counts)
		}
	}
}

// M-008: when copying links, child-table write failures must roll back, not be silently swallowed.
func TestCopyChildrenPropagatesTagInsertError(t *testing.T) {
	a := newTestApp(t)
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DROP TABLE "LinkTags"`); err != nil {
		t.Fatalf("准备故障场景失败: %v", err)
	}
	if err := copyChildren(tx, 1, 2, a); err == nil {
		t.Fatal("LinkTags 写入失败时 copyChildren 应返回错误")
	}
}

// M-006: single-entry review and batch status recalculation must complete within the same transaction.
func TestReviewSubmissionSyncsBatchStatus(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Submissions"
		("Ip","UserAgent","LibraryId","ItemCount","Status","Content","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"8.8.8.8", "", *libID, 1, BatchPending, "", a.db.now())
	if err != nil {
		t.Fatal(err)
	}
	sid64, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	sid := int(sid64)

	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	linkID, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: "t",
		URL: "https://example.com/single", LibraryID: libID, IsHidden: true,
		SubmissionState: SubmissionPending, SubmissionID: &sid,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/api/admin/submissions/1/approve", nil)
	req.SetPathValue("id", strconv.Itoa(linkID))
	rec := httptest.NewRecorder()
	a.reviewSubmission(rec, req, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("单条审核返回 %d（%s）", rec.Code, rec.Body.String())
	}

	var state, status int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "SubmissionState" FROM "Links" WHERE "Id" = ?`), linkID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != SubmissionApproved {
		t.Fatalf("条目状态=%d，期望已通过", state)
	}
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Status" FROM "Submissions" WHERE "Id" = ?`), sid).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != BatchApproved {
		t.Fatalf("批次状态=%d，期望已通过（单条审核没同步批次）", status)
	}
}

// M-004: the Postgres per-IP transaction lock key must be stable; SQLite-side counting must use the same tx.
func TestAdvisoryLockKeyAndTransactionalCount(t *testing.T) {
	if advisoryLockKey("1.2.3.4") != advisoryLockKey("1.2.3.4") {
		t.Fatal("同一 IP 的 advisory lock key 必须稳定")
	}
	if advisoryLockKey("1.2.3.4") == advisoryLockKey("5.6.7.8") {
		t.Fatal("不同 IP 不应落到同一把锁")
	}

	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	for _, tc := range []struct {
		ip string
		at any
	}{
		{"9.9.9.9", a.db.now()},
		{"9.9.9.9", time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339Nano)},
	} {
		if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Submissions"
			("Ip","UserAgent","LibraryId","ItemCount","Status","Content","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
			tc.ip, "", *libID, 1, BatchPending, "", tc.at); err != nil {
			t.Fatal(err)
		}
	}
	n, err := a.countRecentBatchesQ(a.db.sql, "9.9.9.9", time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("最近一小时批次数=%d，期望 1", n)
	}
}

// M-010: the probe sends different auth headers per protocol; real calls must likewise build
// the URL per protocol, construct the request body, and parse the output.
func TestNormalizeProtocolAndEndpointHelpers(t *testing.T) {
	for in, want := range map[string]string{
		"":                 "openai",
		"claude":           "anthropic",
		"ANTHROPIC":        "anthropic",
		"google":           "gemini",
		"responses":        "openai_responses",
		"OpenAI-Responses": "openai_responses",
	} {
		if got := normalizeProtocol(in); got != want {
			t.Errorf("normalizeProtocol(%q)=%q want %q", in, got, want)
		}
	}
	if got := anthropicMessagesURL("https://api.anthropic.com/v1"); got != "https://api.anthropic.com/v1/messages" {
		t.Errorf("anthropicMessagesURL=%q", got)
	}
	if got := geminiGenerateURL("https://generativelanguage.googleapis.com/v1beta", "gemini-2.0-flash"); got != "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.0-flash:generateContent" {
		t.Errorf("geminiGenerateURL=%q", got)
	}
	if got := responsesURL("https://api.openai.com/v1"); got != "https://api.openai.com/v1/responses" {
		t.Errorf("responsesURL=%q", got)
	}
	if got := chatURL("https://api.openai.com/v1"); got != "https://api.openai.com/v1/chat/completions" {
		t.Errorf("chatURL=%q", got)
	}
}

func TestExtractChatTextByProtocol(t *testing.T) {
	cases := []struct {
		protocol string
		payload  string
		want     string
	}{
		{"openai", `{"choices":[{"message":{"content":"from-chat"}}]}`, "from-chat"},
		{"anthropic", `{"content":[{"type":"text","text":"from-anthropic"}]}`, "from-anthropic"},
		{"gemini", `{"candidates":[{"content":{"parts":[{"text":"from-gemini"}]}}]}`, "from-gemini"},
		{"openai_responses", `{"output":[{"content":[{"type":"output_text","text":"from-responses"}]}]}`, "from-responses"},
	}
	for _, c := range cases {
		got, err := extractChatText([]byte(c.payload), c.protocol)
		if err != nil || got != c.want {
			t.Errorf("%s: got=%q err=%v want %q", c.protocol, got, err, c.want)
		}
	}
	if _, err := extractChatText([]byte(`{"error":{"message":"quota exceeded"}}`), "openai"); err == nil {
		t.Fatal("模型返回 error 字段时应报错")
	}
}

// M-010 end-to-end: the probe must build /v1/models and /v1beta/models per protocol, not just align auth headers.
func TestProbeLLMUsesProtocolModelURL(t *testing.T) {
	cases := []struct {
		protocol   string
		suffix     string
		wantPath   string
		header     string
		wantHeader string
	}{
		{"anthropic", "", "/v1/models", "x-api-key", "probe-key"},
		{"gemini", "", "/v1beta/models", "x-goog-api-key", "probe-key"},
		{"openai-responses", "/v1", "/v1/models", "Authorization", "Bearer probe-key"},
	}
	for _, c := range cases {
		var gotPath, gotHeader string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotHeader = r.Header.Get(c.header)
			_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
		}))
		res := (&App{}).probeLLM(t.Context(), srv.URL+c.suffix, "probe-key", c.protocol)
		srv.Close()
		if !res.Ok || len(res.Models) != 1 || res.Models[0] != "m1" {
			t.Errorf("%s: probe 失败: %+v", c.protocol, res)
			continue
		}
		if gotPath != c.wantPath {
			t.Errorf("%s: probe path=%q want %q", c.protocol, gotPath, c.wantPath)
		}
		if gotHeader != c.wantHeader {
			t.Errorf("%s: probe %s=%q want %q", c.protocol, c.header, gotHeader, c.wantHeader)
		}
	}
}

func TestCallChatUsesProtocolRequests(t *testing.T) {
	cases := []struct {
		protocol   string
		suffix     string
		wantPath   string
		header     string
		wantHeader string
		bodyKey    string
		extraHead  string
		wantExtra  string
		response   string
		wantText   string
	}{
		{"openai", "/v1", "/v1/chat/completions", "Authorization", "Bearer k", "response_format", "", "",
			`{"choices":[{"message":{"content":"chat-ok"}}]}`, "chat-ok"},
		{"anthropic", "", "/v1/messages", "x-api-key", "k", "max_tokens", "anthropic-version", "2023-06-01",
			`{"content":[{"type":"text","text":"anthropic-ok"}]}`, "anthropic-ok"},
		{"gemini", "", "/v1beta/models/m:generateContent", "x-goog-api-key", "k", "generationConfig", "", "",
			`{"candidates":[{"content":{"parts":[{"text":"gemini-ok"}]}}]}`, "gemini-ok"},
		{"openai-responses", "/v1", "/v1/responses", "Authorization", "Bearer k", "max_output_tokens", "", "",
			`{"output":[{"content":[{"type":"output_text","text":"responses-ok"}]}]}`, "responses-ok"},
	}
	for _, c := range cases {
		var gotPath, gotHeader, gotBody, gotExtra string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotHeader = r.Header.Get(c.header)
			if c.extraHead != "" {
				gotExtra = r.Header.Get(c.extraHead)
			}
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			_, _ = w.Write([]byte(c.response))
		}))
		a := &App{cfg: &Config{}}
		a.cfg.BatchEnrich.MinIntervalMs = 1
		text, err := a.callChat(t.Context(), &LlmConfig{
			Protocol: c.protocol, ApiEndpoint: srv.URL + c.suffix,
			ApiKey: "k", Model: "m", IsConfigured: true,
		}, "system", "user", 20)
		srv.Close()
		if err != nil || text != c.wantText {
			t.Errorf("%s: callChat text=%q err=%v want %q", c.protocol, text, err, c.wantText)
			continue
		}
		if gotPath != c.wantPath {
			t.Errorf("%s: callChat path=%q want %q", c.protocol, gotPath, c.wantPath)
		}
		if gotHeader != c.wantHeader {
			t.Errorf("%s: callChat %s=%q want %q", c.protocol, c.header, gotHeader, c.wantHeader)
		}
		if c.extraHead != "" && gotExtra != c.wantExtra {
			t.Errorf("%s: callChat %s=%q want %q", c.protocol, c.extraHead, gotExtra, c.wantExtra)
		}
		if !strings.Contains(gotBody, c.bodyKey) {
			t.Errorf("%s: callChat body 缺少 %q: %s", c.protocol, c.bodyKey, gotBody)
		}
	}
}
