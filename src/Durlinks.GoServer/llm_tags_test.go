package main

import (
	"reflect"
	"testing"
)

// hasFoldPrefix must agree with EqualFold, not ToLower: U+0130 "İ" lowercases
// to "i" under ToLower, but EqualFold("İ", "i") is false, so "İ" must never
// be treated as a prefix of "i 10" (P3-2).
func TestHasFoldPrefix(t *testing.T) {
	cases := []struct {
		s, prefix string
		want      bool
	}{
		{"AlmaLinux 10", "almalinux ", true},
		{"AlmaLinux 10", "AlmaLinux ", true},
		{"AlmaLinux", "AlmaLinux ", false}, // shorter than the prefix
		{"i 10", "İ ", false},              // ToLower would say true; EqualFold says false
		{"İ 10", "i ", false},
		{"abc", "abcd", false},
		{"abc", "", true},
	}
	for _, tc := range cases {
		if got := hasFoldPrefix(tc.s, tc.prefix); got != tc.want {
			t.Errorf("hasFoldPrefix(%q, %q) = %v, want %v", tc.s, tc.prefix, got, tc.want)
		}
	}
}

func TestNormalizeTagsNestedPrefix(t *testing.T) {
	// ASCII nesting still collapses to the more specific tag.
	if got := normalizeTags([]string{"AlmaLinux", "AlmaLinux 10"}, 0); !reflect.DeepEqual(got, []string{"AlmaLinux 10"}) {
		t.Errorf("nested ASCII: got %v, want [AlmaLinux 10]", got)
	}
	if got := normalizeTags([]string{"almalinux", "AlmaLinux 10"}, 0); !reflect.DeepEqual(got, []string{"AlmaLinux 10"}) {
		t.Errorf("nested case-fold: got %v, want [AlmaLinux 10]", got)
	}
	// U+0130 must not collapse: "İ" and "i 10" are different names under EqualFold.
	if got := normalizeTags([]string{"İ", "i 10"}, 0); !reflect.DeepEqual(got, []string{"İ", "i 10"}) {
		t.Errorf("U+0130 nesting: got %v, want [İ i 10]", got)
	}
}
