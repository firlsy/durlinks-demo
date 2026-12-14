package main

import (
	"encoding/base64"
	"encoding/json"
	"math/bits"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// newTestApp spins up a temporary SQLite database, cleaned up automatically when done.
func newTestApp(t *testing.T) *App {
	t.Helper()
	cfg := &Config{}
	cfg.Database.Provider = "sqlite"
	cfg.Database.Path = "test.db"
	cfg.BatchEnrich.MinIntervalMs = 100
	db, err := OpenDB(cfg, t.TempDir())
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Init(func(string, ...any) {}); err != nil {
		t.Fatalf("初始化测试库失败: %v", err)
	}
	return &App{db: db, cfg: cfg, llmProbeGuard: newQueryLimiter(time.Minute, 10)}
}

// Throttler: the first call must not wait (otherwise every request waits a full interval
// for nothing), and the immediately following second call must wait the full interval.
// Before the fix, lastAt was zero (year 1 AD), wait was always negative, and throttling did nothing.
func TestThrottleLLMActuallyThrottles(t *testing.T) {
	a := &App{cfg: &Config{}}
	a.cfg.BatchEnrich.MinIntervalMs = 80
	llmThrottle.lastAt = time.Time{} // Back to the "just started" state

	ctx := t.Context()
	start := time.Now()
	if err := a.throttleLLM(ctx); err != nil {
		t.Fatalf("首次调用不应报错: %v", err)
	}
	if d := time.Since(start); d > 40*time.Millisecond {
		t.Fatalf("首次调用不该等待，实际等了 %v", d)
	}

	start = time.Now()
	if err := a.throttleLLM(ctx); err != nil {
		t.Fatalf("第二次调用不应报错: %v", err)
	}
	if d := time.Since(start); d < 50*time.Millisecond {
		t.Fatalf("第二次调用应等约 80ms，实际只有 %v（节流没生效）", d)
	}
}

// After cancel, batch enrichment must be able to finish: before the fix, all workers
// exited, the producer got stuck on the unbuffered channel, close(jobs)/wg.Wait() never
// ran, and the status stayed "running" forever.
func TestRunBatchEnrichCancelFinishes(t *testing.T) {
	a := newTestApp(t)
	a.cfg.BatchEnrich.MinIntervalMs = 20

	// Get the library id before opening the transaction: SQLite has a single connection, and a transaction monopolizes it
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		if _, err := a.insertLink(tx, &Link{
			SortOrder: i, LinkType: "普通网址", GroupName: "未分类",
			Title: "t", URL: "https://example.com/" + itoa(i), LibraryID: libID,
		}); err != nil {
			t.Fatalf("插入测试链接失败: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// LLM unconfigured: each call fails quickly, letting the 40 items finish rapidly
	ctx, started := globalBatch.start("missing")
	if !started {
		globalBatch.update(func(s *BatchEnrichStatus) { s.Running = false })
		t.Skip("已存在运行中的补料任务")
	}
	go func() {
		time.Sleep(5 * time.Millisecond)
		globalBatch.requestCancel()
	}()
	done := make(chan struct{})
	go func() {
		a.runBatchEnrich(ctx, &LlmConfig{}, "missing", 40, 4, 0, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("取消后 runBatchEnrich 未返回：生产者/消费者死锁")
	}
	if s := globalBatch.snapshot(); s.Running {
		t.Fatalf("取消后状态仍为运行中: %+v", s)
	}
	globalBatch.update(func(s *BatchEnrichStatus) { s.Running = false })
}

// Clamp the page number before querying: an out-of-range page must land on the last page
// with data, not an empty list paired with "page N/N".
func TestQueryLinksClampedPage(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 45; i++ {
		if _, err := a.insertLink(tx, &Link{
			SortOrder: i, LinkType: "普通网址", GroupName: "未分类",
			Title: "t", URL: "https://example.com/" + itoa(i), LibraryID: libID,
		}); err != nil {
			t.Fatalf("插入测试链接失败: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	items, total, page, size, err := a.db.queryLinksClamped(
		LinkQuery{Page: 99, PageSize: 20}, false, adminMaxPageSize)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if total != 45 || page != 3 || size != 20 {
		t.Fatalf("total/page/size = %d/%d/%d，期望 45/3/20", total, page, size)
	}
	if len(items) != 5 {
		t.Fatalf("第 3 页应有 5 条，实际 %d 条（越界页码没被夹回）", len(items))
	}
}

// IP rules: CIDR must actually take effect, exact matches take priority, and when multiple rules match the denylist wins.
func TestIPRuleKindMatchesCIDR(t *testing.T) {
	a := newTestApp(t)
	for _, r := range []struct {
		ip   string
		kind int
	}{
		{"10.0.0.5", IPRuleWhite},
		{"192.168.1.0/24", IPRuleBlack},
		{"192.168.2.0/24", IPRuleWhite},
	} {
		if err := a.setIPRule(r.ip, r.kind, ""); err != nil {
			t.Fatalf("写入规则 %s 失败: %v", r.ip, err)
		}
	}

	cases := []struct {
		ip   string
		want int
	}{
		{"10.0.0.5", IPRuleWhite},     // Exact match
		{"192.168.1.77", IPRuleBlack}, // Falls inside the denylist range
		{"192.168.2.9", IPRuleWhite},  // Falls inside the allowlist range
		{"172.16.0.1", IPRuleNone},    // Matches neither
	}
	for _, c := range cases {
		got, _, err := a.ipRuleKind(c.ip)
		if err != nil {
			t.Fatalf("查询 %s 失败: %v", c.ip, err)
		}
		if got != c.want {
			t.Errorf("%s 规则 = %d，期望 %d", c.ip, got, c.want)
		}
	}
}

// The rate-limit map must shrink below the threshold when it exceeds its limit.
// Before the fix, each pass deleted only one key; a flood of IPs could blow up memory.
func TestQueryLimiterCleanupShrinks(t *testing.T) {
	q := newQueryLimiter(time.Minute, 10)
	now := time.Now()
	for i := 0; i < 25000; i++ {
		q.data["k"+itoa(i)] = &queryWindow{count: 1, firstAt: now}
	}
	q.allow("fresh")
	if n := len(q.data); n > 15001 {
		t.Fatalf("清理后仍有 %d 条，期望降到 15000 附近", n)
	}
}

// After the lock expires, counting must restart, otherwise a user who waits out the 5
// minutes and retries gets locked again for another 5 minutes immediately.
func TestLoginLimiterResetsAfterLockExpiry(t *testing.T) {
	l := newLoginLimiter()
	key := "1.2.3.4|admin"
	for i := 0; i < loginMaxFails; i++ {
		if blocked, _ := l.reserve(key); blocked {
			t.Fatalf("第 %d 次就被锁了", i+1)
		}
	}
	if blocked, _ := l.reserve(key); !blocked {
		t.Fatal("超过失败上限后应被锁定")
	}

	// Simulate an expired lock
	l.mu.Lock()
	l.data[key].lockedTo = time.Now().Add(-time.Second)
	l.data[key].firstAt = time.Now().Add(-6 * time.Minute)
	l.mu.Unlock()

	if blocked, _ := l.reserve(key); blocked {
		t.Fatal("锁定到期后不应再拦，应重新开始计数")
	}
	l.mu.Lock()
	count := l.data[key].count
	l.mu.Unlock()
	if count != 1 {
		t.Fatalf("锁定到期后计数应重置为 1，实际 %d", count)
	}
}

// A category name containing a comma breaks the "comma-wrapped" multi-value matching forever; it must be rejected.
func TestNormalizeCategoryNameRejectsComma(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"音乐", true},
		{"  音乐  ", true},
		{"音乐,电影", false},
		{"", false},
		{strings.Repeat("长", 201), false},
		{strings.Repeat("长", 200), true},
	}
	for _, c := range cases {
		in := c.in
		if _, ok := normalizeCategoryName(&in); ok != c.want {
			t.Errorf("normalizeCategoryName(%q) = %v，期望 %v", c.in, ok, c.want)
		}
	}
}

// Snapshot truncation must not split multi-byte characters in half.
func TestTruncateUTF8KeepsValidRunes(t *testing.T) {
	src := []byte(strings.Repeat("中文", 1000))
	for _, max := range []int{1, 2, 3, 5, 7, 10, 101, 1000} {
		got := truncateUTF8(src, max)
		if !utf8.Valid(got) {
			t.Fatalf("max=%d 截断后不是合法 UTF-8", max)
		}
		if len(got) > max {
			t.Fatalf("max=%d 截断后长度 %d 超限", max, len(got))
		}
	}
}

// The captcha must no longer write the answer as plaintext <text> into the SVG (otherwise a script regex can crack it).
func TestCaptchaHasNoPlainText(t *testing.T) {
	c := NewCaptchaStore()
	id, svg := c.Generate("")
	if id == "" {
		t.Fatal("验证码 id 为空")
	}
	if strings.Contains(svg, "<text") {
		t.Fatal("SVG 里仍有 <text> 节点，验证码明文可被脚本直接提取")
	}
	if !strings.Contains(svg, "<rect") {
		t.Fatal("SVG 里没有绘制任何字形")
	}
	code := c.store[id].code
	if !c.Verify(id, code) {
		t.Fatal("正确验证码应校验通过")
	}
	if c.Verify(id, code) {
		t.Fatal("验证码必须一次性消费")
	}
}

// Resolving the publish library inside a transaction must go through tx: SQLite has a
// single connection, and the transaction monopolizes it; a further d.sql query would wait
// for a connection it can never get, freezing the whole service.
// PUT /api/admin/links/{id} hit exactly this pitfall (editing a link always carries libraryId).
func TestResolveLibraryIDInsideTxDoesNotBlock(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	done := make(chan error, 1)
	go func() {
		_, qerr := a.db.resolveLibraryIDQ(tx, libID)
		done <- qerr
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("事务内查询失败: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("事务内查询被阻塞：SQLite 单连接死锁")
	}
}

// Every character in the charset must have a glyph: one missing glyph means the captcha
// draws one character less, and user input from the screen never verifies — effectively
// locking out login.
func TestCaptchaGlyphsCoverCharset(t *testing.T) {
	c := NewCaptchaStore()
	for _, ch := range c.chars {
		glyph, ok := captchaGlyphs[ch]
		if !ok {
			t.Fatalf("字符 %c 没有点阵字形", ch)
		}
		n := 0
		for _, row := range glyph {
			n += bits.OnesCount8(row)
		}
		if n < 8 || n > 24 {
			t.Errorf("字形 %c 亮点数 %d 不合理（可能画错）", ch, n)
		}
	}
}

// A semicolon-separated connection string must convert to a pgx-compatible URL:
// handing "Host=x;Port=5432;..." directly to pgx silently becomes localhost with an empty database name.
func TestNormalizePostgresDSN(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"分号形式", "Host=db;Port=5433;Database=durlinks;Username=u;Password=p@ss",
			"postgres://u:p%40ss@db:5433/durlinks"},
		{"带 sslmode", "Host=db;Database=d;Username=u;Password=p;SslMode=disable",
			"postgres://u:p@db:5432/d?sslmode=disable"},
		{"URL 形式原样", "postgres://u:p@db:5432/d", "postgres://u:p@db:5432/d"},
		{"空格分隔原样", "host=db port=5432 dbname=d", "host=db port=5432 dbname=d"},
		{"缺主机原样", "Database=d;Username=u", "Database=d;Username=u"},
	}
	for _, c := range cases {
		if got := normalizePostgresDSN(c.in); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
	// The generated string must actually be parseable by pgx into the correct host and database name
	cfg, err := pgx.ParseConfig(normalizePostgresDSN("Host=db;Port=5433;Database=durlinks;Username=u;Password=p"))
	if err != nil {
		t.Fatalf("转换后的连接串 pgx 解析失败: %v", err)
	}
	if cfg.Host != "db" || cfg.Port != 5433 || cfg.Database != "durlinks" || cfg.User != "u" {
		t.Fatalf("解析结果不对: host=%s port=%d db=%s user=%s", cfg.Host, cfg.Port, cfg.Database, cfg.User)
	}
}

// Security response headers must actually be sent, otherwise a public deployment is running naked (iframe embedding / MIME sniffing).
func TestSecurityHeaders(t *testing.T) {
	a := &App{}
	h := a.securityHeadersMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), "'self'")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))

	for k, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "no-referrer",
	} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("%s = %q，期望 %q", k, got, want)
		}
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "default-src 'self'") {
		t.Errorf("CSP 缺少关键指令: %q", csp)
	}
	// 列表要显示各站点自己的 favicon，img-src 必须允许外部图片，其余指令保持收紧
	if !strings.Contains(csp, "img-src 'self' data: https:") {
		t.Errorf("CSP 的 img-src 应允许外部站点图标: %q", csp)
	}
	// 公开站只连自己；管理端放宽 connect-src 是因为浏览器源检测 worker
	// 必须 fetch 任意链接 URL（见 TestBrowserClaimHappyPath 的试运行），
	// 其余指令与公开站一致。
	if !strings.Contains(csp, "connect-src 'self'") || strings.Contains(csp, "connect-src 'self' http:") {
		t.Errorf("公开站 CSP 的 connect-src 应为 'self': %q", csp)
	}
	admin := a.securityHeadersMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), "'self' http: https:")
	adminRec := httptest.NewRecorder()
	admin.ServeHTTP(adminRec, httptest.NewRequest("GET", "/", nil))
	adminCSP := adminRec.Header().Get("Content-Security-Policy")
	if !strings.Contains(adminCSP, "connect-src 'self' http: https:") {
		t.Errorf("管理端 CSP 的 connect-src 应允许 http:/https:（浏览器检测用）: %q", adminCSP)
	}
	if !strings.Contains(adminCSP, "script-src 'self' 'unsafe-inline'") || !strings.Contains(adminCSP, "form-action 'self'") {
		t.Errorf("管理端 CSP 不应放宽脚本/表单: %q", adminCSP)
	}
}

