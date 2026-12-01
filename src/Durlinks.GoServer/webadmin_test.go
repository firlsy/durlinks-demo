package main

import "testing"

// Aggregated state of the "all libraries" toggle: on = all visible, off = all hidden, mixed = partially visible.
// In the mixed state, one click in the frontend opens everything, so it must map one-to-one to the button semantics.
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
