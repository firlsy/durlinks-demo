package main

import (
	"os"
	"strings"
	"testing"
)

// The review editor prefills from the displayed AI recognition result
// (subEditPrefill in admin.js): original-filled wins, blanks and system
// placeholders （未分类/普通网址/slug title) take the AI draft. The merge
// itself is frontend-only; this guards the wiring and that the recognize
// DTO carries every field the prefill reads.
func TestSubEditPrefillWiring(t *testing.T) {
	item := toSubmissionRecognizeItem(7, TaskItem{
		URL:   "https://github.com/ldjx7/multi-agent-account-manager",
		Title: "Multi Agent Account Manager", LinkType: "普通网址",
		GroupName: "开发工具", Platform: "跨平台", Summary: "多智能体账号管理",
		MemoryPoint: "Rust 多账号管理", Version: "v1.0", Remark: "备注",
		Tags: []string{"GitHub", "Rust"}, Recognized: true,
	})
	if item.MemoryPoint != "Rust 多账号管理" || item.Version != "v1.0" || item.Remark != "备注" {
		t.Fatalf("识别 DTO 未带齐预填字段: %+v", item)
	}
	if !item.HasInfo {
		t.Fatalf("有内容识别结果 HasInfo 应为 true: %+v", item)
	}

	b, err := os.ReadFile("webadmin/static/admin.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	for _, want := range []string{
		"if (subEdit) l = subEditPrefill(l);",
		"function subEditPrefill(l)",
		"function subTitleIsPlaceholder(title, url)",
		"subRecogMap[l.id]",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("admin.js 缺少投稿编辑预填接线 %q", want)
		}
	}
}
