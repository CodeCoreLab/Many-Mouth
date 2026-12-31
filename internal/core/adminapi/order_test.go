package adminapi

import (
	"strings"
	"testing"
)

func TestOrderIDs(t *testing.T) {
	got := OrderIDs([]string{"a", "b", "c"}, []string{"c", "x", "a", "c"})
	want := "c,a,b"
	if strings.Join(got, ",") != want {
		t.Fatalf("got %v want %s", got, want)
	}
	empty := OrderIDs(nil, []string{"a"})
	if len(empty) != 0 {
		t.Fatalf("expected empty order, got %v", empty)
	}
}
