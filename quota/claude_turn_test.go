package quota

import (
	"testing"
	"time"
)

// TestParseClaudeTurnLine pins the structural match for a served assistant
// turn (#8634 review): only a real model's reply counts; Claude's own
// synthetic error records, user turns quoting the shape, and unordered
// records do not.
func TestParseClaudeTurnLine(t *testing.T) {
	want := time.Date(2026, 12, 20, 8, 37, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		line string
		ok   bool
	}{
		{"served turn", `{"type":"assistant","timestamp":"2026-12-20T08:37:00Z","message":{"role":"assistant","model":"claude-opus-5-5","content":[]}}`, true},
		{"usage-limit refusal", `{"type":"assistant","timestamp":"2026-12-20T08:37:00Z","apiError":"usage_limit_reached","isApiErrorMessage":true,"message":{"role":"assistant","model":"<synthetic>","content":[]}}`, false},
		{"synthetic record without error markers", `{"type":"assistant","timestamp":"2026-12-20T08:37:00Z","message":{"role":"assistant","model":"<synthetic>","content":[]}}`, false},
		{"error marker on a real model", `{"type":"assistant","timestamp":"2026-12-20T08:37:00Z","isApiErrorMessage":true,"message":{"role":"assistant","model":"claude-opus-5-5"}}`, false},
		{"apiError on a real model", `{"type":"assistant","timestamp":"2026-12-20T08:37:00Z","apiError":"overloaded","message":{"role":"assistant","model":"claude-opus-5-5"}}`, false},
		{"user turn quoting the shape", `{"type":"user","timestamp":"2026-12-20T08:37:00Z","message":{"role":"user","content":"{\"type\":\"assistant\",\"message\":{\"role\":\"assistant\",\"model\":\"x\"}}"}}`, false},
		{"no timestamp", `{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5"}}`, false},
		{"torn line", `{"type":"assistant","timestamp":"2026-12-20T08:37:00Z","message":{"role":"assis`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at, ok := ParseClaudeTurnLine([]byte(tc.line))
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && !at.Equal(want) {
				t.Fatalf("at = %v, want %v", at, want)
			}
		})
	}
}
