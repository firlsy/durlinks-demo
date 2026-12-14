package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skip2/go-qrcode"
)

// MFA setup must be idempotent while enrollment is pending: calling setup
// twice used to mint a fresh secret and overwrite MfaSecret each time, so
// the secret already entered into the authenticator app silently stopped
// matching and every code failed with "动态码错误".
func TestMfaSetupIdempotent(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "victim", RoleAdmin)

	setup := func() (int, MfaSetupDto) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/mfa/setup", strings.NewReader(`{"password":"long-enough-123"}`))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "victim", Role: "Admin"}))
		rec := httptest.NewRecorder()
		a.handleMfaSetup(rec, req)
		var dto MfaSetupDto
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
				t.Fatalf("解析 setup 响应失败: %v", err)
			}
		}
		return rec.Code, dto
	}

	code1, dto1 := setup()
	if code1 != http.StatusOK || dto1.Secret == "" {
		t.Fatalf("第一次 setup 应返回 200 与密钥，实际 %d", code1)
	}
	code2, dto2 := setup()
	if code2 != http.StatusOK {
		t.Fatalf("第二次 setup 应返回 200，实际 %d", code2)
	}
	if dto1.Secret != dto2.Secret {
		t.Fatal("重复 setup 应返回同一密钥，而不是重新生成")
	}
	if dto1.QrURI != dto2.QrURI {
		t.Fatal("重复 setup 应返回同一绑定链接")
	}
	if dto1.QrImage == "" || dto1.QrImage != dto2.QrImage {
		t.Fatal("重复 setup 应返回同一二维码图片")
	}
	// The returned secret actually enrolls.
	verify := func(code string) int {
		t.Helper()
		body := `{"code":` + strconv.Quote(code) + `,"password":"long-enough-123"}`
		req := httptest.NewRequest("POST", "/api/auth/mfa/verify", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "victim", Role: "Admin"}))
		rec := httptest.NewRecorder()
		a.handleMfaVerify(rec, req)
		return rec.Code
	}
	if code := verify(computeTOTP(dto1.Secret, time.Now().Unix()/30)); code != http.StatusOK {
		t.Fatalf("用返回密钥算出的动态码验证应返回 200，实际 %d", code)
	}
}

// The setup response carries a scannable QR image of the otpauth URI.
func TestMfaSetupQRImage(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "victim", RoleAdmin)
	req := httptest.NewRequest("POST", "/api/auth/mfa/setup", strings.NewReader(`{"password":"long-enough-123"}`))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "victim", Role: "Admin"}))
	rec := httptest.NewRecorder()
	a.handleMfaSetup(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("setup 应返回 200，实际 %d", rec.Code)
	}
	var dto MfaSetupDto
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("解析 setup 响应失败: %v", err)
	}
	if dto.QrURI != BuildOtpAuthURI("victim", dto.Secret) {
		t.Fatalf("qrUri 与密钥不符: %s", dto.QrURI)
	}
	const prefix = "data:image/png;base64,"
	if !strings.HasPrefix(dto.QrImage, prefix) {
		t.Fatalf("qrImage 应为 PNG data URL，实际前缀 %.40s", dto.QrImage)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(dto.QrImage, prefix))
	if err != nil {
		t.Fatalf("qrImage base64 解码失败: %v", err)
	}
	if len(raw) < 8 || !bytes.Equal(raw[:8], []byte{0x89, 'P', 'N', 'G', 13, 10, 26, 10}) {
		t.Fatal("qrImage 不是有效的 PNG")
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("解析二维码 PNG 失败: %v", err)
	}
	if cfg.Width != 256 || cfg.Height != 256 {
		t.Fatalf("二维码应为 256x256，实际 %dx%d", cfg.Width, cfg.Height)
	}
	// The QR image encodes exactly the returned otpauth URI: re-encode the
	// same URI with the same settings and compare bytes. (go-qrcode output
	// is deterministic for a given input.)
	wantQR, err := qrcode.Encode(dto.QrURI, qrcode.Medium, 256)
	if err != nil {
		t.Fatalf("重新编码二维码失败: %v", err)
	}
	if !bytes.Equal(raw, wantQR) {
		t.Fatal("二维码图片内容与返回的绑定链接不符")
	}
}

