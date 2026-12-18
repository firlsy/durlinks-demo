package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Four-checks groups 1–2 (2026-12-19): GBK titles must be decoded
// before they reach a TEXT column, and content monitoring must only
// trust observations that actually describe the linked page.

// gbkTitleMirrorSite is 开源软件镜像站 in GBK bytes, hard-coded so the
// test needs no extra encoding dependency.
const gbkTitleMirrorSite = "\xbf\xaa\xd4\xb4\xc8\xed\xbc\xfe\xbe\xb5\xcf\xf1\xd5\xbe"

func TestFourChecksGBKTitleDecoded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gbk-header":
			w.Header().Set("Content-Type", "text/html; charset=gbk")
		case "/gbk-meta":
			// No charset in the header: the <meta charset> sniff
			// in charset.NewReader must find it.
			w.Header().Set("Content-Type", "text/html")
		case "/invalid-utf8":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodGet {
			return
		}
		switch r.URL.Path {
		case "/gbk-header":
			_, _ = w.Write([]byte("<html><head><title>" + gbkTitleMirrorSite + "</title></head><body>ok</body></html>"))
		case "/gbk-meta":
			_, _ = w.Write([]byte(`<html><head><meta charset="gbk"><title>` + gbkTitleMirrorSite + "</title></head><body>ok</body></html>"))
		case "/invalid-utf8":
			_, _ = w.Write([]byte("<html><head><title>abc\xff\xfe\x80def</title></head><body>ok</body></html>"))
		}
	}))
	defer server.Close()
	old := linkCheckClient
	linkCheckClient = server.Client()
	t.Cleanup(func() { linkCheckClient = old })

	for _, path := range []string{"/gbk-header", "/gbk-meta"} {
		res := (&App{}).checkOneLink(context.Background(), server.URL+path)
		if res.Status != checkOK || !res.PageBodyRead {
			t.Fatalf("checkOneLink(%s) = %+v, want ok with a trusted body", path, res)
		}
		if res.PageTitle != "开源软件镜像站" {
			t.Errorf("checkOneLink(%s) title = %q, want GBK decoded to 开源软件镜像站", path, res.PageTitle)
		}
		if !utf8.ValidString(res.PageTitle) {
			t.Errorf("checkOneLink(%s) title is not valid UTF-8: %q", path, res.PageTitle)
		}
	}
	// Declared UTF-8 but carrying invalid sequences: the stored
	// title must still be valid UTF-8 (ToValidUTF8 fallback), never
	// raw bytes that would abort a PostgreSQL TEXT write.
	res := (&App{}).checkOneLink(context.Background(), server.URL+"/invalid-utf8")
	if !utf8.ValidString(res.PageTitle) || !strings.Contains(res.PageTitle, "abc") {
		t.Errorf("invalid-UTF8 title = %q, want sanitised valid UTF-8 keeping the readable part", res.PageTitle)
	}
}

