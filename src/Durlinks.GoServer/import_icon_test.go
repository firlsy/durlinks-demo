package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 导入的链接以前从来不触发图标解析（只有手动保存才调 refreshLinkIcon），
// 所以任务中心 / Excel / 备份包导入的行一直没有图标。importParsedLinksLocked
// 现在在每批提交成功后调 startIconsForIDs，这两个用例覆盖成功与失败两条路。

// waitIconJobIdle 等上一个补图标任务跑完（含排队的批次，P2-3）：
// startIconsForIDs 在已有任务运行时把行排队而不是丢掉，空闲判断要等
// 队列也排空。收尾的任务在排空队列后立刻启动下一批，两次空闲观测
// 之间留 100ms，避免正好落在“上一批已结束、下一批未启动”的缝隙里。
func waitIconJobIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if !globalIconJob.snapshot().Running && iconPendingLen() == 0 {
			time.Sleep(100 * time.Millisecond)
			if !globalIconJob.snapshot().Running && iconPendingLen() == 0 {
				return
			}
			continue
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("30 秒内上一个补图标任务未结束，无法开始导入图标测试")
}

// pollLinkIcon 轮询一行的图标字段，直到 IconAt 被写上（成功与失败都会写
// IconAt，见 runIconJob 的注释），返回当时的 IconUrl 与 IconAt。
func pollLinkIcon(t *testing.T, a *App, rawURL string) (string, string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var iconURL, iconAt sql.NullString
		err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "IconUrl", "IconAt" FROM "Links" WHERE "Url" = ?`), rawURL).Scan(&iconURL, &iconAt)
		if err == nil && iconAt.Valid && iconAt.String != "" {
			return iconURL.String, iconAt.String
		}
		if time.Now().After(deadline) {
			if err != nil {
				t.Fatalf("轮询图标失败：%v", err)
			}
			t.Fatalf("15 秒内图标任务未写 IconAt（IconUrl=%q）", iconURL.String)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func importOneLink(t *testing.T, a *App, libID int, rawURL string) {
	t.Helper()
	imported, skipped, failed, _ := a.importParsedLinks([]*parsedLink{{
		SortOrder: 1, LinkType: "普通网址", GroupName: "未分类",
		Title: "图标导入", URL: rawURL,
	}}, libID, ImportAI, nil, nil)
	if imported != 1 || skipped != 0 || failed != 0 {
		t.Fatalf("导入应为 1/0/0，实际 imported=%d skipped=%d failed=%d", imported, skipped, failed)
	}
}

// 成功路径：页面声明了图标 → 导入后后台任务把图标地址写进 IconUrl。
func TestImportFillsSiteIcon(t *testing.T) {
	a := newTestApp(t)
	withPlainHTTPClient(t)
	waitIconJobIdle(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><link rel="icon" type="image/png" href="/media/icon-64.png"></head><body>x</body></html>`))
	})
	mux.HandleFunc("/media/icon-64.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 32)))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	pageURL := srv.URL + "/"
	importOneLink(t, a, *libID, pageURL)

	iconURL, iconAt := pollLinkIcon(t, a, pageURL)
	if want := srv.URL + "/media/icon-64.png"; iconURL != want {
		t.Fatalf("IconUrl 应为 %s，实际 %q", want, iconURL)
	}
	if iconAt == "" {
		t.Fatal("IconAt 应被写上")
	}
}

// 失败路径：页面声明的图标与 /favicon.ico 都返回 404 → 不断言成功，只断言
// 导入本身成功，且失败那次尝试也被记下来（IconAt 非空，IconUrl 保持空）。
func TestImportIconFailureStampsAttempt(t *testing.T) {
	a := newTestApp(t)
	withPlainHTTPClient(t)
	waitIconJobIdle(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/bad", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><link rel="icon" href="/missing.png"></head><body>x</body></html>`))
	})
	mux.HandleFunc("/missing.png", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	pageURL := srv.URL + "/bad"
	importOneLink(t, a, *libID, pageURL)

	iconURL, iconAt := pollLinkIcon(t, a, pageURL)
	if iconURL != "" {
		t.Fatalf("图标解析失败时 IconUrl 应保持空，实际 %q", iconURL)
	}
	if iconAt == "" {
		t.Fatal("图标解析失败也应写 IconAt（记录这次尝试）")
	}
}

// P2-3/M2: a 600-row import must not lose its tail to the 400-per-run cap
// or to a run already in progress — every batch is queued and drained,
// so all 600 rows eventually get an icon attempt (IconAt written).
func TestImportIconsAcrossBatches(t *testing.T) {
	a := newTestApp(t)
	withPlainHTTPClient(t)
	waitIconJobIdle(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><link rel="icon" type="image/png" href="/media/icon-64.png"></head><body>x</body></html>`))
	})
	mux.HandleFunc("/media/icon-64.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 32)))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	const n = 600
	links := make([]*parsedLink, 0, n)
	for i := 0; i < n; i++ {
		// Distinct URLs (query string) so the import does not dedup them;
		// the catch-all handler serves the same icon page for each.
		links = append(links, &parsedLink{
			SortOrder: i + 1, LinkType: "普通网址", GroupName: "未分类",
			Title: "批量图标", URL: srv.URL + "/?n=" + itoa(i),
		})
	}
	imported, skipped, failed, _ := a.importParsedLinks(links, *libID, ImportAI, nil, nil)
	if imported != n || skipped != 0 || failed != 0 {
		t.Fatalf("导入结果 = %d/%d/%d, want %d/0/0", imported, skipped, failed, n)
	}
	waitIconJobIdle(t)

	var attempted int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "IconAt" IS NOT NULL AND "IconAt" <> ''`)).Scan(&attempted); err != nil {
		t.Fatalf("统计图标尝试失败：%v", err)
	}
	if attempted != n {
		t.Errorf("写了 IconAt 的行 = %d, want %d（后 400 行之外也被补上了）", attempted, n)
	}
	var withIcon int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE COALESCE("IconUrl", '') <> ''`)).Scan(&withIcon); err != nil {
		t.Fatalf("统计图标失败：%v", err)
	}
	if withIcon != n {
		t.Errorf("拿到图标的行 = %d, want %d", withIcon, n)
	}
}
