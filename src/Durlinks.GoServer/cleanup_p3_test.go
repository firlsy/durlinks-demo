package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Tests for the 2026-12-09 low-risk cleanup round (code-review P3 items,
// logic-audit L3–L5, duplication D1–D5).

// ---------- D1: one full mask, full-value sentinel ----------

func TestMaskSecretAndIsMaskedValue(t *testing.T) {
	if got := maskSecret(""); got != "" {
		t.Errorf("maskSecret(\"\") = %q, want \"\"", got)
	}
	if got := maskSecret("sk-secret-key"); got != "********" {
		t.Errorf("maskSecret should fully mask, got %q", got)
	}
	// A key of 4 characters or fewer used to leak in full through the tail.
	if got := maskSecret("abc"); got != "********" {
		t.Errorf("maskSecret(\"abc\") = %q, want full mask", got)
	}
	if !isMaskedValue("********") {
		t.Error("isMaskedValue(\"********\") should be true")
	}
	if !isMaskedValue("  ********  ") {
		t.Error("isMaskedValue should ignore surrounding spaces")
	}
	// Only the exact sentinel counts: a real key starting with stars is a
	// real key (P3-11), and the old "****" + tail-4 mask is gone.
	for _, s := range []string{"", "****", "****cret", "********x", "x********"} {
		if isMaskedValue(s) {
			t.Errorf("isMaskedValue(%q) should be false", s)
		}
	}
}

// A new LLM key starting with "****" must be stored, not mistaken for the
// mask; sending the exact mask keeps the stored key (D1/P3-11).
func TestSaveLlmConfigStarPrefixedKeyIsStored(t *testing.T) {
	a := newTestApp(t)
	id := insertTestLlmConfig(t, a, "https://api.good.example/v1", "old-key")
	save := func(apiKey string) int {
		t.Helper()
		body := fmt.Sprintf(`{"id":%d,"name":"test","protocol":"openai","apiEndpoint":"https://api.good.example/v1","apiKey":%q,"model":"m","models":["m"]}`,
			id, apiKey)
		req := httptest.NewRequest("POST", "/api/admin/llm/configs", strings.NewReader(body))
		rec := httptest.NewRecorder()
		a.handleSaveLlmConfig(rec, req)
		return rec.Code
	}
	storedKey := func() string {
		t.Helper()
		var key string
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "ApiKey" FROM "LlmConfigs" WHERE "Id" = ?`), id).Scan(&key); err != nil {
			t.Fatal(err)
		}
		return key
	}
	if code := save("****starts-with-stars"); code != http.StatusOK {
		t.Fatalf("以 **** 开头的新密钥应保存，实际 %d", code)
	}
	if got := storedKey(); got != "****starts-with-stars" {
		t.Fatalf("新密钥未保存，实际 %q", got)
	}
	if code := save("********"); code != http.StatusOK {
		t.Fatalf("发送掩码值应保存，实际 %d", code)
	}
	if got := storedKey(); got != "****starts-with-stars" {
		t.Fatalf("掩码提交应保留原密钥，实际 %q", got)
	}
	// The DTO never leaks any part of the key, not even the last 4 chars.
	c, err := a.getLlmConfig(id)
	if err != nil || c == nil {
		t.Fatal(err)
	}
	if dto := toLlmDto(c); dto.ApiKey != "********" || !dto.HasApiKey {
		t.Fatalf("DTO 密钥应为全掩码且 HasApiKey=true，实际 %+v", dto)
	}
	// The old-style tail mask is now a caller-supplied key, not a sentinel.
	if key, err := a.resolveProbeKey(LlmConfigDto{ID: id, ApiEndpoint: "https://evil.example/v1", ApiKey: "****cret"}); err != nil || key != "****cret" {
		t.Fatalf("****cret 应被视为调用方提供的密钥，key=%q err=%v", key, err)
	}
}

// ---------- P3-1: saving an LLM config validates the endpoint ----------

func TestSaveLlmConfigValidatesEndpoint(t *testing.T) {
	a := newTestApp(t)
	save := func(endpoint string) (int, string) {
		t.Helper()
		body := fmt.Sprintf(`{"id":0,"name":"t","protocol":"openai","apiEndpoint":%q,"apiKey":"k","model":"m","models":["m"]}`,
			endpoint)
		req := httptest.NewRequest("POST", "/api/admin/llm/configs", strings.NewReader(body))
		rec := httptest.NewRecorder()
		a.handleSaveLlmConfig(rec, req)
		return rec.Code, rec.Body.String()
	}
	if code, body := save("::::"); code != http.StatusBadRequest || !strings.Contains(body, "接口地址无效") {
		t.Errorf("非法地址 :::: 应返回 400，实际 %d %s", code, body)
	}
	if code, _ := save("http://169.254.169.254/"); code != http.StatusBadRequest {
		t.Errorf("元数据地址应返回 400，实际 %d", code)
	}
	// Loopback stays allowed: local models are unaffected.
	if code, body := save("http://127.0.0.1:11434/v1"); code != http.StatusOK {
		t.Errorf("loopback 地址应保存成功，实际 %d %s", code, body)
	}
	// A scheme-less legacy value is normalized to http:// on save.
	if code, _ := save("127.0.0.1:11434/v1"); code != http.StatusOK {
		t.Errorf("无 scheme 地址应规范化后保存，实际 %d", code)
	}
	var ep string
	if err := a.db.sql.QueryRow(`SELECT "ApiEndpoint" FROM "LlmConfigs" ORDER BY "Id" DESC LIMIT 1`).Scan(&ep); err != nil {
		t.Fatal(err)
	}
	if ep != "http://127.0.0.1:11434/v1" {
		t.Errorf("保存后地址应规范化为 http://127.0.0.1:11434/v1，实际 %q", ep)
	}
	// An empty endpoint stays allowed: an incomplete config is a valid draft.
	if code, _ := save(""); code != http.StatusOK {
		t.Errorf("空地址（未完成草稿）应保存成功，实际 %d", code)
	}
}

// ---------- P3-2: exactly one default, enforced in a transaction ----------

func TestLlmDefaultStaysUnique(t *testing.T) {
	a := newTestApp(t)
	save := func(name string, isDefault bool) int {
		t.Helper()
		body := fmt.Sprintf(`{"id":0,"name":%q,"protocol":"openai","apiEndpoint":"http://127.0.0.1:11434/v1","apiKey":"k-%s","model":"m","models":["m"],"isDefault":%v}`,
			name, name, isDefault)
		req := httptest.NewRequest("POST", "/api/admin/llm/configs", strings.NewReader(body))
		rec := httptest.NewRecorder()
		a.handleSaveLlmConfig(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("保存 %s 失败: %d %s", name, rec.Code, rec.Body.String())
		}
		var dto map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
			t.Fatal(err)
		}
		return int(dto["id"].(float64))
	}
	countDefaults := func() int {
		t.Helper()
		var n int
		if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "LlmConfigs" WHERE "IsDefault" = ` + a.db.True()).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	isDefault := func(id int) bool {
		t.Helper()
		var v any
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "IsDefault" FROM "LlmConfigs" WHERE "Id" = ?`), id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return scanBool(v)
	}
	idA := save("a", true)
	if countDefaults() != 1 || !isDefault(idA) {
		t.Fatal("第一个默认配置保存后应恰好 1 个默认")
	}
	idB := save("b", true)
	if countDefaults() != 1 || isDefault(idA) || !isDefault(idB) {
		t.Fatal("保存第二个默认后应恰好 1 个默认（b），a 不再默认")
	}
	// Set-default moves the flag in one transaction.
	req := httptest.NewRequest("POST", "/api/admin/llm/configs/x/default", nil)
	req.SetPathValue("id", strconv.Itoa(idA))
	rec := httptest.NewRecorder()
	a.handleSetDefaultLlmConfig(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("设默认返回 %d %s", rec.Code, rec.Body.String())
	}
	if countDefaults() != 1 || !isDefault(idA) || isDefault(idB) {
		t.Fatal("设默认后应恰好 1 个默认（a）")
	}
	// Deleting the default promotes the next config in the same transaction.
	req = httptest.NewRequest("DELETE", "/api/admin/llm/configs/x", nil)
	req.SetPathValue("id", strconv.Itoa(idA))
	rec = httptest.NewRecorder()
	a.handleDeleteLlmConfig(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("删除默认返回 %d %s", rec.Code, rec.Body.String())
	}
	if countDefaults() != 1 || !isDefault(idB) {
		t.Fatal("删除默认后应恰好 1 个默认（b 被提升）")
	}
}

// ---------- P3-3: LLM probes are rate-limited per IP ----------

func TestLlmProbeRateLimit(t *testing.T) {
	a := newTestApp(t)
	// "::::" fails endpoint validation inside the probe, so no network is
	// touched; the point is the limiter counting calls, not probe results.
	call := func(path string) int {
		t.Helper()
		req := httptest.NewRequest("POST", path, strings.NewReader(`{"apiEndpoint":"::::","apiKey":"","protocol":"openai"}`))
		rec := httptest.NewRecorder()
		if strings.HasSuffix(path, "/test") {
			a.handleTestLlm(rec, req)
		} else {
			a.handleListLlmModels(rec, req)
		}
		return rec.Code
	}
	for i := 0; i < 10; i++ {
		if code := call("/api/admin/llm/test"); code != http.StatusOK {
			t.Fatalf("第 %d 次探针应返回 200，实际 %d", i+1, code)
		}
	}
	// The 11th probe — on either endpoint, they share one limiter — is 429.
	if code := call("/api/admin/llm/models"); code != http.StatusTooManyRequests {
		t.Fatalf("第 11 次探针应返回 429，实际 %d", code)
	}
}

// ---------- P3-6/L3: single-entry review distinguishes 404 from 409 ----------

func TestReviewSubmissionNotFoundVsHandled(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	sid := seedTestBatch(t, a, *libID, "203.0.113.7", "单条审核", "https://single.example.com/")
	var linkID int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Id" FROM "Links" WHERE "SubmissionId" = ?`), sid).Scan(&linkID); err != nil {
		t.Fatal(err)
	}
	approve := func(id int) int {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/submissions/x/approve", nil)
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleApproveSubmission(rec, req)
		return rec.Code
	}
	if code := approve(999999); code != http.StatusNotFound {
		t.Errorf("不存在的单条投稿应返回 404，实际 %d", code)
	}
	if code := approve(linkID); code != http.StatusOK {
		t.Errorf("首次单条通过应返回 200，实际 %d", code)
	}
	if code := approve(linkID); code != http.StatusConflict {
		t.Errorf("已处理的单条投稿应返回 409，实际 %d", code)
	}
	// The whole-batch endpoint mirrors the same split: 404 / 409.
	decide := func(id int) int {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/submissions/batches/x/approve", nil)
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		a.handleAdminBatchDecision(rec, req)
		return rec.Code
	}
	if code := decide(999999); code != http.StatusNotFound {
		t.Errorf("不存在的批次应返回 404，实际 %d", code)
	}
	if code := decide(sid); code != http.StatusConflict {
		t.Errorf("已处理的批次应返回 409，实际 %d", code)
	}
}