// A challenge wall, a non-2xx secondary GET, or a secondary GET that
// lands on a different URL than the HEAD probe must not become a
// content observation: no title, no parking, bodyRead=false. The
// verdict itself still follows the existing rules (challenge →
// blocked, HEAD 200 + GET 404 → ok).
func TestFourChecksUntrustedBodyNotObserved(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/challenge":
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`<html><head><title>Attention Required | Cloudflare</title></head><body><div class="cf-challenge">Verify you are human</div></body></html>`))
			}
		case "/get-404":
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`<html><head><title>页面不存在错误页</title></head><body>gone</body></html>`))
			} else {
				w.WriteHeader(http.StatusOK)
			}
		case "/get-503-challenge":
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`<html><head><title>Attention Required</title></head><body>cf-challenge Verify you are human</body></html>`))
			} else {
				w.WriteHeader(http.StatusOK)
			}
		case "/landing-mismatch":
			if r.Method == http.MethodGet {
				http.Redirect(w, r, "/elsewhere", http.StatusFound)
			} else {
				w.WriteHeader(http.StatusOK)
			}
		case "/elsewhere":
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`<html><head><title>别处落点的标题站</title></head><body>elsewhere</body></html>`))
			}
		case "/normal":
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`<html><head><title>正常标题站</title></head><body>ok</body></html>`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	old := linkCheckClient
	linkCheckClient = server.Client()
	t.Cleanup(func() { linkCheckClient = old })

	cases := []struct {
		path          string
		wantStatus    string
		wantRead      bool
		wantTitle     string
		wantChallenge bool
	}{
		{"/challenge", checkBlocked, false, "", true},
		{"/get-404", checkOK, false, "", false},
		{"/get-503-challenge", checkBlocked, false, "", true},
		{"/landing-mismatch", checkOK, false, "", false},
		{"/normal", checkOK, true, "正常标题站", false},
	}
	for _, c := range cases {
		res := (&App{}).checkOneLink(context.Background(), server.URL+c.path)
		if res.Status != c.wantStatus {
			t.Errorf("checkOneLink(%s) status = %s, want %s (err %q)", c.path, res.Status, c.wantStatus, res.Err)
		}
		if res.PageBodyRead != c.wantRead || res.PageTitle != c.wantTitle || res.PageParked || res.PageChallenge != c.wantChallenge {
			t.Errorf("checkOneLink(%s) observation = read=%v title=%q parked=%v challenge=%v, want read=%v title=%q parked=false challenge=%v",
				c.path, res.PageBodyRead, res.PageTitle, res.PageParked, res.PageChallenge, c.wantRead, c.wantTitle, c.wantChallenge)
		}
	}
}

