package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// D fix round, lane D (12b): the click-beacon window table is hard-capped,
// the global/in-flight gates run before any per-IP entry is allocated, and
// cleanup is amortized via the creation queue instead of a full-table scan
// under the lock on every beacon. Quota semantics (120 counted / 30
// invalid per IP per minute, 300 global invalid, uniform 204) are
// unchanged; see d_fix_c_test.go for the outcome-charging tests.

// A rotating-IP flood cannot grow the table past the cap: once it is full
// of live windows, new IPs are refused counting (begin=false -> uniform
// 204, no UPDATE) while already-tracked IPs keep their exact quotas.
func TestClickLimiterWindowTableHardCap(t *testing.T) {
	l := newClickLimiter(120, 30, 300, 64)
	l.maxWindows = 3
	for i := 0; i < 3; i++ {
		ip := fmt.Sprintf("198.51.100.%d", i+1)
		if !l.begin(ip) {
			t.Fatalf("第 %d 个 IP 应放行", i+1)
		}
		l.finish(ip, true)
	}
	if len(l.windows) != 3 {
		t.Fatalf("窗口表应有 3 条，实际 %d", len(l.windows))
	}
	// New IPs are refused, and refusing them allocates nothing.
	for i := 0; i < 100; i++ {
		if l.begin(fmt.Sprintf("203.0.113.%d", i)) {
			t.Fatal("表满时新 IP 应拒绝计数")
		}
	}
	if len(l.windows) != 3 {
		t.Fatalf("拒绝新 IP 不应分配条目，表大小 %d", len(l.windows))
	}
	// A tracked IP is unaffected by the full table.
	if !l.begin("198.51.100.1") {
		t.Fatal("已跟踪 IP 在表满时仍应放行")
	}
	l.finish("198.51.100.1", true)
	if got := l.windows["198.51.100.1"].valid; got != 2 {
		t.Fatalf("已跟踪 IP 有效计数应为 2，实际 %d", got)
	}
}

// The global-invalid and in-flight gates are checked before creating a
// per-IP entry: beacons stopped by those gates allocate no table entry,
// so the flood shape those gates exist for cannot fill the table.
func TestClickLimiterGatesBeforeAllocatingWindow(t *testing.T) {
	// Global invalid exhausted.
	l := newClickLimiter(120, 30, 1, 64)
	if !l.begin("198.51.100.1") {
		t.Fatal("首个 begin 应放行")
	}
	l.finish("198.51.100.1", false) // global invalid now at cap
	for i := 0; i < 50; i++ {
		if l.begin(fmt.Sprintf("203.0.113.%d", i)) {
			t.Fatal("全局无效配额耗尽后应拒绝")
		}
	}
	if len(l.windows) != 1 {
		t.Fatalf("被全局门拒绝的信标不应建条目，表大小 %d", len(l.windows))
	}

	// In-flight full.
	l = newClickLimiter(120, 30, 300, 1)
	if !l.begin("198.51.100.1") {
		t.Fatal("首个 begin 应放行")
	}
	for i := 0; i < 50; i++ {
		if l.begin(fmt.Sprintf("203.0.113.%d", i)) {
			t.Fatal("在飞已满时应拒绝")
		}
	}
	if len(l.windows) != 1 {
		t.Fatalf("被在飞门拒绝的信标不应建条目，表大小 %d", len(l.windows))
	}
	l.finish("198.51.100.1", true)
	if !l.begin("203.0.113.99") {
		t.Fatal("在飞释放后新 IP 应放行")
	}
	l.finish("203.0.113.99", true)
}