// ---------- P3-8: unique-violation mapping ----------

func TestIsUniqueViolation(t *testing.T) {
	if !isUniqueViolation(fmt.Errorf("UNIQUE constraint failed: Users.Username")) {
		t.Error("SQLite 唯一约束错误应识别")
	}
	if !isUniqueViolation(fmt.Errorf(`pq: duplicate key value violates unique constraint "IX_Users_Username"`)) {
		t.Error("PostgreSQL 唯一约束错误应识别")
	}
	if isUniqueViolation(fmt.Errorf("database is locked")) || isUniqueViolation(nil) {
		t.Error("非唯一约束错误不应识别")
	}
}

// Concurrent creates of the same username: exactly one succeeds, the rest
// get 409 (never 500) via the unique-constraint mapping.
func TestCreateUserConcurrentSameName(t *testing.T) {
	a := newTestApp(t)
	const n = 8
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest("POST", "/api/auth/users", strings.NewReader(`{"username":"race-user","password":"race-pass-123"}`))
			rec := httptest.NewRecorder()
			a.handleCreateUser(rec, req)
			codes[i] = rec.Code
		}(i)
	}
	wg.Wait()
	ok, conflict, other := 0, 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			conflict++
		default:
			other++
		}
	}
	if ok != 1 || conflict != n-1 || other != 0 {
		t.Fatalf("并发建同名应 1 个成功、%d 个 409，实际 ok=%d conflict=%d other=%d codes=%v", n-1, ok, conflict, other, codes)
	}
}

