package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseGitHubRepo(t *testing.T) {
	cases := []struct {
		in    string
		ok    bool
		owner string
		repo  string
	}{
		{"https://github.com/yt-dlp/yt-dlp", true, "yt-dlp", "yt-dlp"},
		{"http://github.com/yt-dlp/yt-dlp", true, "yt-dlp", "yt-dlp"},
		{"github.com/yt-dlp/yt-dlp", true, "yt-dlp", "yt-dlp"},
		{"www.github.com/yt-dlp/yt-dlp", true, "yt-dlp", "yt-dlp"},
		{"https://github.com/yt-dlp/yt-dlp.git", true, "yt-dlp", "yt-dlp"},
		{"https://github.com/yt-dlp/yt-dlp/tree/main/docs", true, "yt-dlp", "yt-dlp"},
		{"https://github.com/yt-dlp/yt-dlp?tab=readme", true, "yt-dlp", "yt-dlp"},
		{"  https://github.com/a_b/c.d-e_f  ", true, "a_b", "c.d-e_f"},
		{"https://github.com/topics/golang", false, "", ""},
		{"https://github.com/settings/profile", false, "", ""},
		{"https://github.com/onlyowner", false, "", ""},
		{"https://gist.github.com/u/abc", false, "", ""},
		{"https://gitlab.com/a/b", false, "", ""},
		{"https://example.com/a/b", false, "", ""},
		{"", false, "", ""},
		{"magnet:?xt=urn:btih:abc", false, "", ""},
	}
	for _, c := range cases {
		got, ok := parseGitHubRepo(c.in)
		if ok != c.ok || (ok && (got.Owner != c.owner || got.Repo != c.repo)) {
			t.Errorf("parseGitHubRepo(%q) = %+v,%v want %s/%s,%v", c.in, got, ok, c.owner, c.repo, c.ok)
		}
	}
}

func TestCleanGitHubDescription(t *testing.T) {
	cases := map[string]string{
		"GTA6 PC移植版. Contribute to readmet3xt-lab/foxhound development by creating an account on GitHub.": "GTA6 PC移植版",
		"A feature-rich command-line audio/video downloader":                                              "A feature-rich command-line audio/video downloader",
		"  spaced\n\tout  ":       "spaced out",
		"&quot;quoted&quot; desc": `"quoted" desc`,
	}
	for in, want := range cases {
		if got := cleanGitHubDescription(in); got != want {
			t.Errorf("cleanGitHubDescription(%q) = %q want %q", in, got, want)
		}
	}
}

func TestParseGitHubMetaDescription(t *testing.T) {
	page := `<html><head>
<meta property="og:site_name" content="GitHub">
<meta name="description" content="A feature-rich command-line audio/video downloader. Contribute to yt-dlp/yt-dlp development by creating an account on GitHub.">
</head><body>
<a class="topic-tag topic-tag-link" href="/topics/cli">cli</a>
<a class="topic-tag topic-tag-link" href="/topics/downloader">downloader</a>
</body></html>`
	got := parseGitHubMetaDescription(page)
	if got != "A feature-rich command-line audio/video downloader" {
		t.Fatalf("meta description = %q", got)
	}
	topics := parseGitHubTopics(page)
	if len(topics) != 2 || topics[0] != "cli" || topics[1] != "downloader" {
		t.Fatalf("topics = %v", topics)
	}
	if parseGitHubMetaDescription("<html><head></head></html>") != "" {
		t.Fatal("page without description should return empty")
	}
}

func TestWeakSummary(t *testing.T) {
	weak := []string{"", "很短", "无法确认该链接的用途", "未知资源", "信息不足，无法判断", "这是一个开源项目"}
	for _, s := range weak {
		if !weakSummary(s) {
			t.Errorf("weakSummary(%q) = false, want true", s)
		}
	}
	strong := []string{"功能丰富的命令行音视频下载工具", "AlmaLinux 10 x86_64 DVD ISO"}
	for _, s := range strong {
		if weakSummary(s) {
			t.Errorf("weakSummary(%q) = true, want false", s)
		}
	}
}

