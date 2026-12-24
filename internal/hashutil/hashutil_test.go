package hashutil

import "testing"

// The empty-input digest is the well-known sha256 constant; pinning it also
// pins "full sum, lowercase hex" against a silent truncation refactor.
func TestSHA256Hex(t *testing.T) {
	const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if got := SHA256Hex(nil); got != emptySHA256 {
		t.Fatalf("SHA256Hex(nil) = %q, want %q", got, emptySHA256)
	}
	got := SHA256Hex([]byte("af"))
	if got == emptySHA256 {
		t.Fatal(`SHA256Hex("af") returned the empty-input digest`)
	}
	if len(got) != 64 {
		t.Fatalf("SHA256Hex length = %d, want 64 hex chars (full sum, no truncation)", len(got))
	}
}
