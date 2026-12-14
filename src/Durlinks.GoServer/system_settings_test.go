package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ---------- D1: DingTalk webhook access_token must be masked ----------

func TestMaskWebhookURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"https://oapi.dingtalk.com/robot/send?access_token=abc123", "https://oapi.dingtalk.com/robot/send?access_token=********"},
		{"https://oapi.dingtalk.com/robot/send?access_token=abc123&x=1", "https://oapi.dingtalk.com/robot/send?access_token=********&x=1"},
		{"https://example.com/hook", "https://example.com/hook"},
		// P3-9: every access_token occurrence is masked, not just the first.
		{"https://oapi.dingtalk.com/robot/send?access_token=AAA&x=1&access_token=BBB", "https://oapi.dingtalk.com/robot/send?access_token=********&x=1&access_token=********"},
		// Parameter name match is case-insensitive; the original spelling is kept.
		{"https://oapi.dingtalk.com/robot/send?Access_Token=abc123", "https://oapi.dingtalk.com/robot/send?Access_Token=********"},
		{"https://oapi.dingtalk.com/robot/send?ACCESS_TOKEN=abc123&other=keep", "https://oapi.dingtalk.com/robot/send?ACCESS_TOKEN=********&other=keep"},
		// Other parameters and fragments are untouched.
		{"https://oapi.dingtalk.com/robot/send?x=1&access_token=abc#frag", "https://oapi.dingtalk.com/robot/send?x=1&access_token=********#frag"},
	}
	for _, c := range cases {
		if got := maskWebhookURL(c.in); got != c.want {
			t.Fatalf("maskWebhookURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// Saving with the masked webhook (what GET returns) must keep the stored token;
// submitting a new webhook must replace it.
func TestSaveNotifyKeepsMaskedWebhook(t *testing.T) {
	a := newTestApp(t)
	real := "https://oapi.dingtalk.com/robot/send?access_token=tok123"
	if err := a.saveNotifyConfig(&NotifyConfig{
		DingEnabled: true, DingWebhook: real, DingSecret: "SEC-old",
		Template: defaultNotifyTemplate,
	}); err != nil {
		t.Fatal(err)
	}

	put := func(body string) (int, NotifyConfigDto) {
		t.Helper()
		req := httptest.NewRequest("PUT", "/api/admin/notify", strings.NewReader(body))
		rec := httptest.NewRecorder()
		a.handleSaveNotifyConfig(rec, req)
		var dto NotifyConfigDto
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
				t.Fatalf("解析保存响应失败: %v", err)
			}
		}
		return rec.Code, dto
	}

	// Masked webhook + changed template: token kept, template updated.
	code, dto := put(`{"dingEnabled":true,"dingWebhook":"https://oapi.dingtalk.com/robot/send?access_token=********","template":"新模板 {code}"}`)
	if code != http.StatusOK {
		t.Fatalf("提交掩码 webhook 应返回 200，实际 %d", code)
	}
	if dto.DingWebhook != "https://oapi.dingtalk.com/robot/send?access_token=********" {
		t.Fatalf("GET 形态的 webhook 应继续掩码，实际 %q", dto.DingWebhook)
	}
	cfg, err := a.loadNotifyConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DingWebhook != real {
		t.Fatalf("掩码提交后应保留原 token，实际 %q", cfg.DingWebhook)
	}
	if cfg.Template != "新模板 {code}" {
		t.Fatalf("其它字段应正常更新，模板实际 %q", cfg.Template)
	}

	// A genuinely new webhook replaces the stored one.
	newHook := "https://oapi.dingtalk.com/robot/send?access_token=tok999"
	code, _ = put(`{"dingEnabled":true,"dingWebhook":"` + newHook + `","template":"新模板 {code}"}`)
	if code != http.StatusOK {
		t.Fatalf("提交新 webhook 应返回 200，实际 %d", code)
	}
	cfg, err = a.loadNotifyConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DingWebhook != newHook {
		t.Fatalf("新 webhook 应保存，实际 %q", cfg.DingWebhook)
	}

	// GET must never leak the token.
	req := httptest.NewRequest("GET", "/api/admin/notify", nil)
	rec := httptest.NewRecorder()
	a.handleGetNotifyConfig(rec, req)
	if strings.Contains(rec.Body.String(), "tok999") {
		t.Fatal("GET /api/admin/notify 返回了明文 access_token")
	}
}

// ---------- D4: new password must differ from the current one ----------

func TestChangePasswordRejectsSamePassword(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "pwd-user", RoleAdmin)
	do := func(body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/password", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "pwd-user"}))
		rec := httptest.NewRecorder()
		a.handleChangePassword(rec, req)
		return rec.Code, rec.Body.String()
	}
	if code, body := do(`{"currentPassword":"long-enough-123","newPassword":"long-enough-123"}`); code != http.StatusBadRequest || !strings.Contains(body, "不能与当前密码相同") {
		t.Fatalf("新旧密码相同应返回 400 并提示，实际 %d %s", code, body)
	}
	if code, _ := do(`{"currentPassword":"long-enough-123","newPassword":"different-456"}`); code != http.StatusOK {
		t.Fatalf("不同新密码应返回 200，实际 %d", code)
	}
}

// Change-password length counts runes, like create/reset (P2-2): 4 CJK
// characters are 12 bytes but only 4 runes, 4 emoji are 16 bytes but only
// 4 runes — both must be rejected, while 8 runes must pass.
func TestChangePasswordLengthCountsRunes(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "pwd-rune-user", RoleAdmin)
	do := func(newPwd string) int {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"currentPassword": "long-enough-123", "newPassword": newPwd})
		req := httptest.NewRequest("POST", "/api/auth/password", strings.NewReader(string(body)))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "pwd-rune-user"}))
		rec := httptest.NewRecorder()
		a.handleChangePassword(rec, req)
		return rec.Code
	}
	if code := do("密码密码"); code != http.StatusBadRequest {
		t.Errorf("4 个汉字的新密码应返回 400，实际 %d", code)
	}
	if code := do("😀😀😀😀"); code != http.StatusBadRequest {
		t.Errorf("4 个 emoji 的新密码应返回 400，实际 %d", code)
	}
	if code := do("密码密码密码密码"); code != http.StatusOK {
		t.Errorf("8 个汉字的新密码应返回 200，实际 %d", code)
	}
}
