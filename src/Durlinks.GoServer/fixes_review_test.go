package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ---------- Blocker 1: stored LLM keys must not follow a changed endpoint ----------

func insertTestLlmConfig(t *testing.T, a *App, endpoint, key string) int {
	t.Helper()
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "LlmConfigs"
		("Name","Protocol","RetryPolicy","MaxRetries","RetryOn","ApiEndpoint","ApiKey","Model","ModelsJson","IsConfigured","IsDefault","UpdatedAt")
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`),
		"test", "openai", "default", 2, "empty,rate_limit,server,timeout,network",
		endpoint, key, "m", "", a.db.BoolValue(true), a.db.BoolValue(true), a.db.now())
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return int(id)
}

func TestResolveProbeKeyOnlyUsesStoredKeyOnOriginalHost(t *testing.T) {
	a := newTestApp(t)
	id := insertTestLlmConfig(t, a, "https://api.good.example/v1", "sk-stored-secret")

	// A masked key means "keep the stored one"; pointing at another host must fail.
	if _, err := a.resolveProbeKey(LlmConfigDto{ID: id, ApiEndpoint: "https://evil.example/v1", ApiKey: "********"}); err == nil {
		t.Fatal("把已保存的密钥发往新域名必须被拒绝")
	}
	// Same host, different path: still the same server, allowed.
	key, err := a.resolveProbeKey(LlmConfigDto{ID: id, ApiEndpoint: "https://api.good.example/v1/other", ApiKey: "********"})
	if err != nil || key != "sk-stored-secret" {
		t.Fatalf("同主机应复用已保存密钥，key=%q err=%v", key, err)
	}
	// A scheme downgrade is a different trust boundary.
	if _, err := a.resolveProbeKey(LlmConfigDto{ID: id, ApiEndpoint: "http://api.good.example/v1"}); err == nil {
		t.Fatal("https→http 降级时不得复用已保存密钥")
	}
	// An explicitly typed key may go to any endpoint (the admin supplied it for this call).
	if key, err := a.resolveProbeKey(LlmConfigDto{ID: id, ApiEndpoint: "https://evil.example/v1", ApiKey: "typed-here-key"}); err != nil || key != "typed-here-key" {
		t.Fatalf("显式填写的密钥应直接使用，key=%q err=%v", key, err)
	}
	// No id: the default config's key follows the same host-binding rule.
	if _, err := a.resolveProbeKey(LlmConfigDto{ApiEndpoint: "https://evil.example/v1"}); err == nil {
		t.Fatal("默认配置的密钥同样不能发往新域名")
	}
	if key, err := a.resolveProbeKey(LlmConfigDto{ApiEndpoint: "https://api.good.example/v1"}); err != nil || key != "sk-stored-secret" {
		t.Fatalf("默认配置原地址应返回其密钥，key=%q err=%v", key, err)
	}
	// Legacy scheme-less endpoints must compare consistently instead of blocking save.
	legacyID := insertTestLlmConfig(t, a, "localhost:11434/v1", "legacy-key")
	if key, err := a.resolveProbeKey(LlmConfigDto{ID: legacyID, ApiEndpoint: "http://localhost:11434/v1"}); err != nil || key != "legacy-key" {
		t.Fatalf("无 scheme 的旧配置应按 http 比较，key=%q err=%v", key, err)
	}
}

func TestSaveLlmConfigRejectsEndpointChangeWithoutNewKey(t *testing.T) {
	a := newTestApp(t)
	id := insertTestLlmConfig(t, a, "https://api.good.example/v1", "sk-stored-secret")
	do := func(endpoint, apiKey string) int {
		t.Helper()
		body := fmt.Sprintf(`{"id":%d,"name":"test","protocol":"openai","apiEndpoint":%q,"apiKey":%q,"model":"m","models":["m"]}`,
			id, endpoint, apiKey)
		req := httptest.NewRequest("POST", "/api/admin/llm/configs", strings.NewReader(body))
		rec := httptest.NewRecorder()
		a.handleSaveLlmConfig(rec, req)
		return rec.Code
	}
	if code := do("https://evil.example/v1", "********"); code != http.StatusBadRequest {
		t.Fatalf("改地址且沿用旧密钥应返回 400，实际 %d", code)
	}
	if code := do("https://api.good.example/api/v1", "********"); code != http.StatusOK {
		t.Fatalf("同主机改路径应允许保存，实际 %d", code)
	}
	var key string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "ApiKey" FROM "LlmConfigs" WHERE "Id" = ?`), id).Scan(&key); err != nil {
		t.Fatal(err)
	}
	if key != "sk-stored-secret" {
		t.Fatalf("同主机保存后密钥被改动: %q", key)
	}
	if code := do("https://evil.example/v1", "brand-new-key"); code != http.StatusOK {
		t.Fatalf("改地址并提供新密钥应允许保存，实际 %d", code)
	}
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT "ApiKey" FROM "LlmConfigs" WHERE "Id" = ?`), id).Scan(&key)
	if key != "brand-new-key" {
		t.Fatalf("新密钥未保存，实际 %q", key)
	}
}

func TestSafeLLMRedirectStaysOnHost(t *testing.T) {
	u := func(raw string) *url.URL {
		t.Helper()
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	first := &http.Request{URL: u("https://127.0.0.1/a")}
	if err := safeLLMRedirect(&http.Request{URL: u("https://127.0.0.1/b")}, []*http.Request{first}); err != nil {
		t.Fatalf("同主机重定向应允许: %v", err)
	}
	if err := safeLLMRedirect(&http.Request{URL: u("https://127.0.0.2/b")}, []*http.Request{first}); err == nil {
		t.Fatal("跨主机重定向必须拒绝（自定义鉴权头会被转发）")
	}
	if err := safeLLMRedirect(&http.Request{URL: u("http://127.0.0.1/b")}, []*http.Request{first}); err == nil {
		t.Fatal("https→http 重定向必须拒绝")
	}
}

// ---------- Blocker 2: disabling MFA needs password AND TOTP ----------

func TestMfaDisableRequiresPasswordAndCode(t *testing.T) {
	a := newTestApp(t)
	const pwd = "long-enough-123"
	secret := GenerateMfaSecret()
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Users"
		("Username","PasswordHash","Role","MfaSecret","MfaEnabled","TokenVersion","CreatedAt")
		VALUES (?,?,?,?,?,?,?)`),
		"mfa-user", HashPassword(pwd), int(RoleAdmin), secret, a.db.BoolValue(true), 1, a.db.now()); err != nil {
		t.Fatal(err)
	}
	code := computeTOTP(secret, time.Now().Unix()/30)
	do := func(body string) int {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/mfa/disable", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "mfa-user"}))
		rec := httptest.NewRecorder()
		a.handleMfaDisable(rec, req)
		return rec.Code
	}
	if got := do(fmt.Sprintf(`{"code":%q}`, code)); got != http.StatusBadRequest {
		t.Fatalf("只给动态码应返回 400，实际 %d", got)
	}
	if got := do(fmt.Sprintf(`{"password":%q}`, pwd)); got != http.StatusBadRequest {
		t.Fatalf("只给密码应返回 400，实际 %d", got)
	}
	var enabled any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "MfaEnabled" FROM "Users" WHERE "Username" = ?`), "mfa-user").Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if !scanBool(enabled) {
		t.Fatal("失败请求不应改变 MFA 状态")
	}
	if got := do(fmt.Sprintf(`{"code":%q,"password":%q}`, code, pwd)); got != http.StatusOK {
		t.Fatalf("双因子都正确应返回 200，实际 %d", got)
	}
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT "MfaEnabled" FROM "Users" WHERE "Username" = ?`), "mfa-user").Scan(&enabled)
	if scanBool(enabled) {
		t.Fatal("双因子校验通过后 MFA 应关闭")
	}
}