// Tag deletion is a two-step flow: the first attempt returns 409 with inUse; only with force=1 is the tag actually deleted (and associations removed).
func TestDeleteTagTwoStep(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	linkID, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "t", URL: "https://example.com/a", LibraryID: libID,
	})
	if err != nil {
		t.Fatalf("插入链接失败: %v", err)
	}
	if err := a.replaceTags(tx, linkID, []string{"在用标签"}); err != nil {
		t.Fatalf("写入标签失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	do := func(force bool) *httptest.ResponseRecorder {
		target := "/api/admin/categories/tag?name=" + url.QueryEscape("在用标签")
		if force {
			target += "&force=1"
		}
		req := httptest.NewRequest("DELETE", target, nil)
		req.SetPathValue("kind", "tag")
		rec := httptest.NewRecorder()
		a.handleDeleteCategory(rec, req)
		return rec
	}

	rec := do(false)
	if rec.Code != http.StatusConflict {
		t.Fatalf("第一次删除应返回 409，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		InUse   int    `json:"inUse"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if body.InUse != 1 {
		t.Fatalf("inUse = %d，期望 1", body.InUse)
	}
	if !a.categoryExists("tag", "在用标签") {
		t.Fatal("未带 force 时标签不应被删除")
	}

	rec2 := do(true)
	if rec2.Code != http.StatusNoContent {
		t.Fatalf("带 force 删除应返回 204，实际 %d（%s）", rec2.Code, rec2.Body.String())
	}
	if a.categoryExists("tag", "在用标签") {
		t.Fatal("带 force 后标签应已删除")
	}
	var links int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "LinkTags" WHERE "LinkId" = ?`), linkID).Scan(&links); err != nil {
		t.Fatal(err)
	}
	if links != 0 {
		t.Fatalf("标签关联应被清除，实际还剩 %d 条", links)
	}
}

// Batch tag deletion must skip tags still in use (so one misclick can't wipe tags from dozens of links).
func TestBatchDeleteTagsSkipsInUse(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	linkID, err := a.insertLink(tx, &Link{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "t", URL: "https://example.com/b", LibraryID: libID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.replaceTags(tx, linkID, []string{"在用"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Create an orphan tag as well
	if _, err := a.db.sql.Exec(`INSERT INTO "Tags" ("Name") VALUES ('闲置')`); err != nil {
		t.Fatal(err)
	}

	body := `{"names":["在用","闲置"]}`
	req := httptest.NewRequest("POST", "/api/admin/categories/tag/batch-delete", strings.NewReader(body))
	req.SetPathValue("kind", "tag")
	rec := httptest.NewRecorder()
	a.handleBatchDeleteCategories(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("批量删除返回 %d（%s）", rec.Code, rec.Body.String())
	}
	var res CategoryBatchDeleteResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Deleted) != 1 || res.Deleted[0] != "闲置" {
		t.Fatalf("应只删除闲置标签，实际 deleted=%v", res.Deleted)
	}
	if len(res.Skipped) != 1 || res.Skipped[0] != "在用" {
		t.Fatalf("在用标签应被跳过，实际 skipped=%v", res.Skipped)
	}
}

// Chunked soft delete: when the chunk size is smaller than the total, not a single entry may be missed.
func TestSoftDeleteInChunks(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for i := 0; i < 7; i++ {
		id, err := a.insertLink(tx, &Link{
			SortOrder: i, LinkType: "普通网址", GroupName: "未分类",
			Title: "t", URL: "https://example.com/c" + itoa(i), LibraryID: libID,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	n, err := a.softDeleteInChunks(ids, 3)
	if err != nil {
		t.Fatalf("分块删除失败: %v", err)
	}
	if n != 7 {
		t.Fatalf("应删除 7 条，实际 %d", n)
	}
	var left int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = ` + a.db.False()).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("仍有 %d 条未删除", left)
	}
	// Re-running must not double-count
	if n2, _ := a.softDeleteInChunks(ids, 2); n2 != 0 {
		t.Fatalf("重复删除应影响 0 条，实际 %d", n2)
	}
}

