package handoffengine

// engine_daylog_test.go pins the shadow decision log's rate (#6776): it
// records decisions and changes, not ticks, keeps room for decisions, and
// bounds what a refused write holds.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/handoff"
)

// dayFleet is 60 sessions: 20 walled (a decision row), 30 idle on the ambient
// login (an ignored row), and 10 that flap between the two every hour.
func dayFleet(hour int) []SessionInput {
	fleet := make([]SessionInput, 0, 60)
	for i := range 60 {
		in := shadowSession()
		walled := i < 20 || (i >= 50 && hour%2 == 0)
		if !walled {
			in = observerSession()
		}
		in.Key, in.Title = fmt.Sprintf("s-%02d", i), fmt.Sprintf("t-%02d", i)
		fleet = append(fleet, in)
	}
	return fleet
}

// logDeps wires an engine to a real event log under dir, on a clock the test
// steers.
func logDeps(t *testing.T, dir string, now *time.Time) Deps {
	t.Helper()
	log := handoff.NewEventLog(dir)
	deps := (&depCounts{mode: "shadow"}).deps()
	deps.Now = func() time.Time { return *now }
	deps.WriteRows = log.Append
	deps.SeedRows = log.RowsOn
	return deps
}

// A day with 60 sessions ticking every 40s writes one row per verdict change,
// and a restart at noon writes nothing for the verdicts it finds unchanged.
func TestShadowDayLogsChangesNotTicks(t *testing.T) {
	dir := t.TempDir()
	start := time.Now().UTC().Truncate(24 * time.Hour) // a real day: prune keeps it
	now := start
	deps := logDeps(t, dir, &now)
	e := New(deps)
	log := handoff.NewEventLog(dir)
	for now.Before(start.Add(24*time.Hour - time.Minute)) {
		if now.Equal(start.Add(12*time.Hour + 30*time.Minute)) { // between two flaps
			before, _ := log.RowsOn(now)
			e = New(deps) // the daemon restarts
			if _, err := e.Tick(dayFleet(now.Hour())); err != nil {
				t.Fatal(err)
			}
			after, _ := log.RowsOn(now)
			if len(after) != len(before) {
				t.Fatalf("a restart wrote %d rows for unchanged verdicts", len(after)-len(before))
			}
		}
		if _, err := e.Tick(dayFleet(now.Hour())); err != nil {
			t.Fatalf("%s: %v", now.Format(time.TimeOnly), err)
		}
		now = now.Add(40 * time.Second)
	}
	rows, err := log.RowsOn(start)
	if err != nil {
		t.Fatal(err)
	}
	per := map[string]int{}
	for _, r := range rows {
		per[r.SessionKey]++
	}
	for i := range 50 {
		if n := per[fmt.Sprintf("s-%02d", i)]; n != 1 {
			t.Fatalf("steady session s-%02d wrote %d rows in a day, want 1", i, n)
		}
	}
	for i := 50; i < 60; i++ {
		if n := per[fmt.Sprintf("s-%02d", i)]; n != 24 { // its first sighting plus 23 hourly changes
			t.Fatalf("flapping session s-%02d wrote %d rows, want 24", i, n)
		}
	}
	if len(rows) != 50+10*24 {
		t.Fatalf("the day wrote %d rows, want %d", len(rows), 50+10*24)
	}
}