// ---------- Blocker 3: retry policy actually drives retries ----------

func TestCallChatRetriesAccordingToPolicy(t *testing.T) {
	oldDelay := llmRetryBaseDelay
	llmRetryBaseDelay = time.Millisecond
	t.Cleanup(func() { llmRetryBaseDelay = oldDelay })

	newApp := func() *App {
		a := &App{cfg: &Config{}}
		a.cfg.BatchEnrich.MinIntervalMs = 1
		return a
	}

	// default policy retries 5xx until MaxRetries is exhausted, then succeeds.
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) <= 2 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()
	cfg := &LlmConfig{
		Protocol: "openai", ApiEndpoint: srv.URL + "/v1", ApiKey: "k", Model: "m", IsConfigured: true,
		RetryPolicy: "default", MaxRetries: 2, RetryOn: "empty,rate_limit,server,timeout,network",
	}
	text, err := newApp().callChat(t.Context(), cfg, "system", "user", 20)
	if err != nil || text != "ok" {
		t.Fatalf("重试后应成功: text=%q err=%v", text, err)
	}
	if n := atomic.LoadInt32(&hits); n != 3 {
		t.Fatalf("默认策略应重试 2 次（共 3 次请求），实际 %d", n)
	}

	// Non-retryable status: 401 with MaxRetries=3 must still hit once.
	var authHits int32
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&authHits, 1)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer authSrv.Close()
	cfg.ApiEndpoint = authSrv.URL + "/v1"
	cfg.MaxRetries = 3
	if _, err := newApp().callChat(t.Context(), cfg, "system", "user", 20); err == nil {
		t.Fatal("401 应返回错误")
	}
	if n := atomic.LoadInt32(&authHits); n != 1 {
		t.Fatalf("401 不应重试，实际请求 %d 次", n)
	}

	// "transient" follows the checked list: 5xx not selected means no retry.
	var listHits int32
	listSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&listHits, 1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer listSrv.Close()
	cfg.ApiEndpoint = listSrv.URL + "/v1"
	cfg.RetryPolicy = "transient"
	cfg.RetryOn = "empty"
	cfg.MaxRetries = 3
	if _, err := newApp().callChat(t.Context(), cfg, "system", "user", 20); err == nil {
		t.Fatal("500 应返回错误")
	}
	if n := atomic.LoadInt32(&listHits); n != 1 {
		t.Fatalf("未勾选 server 时 500 不应重试，实际请求 %d 次", n)
	}
}