// The new format embeds the iteration count; the legacy format (salt:hash only) still verifies
// at the old strength and is flagged as needing an upgrade.
func legacyPasswordHash(password string) string {
	salt := []byte("legacy-salt-1234")
	sum := pbkdf2SHA256(password, salt, legacyIterations, pbkdf2KeyLen)
	return base64.StdEncoding.EncodeToString(salt) + ":" + base64.StdEncoding.EncodeToString(sum)
}

func TestVerifyPasswordFormats(t *testing.T) {
	const pwd = "correct horse battery staple"

	newHash := HashPassword(pwd)
	if ok, needs := VerifyPassword(pwd, newHash); !ok || needs {
		t.Fatalf("新格式校验应通过且无需升级: ok=%v needs=%v", ok, needs)
	}
	if ok, _ := VerifyPassword("wrong-password", newHash); ok {
		t.Fatal("错误口令校验不应通过")
	}

	oldHash := legacyPasswordHash(pwd)
	if ok, needs := VerifyPassword(pwd, oldHash); !ok || !needs {
		t.Fatalf("历史格式校验应通过并标记升级: ok=%v needs=%v", ok, needs)
	}
	if ok, _ := VerifyPassword("wrong-password", oldHash); ok {
		t.Fatal("历史格式下错误口令也不应通过")
	}
}

