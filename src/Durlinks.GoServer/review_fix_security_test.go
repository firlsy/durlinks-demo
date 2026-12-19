package main

import (
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// LLM endpoint shape: userinfo/query/fragment and non-LLM paths are SSRF
// probe shapes and must be rejected before any DNS lookup; standard forms
// (including gateway prefixes) stay valid.
func TestValidateLLMEndpointShape(t *testing.T) {
	bad := []string{
		"https://user:pass@127.0.0.1/v1",
		"https://127.0.0.1/v1?api-version=2024-02-01",
		"https://127.0.0.1/v1#frag",
		"http://127.0.0.1/latest/meta-data/",
		"http://127.0.0.1/admin/delete",
		"https://127.0.0.1/v1/../../etc",
		"https://127.0.0.1/%2e%2e/admin",
		"https://127.0.0.1:99999/v1",
		"ftp://127.0.0.1/v1",
	}
	for _, raw := range bad {
		if _, err := validateEndpointURL(raw); err == nil {
			t.Errorf("validateEndpointURL(%q) 应拒绝", raw)
		}
	}
	good := []string{
		"http://127.0.0.1:11434/v1",
		"http://127.0.0.1:11434",
		"http://127.0.0.1:8080/llm/v1",
		"http://127.0.0.1:8080/api/v1/chat/completions",
		"http://127.0.0.1:8080/compatible-mode/v1",
		"http://127.0.0.1/v1beta/models/gemini-2.0-flash:generateContent",
		"http://[::1]:1234/v1",
	}
	for _, raw := range good {
		if _, err := validateEndpointURL(raw); err != nil {
			t.Errorf("validateEndpointURL(%q) 应通过，实际 %v", raw, err)
		}
	}
}

// Cloud metadata addresses that are not link-local must still be forbidden
// on the LLM egress path (which otherwise allows private ranges).
func TestCloudMetadataIPsForbidden(t *testing.T) {
	for _, s := range []string{"100.100.100.200", "fd00:ec2::254", "192.0.0.192", "169.254.169.254"} {
		if !isForbiddenIP(net.ParseIP(s)) {
			t.Errorf("isForbiddenIP(%s) 应为 true", s)
		}
		if llmEgressIP(net.ParseIP(s)) {
			t.Errorf("llmEgressIP(%s) 应拒绝", s)
		}
	}
	for _, raw := range []string{"http://100.100.100.200/v1", "http://[fd00:ec2::254]/v1"} {
		if _, err := validateEndpointURL(raw); err == nil {
			t.Errorf("validateEndpointURL(%q) 应拒绝元数据地址", raw)
		}
	}
	// Local/intranet models remain reachable.
	if !llmEgressIP(net.ParseIP("127.0.0.1")) || !llmEgressIP(net.ParseIP("192.168.1.10")) {
		t.Error("回环/内网模型地址不应被封")
	}
}

// URL builders join via url.Parse: legacy stored userinfo/query/fragment
// never reaches the request URL, gateway prefixes survive.
func TestLLMURLBuildersStripSmuggledParts(t *testing.T) {
	if got := chatURL("https://user:pass@api.example.com/llm/v1?x=1#y"); got != "https://api.example.com/llm/v1/chat/completions" {
		t.Errorf("chatURL = %q", got)
	}
	if got := modelsURLForProtocol("https://api.example.com/api/v1/chat/completions", "openai"); got != "https://api.example.com/api/v1/models" {
		t.Errorf("modelsURLForProtocol = %q", got)
	}
	if got := geminiGenerateURL("https://generativelanguage.googleapis.com", "gemini-2.0-flash"); got != "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.0-flash:generateContent" {
		t.Errorf("geminiGenerateURL = %q", got)
	}
	if got := chatURL("::::"); got != "" {
		t.Errorf("chatURL(无效) = %q, want 空", got)
	}
}

// Public submission main link: userinfo and private/loopback hosts (in any
// spelling) are rejected; ordinary public links and bare domains pass.
func TestNormalizeSubmitURLHardening(t *testing.T) {
	bad := []string{
		"https://user:pass@pan.baidu.com/s/abc",
		"http://127.0.0.1/admin",
		"http://127.1/admin",
		"http://2130706433/admin",
		"http://0x7f000001/admin",
		"http://0177.0.0.1/admin",
		"http://10.0.0.5/share",
		"http://192.168.1.1/router",
		"http://172.16.0.9/x",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.100.100.200/v1",
		"http://[::1]/x",
		"http://[fd00:ec2::254]/x",
		"http://localhost:8788/console",
		"http://foo.localhost/x",
		"magnet:?xt=urn:btih:0123456789abcdef",
		"javascript:alert(1)",
	}
	for _, raw := range bad {
		if _, err := normalizeSubmitURL(raw, langZhCN); err == nil {
			t.Errorf("normalizeSubmitURL(%q) 应拒绝", raw)
		}
	}
	good := map[string]string{
		"pan.baidu.com/s/abc":            "https://pan.baidu.com/s/abc",
		"https://example.com/a?b=c#d":    "https://example.com/a?b=c#d",
		"http://8.8.8.8/dns":             "http://8.8.8.8/dns",
		"https://sub.example.co.uk/path": "https://sub.example.co.uk/path",
	}
	for raw, want := range good {
		got, err := normalizeSubmitURL(raw, langZhCN)
		if err != nil || got != want {
			t.Errorf("normalizeSubmitURL(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
}

// Sub-links share the main link's rules: exact http/https, length cap, no
// userinfo/private hosts; invalid entries drop instead of failing the batch.
func TestCleanSubLinksHardening(t *testing.T) {
	long := "https://example.com/" + strings.Repeat("a", 2100)
	out := cleanSubLinks([]string{
		"https://example.com/ok",
		"httpx://example.com/evil",
		"httpfoo://example.com/evil",
		"https://user:pass@example.com/cred",
		"http://127.0.0.1/internal",
		"javascript:alert(1)",
		long,
		"example.com/bare",
		"https://example.com/ok", // duplicate
	})
	if len(out) != 2 || out[0].URL != "https://example.com/ok" || out[1].URL != "https://example.com/bare" {
		t.Fatalf("cleanSubLinks = %+v, want 仅两条合法子链接", out)
	}
	many := make([]string, 0, 30)
	for i := 0; i < 30; i++ {
		many = append(many, "https://example.com/"+strings.Repeat("x", i+1))
	}
	if got := cleanSubLinks(many); len(got) != submitMaxSubLinks {
		t.Errorf("子链接条数 = %d, want 上限 %d", len(got), submitMaxSubLinks)
	}
}

// CF-Connecting-IP wins over a client-supplied X-Forwarded-For first entry
// when the peer is a trusted proxy; untrusted peers cannot forge any of it.
func TestRealClientIPPrefersCFConnectingIP(t *testing.T) {
	cfg := &Config{}
	cfg.Security.BehindProxy = true
	a := &App{cfg: cfg}
	req := httptest.NewRequest("POST", "/api/auth/login", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("CF-Connecting-IP", "203.0.113.7")
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.7")
	if got := a.realClientIP(req); got != "203.0.113.7" {
		t.Errorf("realClientIP = %q, want CF-Connecting-IP", got)
	}
	req.RemoteAddr = "198.51.100.9:1234"
	if got := a.realClientIP(req); got != "198.51.100.9" {
		t.Errorf("不可信来源 realClientIP = %q, want RemoteAddr", got)
	}
}

// TOTP replay: a counter that logged in once never succeeds again; wrong
// codes consume an account-level budget that fresh challenges cannot reset.
func TestTotpReplayAndAccountBudget(t *testing.T) {
	secret := GenerateMfaSecret()
	code := computeTOTP(secret, time.Now().Unix()/30)
	if ok, over := claimTotpLogin(910001, secret, code); !ok || over {
		t.Fatalf("首次登录应成功 ok=%v over=%v", ok, over)
	}
	if ok, _ := claimTotpLogin(910001, secret, code); ok {
		t.Fatal("同一 counter 重放不应成功")
	}
	// A different secret (re-bind) starts clean for the same account.
	secret2 := GenerateMfaSecret()
	if ok, _ := claimTotpLogin(910001, secret2, computeTOTP(secret2, time.Now().Unix()/30)); !ok {
		t.Fatal("换密钥后应可正常登录")
	}

	// Budget: 10 wrong codes lock the account even for the correct code.
	secret3 := GenerateMfaSecret()
	valid := map[string]bool{}
	now := time.Now().Unix() / 30
	for d := int64(-1); d <= 1; d++ {
		valid[computeTOTP(secret3, now+d)] = true
	}
	wrong := "000000"
	for valid[wrong] {
		wrong = "111111"
	}
	for i := 0; i < totpWrongBudgetMax; i++ {
		if ok, over := claimTotpLogin(910002, secret3, wrong); ok || over {
			t.Fatalf("第 %d 次错码 ok=%v over=%v", i+1, ok, over)
		}
	}
	if ok, over := claimTotpLogin(910002, secret3, computeTOTP(secret3, now)); ok || !over {
		t.Fatalf("超预算后正确码也应拒绝 ok=%v over=%v", ok, over)
	}
}