// ---------- P3-9: SMTP port is validated when mail is enabled ----------

func TestSaveNotifySmtpPortRange(t *testing.T) {
	a := newTestApp(t)
	put := func(port int) int {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"mailEnabled": true, "smtpHost": "smtp.example.com", "smtpPort": port,
			"mailTo": "a@example.com", "template": defaultNotifyTemplate,
		})
		req := httptest.NewRequest("PUT", "/api/admin/notify", strings.NewReader(string(body)))
		rec := httptest.NewRecorder()
		a.handleSaveNotifyConfig(rec, req)
		return rec.Code
	}
	for _, port := range []int{0, -1, 65536, 99999} {
		if code := put(port); code != http.StatusBadRequest {
			t.Errorf("启用邮件时端口 %d 应返回 400，实际 %d", port, code)
		}
	}
	for _, port := range []int{1, 465, 65535} {
		if code := put(port); code != http.StatusOK {
			t.Errorf("启用邮件时端口 %d 应返回 200，实际 %d", port, code)
		}
	}
}

// ---------- L4: passwords are trimmed before length check, hash and verify ----------

func TestPasswordTrimRule(t *testing.T) {
	a := newTestApp(t)
	// Create with surrounding spaces: the stored hash is of the trimmed
	// value, so the spaces are not part of the password.
	req := httptest.NewRequest("POST", "/api/auth/users", strings.NewReader(`{"username":"spaced-user","password":"  spaced-pass-123  "}`))
	rec := httptest.NewRecorder()
	a.handleCreateUser(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建用户返回 %d %s", rec.Code, rec.Body.String())
	}
	user, err := a.findUserByUsername("spaced-user")
	if err != nil || user == nil {
		t.Fatal(err)
	}
	if ok, _ := VerifyPassword("spaced-pass-123", user.PasswordHash); !ok {
		t.Error("去空格后的密码应能验证已存哈希")
	}
	if ok, _ := VerifyPassword("  spaced-pass-123  ", user.PasswordHash); ok {
		t.Error("带空格的原值不应再验证已存哈希（存储的是去空格后的值）")
	}
	// Login verifies the trimmed input either way.
	if !a.verifyPassword(user, "spaced-pass-123") || !a.verifyPassword(user, "  spaced-pass-123  ") {
		t.Error("登录时带不带空格都应通过（登录同样 trim）")
	}
	// Change-password accepts the trimmed current password.
	change := func(current, next string) int {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"currentPassword": current, "newPassword": next})
		req := httptest.NewRequest("POST", "/api/auth/password", strings.NewReader(string(body)))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "spaced-user"}))
		rec := httptest.NewRecorder()
		a.handleChangePassword(rec, req)
		return rec.Code
	}
	if code := change("spaced-pass-123", "brand-new-456"); code != http.StatusOK {
		t.Errorf("用去空格后的当前密码改密应成功，实际 %d", code)
	}
	if code := change("brand-new-456", "  brand-new-456  "); code != http.StatusBadRequest {
		t.Errorf("新密码仅差空格应判同值拒绝，实际 %d", code)
	}
}