// After successful login verification, legacy hashes must be upgraded in place; TokenVersion
// must not change (otherwise the current session gets kicked offline).
func TestVerifyPasswordUpgradesLegacyHash(t *testing.T) {
	a := newTestApp(t)
	const pwd = "legacy-pass-123"
	oldHash := legacyPasswordHash(pwd)
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Users"
		("Username","PasswordHash","Role","MfaSecret","MfaEnabled","TokenVersion","CreatedAt")
		VALUES (?,?,?,?,?,?,?)`),
		"legacy-user", oldHash, int(RoleAdmin), nil, a.db.BoolValue(false), 7, a.db.now()); err != nil {
		t.Fatal(err)
	}
	u, err := a.findUserByUsername("legacy-user")
	if err != nil || u == nil {
		t.Fatalf("读取测试用户失败: %v", err)
	}
	if !a.verifyPassword(u, pwd) {
		t.Fatal("正确口令应通过校验")
	}
	if u.PasswordHash == oldHash {
		t.Fatal("内存中的哈希未被升级")
	}
	if strings.HasPrefix(u.PasswordHash, passwordAlgo+"$") == false {
		t.Fatalf("升级后不是新格式: %q", u.PasswordHash)
	}
	if ok, needs := VerifyPassword(pwd, u.PasswordHash); !ok || needs {
		t.Fatalf("升级后应校验通过且无需再次升级: ok=%v needs=%v", ok, needs)
	}

	var storedHash string
	var tokenVersion int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "PasswordHash","TokenVersion" FROM "Users" WHERE "Id" = ?`), u.ID).
		Scan(&storedHash, &tokenVersion); err != nil {
		t.Fatal(err)
	}
	if storedHash != u.PasswordHash {
		t.Fatal("升级后的哈希没有写回数据库")
	}
	if tokenVersion != 7 {
		t.Fatalf("升级口令哈希不应使已有 token 失效，TokenVersion=%d", tokenVersion)
	}

	// Wrong password must not trigger the upgrade
	if a.verifyPassword(u, "definitely-wrong") {
		t.Fatal("错误口令不应通过")
	}
	if u.PasswordHash != storedHash {
		t.Fatal("口令错误时不应改动哈希")
	}
}

