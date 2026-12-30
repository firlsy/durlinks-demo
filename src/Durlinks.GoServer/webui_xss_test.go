package main

import (
	"bytes"
	"strings"
	"testing"
)

// The front page reflects the raw ?q= keyword through Tf, which
// returns template.HTML for the count line's <b> markup. String
// arguments must be escaped so a crafted keyword cannot inject
// markup into the public origin.
func TestFrontPageEscapesKeywordInTf(t *testing.T) {
	payload := `<img src=x onerror=alert(1)>`
	data := webData{
		Q: payload, Page: 1, Total: 0, TotalPages: 1, MaxPage: 1,
		PageSize: 20, PageSizes: []int{20},
		Lang: langZhCN, I18N: i18nJSON(langZhCN),
		Site: siteInfo{Name: payload}.withDefaults(),
	}
	var buf bytes.Buffer
	if err := indexTemplate.Execute(&buf, data); err != nil {
		t.Fatalf("render index: %v", err)
	}
	html := buf.String()
	if strings.Contains(html, payload) {
		t.Fatalf("keyword payload rendered unescaped")
	}
	if !strings.Contains(html, "&lt;img src=x onerror=alert(1)&gt;") {
		t.Fatalf("escaped keyword missing from count line")
	}
	// The trusted markup in the message itself survives, and the
	// numeric arguments are not mangled.
	if !strings.Contains(html, "共 <b>0</b> 条结果") {
		t.Fatalf("count line markup/numbers broken")
	}
}

// The share page foot note interpolates the admin-set site name;
// sharePageData.Tf returns a plain string, so the template escapes
// it — pin that contract.
func TestSharePageEscapesSiteNameInTf(t *testing.T) {
	payload := `<script>alert(1)</script>`
	data := sharePageData{
		Site:     siteInfo{Name: payload}.withDefaults(),
		Count:    0,
		Lang:     langZhCN,
		I18N:     i18nJSON(langZhCN),
		AssetCSS: "test",
	}
	var buf bytes.Buffer
	if err := shareTemplate.Execute(&buf, data); err != nil {
		t.Fatalf("render share: %v", err)
	}
	if strings.Contains(buf.String(), payload) {
		t.Fatalf("site name payload rendered unescaped on share page")
	}
}
