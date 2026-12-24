package printsafety

import (
	"strings"
	"testing"
)

func TestFieldCappedStripsThenCaps(t *testing.T) {
	if got := FieldCapped("a\x1b[2Jb‮c", 10); got != "a[2Jbc" {
		t.Fatalf("control and format runes must go, the rest stay: got %q", got)
	}
	long := strings.Repeat("é", 12)
	if got := FieldCapped(long, 10); got != strings.Repeat("é", 10)+"…" {
		t.Fatalf("the cap counts runes and marks the cut: got %q", got)
	}
	if got := FieldCapped(strings.Repeat("x", 10), 10); got != strings.Repeat("x", 10) {
		t.Fatalf("a value exactly at the cap is whole: got %q", got)
	}
	if got := Field(strings.Repeat("x", FieldCap+1)); got != strings.Repeat("x", FieldCap)+"…" {
		t.Fatalf("Field is FieldCapped at FieldCap: got %q", got)
	}
}
