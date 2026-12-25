// Package fsprobetest holds test helpers for code that runs fsprobe's bounded
// flights. It is imported only by tests.
package fsprobetest

import (
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/fsprobe"
)

// HeldOut is how far a stalled lookup moves the flight clock before it holds:
// well past af's probe bound, so the flight's deadline is spent whatever the
// bound is left at.
const HeldOut = time.Hour

// clocks is each test's manual flight clock. Every stall in a test shares the
// one clock, so a second stall spends the bound on the clock its flights'
// timers run on rather than installing one those timers never see.
var clocks sync.Map // testing.TB → *fsprobe.ManualClock

// Clock returns the test's shared manual flight clock, installed under
// fsprobe's seam on first use and restored at cleanup. A flight's deadline is
// a fixed instant on it, so a lookup a stand-in holds out (Advance(HeldOut),
// then block) times out by declaration, and a lookup that answers is never
// raced against the runner's scheduler: nothing moves the clock while it runs.
//
// Advance fires every timer whose deadline it reaches, including the timer of
// a healthy flight still running at that moment. A stand-in may advance only
// when no healthy flight is in flight beside it.
func Clock(t testing.TB) *fsprobe.ManualClock {
	t.Helper()
	if clock, ok := clocks.Load(t); ok {
		return clock.(*fsprobe.ManualClock)
	}
	clock := fsprobe.NewManualClock(time.Now())
	clocks.Store(t, clock)
	restore := fsprobe.SetFlightClockForTest(clock)
	t.Cleanup(func() {
		clocks.Delete(t)
		restore()
	})
	return clock
}