// P1-1 (global review 2026-12-10): a legacy-hash account logging in once
// with a spaced password must not be locked out by the upgrade — the
// upgraded hash must be of the TRIMMED password, so the unspaced password
// still verifies afterwards.
func TestVerifyPasswordUpgradeTrimsSpacedPassword(t *testing.T) {
	a := newTestApp(t)
	const pwd = "legacy-pass-123"
	oldHash := legacyPasswordHash(pwd)
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Users"
		("Username","PasswordHash","Role","MfaSecret","MfaEnabled","TokenVersion","CreatedAt")
		VALUES (?,?,?,?,?,?,?)`),
		"legacy-user-spaced", oldHash, int(RoleAdmin), nil, a.db.BoolValue(false), 7, a.db.now()); err != nil {
		t.Fatal(err)
	}
	u, err := a.findUserByUsername("legacy-user-spaced")
	if err != nil || u == nil {
		t.Fatalf("读取测试用户失败: %v", err)
	}
	// Login with surrounding spaces (pasted password): verification trims,
	// so this passes and triggers the upgrade.
	if !a.verifyPassword(u, "  "+pwd+" ") {
		t.Fatal("带空格的正确口令应通过校验")
	}
	if u.PasswordHash == oldHash {
		t.Fatal("内存中的哈希未被升级")
	}
	// The unspaced password must still verify — before the fix, the upgrade
	// stored a hash of the spaced password and every later login failed.
	// (VerifyPassword itself does not trim; the trim lives in verifyPassword
	// and the login path, so re-check through the method, like a real login.)
	u2, err := a.findUserByUsername("legacy-user-spaced")
	if err != nil || u2 == nil {
		t.Fatalf("重读测试用户失败: %v", err)
	}
	if !a.verifyPassword(u2, pwd) {
		t.Fatal("升级后不带空格的口令仍应通过校验")
	}
	if !a.verifyPassword(u2, "  "+pwd+" ") {
		t.Fatal("升级后带空格的口令也应通过校验（验证侧 trim）")
	}
}
