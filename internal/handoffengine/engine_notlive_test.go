package handoffengine

// engine_notlive_test.go pins the shadow log's archive-fleet bound (#6776):
// a session that is not live is never governed, so it authors no row, keeps
// no edge state and feeds no report_to payload. On a real install ~6,000
// archived rows re-announced "ignored: not-live" every heartbeat and filled the
// day's 4 MiB log in 90 minutes, after which real decisions could not land.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
)

// archivedFleet is n archived rows in the same shadow project as the live ones.
func archivedFleet(n int) []SessionInput {
	fleet := make([]SessionInput, 0, n)
	for i := range n {
		in := shadowSession()
		in.Key, in.Title = fmt.Sprintf("archived-%d", i), fmt.Sprintf("old-%d", i)
		in.Live = false
		if i%2 == 0 {
			in.Started = false // never-started rows are not live either
		}
		fleet = append(fleet, in)
	}
	return fleet
}

func TestTickArchivedFleetWritesOnlyLiveRows(t *testing.T) {
	d := &depCounts{mode: "shadow", reportTo: "observer"}
	e := New(d.deps())
	live := shadowSession()
	obs := observerSession()
	sessions := append([]SessionInput{live, obs}, archivedFleet(3000)...)

	now := testNow
	e.deps.Now = func() time.Time { return now }
	for tick := range 4 { // the first sighting plus three heartbeats, which report but do not log
		before := len(d.rows)
		if _, err := e.Tick(sessions); err != nil {
			t.Fatalf("tick %d: %v", tick, err)
		}
		written := d.rows[before:]
		if tick == 0 && len(written) == 0 {
			t.Fatalf("tick %d: live sessions were not announced", tick)
		}
		if tick > 0 && len(written) != 0 {
			t.Fatalf("tick %d: an unchanged verdict was logged again: %+v", tick, written)
		}
		for _, row := range written {
			if row.SessionKey != live.Key && row.SessionKey != obs.Key {
				t.Fatalf("tick %d: not-live session authored a row: %+v", tick, row)
			}
			if row.ReasonCode == "not-live" {
				t.Fatalf("tick %d: not-live row written: %+v", tick, row)
			}
		}
		if n := e.edges.Len(); n > 3 { // two live sessions plus the mover
			t.Fatalf("tick %d: edge state holds %d keys, want <= 3", tick, n)
		}
		now = now.Add(Reannounce)
	}
	for _, r := range d.reports {
		for _, row := range r.rows {
			if row.SessionKey != live.Key {
				t.Fatalf("report_to carried a row other than the live worker's: %+v", row)
			}
		}
	}
}

func TestTickSessionBecomingLiveIsAnnounced(t *testing.T) {
	d := &depCounts{mode: "shadow"}
	e := New(d.deps())
	in := shadowSession()
	in.Live = false
	if _, err := e.Tick([]SessionInput{in}); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(d.rows) != 0 {
		t.Fatalf("archived session authored rows: %+v", d.rows)
	}
	in.Live = true
	if _, err := e.Tick([]SessionInput{in}); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(d.rows) == 0 || d.rows[0].SessionKey != in.Key {
		t.Fatalf("revived session was not announced: %+v", d.rows)
	}
}

// report_to naming an archived session still reads "not live", not "no match":
// the archived row stays resolution evidence even though it is not governed.
func TestTickReportToArchivedSessionStillSaysNotLive(t *testing.T) {
	d := &depCounts{mode: "shadow", reportTo: "observer"}
	e := New(d.deps())
	archived := observerSession()
	archived.Live = false
	if _, err := e.Tick([]SessionInput{shadowSession(), archived}); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(d.reports) != 0 || len(d.warns) != 1 {
		t.Fatalf("reports=%v warns=%v", d.reports, d.warns)
	}
	if got := d.warns[0]; !strings.Contains(got, "not live") {
		t.Fatalf("warn = %q, want the not-live skip", got)
	}
}

// Retention still honours a shadow root whose sessions are all archived: its
// wider max_moves_window keeps the shared ledger's records it still counts.
func TestTickPruneWindowCountsAnArchivedOnlyRoot(t *testing.T) {
	var pruned []time.Duration
	d := &depCounts{mode: "shadow"}
	deps := d.deps()
	resolve := deps.ResolveConfig
	deps.ResolveConfig = func(root string) (*config.ResolvedConfig, error) {
		cfg, err := resolve(root)
		if err == nil && root == "/archived" {
			cfg.AccountHandoff.MaxMovesWindow = "2h"
		}
		return cfg, err
	}
	deps.PruneRails = func(maxWindow time.Duration, now time.Time) error {
		pruned = append(pruned, maxWindow)
		return nil
	}
	old := shadowSession()
	old.Key, old.RepoRoot, old.Live = "archived", "/archived", false
	if _, err := New(deps).Tick([]SessionInput{shadowSession(), old}); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(pruned) != 1 || pruned[0] != 2*time.Hour {
		t.Fatalf("pruned = %v, want one pass at the archived root's 2h window", pruned)
	}
}
