package main

import (
	"testing"
)

// endpointHostKey / resolveProbeKey guard the "a stored key only travels back
// to the host it was saved for" invariant. The 2026-12-09 review flagged zero
// coverage for these two functions; the resolveProbeKey happy path already
// had TestResolveProbeKeyOnlyUsesStoredKeyOnOriginalHost, this file covers
// the host-key normalization table and the remaining probe edges.

// endpointHostKey keeps scheme + host + port and drops everything else.
func TestEndpointHostKey(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://api.example.com/v1", "https://api.example.com:443"},
		{"https://api.example.com:8443/v1", "https://api.example.com:8443"},
		{"http://api.example.com/v1", "http://api.example.com:80"},
		// An explicit default port is the same endpoint as the implicit one.
		{"https://api.example.com:443/v1", "https://api.example.com:443"},
		{"http://api.example.com:80/v1", "http://api.example.com:80"},
		// Host and scheme compare case-insensitively.
		{"https://API.Example.COM/v1", "https://api.example.com:443"},
		{"HTTPS://api.example.com/v1", "https://api.example.com:443"},
		// Path and query are not part of the key.
		{"https://api.example.com/v1/other?x=1", "https://api.example.com:443"},
		// Legacy scheme-less configs compare as http, like validateEndpointURL does.
		{"api.example.com/v1", "http://api.example.com:80"},
		{"localhost:11434/v1", "http://localhost:11434"},
		// Empty / unparseable input maps to the empty key, never to a host.
		{"", ""},
		{"https://", ""},
		{"://", ""},
		{"http://[::1", ""},
	}
	for _, c := range cases {
		if got := endpointHostKey(c.in); got != c.want {
			t.Errorf("endpointHostKey(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestResolveProbeKeyHostBindingEdges(t *testing.T) {
	a := newTestApp(t)
	id := insertTestLlmConfig(t, a, "https://api.good.example/v1", "sk-stored-secret")

	// A different port is a different endpoint, even on the same host.
	if _, err := a.resolveProbeKey(LlmConfigDto{ID: id, ApiEndpoint: "https://api.good.example:8443/v1", ApiKey: "********"}); err == nil {
		t.Error("换端口时不得复用已保存密钥")
	}
	// Explicit default port equals the implicit one.
	if key, err := a.resolveProbeKey(LlmConfigDto{ID: id, ApiEndpoint: "https://api.good.example:443/v1", ApiKey: "********"}); err != nil || key != "sk-stored-secret" {
		t.Errorf("显式 443 端口应视为同一地址，key=%q err=%v", key, err)
	}
	// An empty target endpoint never matches a stored one.
	if _, err := a.resolveProbeKey(LlmConfigDto{ID: id, ApiEndpoint: "", ApiKey: "********"}); err == nil {
		t.Error("目标地址为空时不得复用已保存密钥")
	}
	// No stored config at all: a masked key resolves to "no key", not an error.
	b := newTestApp(t)
	if key, err := b.resolveProbeKey(LlmConfigDto{ApiEndpoint: "https://api.good.example/v1", ApiKey: "********"}); err != nil || key != "" {
		t.Errorf("无已存配置时应返回空密钥，key=%q err=%v", key, err)
	}
	// A stored config with an empty key also resolves to "no key".
	emptyID := insertTestLlmConfig(t, a, "https://api.good.example/v1", "")
	if key, err := a.resolveProbeKey(LlmConfigDto{ID: emptyID, ApiEndpoint: "https://api.good.example/v1", ApiKey: "********"}); err != nil || key != "" {
		t.Errorf("已存密钥为空时应返回空密钥，key=%q err=%v", key, err)
	}
	// Both endpoints unparseable: the host keys are both "" and compare equal,
	// so the stored key is returned. Benign: the key only travels in-process
	// to the probe, which then fails on the unparseable endpoint, and the key
	// is never echoed in any probe response.
	badID := insertTestLlmConfig(t, a, "::::", "bad-stored-key")
	if key, err := a.resolveProbeKey(LlmConfigDto{ID: badID, ApiEndpoint: "::::", ApiKey: "********"}); err != nil || key != "bad-stored-key" {
		t.Errorf("两端都无法解析时当前行为是返回已存密钥，key=%q err=%v", key, err)
	}
}
