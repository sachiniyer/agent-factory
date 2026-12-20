package ptrutil

import "testing"

func TestCloneNil(t *testing.T) {
	if got := Clone((*bool)(nil)); got != nil {
		t.Fatalf("Clone(nil) = %v, want nil", *got)
	}
}

func TestCloneBool(t *testing.T) {
	original := true
	clone := Clone(&original)
	if clone == nil || *clone != original {
		t.Fatalf("Clone(&%v) = %v, want a pointer to %v", original, clone, original)
	}
	if clone == &original {
		t.Fatal("Clone returned the input pointer, want a fresh one")
	}
	*clone = false
	if !original {
		t.Fatal("mutating the clone changed the original")
	}
}

func TestCloneOtherTypes(t *testing.T) {
	s := "value"
	if got := Clone(&s); got == nil || *got != s {
		t.Fatalf("Clone(%q) = %v", s, got)
	}
	type pair struct{ a, b int }
	p := pair{1, 2}
	if got := Clone(&p); got == nil || *got != p {
		t.Fatalf("Clone(%v) = %v", p, got)
	}
}
