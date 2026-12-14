package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// validateEndpointURL validates the LLM endpoint URL, blocking SSRF access to cloud
// metadata / link-local / special addresses.
// Loopback (Ollama/LM Studio local models) and private networks (intranet-deployed LLM
// services) are kept available to preserve functionality.
func validateEndpointURL(raw string) (string, error) {
	if err := validateLLMEndpointShape(raw); err != nil {
		return "", err
	}
	return validateURL(raw, llmEndpointRule)
}

// validateLLMEndpointShape rejects endpoint forms that turn the LLM client
// into a general-purpose SSRF probe: embedded credentials (userinfo), query
// strings and fragments (the client appends its own path, so a query would
// also break request construction), and paths that are not a known LLM API
// shape. A gateway prefix before the known suffix stays allowed
// (https://gw.example/llm/v1, OpenRouter's /api/v1, DashScope's
// /compatible-mode/v1); arbitrary paths such as /admin/delete or
// /latest/meta-data/ do not.
func validateLLMEndpointShape(raw string) error {
	e := strings.TrimSpace(raw)
	if e == "" {
		return fmt.Errorf("接口地址为空")
	}
	u, err := url.Parse(e)
	if err != nil {
		return fmt.Errorf("接口地址无效: %v", err)
	}
	if u.User != nil {
		return errors.New("接口地址不能包含用户名或密码")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return errors.New("接口地址不能包含查询参数")
	}
	if u.Fragment != "" {
		return errors.New("接口地址不能包含片段（#）")
	}
	if port := u.Port(); port != "" {
		n := 0
		for _, c := range port {
			if c < '0' || c > '9' {
				return errors.New("接口地址端口无效")
			}
			n = n*10 + int(c-'0')
		}
		if n < 1 || n > 65535 {
			return errors.New("接口地址端口无效")
		}
	}
	esc := strings.ToLower(u.EscapedPath())
	if strings.Contains(esc, "%2f") || strings.Contains(esc, "%5c") || strings.Contains(esc, "%2e") ||
		strings.Contains(u.Path, "\\") || strings.Contains(u.Path, "..") {
		return errors.New("接口地址路径无效")
	}
	path := strings.TrimSuffix(strings.ToLower(u.Path), "/")
	if path == "" {
		return nil
	}
	for _, suffix := range []string{
		"/v1", "/v1beta",
		"/v1/chat/completions", "/chat/completions",
		"/v1/messages", "/messages",
		"/v1/responses", "/responses",
		"/v1/models", "/v1beta/models", "/models",
	} {
		if path == suffix || strings.HasSuffix(path, suffix) {
			return nil
		}
	}
	// Gemini full form: …/models/{model}:generateContent
	if strings.HasSuffix(path, ":generatecontent") && strings.Contains(path, "/models/") {
		return nil
	}
	return errors.New("接口地址路径不受支持，请填写服务根地址或 /v1 等标准接口路径")
}

// isForbiddenIP identifies high-risk SSRF targets: link-local (including cloud metadata
// 169.254.169.254), unspecified addresses, multicast, broadcast. Loopback and RFC1918
// private ranges are allowed (local/intranet models need them).
// cloudMetadataIPs are metadata endpoints that are NOT link-local, so the
// range checks below would miss them: Alibaba Cloud 100.100.100.200 (inside
// CGNAT 100.64/10, which the LLM path otherwise treats as private) and the
// AWS IPv6 endpoint fd00:ec2::254 (ULA, likewise allowed for intranet
// models). 192.0.0.192 is Oracle Cloud's legacy metadata address.
var cloudMetadataIPs = []net.IP{
	net.ParseIP("100.100.100.200"),
	net.ParseIP("fd00:ec2::254"),
	net.ParseIP("192.0.0.192"),
}

func isForbiddenIP(ip net.IP) bool {
	for _, m := range cloudMetadataIPs {
		if ip.Equal(m) {
			return true
		}
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	if ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return true
	}
	v4 := ip.To4()
	if v4 != nil {
		// 169.254.0.0/16 is already covered by IsLinkLocalUnicast; additionally block the
		// 0.x and 240/4 reserved ranges
		if v4[0] == 0 || v4[0] >= 240 {
			return true
		}
	}
	return false
}

// newLLMTransport re-validates resolved addresses at connection time and dials the
// validated IP directly. validateEndpointURL resolves once for a fast failure message;
// without this, DNS could answer "public" during validation and "link-local" at dial
// time (DNS rebinding). Loopback / private ranges stay allowed for local and intranet
// models, matching validateEndpointURL.
func newLLMTransport() *http.Transport {
	return &http.Transport{
		// Local models (Ollama/LM Studio) run on loopback and must bypass the system proxy
		Proxy:               nil,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
		DialContext: dialGuarded(dialPolicy{
			allow:     llmEgressIP,
			timeout:   10 * time.Second,
			noResolve: "接口域名无解析结果",
			tryAll:    true,
			noAddr:    "接口域名无可用地址",
		}),
	}
}