// Expired windows are reclaimed by the amortized queue cleanup (freeing
// cap slots for new IPs), live windows behind them are kept, and a reset
// window's stale queue ref does not delete the live incarnation.
func TestClickLimiterAmortizedCleanupFreesCap(t *testing.T) {
	l := newClickLimiter(120, 30, 300, 64)
	l.maxWindows = 2
	old := time.Now().Add(-2 * time.Minute)
	for _, ip := range []string{"198.51.100.1", "198.51.100.2"} {
		win := &clickWindow{start: old, valid: 7}
		l.windows[ip] = win
		l.trackLocked(ip, win)
	}
	// Table is "full" but both windows are expired: cleanup frees them.
	if !l.begin("203.0.113.1") {
		t.Fatal("过期窗口清理后新 IP 应放行")
	}
	l.finish("203.0.113.1", true)
	if len(l.windows) != 1 {
		t.Fatalf("过期窗口应被清理，表大小 %d", len(l.windows))
	}

	// Reset path: an expired tracked IP reuses its slot with zeroed
	// buckets, and later cleanup must not delete the reset window via
	// its stale queue ref.
	l.windows["203.0.113.1"].start = old
	l.windows["203.0.113.1"].valid = 119
	if !l.begin("203.0.113.1") {
		t.Fatal("过期窗口重置后应放行")
	}
	l.finish("203.0.113.1", true)
	if got := l.windows["203.0.113.1"].valid; got != 1 {
		t.Fatalf("重置后计数应从 0 起，实际 %d", got)
	}
	// Another beacon triggers cleanup; the stale ref is consumed but the
	// live window survives.
	if !l.begin("203.0.113.2") {
		t.Fatal("第二个 IP 应放行")
	}
	l.finish("203.0.113.2", false)
	if _, ok := l.windows["203.0.113.1"]; !ok {
		t.Fatal("清理不应误删重置后的活窗口")
	}
}

// finish() must not exceed the cap either: if the window vanished during
// the UPDATE and the table filled meanwhile, the per-IP charge is dropped
// but the global invalid bucket is still charged.
func TestClickLimiterFinishRespectsCapButChargesGlobal(t *testing.T) {
	l := newClickLimiter(120, 30, 300, 64)
	l.maxWindows = 1
	if !l.begin("198.51.100.1") {
		t.Fatal("首个 begin 应放行")
	}
	l.finish("198.51.100.1", true)
	// Simulate an in-flight beacon from an IP whose window is gone while
	// the table is full.
	l.inFlight = 1
	l.finish("203.0.113.7", false)
	if len(l.windows) != 1 {
		t.Fatalf("finish 不应突破硬上限，表大小 %d", len(l.windows))
	}
	if l.globalInvalid.invalid != 1 {
		t.Fatalf("全局无效桶仍应计数，实际 %d", l.globalInvalid.invalid)
	}
	if l.inFlight != 0 {
		t.Fatalf("在飞应释放，实际 %d", l.inFlight)
	}
}

// End to end: with the table full, a new IP's beacon is still a uniform
// 204 and simply uncounted; a tracked IP still counts.
func TestClickBeaconTableFullUniform204(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	id := insertClickLink(t, a, "dfixd-cap", libID, 0, false, 0, false)
	limiter := newClickLimiter(120, 30, 300, 64)
	limiter.maxWindows = 1
	old := clickWrites
	clickWrites = limiter
	t.Cleanup(func() { clickWrites = old })
	postClickFrom := func(ip string) int {
		req := httptest.NewRequest("POST", "/api/links/"+itoa(id)+"/click", nil)
		req.SetPathValue("id", itoa(id))
		req.RemoteAddr = ip + ":12345"
		rec := httptest.NewRecorder()
		a.handleLinkClick(rec, req)
		return rec.Code
	}

	if code := postClickFrom("198.51.100.1"); code != http.StatusNoContent {
		t.Fatalf("首个信标应 204，实际 %d", code)
	}
	if code := postClickFrom("203.0.113.1"); code != http.StatusNoContent {
		t.Fatalf("表满时新 IP 信标仍应统一 204，实际 %d", code)
	}
	if count, _ := readClicks(t, a, id); count != 1 {
		t.Fatalf("表满时新 IP 不应计数，count=%d want 1", count)
	}
	if code := postClickFrom("198.51.100.1"); code != http.StatusNoContent {
		t.Fatalf("已跟踪 IP 信标应 204，实际 %d", code)
	}
	if count, _ := readClicks(t, a, id); count != 2 {
		t.Fatalf("已跟踪 IP 应继续计数，count=%d want 2", count)
	}
}
