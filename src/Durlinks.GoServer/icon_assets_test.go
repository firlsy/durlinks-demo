package main

import (
	"bytes"
	"encoding/json"
	"image"
	_ "image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The light folder icon (scheme 4) ships embedded for both the public site
// and the admin console: favicon set, apple-touch icon, PWA icons, manifest
// and the in-page brand logo. The two embeds are separate trees, so guard
// against a file going missing from one side, the two copies drifting apart
// on a future icon swap, and a PNG whose real size breaks its declaration.
func TestIconAssetsEmbedded(t *testing.T) {
	// name -> declared square size (0 = not a PNG with a declared size)
	files := map[string]int{
		"favicon.ico": 0, "favicon.png": 64, "favicon-16x16.png": 16,
		"favicon-32x32.png": 32, "apple-touch-icon.png": 180,
		"icon-192x192.png": 192, "icon-512x512.png": 512, "logo.png": 128,
	}
	trees := []struct {
		root string
		read func(string) ([]byte, error)
	}{
		{"web/static", webAssets.ReadFile},
		{"webadmin/static", adminAssets.ReadFile},
	}
	for name, size := range files {
		var prev []byte
		for _, tc := range trees {
			data, err := tc.read(tc.root + "/" + name)
			if err != nil || len(data) == 0 {
				t.Errorf("%s/%s missing or empty: %v", tc.root, name, err)
				continue
			}
			if prev != nil && !bytes.Equal(prev, data) {
				t.Errorf("%s differs between web/static and webadmin/static", name)
			}
			prev = data
			if size > 0 {
				cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
				if err != nil || cfg.Width != size || cfg.Height != size {
					t.Errorf("%s/%s is %dx%d (err %v), want %dx%d",
						tc.root, name, cfg.Width, cfg.Height, err, size, size)
				}
			}
		}
	}
	// Manifests: parse, icons exist beside them, and scope covers the whole
	// origin — on the admin port that means login (/) and MFA (/mfa) stay
	// inside the installed app, not just /console/.
	for _, tc := range trees {
		raw, err := tc.read(tc.root + "/site.webmanifest")
		if err != nil {
			t.Fatalf("%s manifest: %v", tc.root, err)
		}
		var manifest struct {
			Name     string `json:"name"`
			StartURL string `json:"start_url"`
			Scope    string `json:"scope"`
			Icons    []struct {
				Src string `json:"src"`
			} `json:"icons"`
		}
		if err := json.Unmarshal(raw, &manifest); err != nil {
			t.Fatalf("%s manifest parse: %v", tc.root, err)
		}
		if manifest.StartURL != "/" || manifest.Scope != "/" {
			t.Errorf("%s manifest start_url/scope = %q/%q, want / and /",
				tc.root, manifest.StartURL, manifest.Scope)
		}
		if len(manifest.Icons) == 0 {
			t.Errorf("%s manifest has no icons", tc.root)
		}
		for _, icon := range manifest.Icons {
			if _, err := tc.read(tc.root + "/" + icon.Src); err != nil {
				t.Errorf("%s manifest icon %s missing: %v", tc.root, icon.Src, err)
			}
		}
	}
	// The two manifests must not share a name, or the installed public site
	// and console are indistinguishable on a home screen.
	names := map[string]bool{}
	for _, tc := range trees {
		raw, _ := tc.read(tc.root + "/site.webmanifest")
		var manifest struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(raw, &manifest)
		if names[manifest.Name] {
			t.Errorf("duplicate manifest name %q", manifest.Name)
		}
		names[manifest.Name] = true
	}
	if got := contentTypeFor("site.webmanifest"); got != "application/manifest+json" {
		t.Errorf("webmanifest content type = %q", got)
	}
	if got := contentTypeFor("favicon.ico"); got != "image/x-icon" {
		t.Errorf("ico content type = %q", got)
	}
}

// Clients that never parse HTML fetch /favicon.ico (and iOS
// /apple-touch-icon.png) from the origin root; both ports must answer with
// the icon itself, unauthenticated, not a redirect or the login page.
func TestRootIconRoutes(t *testing.T) {
	a := newTestApp(t)
	a.webMode = "go"
	a.adminWebMode = "go"
	for _, tc := range []struct {
		name    string
		handler http.Handler
	}{
		{"public", a.publicHandler()},
		{"admin", a.adminHandler()},
	} {
		for _, path := range []string{"/favicon.ico", "/apple-touch-icon.png"} {
			rec := httptest.NewRecorder()
			tc.handler.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
			if rec.Code != http.StatusOK {
				t.Errorf("%s %s = %d, want 200", tc.name, path, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/") {
				t.Errorf("%s %s content type = %q", tc.name, path, ct)
			}
			if rec.Body.Len() == 0 {
				t.Errorf("%s %s empty body", tc.name, path)
			}
		}
	}
}

// Every page head references the icon set, and the in-page brand marks use
// logo.png instead of the old DL / chain-SVG marks.
func TestIconReferencesInTemplates(t *testing.T) {
	pages := []struct {
		read func(string) ([]byte, error)
		path string
		want []string
	}{
		{webAssets.ReadFile, "web/templates/index.html",
			[]string{"/assets/favicon.ico", "/assets/favicon-16x16.png", "/assets/favicon-32x32.png", "/assets/apple-touch-icon.png", "/assets/site.webmanifest", "/assets/logo.png"}},
		{adminAssets.ReadFile, "webadmin/templates/admin.html",
			[]string{"/console/assets/favicon.ico", "/console/assets/favicon-16x16.png", "/console/assets/favicon-32x32.png", "/console/assets/apple-touch-icon.png", "/console/assets/site.webmanifest", "/console/assets/logo.png"}},
		{adminAssets.ReadFile, "webadmin/templates/login.html",
			[]string{"/console/assets/favicon.ico", "/console/assets/favicon-16x16.png", "/console/assets/favicon-32x32.png", "/console/assets/apple-touch-icon.png", "/console/assets/site.webmanifest", "/console/assets/logo.png"}},
		{adminAssets.ReadFile, "webadmin/templates/mfa.html",
			[]string{"/console/assets/favicon.ico", "/console/assets/favicon-16x16.png", "/console/assets/favicon-32x32.png", "/console/assets/apple-touch-icon.png", "/console/assets/site.webmanifest", "/console/assets/logo.png"}},
	}
	for _, page := range pages {
		raw, err := page.read(page.path)
		if err != nil {
			t.Fatalf("%s: %v", page.path, err)
		}
		html := string(raw)
		for _, want := range page.want {
			if !strings.Contains(html, want) {
				t.Errorf("%s missing %s", page.path, want)
			}
		}
		if strings.Contains(html, ">DL<") {
			t.Errorf("%s still has the old DL brand mark", page.path)
		}
		if strings.Contains(html, `sizes="any"`) {
			t.Errorf("%s still declares ico sizes=\"any\"", page.path)
		}
	}
}
