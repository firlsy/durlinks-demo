package main

import (
	"strings"
	"testing"
	"time"
)

func TestContentTitleSimilarity(t *testing.T) {
	cases := []struct {
		a, b string
		flag bool // similarity below threshold
	}{
		{"示例站 - 官方网站", "示例站 - 官方网站", false},
		{"新闻中心 (128)", "新闻中心 (256)", false},           // counter churn
		{"每日资讯 2026-12-16", "每日资讯 2026-12-17", false}, // date rollover
		{"示例站", "示例站 - 官方网站", false},                  // suffix added
		{"示例工具下载站", "示例工具下载", false},
		{"开源软件镜像站", "棋牌游戏大厅注册送金", true}, // replaced content
		{"Example Tools", "Casino Bonus Offers", true},
		{"短", "完全不同的标题啊", false}, // too short to judge
	}
	for _, c := range cases {
		sim := contentTitleSimilarity(c.a, c.b)
		if flag := sim < contentTitleSimilarityThreshold; flag != c.flag {
			t.Errorf("similarity(%q,%q)=%.2f flag=%v, want flag=%v", c.a, c.b, sim, flag, c.flag)
		}
	}
}

func TestEvaluateContentChange(t *testing.T) {
	now := isoTime(time.Now())
	obs := func(title string) contentObservation {
		return contentObservation{title: title, bodyRead: true}
	}
	// First observation baselines, never alerts — even a parked page.
	st, ev := evaluateContentChange(contentState{}, "https://example.com/", "https://example.com/",
		contentObservation{title: "example.com is for sale", parked: true, bodyRead: true}, 200, now)
	if ev != "" || st.changedAt != "" || st.baseTitle == "" {
		t.Fatalf("first observation must baseline silently: %+v ev=%q", st, ev)
	}
	// Normal baseline, then title rewrite flags.
	st, _ = evaluateContentChange(contentState{}, "https://example.com/", "https://example.com/", obs("开源软件镜像站"), 200, now)
	st, ev = evaluateContentChange(st, "https://example.com/", "https://example.com/", obs("棋牌游戏大厅注册送金"), 200, now)
	if st.changedAt == "" || !strings.Contains(st.reason, "标题大改") || ev == "" {
		t.Fatalf("title rewrite not flagged: %+v ev=%q", st, ev)
	}
	// Dynamic-number churn does not flag.
	st2, _ := evaluateContentChange(contentState{}, "https://example.com/", "https://example.com/", obs("新闻中心 (128)"), 200, now)
	st2, ev = evaluateContentChange(st2, "https://example.com/", "https://example.com/", obs("新闻中心 (9999)"), 200, now)
	if st2.changedAt != "" || ev != "" {
		t.Fatalf("counter churn flagged: %+v ev=%q", st2, ev)
	}
	// Landing domain move flags; same registrable domain (www/sub) does not.
	st3, _ := evaluateContentChange(contentState{}, "https://example.com/a", "https://www.example.com/a", obs("示例站"), 200, now)
	st3, _ = evaluateContentChange(st3, "https://example.com/a", "https://docs.example.com/a", obs("示例站"), 200, now)
	if st3.changedAt != "" {
		t.Fatalf("subdomain move flagged: %+v", st3)
	}
	st3, ev = evaluateContentChange(st3, "https://example.com/a", "https://other-site.net/a", obs("示例站"), 200, now)
	if st3.changedAt == "" || !strings.Contains(st3.reason, "新域名") {
		t.Fatalf("domain move not flagged: %+v ev=%q", st3, ev)
	}
	// Parked page flags; drifting back to baseline clears.
	st4, _ := evaluateContentChange(contentState{}, "https://example.com/", "https://example.com/", obs("示例工具站"), 200, now)
	st4, _ = evaluateContentChange(st4, "https://example.com/", "https://example.com/",
		contentObservation{title: "example.com", parked: true, bodyRead: true}, 200, now)
	if st4.changedAt == "" || !strings.Contains(st4.reason, "停放") {
		t.Fatalf("parked page not flagged: %+v", st4)
	}
	st4, ev = evaluateContentChange(st4, "https://example.com/", "https://example.com/", obs("示例工具站"), 200, now)
	if st4.changedAt != "" || ev == "" {
		t.Fatalf("return to baseline did not clear: %+v ev=%q", st4, ev)
	}
	// No body read: no title/parked conclusion.
	st5, _ := evaluateContentChange(contentState{}, "https://example.com/", "https://example.com/", obs("示例工具站"), 200, now)
	st5, ev = evaluateContentChange(st5, "https://example.com/", "https://example.com/", contentObservation{}, 0, now)
	if st5.changedAt != "" || ev != "" {
		t.Fatalf("unread body flagged: %+v ev=%q", st5, ev)
	}
}

