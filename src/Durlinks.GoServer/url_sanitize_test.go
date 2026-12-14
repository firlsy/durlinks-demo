package main

import (
	"strings"
	"testing"
)

// id9 §3.1：链接 URL 清洗的表驱动测试。sanitizeMultilineURL 的基础用例
// （合法多行、第二行 javascript:/data:、tab 变形的 javascript:）已在
// fixes_major_test.go 的 TestSanitizeMultilineURL 里，本文件只补缺口。

func TestSanitizeLinkURL(t *testing.T) {
	reject := []string{
		"javascript:alert(1)",
		"JaVaScRiPt:alert(1)", // scheme 大小写不敏感
		"vbscript:msgbox(1)",
		"data:text/html,<script>alert(1)</script>",
		"file:///etc/passwd",
		"about:blank",
		"blob:https://example.com/123",
		"jar:https://example.com/x.jar!/",
		"  javascript:alert(1)",   // 前导空白
		"\x01javascript:alert(1)", // 前导控制字符
		"java\tscript:alert(1)",   // scheme 内的 tab
		"javascript :alert(1)",    // 冒号前的空白
	}
	for _, raw := range reject {
		if got, err := sanitizeLinkURL(raw); err == nil {
			t.Errorf("sanitizeLinkURL(%q) 应被拒绝，实际通过并返回 %q", raw, got)
		}
	}

	pass := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"https://example.com", "https://example.com"},
		{"http://example.com/path?q=1", "http://example.com/path?q=1"},
		{"magnet:?xt=urn:btih:abc", "magnet:?xt=urn:btih:abc"}, // 库里合法的自定义协议
		{"ed2k://|file|name|123|abc|/", "ed2k://|file|name|123|abc|/"},
		{"thunder://abc", "thunder://abc"},
		{"/relative/path", "/relative/path"},                   // 相对路径放行
		{"example.com/path", "example.com/path"},               // 无 scheme 放行
		{":foo", ":foo"},                                       // 冒号在首位，不算 scheme
		{"123:foo", "123:foo"},                                 // 纯数字 scheme 不在黑名单
		{"foo bar:baz", "foo bar:baz"},                         // 探针去空白后 scheme 是 foobar，不在黑名单
		{"  https://example.com/x  ", "https://example.com/x"}, // 首尾空白被 trim
	}
	for _, tc := range pass {
		got, err := sanitizeLinkURL(tc.in)
		if err != nil {
			t.Errorf("sanitizeLinkURL(%q) 不应被拒绝：%v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("sanitizeLinkURL(%q) = %q，期望 %q", tc.in, got, tc.want)
		}
	}
}

func TestSanitizeMultilineURLRejectsLaterLines(t *testing.T) {
	// 危险协议在第三行也要被拒（第一行/第二行已由 fixes_major_test.go 覆盖）。
	for _, raw := range []string{
		"https://a.example/1\nhttps://a.example/2\njavascript:alert(1)",
		"https://a.example\nvbscript:msgbox(1)",
		"https://a.example\nfile:///etc/passwd",
	} {
		if _, err := sanitizeMultilineURL(raw); err == nil {
			t.Errorf("sanitizeMultilineURL(%q) 应被拒绝", raw)
		}
	}
	// 空输入与只有空行时返回空串，不报错。
	for _, raw := range []string{"", "\n\n", "  \r\n  "} {
		got, err := sanitizeMultilineURL(raw)
		if err != nil || got != "" {
			t.Errorf("sanitizeMultilineURL(%q) = %q, %v，期望 \"\", nil", raw, got, err)
		}
	}
	// 空行被跳过，合法行保留原顺序。
	got, err := sanitizeMultilineURL("https://a.example/1\n\nhttps://a.example/2\r\n")
	if err != nil || got != "https://a.example/1\nhttps://a.example/2" {
		t.Fatalf("合法多行含空行：got=%q err=%v", got, err)
	}
}

func TestNormalizeURLKey(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"HTTPS://Example.COM/Path/", "https://example.com/path"},
		{"https://example.com/a/", "https://example.com/a"},
		{"https://example.com/a", "https://example.com/a"},
		{"  https://example.com/  ", "https://example.com"},
		{"https://example.com///", "https://example.com"},
		{"/", "/"}, // 长度 1 的 "/" 不再剥
		{"", ""},
	}
	for _, tc := range cases {
		if got := normalizeURLKey(tc.in); got != tc.want {
			t.Errorf("normalizeURLKey(%q) = %q，期望 %q", tc.in, got, tc.want)
		}
	}
	// 去重命中：大小写与尾部 "/" 差异应归一到同一个 key。
	a, b := normalizeURLKey("HTTPS://Example.com/Path/"), normalizeURLKey("https://example.com/path")
	if a != b {
		t.Errorf("归一化后两 key 应相等：%q vs %q", a, b)
	}
}

func TestExtractDomain(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"https://www.example.com/path", "example.com"},
		{"https://example.com:8080/x", "example.com:8080"}, // 端口保留
		{"www.example.com", "example.com"},
		{"example.com/path", "example.com"},
		{"https://sub.example.com", "sub.example.com"},
		{"   https://www.example.com  ", "example.com"},
		{"", ""},
		{"   ", ""},
	}
	for _, tc := range cases {
		if got := extractDomain(tc.in); got != tc.want {
			t.Errorf("extractDomain(%q) = %q，期望 %q", tc.in, got, tc.want)
		}
	}
	// 空串与空白串都不 panic（上面已覆盖），再确认非法输入也不 panic。
	for _, raw := range []string{"://", "http://", "://bad", strings.Repeat("x", 5000)} {
		_ = extractDomain(raw)
	}
}

// P3-5 (global review 2026-12-10): the shared empty-title fallback is the
// full first URL, then "(未命名)" — never a bare domain.
func TestFallbackTitle(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"https://example.com/path", "https://example.com/path"},
		{"https://example.com/a\nhttps://example.com/b", "https://example.com/a"},
		{"", "(未命名)"},
		{"   ", "(未命名)"},
		{"plain text without a URL", "plain text without a URL"},
	}
	for _, tc := range cases {
		if got := fallbackTitle(tc.in); got != tc.want {
			t.Errorf("fallbackTitle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
