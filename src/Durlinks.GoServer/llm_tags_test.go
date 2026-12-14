package main

import (
	"reflect"
	"testing"
)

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
