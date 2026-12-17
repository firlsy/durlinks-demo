package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{200, 30, 30, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func brandUploadReq(t *testing.T, path string, data []byte, role string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "icon.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	ctx := context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: "boss", Role: role, NameID: "7"})
	return req.WithContext(ctx)
}

// Upload → every brand spot serves the custom bytes; clear → built-in.
func TestBrandIconUploadServeAndClear(t *testing.T) {
	a := setupAuditApp(t)
	logo := testPNG(t, 64, 64)

	// Ordinary admin cannot upload (route gate).
	rec := httptest.NewRecorder()
	superAdminOnly(a.handleUploadBrandIcon("logo"))(rec,
		brandUploadReq(t, "/api/admin/site-info/logo", logo, "Admin"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("普通管理员上传 Logo 状态码=%d，期望 403", rec.Code)
	}

	rec = httptest.NewRecorder()
	superAdminOnly(a.handleUploadBrandIcon("logo"))(rec,
		brandUploadReq(t, "/api/admin/site-info/logo", logo, "SuperAdmin"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "logo.png?v=1") {
		t.Fatalf("上传 Logo=%d %s", rec.Code, rec.Body.String())
	}

	// Logo spots and (cross-fallback) favicon spots serve custom bytes.
	for _, name := range []string{"logo.png", "apple-touch-icon.png", "icon-512x512.png", "favicon.ico", "favicon-32x32.png"} {
		rec = httptest.NewRecorder()
		if !a.serveBrandAsset(rec, httptest.NewRequest("GET", "/assets/"+name+"?v=1", nil), name) {
			t.Fatalf("%s 应由自定义图标应答", name)
		}
		if !bytes.Equal(rec.Body.Bytes(), logo) || rec.Header().Get("Content-Type") != "image/png" {
			t.Fatalf("%s 内容不符 ct=%s len=%d", name, rec.Header().Get("Content-Type"), rec.Body.Len())
		}
		if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
			t.Fatalf("版本化图标应长缓存，得到 %q", cc)
		}
	}
	// Unversioned root favicon: custom bytes, no-cache.
	rec = httptest.NewRecorder()
	a.serveBrandAsset(rec, httptest.NewRequest("GET", "/favicon.ico", nil), "favicon.ico")
	if rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("根 favicon 应 no-cache，得到 %q", rec.Header().Get("Cache-Control"))
	}
	// Manifest points at the versioned custom icon.
	rec = httptest.NewRecorder()
	if !a.serveBrandAsset(rec, httptest.NewRequest("GET", "/assets/site.webmanifest", nil), "site.webmanifest") ||
		!strings.Contains(rec.Body.String(), "logo.png?v=1") {
		t.Fatalf("manifest 应指向自定义图标：%s", rec.Body.String())
	}
	// Pages stamp the version onto icon URLs.
	page := a.stampBrandIcons([]byte(`<link href="/assets/favicon.ico"><img src="/assets/logo.png">`), "/assets/")
	if !strings.Contains(string(page), "/assets/favicon.ico?v=1") || !strings.Contains(string(page), "/assets/logo.png?v=1") {
		t.Fatalf("页面图标 URL 应带版本：%s", page)
	}
	// Audit recorded.
	found := false
	for _, row := range auditRows(t, a) {
		if row.TargetID == "site_logo" {
			found = true
		}
	}
	if !found {
		t.Fatal("上传 Logo 应记审计")
	}

	// Clear restores built-in (serveBrandAsset declines).
	rec = httptest.NewRecorder()
	superAdminOnly(a.handleClearBrandIcon("logo"))(rec,
		auditClaimsReq("DELETE", "/api/admin/site-info/logo", "", "boss", "SuperAdmin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("恢复内置 Logo=%d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	if a.serveBrandAsset(rec, httptest.NewRequest("GET", "/assets/logo.png", nil), "logo.png") {
		t.Fatal("恢复内置后不应再应答自定义图标")
	}
}

// Disguised / oversized / over-dimension uploads are rejected and the
// previous icon stays.
func TestBrandIconValidation(t *testing.T) {
	a := setupAuditApp(t)
	up := superAdminOnly(a.handleUploadBrandIcon("favicon"))
	for name, data := range map[string][]byte{
		"html伪装":  []byte("<html><script>alert(1)</script></html>"),
		"png签名损坏": append([]byte("\x89PNG\r\n\x1a\n"), []byte("not-a-png")...),
		"ico条目越界": {0, 0, 1, 0, 1, 0, 32, 32, 0, 0, 1, 0, 32, 0, 0xff, 0xff, 0, 0, 0xff, 0xff, 0, 0},
		"尺寸超限":    testPNG(t, 600, 600),
		"体积超限":    append(testPNG(t, 64, 64), make([]byte, brandIconMaxBytes)...),
	} {
		rec := httptest.NewRecorder()
		up(rec, brandUploadReq(t, "/api/admin/site-info/favicon", data, "SuperAdmin"))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s 应 400，得到 %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if a.loadBrandIconMeta().any() {
		t.Fatal("非法上传不应落库")
	}
}

// 2B: data export (Excel / OPML / package) is super-admin only.
func TestDataExportSuperAdminOnly(t *testing.T) {
	a := setupAuditApp(t)
	for _, tc := range []struct {
		name string
		h    http.HandlerFunc
		req  *http.Request
	}{
		{"excel", superAdminOnly(a.handleExportEnriched),
			auditClaimsReq("GET", "/api/admin/ai/enrich/export", "", "alice", "Admin")},
		{"opml", superAdminOnly(a.handleExportOPML),
			auditClaimsReq("GET", "/api/admin/export/opml", "", "alice", "Admin")},
		{"package", superAdminOnly(a.handleExportPackage),
			auditClaimsReq("POST", "/api/admin/export/package", `{"password":"x"}`, "alice", "Admin")},
	} {
		rec := httptest.NewRecorder()
		tc.h(rec, tc.req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("普通管理员 %s 导出状态码=%d，期望 403", tc.name, rec.Code)
		}
	}
}
