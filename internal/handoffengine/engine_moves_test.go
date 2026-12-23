package handoffengine

// engine_moves_test.go pins the rule a live mover acts by (#6776 PR 6): only a
// decision whose own row was written is offered as a move.

import (
	"errors"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/handoff"
)

// movingEngine is an engine whose shadowSession decides to move while walled
// is true: its home reads 98%, a confirmed wall.
func movingEngine(d *depCounts, now *time.Time, walled *bool) (*Engine, func() []SessionInput) {
	in := shadowSession() // movableTickWith's shape: an empty composer at the banner
	in.Account, in.LimitAccount, in.HomeDir = "third", "third", "/home/codex/third"
	in.Content = "You've hit your usage limit\n› Ask Codex to do anything\n"
	deps := d.deps()
	deps.Now = func() time.Time { return *now }
	deps.ReadUsage = func(dir string, c map[string]int64) handoff.ReadingFacts {
		if dir == in.HomeDir && *walled {
			return handoff.ReadingFacts{
				Status:     handoff.ReadingObserved,
				Windows:    []handoff.WindowFact{{Name: "primary", UsedPercent: 98}},
				RecordedAt: now.Add(-time.Minute), Complete: true,
			}
		}
		return handoff.ReadingFacts{Status: handoff.ReadingNone}
	}
	// Each tick's capture is fresh, as the poll's would be.
	tick := func() []SessionInput {
		in.CapturedAt = now.Add(-time.Second)
		return []SessionInput{in}
	}
	return New(deps), tick
}

func TestMovesOfferOnlyAWrittenDecision(t *testing.T) {
	d := &depCounts{mode: "shadow"}
	now, walled := testNow, true
	e, fleet := movingEngine(d, &now, &walled)

	d.writeErr = errors.New("no space left on device")
	if _, err := e.Tick(fleet()); err == nil {
		t.Fatal("the refused write must report")
	}
	if m := e.Moves(); len(m) != 0 {
		t.Fatalf("a refused write offered %+v", m)
	}

	d.writeErr = nil
	now = now.Add(time.Minute)
	if _, err := e.Tick(fleet()); err != nil {
		t.Fatal(err)
	}
	m := e.Moves()
	if len(m) != 1 || m[0].Key != "sess-1" || m[0].To == "" {
		t.Fatalf("the retry wrote the move, so it is offered: %+v (rows %+v)", m, d.rows)
	}

	now = now.Add(time.Minute) // unchanged and on disk: still offered, writing nothing
	before := len(d.rows)
	if _, err := e.Tick(fleet()); err != nil {
		t.Fatal(err)
	}
	if len(e.Moves()) != 1 || len(d.rows) != before {
		t.Fatalf("an unchanged written move: moves %+v, new rows %d", e.Moves(), len(d.rows)-before)
	}
}

func TestMovesNeverOfferAHeldMoveTheTickNoLongerDecides(t *testing.T) {
	d := &depCounts{mode: "shadow", writeErr: errors.New("refused")}
	now, walled := testNow, true
	e, fleet := movingEngine(d, &now, &walled)
	_, _ = e.Tick(fleet())
	walled, d.writeErr = false, nil // the wall clears before the retry
	now = now.Add(time.Minute)
	if _, err := e.Tick(fleet()); err != nil {
		t.Fatal(err)
	}
	if m := e.Moves(); len(m) != 0 {
		t.Fatalf("a held move the tick no longer decides was offered: %+v", m)
	}
}

func TestMovesNeverOfferAMoveDroppedAtTheDayEnd(t *testing.T) {
	d := &depCounts{mode: "shadow", writeErr: errors.New("refused")}
	now := time.Date(2026, 12, 23, 23, 59, 0, 0, time.UTC)
	walled := true
	e, fleet := movingEngine(d, &now, &walled)
	_, _ = e.Tick(fleet())
	now = now.Add(2 * time.Minute) // 00:01: the held row is dropped, the write still refused
	_, _ = e.Tick(fleet())
	if m := e.Moves(); len(m) != 0 {
		t.Fatalf("a move whose row was dropped and not rewritten was offered: %+v", m)
	}
	d.writeErr = nil
	now = now.Add(time.Minute) // the new day's write carries the verdict
	if _, err := e.Tick(fleet()); err != nil {
		t.Fatal(err)
	}
	if m := e.Moves(); len(m) != 1 {
		t.Fatalf("once the new day's file holds the verdict, the move is offered: %+v", m)
	}
}
