package main

import (
	"context"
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
	e := strings.TrimSpace(raw)
	if e == "" {
		return "", fmt.Errorf("接口地址为空")
	}
	u, err := url.Parse(e)
	if err != nil {
		return "", fmt.Errorf("接口地址无效: %v", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("接口地址仅支持 http/https")
	}
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("接口地址缺少主机名")
	}
	// Resolve the host (the resolved IPs must also be checked, in case example.com points
	// at a metadata address)
	ips, err := net.LookupIP(host)
	if err != nil {
		return "", fmt.Errorf("接口地址域名解析失败: %v", err)
	}
	if len(ips) == 0 {
		return "", fmt.Errorf("接口地址域名无解析结果")
	}
	for _, ip := range ips {
		if isForbiddenIP(ip) {
			return "", fmt.Errorf("接口地址指向受限网络地址：%s", ip.String())
		}
	}
	return e, nil
}

// isForbiddenIP identifies high-risk SSRF targets: link-local (including cloud metadata
// 169.254.169.254), unspecified addresses, multicast, broadcast. Loopback and RFC1918
// private ranges are allowed (local/intranet models need them).
func isForbiddenIP(ip net.IP) bool {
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
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Transport{
		// Local models (Ollama/LM Studio) run on loopback and must bypass the system proxy
		Proxy:               nil,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.LookupIP(host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("接口域名无解析结果")
			}
			for _, ip := range ips {
				if isForbiddenIP(ip) {
					return nil, fmt.Errorf("连接目标被拒绝：%s", ip.String())
				}
			}
			// Dial the addresses that were just validated instead of letting the dialer
			// resolve the hostname again; try each one so a multi-A-record host still
			// connects when the first address is unreachable.
			var lastErr error
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr == nil {
				lastErr = fmt.Errorf("接口域名无可用地址")
			}
			return nil, lastErr
		},
	}
}

// safeLLMRedirect reuses the SSRF-hardened redirect policy, forbidding redirects to
// restricted addresses.
func safeLLMRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return fmt.Errorf("重定向次数过多")
	}
	// Stay on the configured scheme + host: a provider that redirects to another host
	// would otherwise receive the stored key (Go strips Authorization cross-host but
	// not custom headers such as x-api-key / x-goog-api-key), and an https→http
	// redirect would put it on the wire in plaintext.
	if len(via) > 0 {
		first := via[0].URL
		if !strings.EqualFold(first.Scheme, req.URL.Scheme) || !strings.EqualFold(first.Host, req.URL.Host) {
			return fmt.Errorf("拒绝跨主机或降级的重定向")
		}
	}
	host := req.URL.Hostname()
	if host == "" {
		return fmt.Errorf("重定向地址缺少主机名")
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return err
	}
	for _, ip := range ips {
		if isForbiddenIP(ip) {
			return fmt.Errorf("重定向目标被拒绝：%s", ip.String())
		}
	}
	return nil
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
	e := strings.TrimSpace(raw)
	if e == "" {
		return "", fmt.Errorf("地址为空")
	}
	u, err := url.Parse(e)
	if err != nil {
		return "", fmt.Errorf("地址无效: %v", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("仅支持 https 地址")
	}
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("缺少主机名")
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return "", fmt.Errorf("域名解析失败: %v", err)
	}
	if len(ips) == 0 {
		return "", fmt.Errorf("域名无解析结果")
	}
	for _, ip := range ips {
		if !isPublicHTTPIP(ip) {
			return "", fmt.Errorf("地址指向非公网地址：%s", ip.String())
		}
	}
	return e, nil
}

// publicHTTPClient re-validates public IPs at actual connection time to defeat DNS rebinding:
// the window where validation resolves to a public IP but the connection re-resolves to
// metadata is closed.
func publicHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.LookupIP(host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("目标域名无解析结果")
			}
			for _, ip := range ips {
				if !isPublicHTTPIP(ip) {
					return nil, fmt.Errorf("连接目标被拒绝：%s", ip.String())
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
		},
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	return &http.Client{
		Timeout:       10 * time.Second,
		Transport:     transport,
		CheckRedirect: safePublicHTTPRedirect,
	}
}

func safePublicHTTPRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return fmt.Errorf("重定向次数过多")
	}
	// The initial URL must be https; if a redirect downgrades to http, the webhook signature
	// and message body leave the machine in plaintext.
	if !strings.EqualFold(req.URL.Scheme, "https") {
		return fmt.Errorf("重定向目标必须使用 https")
	}
	host := req.URL.Hostname()
	if host == "" {
		return fmt.Errorf("重定向地址缺少主机名")
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return err
	}
	for _, ip := range ips {
		if !isPublicHTTPIP(ip) {
			return fmt.Errorf("重定向目标被拒绝：%s", ip.String())
		}
	}
	return nil
}

// ---------- Public web page egress (link recognition reads site source) ----------

// pageFetchClient is the read-only twin of publicHTTPClient used by link
// recognition: it must also reach plain http sites (many download sites still
// have no TLS), but the dial-time check still refuses loopback / private /
// link-local targets, so a pasted intranet URL cannot be probed.
func pageFetchClient() *http.Client {
	dialer := &net.Dialer{Timeout: 8 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.LookupIP(host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("目标域名无解析结果")
			}
			for _, ip := range ips {
				if !isPublicHTTPIP(ip) {
					return nil, fmt.Errorf("连接目标被拒绝：%s", ip.String())
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
		},
		TLSHandshakeTimeout: 8 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	return &http.Client{
		Timeout:       12 * time.Second,
		Transport:     transport,
		CheckRedirect: safePageRedirect,
	}
}

func safePageRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return fmt.Errorf("重定向次数过多")
	}
	if s := strings.ToLower(req.URL.Scheme); s != "http" && s != "https" {
		return fmt.Errorf("重定向目标协议不支持")
	}
	host := req.URL.Hostname()
	if host == "" {
		return fmt.Errorf("重定向地址缺少主机名")
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return err
	}
	for _, ip := range ips {
		if !isPublicHTTPIP(ip) {
			return fmt.Errorf("重定向目标被拒绝：%s", ip.String())
		}
	}
	return nil
}