// Past the ignored budget a decision still lands and an ignored row does not.
func TestShadowDecisionFitsPastTheIgnoredBudget(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Hour)
	e := New(logDeps(t, dir, &now))
	file := filepath.Join(dir, handoff.EventFilePrefix+now.Format("20060102")+".jsonl")
	pad := `{"ts":"` + now.Format(time.RFC3339) + `","kind":"ignored","session_key":"pad","reason_code":"pad","mode":"shadow"}` + "\n"
	if err := os.WriteFile(file, []byte(strings.Repeat(pad, (3<<20)/len(pad)+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Tick(dayFleet(1)); err != nil {
		t.Fatalf("a tick past the ignored budget: %v", err)
	}
	rows, _ := handoff.NewEventLog(dir).RowsOn(now)
	walls, ignored := 0, 0
	for _, r := range rows {
		switch {
		case r.SessionKey == "pad":
		case r.Kind == handoff.EventIgnored:
			ignored++
		default:
			walls++
		}
	}
	if walls != 20 || ignored != 0 {
		t.Fatalf("past the ignored budget: %d decisions, %d ignored rows; want 20, 0", walls, ignored)
	}
}

// A refused write holds at most heldRowsCap rows, decisions first, reports the
// episode once, and drops what it holds at the day's end with a count.
func TestShadowHeldRowsAreBoundedAndDroppedAtDayEnd(t *testing.T) {
	d := &depCounts{mode: "shadow", writeErr: errors.New("day cap")}
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	deps := d.deps()
	deps.Now = func() time.Time { return now }
	e := New(deps)
	errs := 0
	for range 24 { // each tick a fresh hour of one day: 10 flappers change, and 60 new keys appear
		fleet := dayFleet(now.Hour())
		for i := range fleet {
			fleet[i].Key += now.Format("-15")
		}
		if _, err := e.Tick(fleet); err != nil {
			errs++
		}
		if len(e.held) > heldRowsCap {
			t.Fatalf("held %d rows, cap %d", len(e.held), heldRowsCap)
		}
		for i, r := range e.held {
			if r.Kind != handoff.EventIgnored && i > 0 && e.held[i-1].Kind == handoff.EventIgnored {
				t.Fatal("a held decision sits behind an ignored row")
			}
		}
		now = now.Add(time.Hour)
	}
	if len(d.warns) != 0 {
		t.Fatalf("the episode warned before it ended: %q", d.warns)
	}
	d.writeErr = nil
	if _, err := e.Tick(dayFleet(0)); err != nil { // the day's first tick
		t.Fatal(err)
	}
	if len(e.held) != 0 {
		t.Fatalf("%d rows still held past their day", len(e.held))
	}
	if errs != 1 {
		t.Fatalf("the refused-write episode reported %d times, want 1", errs)
	}
	var dropped string
	for _, w := range d.warns {
		if strings.Contains(w, "dropped at the day's end") {
			dropped = w
		}
	}
	if dropped == "" {
		t.Fatalf("no count of rows dropped at the day's end: %q", d.warns)
	}
}

// A decision whose held row is dropped at the day's end is logged again on the
// new day (#8752 review P2): the drop forgets its edge, so the next tick sees
// a change and writes the standing verdict to the new day's file.
func TestShadowDroppedHeldRowIsLoggedOnTheNewDay(t *testing.T) {
	d := &depCounts{mode: "shadow", writeErr: errors.New("no space left on device")}
	now := time.Date(2026, 12, 23, 23, 59, 0, 0, time.UTC)
	deps := d.deps()
	deps.Now = func() time.Time { return now }
	e := New(deps)
	walled := shadowSession()
	if _, err := e.Tick([]SessionInput{walled}); err == nil {
		t.Fatal("the refused write must report")
	}
	d.writeErr = nil
	var written []handoff.EventRow
	for _, at := range []string{"00:01", "00:02", "00:39", "01:59"} {
		now, _ = time.Parse(time.RFC3339, "2026-12-24T"+at+":00Z")
		before := len(d.rows)
		if _, err := e.Tick([]SessionInput{walled}); err != nil {
			t.Fatal(err)
		}
		written = append(written, d.rows[before:]...)
	}
	if len(written) == 0 {
		t.Fatal("the standing wall decision was never logged on the new day")
	}
	for _, r := range written {
		if r.TS.Day() != 24 || r.TS.Hour() != 0 || r.TS.Minute() != 1 {
			t.Fatalf("want the verdict once, on the new day's first tick (00:01): %+v", written)
		}
	}
}