// The title and domain baselines complete independently: a
// half-built baseline must not disable the missing half forever,
// and completing it never alerts on that field.
func TestFourChecksContentBaselinePerField(t *testing.T) {
	now := isoTime(time.Now())
	titleObs := func(title string) contentObservation {
		return contentObservation{title: title, bodyRead: true}
	}

	// Domain first (e.g. a non-HTML 200): only the domain baseline.
	st, ev := evaluateContentChange(contentState{}, "https://example.com/", "https://example.com/",
		contentObservation{}, 200, now)
	if ev != "" || st.baseFinalURL == "" || st.baseTitle != "" {
		t.Fatalf("domain-only baseline wrong: %+v ev=%q", st, ev)
	}
	// An empty title does not fill the title baseline.
	st, ev = evaluateContentChange(st, "https://example.com/", "https://example.com/", titleObs(""), 200, now)
	if ev != "" || st.baseTitle != "" || st.changedAt != "" {
		t.Fatalf("empty title filled baseline: %+v ev=%q", st, ev)
	}
	// First trusted title completes the baseline silently…
	st, ev = evaluateContentChange(st, "https://example.com/", "https://example.com/",
		titleObs("开源软件镜像站"), 200, now)
	if ev != "" || st.baseTitle != "开源软件镜像站" || st.changedAt != "" {
		t.Fatalf("title baseline completion wrong: %+v ev=%q", st, ev)
	}
	// …and title monitoring is alive afterwards.
	st, ev = evaluateContentChange(st, "https://example.com/", "https://example.com/",
		titleObs("棋牌游戏大厅注册送金"), 200, now)
	if st.changedAt == "" || ev == "" || !strings.Contains(st.reason, "标题大改") {
		t.Fatalf("title rewrite after completion not flagged: %+v ev=%q", st, ev)
	}

	// Title first (trusted body, no 2xx landing): only the title.
	st2, ev := evaluateContentChange(contentState{}, "https://example.com/", "",
		titleObs("开源软件镜像站"), 0, now)
	if ev != "" || st2.baseTitle == "" || st2.baseFinalURL != "" {
		t.Fatalf("title-only baseline wrong: %+v ev=%q", st2, ev)
	}
	// First 2xx landing completes the domain baseline silently, even
	// on a different domain than the link itself.
	st2, ev = evaluateContentChange(st2, "https://example.com/", "https://other-site.net/",
		titleObs("开源软件镜像站"), 200, now)
	if ev != "" || st2.baseFinalURL != "https://other-site.net/" || st2.changedAt != "" {
		t.Fatalf("domain baseline completion wrong: %+v ev=%q", st2, ev)
	}
	// …and domain monitoring is alive afterwards.
	st2, ev = evaluateContentChange(st2, "https://example.com/", "https://third-site.org/",
		titleObs("开源软件镜像站"), 200, now)
	if st2.changedAt == "" || ev == "" || !strings.Contains(st2.reason, "新域名") {
		t.Fatalf("domain move after completion not flagged: %+v ev=%q", st2, ev)
	}

	// A non-2xx landing builds no baseline and feeds no judgement.
	st3, ev := evaluateContentChange(contentState{}, "https://example.com/", "https://other-site.net/",
		contentObservation{}, 404, now)
	if ev != "" || st3.baseTitle != "" || st3.baseFinalURL != "" || st3.lastFinalURL != "" {
		t.Fatalf("non-2xx landing built a baseline: %+v ev=%q", st3, ev)
	}
	st4, _ := evaluateContentChange(contentState{}, "https://example.com/", "https://example.com/",
		titleObs("开源软件镜像站"), 200, now)
	st4, ev = evaluateContentChange(st4, "https://example.com/", "https://other-site.net/",
		contentObservation{}, 403, now)
	if ev != "" || st4.changedAt != "" || st4.lastFinalURL != "https://example.com/" {
		t.Fatalf("non-2xx landing fed the domain judgement: %+v ev=%q", st4, ev)
	}

	// A challenge wall builds no baseline at all — not even the
	// domain side of a 200 landing — and judges nothing.
	st5, ev := evaluateContentChange(contentState{}, "https://example.com/", "https://example.com/",
		contentObservation{challenge: true}, 200, now)
	if ev != "" || st5.baseTitle != "" || st5.baseFinalURL != "" || st5.lastFinalURL != "" {
		t.Fatalf("challenge probe built a baseline: %+v ev=%q", st5, ev)
	}
	st4, ev = evaluateContentChange(st4, "https://example.com/", "https://other-site.net/",
		contentObservation{challenge: true}, 200, now)
	if ev != "" || st4.changedAt != "" || st4.lastFinalURL != "https://example.com/" {
		t.Fatalf("challenge probe fed the domain judgement: %+v ev=%q", st4, ev)
	}
}

// Auto-clear requires positive evidence: an empty title (nothing
// read) or a parked page keeps the flag; a title similar to the
// baseline, or the domain returning to the baseline, clears it.
func TestFourChecksContentAutoClearNeedsEvidence(t *testing.T) {
	now := isoTime(time.Now())
	obs := func(title string) contentObservation {
		return contentObservation{title: title, bodyRead: true}
	}
	st, _ := evaluateContentChange(contentState{}, "https://example.com/", "https://example.com/",
		obs("开源软件镜像站"), 200, now)
	st, _ = evaluateContentChange(st, "https://example.com/", "https://example.com/",
		obs("棋牌游戏大厅注册送金"), 200, now)
	if st.changedAt == "" {
		t.Fatalf("setup: title rewrite not flagged: %+v", st)
	}
	// Empty title, domain already at baseline: still no clear —
	// "didn't read a title" is not evidence of recovery.
	st, ev := evaluateContentChange(st, "https://example.com/", "https://example.com/", obs(""), 200, now)
	if st.changedAt == "" || ev != "" {
		t.Fatalf("empty title cleared the flag: %+v ev=%q", st, ev)
	}
	// Baseline title but parked markers present: no clear.
	st, ev = evaluateContentChange(st, "https://example.com/", "https://example.com/",
		contentObservation{title: "开源软件镜像站", parked: true, bodyRead: true}, 200, now)
	if st.changedAt == "" || !strings.Contains(st.reason, "停放") {
		t.Fatalf("parked page cleared the flag: %+v ev=%q", st, ev)
	}
	// Title back to baseline wording, no parking: clears.
	st, ev = evaluateContentChange(st, "https://example.com/", "https://example.com/",
		obs("开源软件镜像站"), 200, now)
	if st.changedAt != "" || ev == "" {
		t.Fatalf("return to baseline title did not clear: %+v ev=%q", st, ev)
	}

	// Domain flag: the domain returning to the baseline clears even
	// when no body was read this round.
	st2, _ := evaluateContentChange(contentState{}, "https://example.com/", "https://example.com/",
		obs("开源软件镜像站"), 200, now)
	st2, _ = evaluateContentChange(st2, "https://example.com/", "https://other-site.net/",
		obs("开源软件镜像站"), 200, now)
	if st2.changedAt == "" {
		t.Fatalf("setup: domain move not flagged: %+v", st2)
	}
	st2, ev = evaluateContentChange(st2, "https://example.com/", "https://example.com/",
		contentObservation{}, 200, now)
	if st2.changedAt != "" || ev == "" {
		t.Fatalf("domain return did not clear: %+v ev=%q", st2, ev)
	}
}