func TestCallChatRetriesEmptyContent(t *testing.T) {
	oldDelay := llmRetryBaseDelay
	llmRetryBaseDelay = time.Millisecond
	t.Cleanup(func() { llmRetryBaseDelay = oldDelay })

	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"   "}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()
	a := &App{cfg: &Config{}}
	a.cfg.BatchEnrich.MinIntervalMs = 1
	text, err := a.callChat(t.Context(), &LlmConfig{
		Protocol: "openai", ApiEndpoint: srv.URL + "/v1", ApiKey: "k", Model: "m", IsConfigured: true,
		RetryPolicy: "default", MaxRetries: 1, RetryOn: "empty,rate_limit,server,timeout,network",
	}, "system", "user", 20)
	if err != nil || text != "ok" {
		t.Fatalf("空响应重试后应成功: text=%q err=%v", text, err)
	}
	if n := atomic.LoadInt32(&hits); n != 2 {
		t.Fatalf("空响应应重试一次，实际请求 %d 次", n)
	}
}

func TestRetryClassification(t *testing.T) {
	if !shouldRetryLLM("default", "", "server") || shouldRetryLLM("default", "", "format") {
		t.Fatal("default 策略应只命中内置临时错误集合")
	}
	if !shouldRetryLLM("all", "", "format") {
		t.Fatal("all 策略应重试所有已分类错误")
	}
	if !shouldRetryLLM("transient", "empty,server", "server") || shouldRetryLLM("transient", "empty", "server") {
		t.Fatal("transient 策略应严格按勾选列表")
	}
	if cat, _ := classifyLLMStatus(429, []byte(`{"error":{"message":"insufficient_quota"}}`), http.Header{}); cat != "quota" {
		t.Fatalf("429 + quota 应归类为 quota，实际 %q", cat)
	}
	if cat, _ := classifyLLMStatus(429, []byte(`rate limit exceeded`), http.Header{}); cat != "rate_limit" {
		t.Fatalf("普通 429 应归类为 rate_limit，实际 %q", cat)
	}
	if cat, delay := classifyLLMStatus(503, nil, http.Header{"Retry-After": []string{"7"}}); cat != "server" || delay != 7*time.Second {
		t.Fatalf("503 应归类为 server 并读取 Retry-After，实际 %q %v", cat, delay)
	}
	if cat, _ := classifyLLMStatus(400, nil, http.Header{}); cat != "" {
		t.Fatalf("400 不应参与重试，实际 %q", cat)
	}
}

// ---------- Submission: deleting a pending item must not freeze the batch ----------

