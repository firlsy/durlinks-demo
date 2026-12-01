package main

import "testing"

// 审批通过时按逗号/换行拆多值分类，去重且保留原始大小写。
func TestSplitCategoryNames(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		{"浏览器,下载", []string{"浏览器", "下载"}},
		{"浏览器，下载\n工具", []string{"浏览器", "下载", "工具"}},
		{" Linux , linux ,WINDOWS", []string{"Linux", "WINDOWS"}},
		{"", nil},
	}
	for _, c := range cases {
		got := splitCategoryNames(c.raw)
		if len(got) != len(c.want) {
			t.Fatalf("splitCategoryNames(%q) = %#v, want %#v", c.raw, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("splitCategoryNames(%q) = %#v, want %#v", c.raw, got, c.want)
			}
		}
	}
}
