package main

import (
	"bytes"
	"strings"
	"testing"
)

// 两个列表页共用一个行模板、各自的表头分支，整页渲染一次可以同时盯住三件事：
// 模板执行不报错、表头列数对得上、检测列只在发布库页出现。
func TestAdminPagesRenderLinkTables(t *testing.T) {
	link := LinkDto{ID: 1, Title: "示例", URL: "https://example.com", CheckStatusLabel: "未检测", LinkType: "网页"}
	for _, tc := range []struct {
		view      string
		data      adminData
		wantCols  int
		wantCheck bool
	}{
		{"publish", adminData{View: "publish", Links: []LinkDto{link}}, 12, true},
		{"categories", adminData{View: "categories", CatLinks: []LinkDto{link}, CatTitle: "全部"}, 10, false},
		{"featured", adminData{View: "featured", Links: []LinkDto{link}}, 11, true},
	} {
		var out bytes.Buffer
		if err := adminTemplate.Execute(&out, tc.data); err != nil {
			t.Fatalf("%s 渲染失败：%v", tc.view, err)
		}
		html := out.String()
		if len(html) < 5000 {
			t.Fatalf("%s 输出过短，可能整页没渲染：%d 字节", tc.view, len(html))
		}
		if strings.Contains(html, "<no value>") {
			t.Fatalf("%s 出现 <no value>", tc.view)
		}
		th := strings.Count(html, "<th>") + strings.Count(html, "<th ")
		if th != tc.wantCols {
			t.Fatalf("%s 表头列数 = %d，期望 %d", tc.view, th, tc.wantCols)
		}
		if got := strings.Contains(html, "publish-check-cell"); got != tc.wantCheck {
			t.Fatalf("%s 检测列 = %v，期望 %v", tc.view, got, tc.wantCheck)
		}
	}
}
