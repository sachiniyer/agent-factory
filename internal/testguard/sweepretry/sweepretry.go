// Package sweepretry is the one retry rule for tests that need an answer from
// a live socket-owner sweep. It imports nothing from af, so proctree's own
// tests can use it as well as session/tmux's.
package sweepretry

import (
	"testing"
	"time"
)

// Attempts bounds Until. Each attempt is one ordinary sweep, a few
// milliseconds, plus a short pause, so twenty stay under a second. On CI an
// unsettled sweep is rare (none among 1,340 logged in 45 Test jobs, #8842), so
// the retry is almost never taken; the bound is sized for a box whose sockets
// churn hard: at ~1,000 socket replacements a second about 72% of sweeps end
// unsettled, and ten attempts ran out in 7 of ~60 tests where twenty did not.
const Attempts = 20

// pause spaces the attempts so a churn burst can pass.
var pause = 25 * time.Millisecond

// Until runs a live socket-owner sweep until answered says it gave the
// answer the test needs — a positive tie, or a proved absence — and returns
// that sweep for the test's own assertions.
//
// A sweep that does not answer is repeated only while why names the reason
// it could not: a socket table that never read whole (Unsettled, #8831), a
// pid whose sockets could not be read (Uncovered), or, where a positive tie
// is wanted, an attribution the fd walk's budget cut short. Those are the
// states the product holds on as "not known"; they are not the regression a
// test guards. A sweep that does not answer and names no reason is a complete
// scan with the wrong answer, and fails the test at once. A sweep that keeps
// giving a reason past Attempts fails too, so a sweep that can never
// settle cannot pass. The product's own budgets are untouched: each attempt
// is one ordinary sweep.
func Until[S any](t testing.TB, sweep func() S, answered func(S) bool, why func(S) string) S {
	t.Helper()
	var s S
	var reason string
	for attempt := 1; attempt <= Attempts; attempt++ {
		s = sweep()
		if answered(s) {
			return s
		}
		reason = why(s)
		if reason == "" {
			t.Fatalf("live sweep %d gave the wrong answer on a complete scan (it states no reason it could not answer): %+v", attempt, s)
		}
		t.Logf("live sweep %d could not answer: %s; sweeping again", attempt, reason)
		time.Sleep(pause)
	}
	t.Fatalf("live sweep still could not answer after %d attempts: %s", Attempts, reason)
	return s
}
