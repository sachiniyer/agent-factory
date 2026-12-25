package tmux

import (
	"fmt"
	"testing"

	"github.com/sachiniyer/agent-factory/internal/testguard/sweepretry"
)

// sweepUntilBound sweeps until pid is tied to sock as a bound owner, for the
// end-to-end tests that pin the tie on a real child. The sweep's fd-table
// attribution runs under a 45 ms budget, and on a loaded runner that budget
// can run out before the scan reaches the child: the row was admitted, but
// its holder goes unnamed, so the sweep reports it unattributed — a claim,
// never a determinate empty (#4217, #8831; 23 of 2300 sweeps in a sandbox with ~4000
// churning sockets and every core busy, each with the scan cut short). An
// unsettled sweep — a socket table no read could prove whole, because
// parallel tests churn sockets or a connection waited unaccepted (#8831) —
// is the same kind of claim, as is a pid whose sockets could not be read.
// These are documented degradations, not the regression these tests guard, so
// sweepretry.Until repeats the sweep while one of them is stated, within its
// bound; any other miss — a complete scan that admitted no row — fails at once.
func sweepUntilBound(t *testing.T, sock string, pid int) socketSweep {
	t.Helper()
	return sweepretry.Until(t, func() socketSweep { return probeSocketOwners(sock) },
		func(s socketSweep) bool {
			_, ok := s.bound[pid]
			return ok
		},
		func(s socketSweep) string {
			if r := unreadReason(s); r != "" {
				return r
			}
			if n := s.unattributedBound + s.unattributedUncertain; n > 0 {
				return fmt.Sprintf("%d row(s) left unattributed by a cut-short fd scan", n)
			}
			return ""
		})
}

// unsettledReason names a socket table that never read whole (#8831), in
// which the sweep rules nobody out; "" when every table settled.
func unsettledReason(s socketSweep) string {
	if s.unsettled > 0 {
		return fmt.Sprintf("%d socket table(s) never read whole (pending connections %q)", s.unsettled, s.unsettledPending)
	}
	return ""
}

// unreadReason names what the sweep could not read: an unsettled table or an
// uncovered pid. "" means it read everything.
func unreadReason(s socketSweep) string {
	if r := unsettledReason(s); r != "" {
		return r
	}
	if len(s.uncovered) > 0 {
		return fmt.Sprintf("pid(s) %v uncovered", s.uncovered)
	}
	return ""
}