func TestResetUserPasswordRejectsSamePassword(t *testing.T) {
	a := newTestApp(t)
	victimID := insertTestUser(t, a, "reset-victim", RoleAdmin)
	reset := func(pwd string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"password": pwd})
		req := httptest.NewRequest("POST", "/api/auth/users/x/reset-password", strings.NewReader(string(body)))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "admin", Role: "SuperAdmin"}))
		req.SetPathValue("id", strconv.Itoa(victimID))
		rec := httptest.NewRecorder()
		a.handleResetUserPassword(rec, req)
		return rec.Code, rec.Body.String()
	}
	// insertTestUser sets "long-enough-123" as the current password.
	if code, body := reset("long-enough-123"); code != http.StatusBadRequest || !strings.Contains(body, "不能与当前密码相同") {
		t.Fatalf("重置为当前密码应返回 400 并提示，实际 %d %s", code, body)
	}
	if code, _ := reset("  long-enough-123  "); code != http.StatusBadRequest {
		t.Fatalf("重置为仅差空格的当前密码同样应拒绝，实际 %d", code)
	}
	if code, _ := reset("different-456"); code != http.StatusOK {
		t.Fatalf("重置为不同密码应返回 200，实际 %d", code)
	}
}

// ---------- L5: admin group/platform caps count per atom ----------

func TestOverlongMultiText(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	if msg := overlongMultiText("分组", nil, linkCapGroup); msg != "" {
		t.Errorf("nil 值应无错误，实际 %q", msg)
	}
	// Two 150-rune atoms join to 301 runes: whole-field counting would
	// reject this, per-atom counting (like submission/import) accepts it.
	twoAtoms := strings.Repeat("a", 150) + "," + strings.Repeat("b", 150)
	if msg := overlongMultiText("分组", strPtr(twoAtoms), linkCapGroup); msg != "" {
		t.Errorf("两个 150 字原子应通过，实际 %q", msg)
	}
	oneLong := strings.Repeat("c", 201)
	if msg := overlongMultiText("分组", strPtr(oneLong), linkCapGroup); msg == "" {
		t.Error("单个 201 字原子应拒绝")
	}
}

// The admin create path accepts a group value the submission path accepts:
// two 150-rune atoms (301 runes joined) must save, one 201-rune atom must 400.
func TestCreateLinkGroupCapCountsPerAtom(t *testing.T) {
	a := newTestApp(t)
	create := func(group string) int {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"title": "t", "url": "https://example.com/x", "groupName": group,
		})
		req := httptest.NewRequest("POST", "/api/admin/links", strings.NewReader(string(body)))
		rec := httptest.NewRecorder()
		a.handleCreateLink(rec, req)
		return rec.Code
	}
	twoAtoms := strings.Repeat("a", 150) + "," + strings.Repeat("b", 150)
	if code := create(twoAtoms); code != http.StatusOK {
		t.Errorf("两个 150 字分组原子应保存成功，实际 %d", code)
	}
	if code := create(strings.Repeat("c", 201)); code != http.StatusBadRequest {
		t.Errorf("单个 201 字分组原子应返回 400，实际 %d", code)
	}
}