func TestFourChecksRegistrableDomainIPAndTrailingDot(t *testing.T) {
	cases := []struct{ host, want string }{
		{"192.168.1.1", "192.168.1.1"},  // IPv4: not "1.1"
		{"10.0.0.1", "10.0.0.1"},        // shares no tail with the above
		{"2001:db8::1", "2001:db8::1"},  // IPv6 as-is
		{"example.com.", "example.com"}, // trailing root dot
		{"www.example.com.", "example.com"},
		{"sub.example.co.uk.", "example.co.uk"},
		{"EXAMPLE.COM.", "example.com"},
		{"localhost.", "localhost"},
		{"sub.example.com", "example.com"}, // ordinary case unchanged
		{"example.com", "example.com"},
	}
	for _, c := range cases {
		if got := registrableDomain(c.host); got != c.want {
			t.Errorf("registrableDomain(%q) = %q, want %q", c.host, got, c.want)
		}
	}
	// The dotted and undotted spellings of one landing agree, and
	// two different IPs are different domains.
	if urlRegistrableDomain("https://example.com./a") != urlRegistrableDomain("https://www.example.com/a") {
		t.Error("trailing-dot landing domain disagrees with the plain spelling")
	}
	if urlRegistrableDomain("http://192.168.1.1/a") == urlRegistrableDomain("http://10.0.0.1/a") {
		t.Error("distinct IPs collapsed to one registrable domain")
	}
}

// Even a hand-built result carrying invalid UTF-8 must be sanitised
// before it lands in the content columns.
func TestFourChecksInvalidUTF8SanitizedOnStore(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "示例", "https://example.com/", "", nil)
	a.storeCheckResultSource(id, checkResult{
		Status: checkOK, HTTP: 200, FinalURL: "https://example.com/",
		PageTitle: "标题\xff\xfe站", PageBodyRead: true,
	}, checkTaskSourceServer)
	st := readContentState(t, a, id)
	if !utf8.ValidString(st.baseTitle) || !utf8.ValidString(st.lastTitle) {
		t.Fatalf("stored content titles are not valid UTF-8: base=%q last=%q", st.baseTitle, st.lastTitle)
	}
	if !strings.Contains(st.baseTitle, "标题") || !strings.Contains(st.baseTitle, "站") {
		t.Fatalf("sanitised title lost its readable part: %q", st.baseTitle)
	}
}