func readContentState(t *testing.T, a *App, id int) contentState {
	t.Helper()
	var st contentState
	var changedAt any
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COALESCE("ContentBaseTitle",''),COALESCE("ContentBaseFinalUrl",''),
		COALESCE("ContentLastTitle",''),COALESCE("ContentLastFinalUrl",''),"ContentChangedAt",COALESCE("ContentChangeReason",'')
		FROM "Links" WHERE "Id" = ?`), id).
		Scan(&st.baseTitle, &st.baseFinalURL, &st.lastTitle, &st.lastFinalURL, &changedAt, &st.reason)
	if err != nil {
		t.Fatalf("读内容状态失败: %v", err)
	}
	if tm := scanTime(changedAt); !tm.IsZero() {
		st.changedAt = isoTime(tm)
	}
	return st
}

// Server probes baseline then flag; manual-ok rows are monitored
// without the verdict landing; history records the event; the weekly
// digest carries the section.
func TestContentChangeStoreAndDigest(t *testing.T) {
	a := newTestApp(t)
	id := testLink(t, a, "示例", "https://example.com/", "", nil)
	ok := func(title string) checkResult {
		return checkResult{Status: checkOK, HTTP: 200, FinalURL: "https://example.com/",
			PageTitle: title, PageBodyRead: true}
	}
	a.storeCheckResultSource(id, ok("开源软件镜像站"), checkTaskSourceServer)
	if st := readContentState(t, a, id); st.changedAt != "" || st.baseTitle != "开源软件镜像站" {
		t.Fatalf("baseline wrong: %+v", st)
	}
	a.storeCheckResultSource(id, ok("棋牌游戏大厅注册送金"), checkTaskSourceServer)
	st := readContentState(t, a, id)
	if st.changedAt == "" || !strings.Contains(st.reason, "标题大改") {
		t.Fatalf("change not flagged in store: %+v", st)
	}
	var histChange string
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COALESCE("ContentChange",'') FROM "CheckHistory"
		WHERE "LinkId" = ? ORDER BY "Id" DESC LIMIT 1`), id).Scan(&histChange); err != nil {
		t.Fatalf("读检查历史失败: %v", err)
	}
	if !strings.Contains(histChange, "内容已变") {
		t.Fatalf("history event missing: %q", histChange)
	}
	// Digest carries the section in-window.
	now := time.Now()
	text, _, err := a.buildWeeklyDigest(now.Add(time.Hour), now.AddDate(0, 0, -1))
	if err != nil || !strings.Contains(text, "内容已变 1 条") {
		t.Fatalf("digest missing content section: err=%v text=%q", err, text)
	}
	// Confirm re-baselines and clears.
	st = contentChangeConfirm(st)
	if st.changedAt != "" || st.baseTitle != "棋牌游戏大厅注册送金" {
		t.Fatalf("confirm wrong: %+v", st)
	}

	// Manual-ok: verdict pinned, content still monitored.
	id2 := testLink(t, a, "人工", "https://manual.example.com/", "", nil)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "ManualOkAt" = ?, "ManualOkBy" = 'admin',
		"CheckStatus" = 'ok', "CheckSource" = 'manual' WHERE "Id" = ?`), isoTime(now), id2); err != nil {
		t.Fatal(err)
	}
	res := checkResult{Status: checkBlocked, HTTP: 403, Err: "HTTP 403", FinalURL: "https://manual.example.com/",
		PageTitle: "人工站点首页", PageBodyRead: true}
	a.storeCheckResultSource(id2, res, checkTaskSourceServer)
	if st := readContentState(t, a, id2); st.baseTitle != "人工站点首页" {
		t.Fatalf("manual-ok baseline not recorded: %+v", st)
	}
	res.PageTitle = "博彩平台开户送彩金"
	a.storeCheckResultSource(id2, res, checkTaskSourceServer)
	st = readContentState(t, a, id2)
	status, source, _, _ := readLinkCheckRow(t, a, id2)
	if st.changedAt == "" {
		t.Fatalf("manual-ok content change not flagged: %+v", st)
	}
	if status != checkOK || source != "manual" {
		t.Fatalf("manual-ok verdict moved: %s/%s", status, source)
	}
	// Public DTO never carries the flag; admin filter finds it.
	items, total, err := a.db.queryLinks(LinkQuery{ContentChanged: true, Page: 1, PageSize: 20}, false)
	if err != nil || total != 2 || len(items) != 2 {
		t.Fatalf("admin contentChanged filter: total=%d err=%v", total, err)
	}
	pub, _, err := a.db.queryLinks(LinkQuery{ContentChanged: true, Page: 1, PageSize: 20}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range pub {
		if it.ContentChangedAt != nil || it.ContentChangeReason != "" {
			t.Fatalf("public DTO leaks content flag: %+v", it)
		}
	}
}