func TestSoftDeletePendingSubmissionItemSyncsBatch(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Submissions"
		("Ip","UserAgent","LibraryId","ItemCount","Status","Content","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"1.2.3.4", "", *libID, 2, BatchPending, "", a.db.now())
	if err != nil {
		t.Fatal(err)
	}
	sid64, _ := res.LastInsertId()
	sid := int(sid64)

	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for i, title := range []string{"first", "second"} {
		id, err := a.insertLink(tx, &Link{
			SortOrder: i + 1, LinkType: "普通网址", GroupName: "未分类", Title: title,
			URL: "https://example.com/" + title, LibraryID: libID,
			SubmissionID: &sid, SubmissionState: SubmissionPending,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if n, err := a.softDeleteLinks([]int{ids[0]}); err != nil || n != 1 {
		t.Fatalf("软删第一条失败: n=%d err=%v", n, err)
	}
	var state int
	var deleted any
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "SubmissionState","IsDeleted" FROM "Links" WHERE "Id" = ?`), ids[0]).Scan(&state, &deleted); err != nil {
		t.Fatal(err)
	}
	if state != SubmissionRejected || !scanBool(deleted) {
		t.Fatalf("被删待审条目应转为已拒绝: state=%d deleted=%v", state, deleted)
	}
	var batch int
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT "Status" FROM "Submissions" WHERE "Id" = ?`), sid).Scan(&batch)
	if batch != BatchPending {
		t.Fatalf("还有一条待审时批次应仍为待审核，实际 %d", batch)
	}

	if n, err := a.softDeleteLinks([]int{ids[1]}); err != nil || n != 1 {
		t.Fatalf("软删第二条失败: n=%d err=%v", n, err)
	}
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT "Status" FROM "Submissions" WHERE "Id" = ?`), sid).Scan(&batch)
	if batch != BatchRejected {
		t.Fatalf("全部条目被删后批次应结束为已拒绝，实际 %d", batch)
	}
}

// Legacy databases may already contain a soft-deleted pending item that froze its
// batch in "pending"; the startup migration must repair it.
func TestMigrationRepairsLegacyFrozenBatch(t *testing.T) {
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
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类", Title: "legacy",
		URL: "https://example.com/legacy", LibraryID: libID,
		SubmissionID: &sid, SubmissionState: SubmissionPending,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Simulate the old code path: soft delete without touching the submission state.
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = ? WHERE "SubmissionId" = ?`), a.db.BoolValue(true), sid); err != nil {
		t.Fatal(err)
	}
	if err := a.db.migrate(); err != nil {
		t.Fatal(err)
	}
	var state, batch int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "SubmissionState" FROM "Links" WHERE "SubmissionId" = ?`), sid).Scan(&state); err != nil {
		t.Fatal(err)
	}
	_ = a.db.sql.QueryRow(a.db.Rebind(`SELECT "Status" FROM "Submissions" WHERE "Id" = ?`), sid).Scan(&batch)
	if state != SubmissionRejected || batch != BatchRejected {
		t.Fatalf("启动修复后应为已拒绝/已拒绝，实际 state=%d batch=%d", state, batch)
	}
}

// ---------- Data-at-rest: SQLite files must not be world-readable ----------

func TestSQLiteFilesAreRestricted(t *testing.T) {
	a := newTestApp(t)
	if runtime.GOOS == "windows" {
		t.Skip("Windows 使用 NTFS ACL，模式位无意义")
	}
	for _, p := range []string{a.db.path, a.db.path + "-wal", a.db.path + "-shm"} {
		info, err := os.Stat(p)
		if err != nil {
			continue // WAL/SHM are created lazily
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s 权限为 %o，期望 600", p, perm)
		}
	}
}

// ---------- Import: a failed COMMIT must not poison the dedupe snapshot ----------

func TestImportCommitFailureDoesNotPoisonSeen(t *testing.T) {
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
		mk("https://example.com/commit-dup"),
		mk("https://example.com/commit-dup"),
		mk("https://example.com/commit-second"),
	}
	original := importCommit
	importCommit = func(*sql.Tx) error { return errors.New("forced commit failure") }
	imported, skipped, failed, _ := a.importParsedLinks(links, *libID, ImportManual, nil, nil)
	importCommit = original
	if imported != 0 || skipped != 1 || failed != 2 {
		t.Fatalf("提交失败后 imported=%d skipped=%d failed=%d，期望 0/1/2", imported, skipped, failed)
	}
	// Nothing was committed, so a retry must actually import the rows instead of
	// treating them as already present in the repository.
	imported2, skipped2, failed2, _ := a.importParsedLinks(links, *libID, ImportManual, nil, nil)
	if imported2 != 2 || skipped2 != 1 || failed2 != 0 {
		t.Fatalf("提交失败后的重试 imported=%d skipped=%d failed=%d，期望 2/1/0", imported2, skipped2, failed2)
	}
}
