package handoff

import (
	"os"
	"testing"
	"time"
)

// reset quarantine clears what it names (#6776, #6852 round 2 (a)): a file's
// marker or an account's overflow flag by path, every one with no path, and
// a home with no rails file stays without one.
func TestClearQuarantine(t *testing.T) {
	rails, _ := railsFixture(t)
	if n, err := rails.ClearQuarantine(""); err != nil || n != 0 {
		t.Fatalf("ClearQuarantine on an empty home = %d, %v", n, err)
	}
	if _, err := os.Stat(rails.Path()); !os.IsNotExist(err) {
		t.Fatalf("an empty reset created %s: %v", rails.Path(), err)
	}
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	for _, path := range []string{"/home/a/r1.jsonl", "/home/a/r2.jsonl"} {
		if _, err := rails.NoteUnrecordedCarry(path, "/home/a", 10, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := rails.mutate(func(r *Rails) error {
		noteAccountQuarantine(r, "/home/b", "/home/b/r.jsonl", 5, at)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if n, err := rails.ClearQuarantine("/home/a/r1.jsonl"); err != nil || n != 1 {
		t.Fatalf("clear one marker = %d, %v", n, err)
	}
	if n, err := rails.ClearQuarantine("/home/b"); err != nil || n != 1 {
		t.Fatalf("clear one account flag = %d, %v", n, err)
	}
	if n, err := rails.ClearQuarantine("/nothing"); err != nil || n != 0 {
		t.Fatalf("clear an unknown path = %d, %v", n, err)
	}
	got, err := rails.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got.UnrecordedCarries["/home/a/r2.jsonl"]; !ok || len(got.UnrecordedCarries) != 1 || len(got.QuarantinedAccounts) != 0 {
		t.Fatalf("scoped clears hit the wrong records: %+v / %+v", got.UnrecordedCarries, got.QuarantinedAccounts)
	}
	if n, err := rails.ClearQuarantine(""); err != nil || n != 1 {
		t.Fatalf("clear all = %d, %v", n, err)
	}
}

// A quarantine marker lives in the rails file, which v1.0.345 never reads
// (#6852 round 2 (c)). So the marker also raises the shared state file's
// carried prefix to the span it covers, the one field that version honours,
// and a state file that cannot take the write does not stop the marker.
func TestNoteUnrecordedCarryAlsoRecordsItsSpanForAnOlderReader(t *testing.T) {
	rails, state := railsFixture(t)
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	if _, err := rails.NoteUnrecordedCarry("/home/a/r.jsonl", "/home/a", 42, at); err != nil {
		t.Fatal(err)
	}
	prefixes, err := state.CarriedPrefixes()
	if err != nil {
		t.Fatal(err)
	}
	if prefixes["/home/a/r.jsonl"] != 42 {
		t.Fatalf("state carried prefixes = %v, want the marker's span", prefixes)
	}

	if err := os.WriteFile(state.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := rails.NoteUnrecordedCarry("/home/a/s.jsonl", "/home/a", 7, at); err != nil {
		t.Fatalf("a corrupt state file stopped the marker: %v", err)
	}
	got, err := rails.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.UnrecordedCarries["/home/a/s.jsonl"].Covered != 7 {
		t.Fatalf("marker = %+v", got.UnrecordedCarries)
	}
}