// After MFA is disabled (MfaSecret cleared), the next setup mints a fresh
// secret instead of returning the old one.
func TestMfaSetupFreshAfterDisable(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "victim", RoleAdmin)
	claims := &JWTClaims{UniqueName: "victim", Role: "Admin"}

	setup := func() MfaSetupDto {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/mfa/setup", strings.NewReader(`{"password":"long-enough-123"}`))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, claims))
		rec := httptest.NewRecorder()
		a.handleMfaSetup(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("setup 应返回 200，实际 %d", rec.Code)
		}
		var dto MfaSetupDto
		if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
			t.Fatalf("解析 setup 响应失败: %v", err)
		}
		return dto
	}
	first := setup()
	// Enable with a code from the first secret.
	body := `{"code":` + strconv.Quote(computeTOTP(first.Secret, time.Now().Unix()/30)) + `,"password":"long-enough-123"}`
	req := httptest.NewRequest("POST", "/api/auth/mfa/verify", strings.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey, claims))
	rec := httptest.NewRecorder()
	a.handleMfaVerify(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("验证开启应返回 200，实际 %d", rec.Code)
	}
	// Disable with the current code + password.
	offBody := `{"code":` + strconv.Quote(computeTOTP(first.Secret, time.Now().Unix()/30)) + `,"password":"long-enough-123"}`
	req = httptest.NewRequest("POST", "/api/auth/mfa/disable", strings.NewReader(offBody))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey, claims))
	rec = httptest.NewRecorder()
	a.handleMfaDisable(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("关闭 MFA 应返回 200，实际 %d", rec.Code)
	}
	second := setup()
	if second.Secret == first.Secret {
		t.Fatal("关闭后重新 setup 应生成新密钥，而不是返回旧密钥")
	}
}

// Two concurrent first setups must not mint two different secrets: the
// conditional mint lets exactly one writer through, the other re-reads the
// stored secret.
func TestMfaSetupConcurrentFirstSetup(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "victim", RoleAdmin)
	const n = 8
	secrets := make([]string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest("POST", "/api/auth/mfa/setup", strings.NewReader(`{"password":"long-enough-123"}`))
			req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "victim", Role: "Admin"}))
			rec := httptest.NewRecorder()
			a.handleMfaSetup(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("并发 setup 应返回 200，实际 %d", rec.Code)
				return
			}
			var dto MfaSetupDto
			if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
				t.Errorf("解析 setup 响应失败: %v", err)
				return
			}
			secrets[i] = dto.Secret
		}(i)
	}
	wg.Wait()
	for i := 1; i < n; i++ {
		if secrets[i] != secrets[0] || secrets[0] == "" {
			t.Fatalf("并发 setup 应返回同一密钥，实际 %q vs %q", secrets[0], secrets[i])
		}
	}
	req := httptest.NewRequest("POST", "/api/auth/mfa/verify", strings.NewReader(`{"code":`+strconv.Quote(computeTOTP(secrets[0], time.Now().Unix()/30))+`,"password":"long-enough-123"}`))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "victim", Role: "Admin"}))
	rec := httptest.NewRecorder()
	a.handleMfaVerify(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("并发 setup 得到的密钥应能验证通过，实际 %d", rec.Code)
	}
}

// Regenerating replaces the pending secret: the old secret's code stops
// working and the new secret's code enrolls.
func TestMfaSetupRegenerate(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "victim", RoleAdmin)
	claims := &JWTClaims{UniqueName: "victim", Role: "Admin"}

	setup := func(body string) MfaSetupDto {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/mfa/setup", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, claims))
		rec := httptest.NewRecorder()
		a.handleMfaSetup(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("setup 应返回 200，实际 %d", rec.Code)
		}
		var dto MfaSetupDto
		if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
			t.Fatalf("解析 setup 响应失败: %v", err)
		}
		return dto
	}
	verify := func(code string) int {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/auth/mfa/verify", strings.NewReader(`{"code":`+strconv.Quote(code)+`,"password":"long-enough-123"}`))
		req = req.WithContext(context.WithValue(req.Context(), claimsKey, claims))
		rec := httptest.NewRecorder()
		a.handleMfaVerify(rec, req)
		return rec.Code
	}

	first := setup(`{"password":"long-enough-123"}`)
	second := setup(`{"regenerate":true,"password":"long-enough-123"}`)
	if second.Secret == first.Secret {
		t.Fatal("重新生成应返回新密钥")
	}
	if code := verify(computeTOTP(first.Secret, time.Now().Unix()/30)); code == http.StatusOK {
		t.Fatal("旧密钥的动态码在重新生成后应验证失败")
	}
	if code := verify(computeTOTP(second.Secret, time.Now().Unix()/30)); code != http.StatusOK {
		t.Fatalf("新密钥的动态码应验证通过，实际 %d", code)
	}
}