// withGitHubTestServer points the GitHub bases/client at a test server and
// restores every global afterwards, including the rate-limit gate and cache.
func withGitHubTestServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	oldAPI, oldHTML, oldClient := githubAPIBase, githubHTMLBase, githubHTTPClient
	githubAPIBase = srv.URL
	githubHTMLBase = srv.URL
	githubHTTPClient = srv.Client()
	githubAboutCache.Lock()
	githubAboutCache.m = map[string]githubCacheItem{}
	githubAboutCache.Unlock()
	githubGate.mu.Lock()
	githubGate.blockedUntil = time.Time{}
	githubGate.mu.Unlock()
	githubFailures.mu.Lock()
	githubFailures.count = 0
	githubFailures.until = time.Time{}
	githubFailures.mu.Unlock()
	t.Cleanup(func() {
		githubAPIBase, githubHTMLBase, githubHTTPClient = oldAPI, oldHTML, oldClient
		srv.Close()
		githubAboutCache.Lock()
		githubAboutCache.m = map[string]githubCacheItem{}
		githubAboutCache.Unlock()
		githubGate.mu.Lock()
		githubGate.blockedUntil = time.Time{}
		githubGate.mu.Unlock()
		githubFailures.mu.Lock()
		githubFailures.count = 0
		githubFailures.until = time.Time{}
		githubFailures.mu.Unlock()
	})
	return srv
}

func TestGitHubAboutForFetchesAndCaches(t *testing.T) {
	var hits int32
	srv := withGitHubTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.URL.Path != "/repos/yt-dlp/yt-dlp" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("User-Agent"); got == "" {
			t.Errorf("missing User-Agent")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"full_name":        "yt-dlp/yt-dlp",
			"description":      "A feature-rich command-line audio/video downloader",
			"topics":           []string{"cli", "downloader", "python"},
			"language":         "Python",
			"stargazers_count": 123,
			"license":          map[string]any{"spdx_id": "Unlicense"},
		})
	}))

	a := &App{}
	about := a.githubAboutFor(context.Background(), "https://github.com/yt-dlp/yt-dlp")
	if about == nil {
		t.Fatal("about = nil")
	}
	if about.Description != "A feature-rich command-line audio/video downloader" {
		t.Fatalf("description = %q", about.Description)
	}
	if about.Language != "Python" || len(about.Topics) != 3 || about.License != "Unlicense" {
		t.Fatalf("about = %+v", about)
	}
	// The summary fallback must use the About text verbatim.
	if got := githubAboutSummary(about); got != about.Description {
		t.Fatalf("summary = %q", got)
	}
	// Second lookup must be served from cache (no extra HTTP request).
	if again := a.githubAboutFor(context.Background(), "github.com/yt-dlp/yt-dlp/tree/main"); again == nil || again.Description != about.Description {
		t.Fatalf("cached lookup = %+v", again)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("api hits = %d, want 1 (cache should absorb the repeat)", n)
	}
	_ = srv
}

func TestGitHubAboutRateLimitFallsBackToHTML(t *testing.T) {
	var apiHits, htmlHits int32
	withGitHubTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/repos/") {
			atomic.AddInt32(&apiHits, 1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
			return
		}
		atomic.AddInt32(&htmlHits, 1)
		_, _ = w.Write([]byte(`<html><head><meta name="description" content="GTA6 PC移植版. Contribute to readmet3xt-lab/foxhound development by creating an account on GitHub."></head></html>`))
	}))

	a := &App{}
	about := a.githubAboutFor(context.Background(), "https://github.com/readmet3xt-lab/foxhound")
	if about == nil || about.Description != "GTA6 PC移植版" {
		t.Fatalf("about = %+v", about)
	}
	if apiHits != 1 || htmlHits != 1 {
		t.Fatalf("apiHits=%d htmlHits=%d", apiHits, htmlHits)
	}
	// After a rate-limit response the gate must stop further API calls: a second
	// repo has to fail fast instead of spending another timeout.
	start := time.Now()
	if second := a.githubAboutFor(context.Background(), "https://github.com/other/repo"); second != nil {
		t.Fatalf("second about = %+v, want nil", second)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("blocked lookup took %v, want fast failure", elapsed)
	}
	if apiHits != 1 || htmlHits != 1 {
		t.Fatalf("gate did not stop requests: apiHits=%d htmlHits=%d", apiHits, htmlHits)
	}
}

