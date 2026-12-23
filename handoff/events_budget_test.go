package handoff

import (
	"os"
	"strings"
	"testing"
	"time"
)

// fillDayFile pads today's file with valid rows to size bytes.
func fillDayFile(t *testing.T, log *EventLog, now time.Time, size int) {
	t.Helper()
	line := `{"ts":"2026-12-23T00:00:00Z","kind":"ignored","reason_code":"pad","mode":"shadow"}` + "\n"
	if err := os.WriteFile(log.eventDayFile(now), []byte(strings.Repeat(line, size/len(line)+1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Decisions keep room ignored rows cannot use (#6776): past the ignored budget
// an ignored row is skipped, not held, while a decision still lands; past the
// day cap a decision is held for retry and an ignored row is still skipped.
func TestAppendKeepsRoomForDecisions(t *testing.T) {
	log := NewEventLog(t.TempDir())
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	log.now = func() time.Time { return now }
	ignored := EventRow{TS: now, Kind: EventIgnored, SessionKey: "s", ReasonCode: "working", Mode: "shadow"}
	move := EventRow{TS: now, Kind: EventMove, SessionKey: "s", ReasonCode: "move-decided", To: "work", Mode: "shadow"}

	fillDayFile(t, log, now, eventIgnoredMaxBytes)
	if err := log.Append([]EventRow{ignored, move}); err != nil {
		t.Fatalf("a decision past the ignored budget: %v", err)
	}
	raw, _ := os.ReadFile(log.eventDayFile(now))
	if !strings.Contains(string(raw), `"move-decided"`) || strings.Contains(string(raw), `"reason_code":"working"`) {
		t.Fatal("the decision must land and the ignored row must be skipped")
	}

	fillDayFile(t, log, now, eventDayMaxBytes)
	if err := log.Append([]EventRow{move}); err == nil {
		t.Fatal("a decision past the day cap must be held for retry")
	}
	if err := log.Append([]EventRow{ignored}); err != nil {
		t.Fatalf("an ignored row past its budget is skipped, never held: %v", err)
	}
}

// FilterEdge tells a changed verdict, which the log records, from the
// heartbeat re-announcement, which only report_to receives (#6776).
func TestFilterEdgeTellsAChangeFromAHeartbeat(t *testing.T) {
	tr := NewEdgeTracker()
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	wall := []Event{{Kind: EventWall, Reason: "usage-reading"}}
	if ev, changed := tr.FilterEdge("s", wall, now, 30*time.Minute); len(ev) != 1 || !changed {
		t.Fatalf("first sighting: %v %v", ev, changed)
	}
	if ev, _ := tr.FilterEdge("s", wall, now.Add(time.Minute), 30*time.Minute); ev != nil {
		t.Fatal("an unchanged verdict inside the heartbeat emits nothing")
	}
	if ev, changed := tr.FilterEdge("s", wall, now.Add(31*time.Minute), 30*time.Minute); len(ev) != 1 || changed {
		t.Fatalf("the heartbeat re-announces without a change: %v %v", ev, changed)
	}
	if _, changed := tr.FilterEdge("s", nil, now.Add(32*time.Minute), 30*time.Minute); !changed {
		t.Fatal("going silent is a change")
	}
}

// A restart within the day reads today's file back, so an unchanged verdict
// writes nothing (#6776): each session's last row group is its verdict.
func TestSeedFromTodaysRows(t *testing.T) {
	log := NewEventLog(t.TempDir())
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	log.now = func() time.Time { return now }
	if err := log.Append([]EventRow{
		{TS: now, Kind: EventWall, SessionKey: "a", ReasonCode: "usage-reading", Params: map[string]string{"confirmed": "true", "percent": "98"}, Mode: "shadow"},
		{TS: now, Kind: EventNoAccount, SessionKey: "a", ReasonCode: "no-eligible-candidate", Mode: "shadow"},
		{TS: now.Add(time.Minute), Kind: EventIgnored, SessionKey: "b", ReasonCode: "working", Mode: "shadow"},
		{TS: now.Add(2 * time.Minute), Kind: EventIgnored, SessionKey: "b", ReasonCode: "draft-unprovable", Mode: "shadow"},
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := log.RowsOn(now)
	if err != nil || len(rows) != 4 {
		t.Fatalf("RowsOn = %d rows, %v", len(rows), err)
	}
	tr := NewEdgeTracker()
	tr.Seed(rows)
	later := now.Add(10 * time.Minute)
	a := []Event{
		{Kind: EventWall, Reason: "usage-reading", Params: map[string]string{"confirmed": "true", "percent": "99"}},
		{Kind: EventNoAccount, Reason: "no-eligible-candidate"},
	}
	if ev, _ := tr.FilterEdge("a", a, later, 30*time.Minute); ev != nil {
		t.Fatal("a's unchanged verdict writes nothing after a restart")
	}
	if ev, _ := tr.FilterEdge("b", []Event{{Kind: EventIgnored, Reason: "draft-unprovable"}}, later, 30*time.Minute); ev != nil {
		t.Fatal("b's last verdict is its latest row group")
	}
	if _, changed := tr.FilterEdge("b", []Event{{Kind: EventIgnored, Reason: "working"}}, later, 30*time.Minute); !changed {
		t.Fatal("a different verdict is a change")
	}
}

// A key the log stored sanitized still seeds the raw key's edge (#8752
// review): a restart writes nothing for its unchanged verdict.
func TestSeedMatchesASanitizedKey(t *testing.T) {
	raw := "repo/" + strings.Repeat("k", 300) + "\x07"
	stored := sanitizeEventLabel(raw)
	if stored == raw {
		t.Fatal("the fixture key must change under sanitizing")
	}
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	tr := NewEdgeTracker()
	tr.Seed([]EventRow{{TS: now, Kind: EventWall, SessionKey: stored, ReasonCode: "usage-reading"}})
	if ev, _ := tr.FilterEdge(raw, []Event{{Kind: EventWall, Reason: "usage-reading"}}, now.Add(time.Minute), 30*time.Minute); ev != nil {
		t.Fatal("a sanitized key's seed must match its raw key")
	}
}
