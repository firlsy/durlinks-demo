package main

import "testing"

// 「全库控制」的聚合状态：on = 全部可见，off = 全部隐藏，mixed = 部分可见。
// mixed 时前端点一下会全部打开，所以这里必须和按钮语义一一对上。
func TestChannelState(t *testing.T) {
	cases := []struct {
		name  string
		libs  []LibraryDto
		isWeb bool
		want  string
	}{
		{"空列表按全部关闭处理", nil, true, "off"},
		{"网页端全部开启", []LibraryDto{{VisibleOnWeb: true}, {VisibleOnWeb: true}}, true, "on"},
		{"网页端全部关闭", []LibraryDto{{VisibleOnWeb: false}, {VisibleOnWeb: false}}, true, "off"},
		{"网页端部分开启", []LibraryDto{{VisibleOnWeb: true}, {VisibleOnWeb: false}}, true, "mixed"},
		{"客户端单独计算", []LibraryDto{{VisibleOnWeb: true, VisibleOnClient: false}, {VisibleOnWeb: false, VisibleOnClient: false}}, false, "off"},
		{"客户端部分开启", []LibraryDto{{VisibleOnClient: true}, {VisibleOnClient: false}}, false, "mixed"},
	}
	for _, c := range cases {
		if got := channelState(c.libs, c.isWeb); got != c.want {
			t.Errorf("%s: channelState = %q, want %q", c.name, got, c.want)
		}
	}

	libs := []LibraryDto{
		{VisibleOnWeb: true, VisibleOnClient: false},
		{VisibleOnWeb: true, VisibleOnClient: true},
		{VisibleOnWeb: false, VisibleOnClient: true},
	}
	if n := channelOnCount(libs, true); n != 2 {
		t.Errorf("WebOnCount = %d, want 2", n)
	}
	if n := channelOnCount(libs, false); n != 2 {
		t.Errorf("ClientOnCount = %d, want 2", n)
	}
}
