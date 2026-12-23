package handoff

import (
	"path/filepath"
	"testing"
	"time"
)

// One halt is one record (#8733 review): recording the same reason for the
// same session again keeps the first record and its time, so a retried move
// neither undoes a reset's meaning nor sends a new report; a halt from
// another session replaces it.
func TestRecordHaltKeepsTheSameHalt(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), StateFileName))
	first := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	if err := store.RecordHalt(HaltCarriedLaunchUnverifiable, "sess-1", "worker", first); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordHalt(HaltCarriedLaunchUnverifiable, "sess-1", "worker", first.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := store.HaltedAt()
	if err != nil || got == nil || !got.At.Equal(first) || got.SessionKey != "sess-1" || got.Title != "worker" {
		t.Fatalf("the same halt changed the record: %+v, %v", got, err)
	}
	if err := store.RecordHalt(HaltCarriedLaunchUnverifiable, "sess-2", "other", first.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, _ = store.HaltedAt(); got.SessionKey != "sess-2" || !got.At.Equal(first.Add(2*time.Hour)) {
		t.Fatalf("another session's halt did not replace it: %+v", got)
	}
}