// safeLLMRedirect reuses the SSRF-hardened redirect policy, forbidding redirects to
// restricted addresses.
func safeLLMRedirect(req *http.Request, via []*http.Request) error {
	return redirectGuard(llmRedirectPolicy)(req, via)
}

// ---------- Public-network HTTP egress (notification webhooks etc.) ----------

// isPublicHTTPIP differs from isForbiddenIP by not opening any gap for loopback / private
// / ULA: notification webhooks are entered by the admin, but the test endpoint echoes the
// response, so intranet probing must be ruled out entirely.
func isPublicHTTPIP(ip net.IP) bool {
	if ip == nil || isForbiddenIP(ip) || ip.IsLoopback() || ip.IsPrivate() {
		return false
	}
	if v6 := ip.To16(); v6 != nil && v6[0]&0xfe == 0xfc { // IPv6 ULA fd00::/8
		return false
	}
	return true
}

// validatePublicHTTPURL only accepts https + public hosts, and requires every resolved
// address to be safe, so multiple A records cannot smuggle in 127.0.0.1 / 169.254.169.254.
func validatePublicHTTPURL(raw string) (string, error) {
	return validateURL(raw, publicHTTPRule)
}

// publicHTTPClient re-validates public IPs at actual connection time to defeat DNS rebinding:
// the window where validation resolves to a public IP but the connection re-resolves to
// metadata is closed.
func publicHTTPClient() *http.Client {
	return newGuardedClient(clientPolicy{
		dial: dialPolicy{
			allow:     isPublicHTTPIP,
			timeout:   10 * time.Second,
			noResolve: "目标域名无解析结果",
		},
		tlsTimeout:    10 * time.Second,
		clientTimeout: 10 * time.Second,
		redirect:      safePublicHTTPRedirect,
	})
}

func safePublicHTTPRedirect(req *http.Request, via []*http.Request) error {
	return redirectGuard(publicHTTPRedirectPolicy)(req, via)
}

// ---------- Public web page egress (link recognition reads site source) ----------

// pageFetchClient is the read-only twin of publicHTTPClient used by link
// recognition: it must also reach plain http sites (many download sites still
// have no TLS), but the dial-time check still refuses loopback / private /
// link-local targets, so a pasted intranet URL cannot be probed.
func pageFetchClient() *http.Client {
	return newGuardedClient(clientPolicy{
		dial: dialPolicy{
			allow:     isPublicHTTPIP,
			timeout:   8 * time.Second,
			noResolve: "目标域名无解析结果",
		},
		tlsTimeout:    8 * time.Second,
		clientTimeout: 12 * time.Second,
		redirect:      safePageRedirect,
	})
}

func safePageRedirect(req *http.Request, via []*http.Request) error {
	return redirectGuard(pageRedirectPolicy)(req, via)
}

// ---------- Shared egress machinery ----------
//
// The three egress paths (LLM endpoints, notification webhooks, page fetches) differ
// only in timeouts, redirect policy and which addresses they may reach. The DNS-rebinding
// guard lives here exactly once on purpose: a hole fixed on one path must not silently
// survive on the others.

// llmEgressIP allows loopback and private ranges (local / intranet models) while refusing
// metadata, link-local and reserved addresses.
func llmEgressIP(ip net.IP) bool { return !isForbiddenIP(ip) }

// dialPolicy describes how one egress path resolves and dials.
type dialPolicy struct {
	allow     func(net.IP) bool // which resolved addresses may be connected to
	timeout   time.Duration     // per-connection dial timeout
	noResolve string            // error when the host resolves to no address at all
	tryAll    bool              // dial every validated address instead of only the first
	noAddr    string            // error when tryAll exhausts every validated address
}

// dialGuarded returns a DialContext that resolves the host, checks every resolved address
// against allow, and then dials a validated IP — never the hostname, so the name cannot be
// re-resolved to a metadata address between the check and the connect.
func dialGuarded(p dialPolicy) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: p.timeout}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := net.LookupIP(host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, errors.New(p.noResolve)
		}
		for _, ip := range ips {
			if !p.allow(ip) {
				return nil, fmt.Errorf("连接目标被拒绝：%s", ip.String())
			}
		}
		if !p.tryAll {
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
		}
		// A multi-A-record host must still connect when the first validated address is
		// unreachable, so try each one in turn.
		var lastErr error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr == nil {
			lastErr = errors.New(p.noAddr)
		}
		return nil, lastErr
	}
}

// clientPolicy assembles a guarded client from the pieces the egress paths vary in.
type clientPolicy struct {
	dial          dialPolicy
	tlsTimeout    time.Duration
	clientTimeout time.Duration
	redirect      func(*http.Request, []*http.Request) error
}