// NUL bytes are valid UTF-8, so ToValidUTF8 alone let them into TEXT
// columns, where PostgreSQL rejects the whole verdict transaction.
// The one sanitiser must strip them from every persisted text field.
// (SQLite accepts NUL, so assert on the sanitised values directly.)
func TestFourChecksValidUTF8TextStripsNUL(t *testing.T) {
	if got := validUTF8Text("a\x00b\xffc\x00"); strings.ContainsRune(got, 0) || !utf8.ValidString(got) {
		t.Fatalf("validUTF8Text kept NUL/invalid bytes: %q", got)
	}
	if got := decodeCheckPageText([]byte("<title>镜\x00像站</title>"), "text/html; charset=utf-8"); strings.ContainsRune(got, 0) {
		t.Fatalf("decodeCheckPageText kept NUL: %q", got)
	}
	now := isoTime(time.Now())
	st, _ := evaluateContentChange(contentState{}, "https://example.com/",
		"https://example.com/\x00x",
		contentObservation{title: "开源\x00软件镜像站", bodyRead: true}, 200, now)
	for name, v := range map[string]string{
		"baseTitle": st.baseTitle, "baseFinalURL": st.baseFinalURL,
		"lastTitle": st.lastTitle, "lastFinalURL": st.lastFinalURL, "reason": st.reason,
	} {
		if strings.ContainsRune(v, 0) || !utf8.ValidString(v) {
			t.Fatalf("content state %s carries NUL/invalid bytes: %q", name, v)
		}
	}
}

// Auto-clear evidence is per flagged dimension: recovery in one
// dimension never clears a flag raised in another, and a
// multi-dimension flag needs every dimension back.
func TestFourChecksAutoClearPerDimension(t *testing.T) {
	now := isoTime(time.Now())
	obs := func(title string) contentObservation {
		return contentObservation{title: title, bodyRead: true}
	}
	base, _ := evaluateContentChange(contentState{}, "https://example.com/", "https://example.com/",
		obs("开源软件镜像站"), 200, now)

	// Title flag + only the domain at baseline (empty title read):
	// domain evidence must not clear the title flag.
	st, _ := evaluateContentChange(base, "https://example.com/", "https://example.com/",
		obs("棋牌游戏大厅注册送金"), 200, now)
	if st.changedAt == "" || !strings.Contains(st.reason, "标题大改") {
		t.Fatalf("setup: title flag missing: %+v", st)
	}
	st, ev := evaluateContentChange(st, "https://example.com/", "https://example.com/", obs(""), 200, now)
	if st.changedAt == "" || ev != "" {
		t.Fatalf("domain-only evidence cleared a title flag: %+v ev=%q", st, ev)
	}

	// Pure domain flag + domain back + empty title: clears — the
	// empty title is not part of this flag and must not block it.
	st2, _ := evaluateContentChange(base, "https://example.com/", "https://other-site.net/",
		obs("开源软件镜像站"), 200, now)
	if st2.changedAt == "" || strings.Contains(st2.reason, "标题大改") {
		t.Fatalf("setup: pure domain flag wrong: %+v", st2)
	}
	st2, ev = evaluateContentChange(st2, "https://example.com/", "https://example.com/", obs(""), 200, now)
	if st2.changedAt != "" || ev == "" {
		t.Fatalf("domain recovery did not clear pure domain flag: %+v ev=%q", st2, ev)
	}

	// Multi-dimension flag (title + domain): title back but the
	// domain not observed this round → still flagged; both back →
	// clears.
	st3, _ := evaluateContentChange(base, "https://example.com/", "https://other-site.net/",
		obs("棋牌游戏大厅注册送金"), 200, now)
	if !strings.Contains(st3.reason, "标题大改") || !strings.Contains(st3.reason, "新域名") {
		t.Fatalf("setup: multi-dimension flag wrong: %+v", st3)
	}
	st3, ev = evaluateContentChange(st3, "https://example.com/", "", obs("开源软件镜像站"), 0, now)
	if st3.changedAt == "" || ev != "" {
		t.Fatalf("title-only evidence cleared a title+domain flag: %+v ev=%q", st3, ev)
	}
	st3, ev = evaluateContentChange(st3, "https://example.com/", "https://example.com/",
		obs("开源软件镜像站"), 200, now)
	if st3.changedAt != "" || ev == "" {
		t.Fatalf("full recovery did not clear multi-dimension flag: %+v ev=%q", st3, ev)
	}

	// Parking flag: domain back but no trusted body read → no
	// clear; a trusted clean body clears.
	st4, _ := evaluateContentChange(base, "https://example.com/", "https://example.com/",
		contentObservation{title: "开源软件镜像站", parked: true, bodyRead: true}, 200, now)
	if st4.changedAt == "" || !strings.Contains(st4.reason, "停放") {
		t.Fatalf("setup: parking flag missing: %+v", st4)
	}
	st4, ev = evaluateContentChange(st4, "https://example.com/", "https://example.com/",
		contentObservation{}, 200, now)
	if st4.changedAt == "" || ev != "" {
		t.Fatalf("unread body cleared a parking flag: %+v ev=%q", st4, ev)
	}
	st4, ev = evaluateContentChange(st4, "https://example.com/", "https://example.com/",
		obs("开源软件镜像站"), 200, now)
	if st4.changedAt != "" || ev == "" {
		t.Fatalf("clean trusted body did not clear parking flag: %+v ev=%q", st4, ev)
	}
}