func TestGitHubAboutNotFoundAndNonGitHub(t *testing.T) {
	withGitHubTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	a := &App{}
	if about := a.githubAboutFor(context.Background(), "https://github.com/no/such-repo"); about != nil {
		t.Fatalf("about = %+v, want nil", about)
	}
	if about := a.githubAboutFor(context.Background(), "https://example.com/a/b"); about != nil {
		t.Fatalf("non-github about = %+v, want nil", about)
	}
}

func TestGitHubAboutContextAndFallbackResult(t *testing.T) {
	about := &githubAbout{
		FullName:    "yt-dlp/yt-dlp",
		Description: "A feature-rich command-line audio/video downloader",
		Topics:      []string{"cli", "downloader"},
		Language:    "Python",
	}
	ctxText := githubAboutContext(about)
	for _, want := range []string{"yt-dlp/yt-dlp", "A feature-rich command-line audio/video downloader", "cli", "Python"} {
		if !strings.Contains(ctxText, want) {
			t.Fatalf("context missing %q:\n%s", want, ctxText)
		}
	}
	if githubAboutContext(nil) != "" {
		t.Fatal("nil about should render empty context")
	}
	res := githubFallbackResult(about)
	if res.Summary != about.Description {
		t.Fatalf("summary = %q", res.Summary)
	}
	if len(res.Tags) == 0 || res.Tags[0] != "GitHub" {
		t.Fatalf("tags = %v", res.Tags)
	}
	// Repos without an About still get a readable blurb from language/topics.
	bare := &githubAbout{FullName: "o/r", Language: "Go", Topics: []string{"cli", "tool", "http", "extra"}}
	blurb := githubRepoBlurb(bare)
	if !strings.Contains(blurb, "Go") || !strings.Contains(blurb, "cli") {
		t.Fatalf("blurb = %q", blurb)
	}
	if strings.Contains(blurb, "extra") {
		t.Fatalf("blurb should cap topics at 3: %q", blurb)
	}
	if githubRepoBlurb(nil) != "" {
		t.Fatal("nil blurb should be empty")
	}
}

// A server with no outbound access must not pay a timeout per link: three
// consecutive network errors pause lookups, and the paused call returns at once.
func TestGitHubAboutNetworkFailureBackoff(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close() // connection refused from now on

	oldAPI, oldClient := githubAPIBase, githubHTTPClient
	githubAPIBase, githubHTTPClient = deadURL, &http.Client{Timeout: 2 * time.Second}
	githubAboutCache.Lock()
	githubAboutCache.m = map[string]githubCacheItem{}
	githubAboutCache.Unlock()
	githubFailures.mu.Lock()
	githubFailures.count, githubFailures.until = 0, time.Time{}
	githubFailures.mu.Unlock()
	t.Cleanup(func() {
		githubAPIBase, githubHTTPClient = oldAPI, oldClient
		githubFailures.mu.Lock()
		githubFailures.count, githubFailures.until = 0, time.Time{}
		githubFailures.mu.Unlock()
	})

	a := &App{}
	for i := 0; i < 3; i++ {
		if about := a.githubAboutFor(context.Background(), fmt.Sprintf("https://github.com/o/r%d", i)); about != nil {
			t.Fatalf("lookup %d = %+v, want nil", i, about)
		}
	}
	start := time.Now()
	if about := a.githubAboutFor(context.Background(), "https://github.com/o/r9"); about != nil {
		t.Fatalf("lookup after backoff = %+v, want nil", about)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("backoff lookup took %v, want immediate return", elapsed)
	}
}