func newGuardedClient(p clientPolicy) *http.Client {
	return &http.Client{
		Timeout: p.clientTimeout,
		Transport: &http.Transport{
			DialContext:         dialGuarded(p.dial),
			TLSHandshakeTimeout: p.tlsTimeout,
			ForceAttemptHTTP2:   true,
		},
		CheckRedirect: p.redirect,
	}
}

// redirectPolicy pins what a redirect may target, on top of the shared hop limit and the
// per-hop address check.
type redirectPolicy struct {
	// checkScheme validates the target; first is the original request URL and is nil when
	// the client did not record it.
	checkScheme func(first, target *url.URL) error
	allow       func(net.IP) bool
}

// redirectGuard builds a CheckRedirect from a policy. Every hop is capped at 5, must pass
// the policy's scheme/host rule, and must resolve to addresses the policy allows.
func redirectGuard(p redirectPolicy) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("重定向次数过多")
		}
		var first *url.URL
		if len(via) > 0 {
			first = via[0].URL
		}
		if err := p.checkScheme(first, req.URL); err != nil {
			return err
		}
		host := req.URL.Hostname()
		if host == "" {
			return errors.New("重定向地址缺少主机名")
		}
		ips, err := net.LookupIP(host)
		if err != nil {
			return err
		}
		for _, ip := range ips {
			if !p.allow(ip) {
				return fmt.Errorf("重定向目标被拒绝：%s", ip.String())
			}
		}
		return nil
	}
}

var (
	llmRedirectPolicy = redirectPolicy{
		// Stay on the configured scheme + host: a provider that redirects to another host
		// would otherwise receive the stored key (Go strips Authorization cross-host but
		// not custom headers such as x-api-key / x-goog-api-key), and an https→http
		// redirect would put it on the wire in plaintext.
		checkScheme: func(first, target *url.URL) error {
			if first == nil {
				return nil
			}
			if !strings.EqualFold(first.Scheme, target.Scheme) || !strings.EqualFold(first.Host, target.Host) {
				return errors.New("拒绝跨主机或降级的重定向")
			}
			return nil
		},
		allow: llmEgressIP,
	}
	publicHTTPRedirectPolicy = redirectPolicy{
		// The initial URL must be https; if a redirect downgrades to http, the webhook
		// signature and message body leave the machine in plaintext.
		checkScheme: func(_, target *url.URL) error {
			if !strings.EqualFold(target.Scheme, "https") {
				return errors.New("重定向目标必须使用 https")
			}
			return nil
		},
		allow: isPublicHTTPIP,
	}
	pageRedirectPolicy = redirectPolicy{
		checkScheme: func(_, target *url.URL) error {
			if s := strings.ToLower(target.Scheme); s != "http" && s != "https" {
				return errors.New("重定向目标协议不支持")
			}
			return nil
		},
		allow: isPublicHTTPIP,
	}
)

// urlRule describes how a user-entered URL is accepted, keeping the per-path wording of
// the error messages intact.
type urlRule struct {
	label     string // subject of the message: "接口地址" / "地址"
	schemeOK  func(string) bool
	schemeErr string
	allow     func(net.IP) bool
	denyErr   string // followed by "：<ip>"
}

// validateURL trims, parses, checks the scheme and requires every resolved address to be
// allowed, so multiple A records cannot smuggle in 127.0.0.1 / 169.254.169.254.
func validateURL(raw string, r urlRule) (string, error) {
	e := strings.TrimSpace(raw)
	if e == "" {
		return "", fmt.Errorf("%s为空", r.label)
	}
	u, err := url.Parse(e)
	if err != nil {
		return "", fmt.Errorf("%s无效: %v", r.label, err)
	}
	if !r.schemeOK(u.Scheme) {
		return "", errors.New(r.schemeErr)
	}
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("%s缺少主机名", r.label)
	}
	// Resolve the host (the resolved IPs must also be checked, in case example.com points
	// at a metadata address)
	ips, err := net.LookupIP(host)
	if err != nil {
		return "", fmt.Errorf("%s域名解析失败: %v", r.label, err)
	}
	if len(ips) == 0 {
		return "", fmt.Errorf("%s域名无解析结果", r.label)
	}
	for _, ip := range ips {
		if !r.allow(ip) {
			return "", fmt.Errorf("%s：%s", r.denyErr, ip.String())
		}
	}
	return e, nil
}

var (
	llmEndpointRule = urlRule{
		label:     "接口地址",
		schemeOK:  func(s string) bool { s = strings.ToLower(s); return s == "http" || s == "https" },
		schemeErr: "接口地址仅支持 http/https",
		allow:     llmEgressIP,
		denyErr:   "接口地址指向受限网络地址",
	}
	publicHTTPRule = urlRule{
		label:     "地址",
		schemeOK:  func(s string) bool { return strings.EqualFold(s, "https") },
		schemeErr: "仅支持 https 地址",
		allow:     isPublicHTTPIP,
		denyErr:   "地址指向非公网地址",
	}
)