// A half-built baseline is not completed from a drifted round: the
// page that jumped to a new domain must not donate its title as the
// title baseline. Completion waits for a clean, unflagged round.
func TestFourChecksHalfBaselineNotPoisoned(t *testing.T) {
	now := isoTime(time.Now())
	obs := func(title string) contentObservation {
		return contentObservation{title: title, bodyRead: true}
	}
	// Domain-only baseline (non-HTML 200 first).
	st, _ := evaluateContentChange(contentState{}, "https://example.com/", "https://example.com/",
		contentObservation{}, 200, now)
	if st.baseFinalURL == "" || st.baseTitle != "" {
		t.Fatalf("setup: domain-only baseline wrong: %+v", st)
	}
	// Jump to a new domain with a changed title: flagged for the
	// domain, and the drifted title is NOT adopted as baseline.
	st, ev := evaluateContentChange(st, "https://example.com/", "https://other-site.net/",
		obs("棋牌游戏大厅注册送金"), 200, now)
	if st.changedAt == "" || ev == "" || !strings.Contains(st.reason, "新域名") {
		t.Fatalf("domain jump not flagged: %+v ev=%q", st, ev)
	}
	if st.baseTitle != "" {
		t.Fatalf("drifted round poisoned the title baseline: %q", st.baseTitle)
	}
	// Back at the baseline domain: the flag clears, but the
	// clearing round still does not fill the title baseline.
	st, ev = evaluateContentChange(st, "https://example.com/", "https://example.com/",
		obs("开源软件镜像站"), 200, now)
	if st.changedAt != "" || ev == "" {
		t.Fatalf("domain recovery did not clear: %+v ev=%q", st, ev)
	}
	if st.baseTitle != "" {
		t.Fatalf("clearing round filled the title baseline: %q", st.baseTitle)
	}
	// Next clean round completes it silently.
	st, ev = evaluateContentChange(st, "https://example.com/", "https://example.com/",
		obs("开源软件镜像站"), 200, now)
	if ev != "" || st.baseTitle != "开源软件镜像站" || st.changedAt != "" {
		t.Fatalf("clean round did not complete title baseline: %+v ev=%q", st, ev)
	}

	// Parked round likewise donates no domain baseline.
	st2, _ := evaluateContentChange(contentState{}, "https://example.com/", "",
		obs("开源软件镜像站"), 0, now)
	st2, _ = evaluateContentChange(st2, "https://example.com/", "https://other-site.net/",
		contentObservation{title: "开源软件镜像站", parked: true, bodyRead: true}, 200, now)
	if st2.changedAt == "" || st2.baseFinalURL != "" {
		t.Fatalf("parked round filled the domain baseline: %+v", st2)
	}
}
