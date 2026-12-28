package main

import (
	"bytes"
	"strings"
	"testing"
)

// 待审核行的「更多」菜单是可点的「去审核」（带投稿批次号，在当前页
// 弹窗审核，不跳前端管理），非待审核行仍是隐藏/显示；批次号只进
// 管理端 DTO，公开查询不带。审核弹窗是全局渲染的：发布/精选/分组/
// 前端管理四处都在，且排在 linkModal 之前（编辑弹窗叠在它上面，
// ESC 先关编辑层）。
func TestGoReviewMenuItem(t *testing.T) {
	pending := LinkDto{ID: 11, Title: "待审", URL: "https://example.com/p", CheckStatusLabel: "未检测",
		LinkType: "普通网址", SubmissionState: SubmissionPending, SubmissionID: 7}
	normal := LinkDto{ID: 12, Title: "正常", URL: "https://example.com/n", CheckStatusLabel: "未检测", LinkType: "普通网址"}
	markedAt := "2026-12-28T10:00:00Z"
	marked := LinkDto{ID: 13, Title: "已标记", URL: "https://example.com/m", CheckStatusLabel: "有效",
		LinkType: "普通网址", ManualOkAt: &markedAt}
	var out bytes.Buffer
	data := adminData{View: "publish", Links: []LinkDto{pending, normal, marked}}
	if err := adminTemplate.Execute(&out, data); err != nil {
		t.Fatalf("渲染失败：%v", err)
	}
	html := out.String()
	if !strings.Contains(html, `onclick="goReview( 7 , 11 )"`) || !strings.Contains(html, ">去审核</button>") {
		t.Fatal("待审核行缺少带批次号的去审核菜单项")
	}
	if strings.Count(html, "goReview(") != 1 {
		t.Fatal("非待审核行不应出现去审核")
	}
	if !strings.Contains(html, `onclick="setHidden( 12 ,true)"`) {
		t.Fatal("非待审核行的隐藏菜单项被改动")
	}
	// 更多菜单标记可用/取消标记：未标记行显示标记可用，已标记行显示取消标记。
	if !strings.Contains(html, `data-manual-ok="0" onclick="toggleManualOkMenu( 11 ,this)"`) ||
		!strings.Contains(html, ">标记可用</button>") {
		t.Fatal("未标记行缺少标记可用菜单项")
	}
	if !strings.Contains(html, `data-manual-ok="1" onclick="toggleManualOkMenu( 13 ,this)"`) ||
		!strings.Contains(html, ">标记失效</button>") {
		t.Fatal("已标记行缺少取消标记菜单项")
	}
	// 审核弹窗全局渲染（去审核原地弹窗）：四处视图各一份、只一份，
	// 且在 linkModal 之前，编辑弹窗才能叠在它上面。
	for _, view := range []string{"publish", "featured", "categories", "submissions"} {
		var buf bytes.Buffer
		if err := adminTemplate.Execute(&buf, adminData{View: view}); err != nil {
			t.Fatalf("%s 视图渲染失败：%v", view, err)
		}
		h := buf.String()
		if strings.Count(h, `id="subBatchModal"`) != 1 {
			t.Fatalf("%s 视图应恰有一份投稿审核弹窗", view)
		}
		if strings.Index(h, `id="subBatchModal"`) > strings.Index(h, `id="linkModal"`) {
			t.Fatalf("%s 视图审核弹窗应在 linkModal 之前（编辑层叠在上面）", view)
		}
	}
}

func TestQueryLinksSubmissionIDAdminOnly(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	batchID := 7
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.insertLink(tx, &Link{
		LinkType: "普通网址", GroupName: "未分类", Title: "待审条",
		URL: "https://example.com/pending", LibraryID: libID,
		SubmissionState: SubmissionPending, SubmissionID: &batchID,
	})
	if err != nil {
		t.Fatalf("插入待审核链接失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	admin, _, err := a.db.queryLinks(LinkQuery{Page: 1, PageSize: 10, ID: id}, false)
	if err != nil || len(admin) != 1 {
		t.Fatalf("管理端查询失败: %v (%d 条)", err, len(admin))
	}
	if admin[0].SubmissionID != batchID {
		t.Fatalf("管理端 SubmissionID = %d，期望 %d", admin[0].SubmissionID, batchID)
	}
	pub, _, err := a.db.queryLinks(LinkQuery{Page: 1, PageSize: 10, ID: id}, true)
	if err != nil {
		t.Fatalf("公开查询失败: %v", err)
	}
	for _, it := range pub {
		if it.SubmissionID != 0 {
			t.Fatalf("公开 DTO 带了 SubmissionID = %d", it.SubmissionID)
		}
	}
}
