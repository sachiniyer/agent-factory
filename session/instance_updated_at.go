package session

import "time"

// instanceNow is the mutation clock; tests replace it only outside parallel tests.
var instanceNow = time.Now

// SetInstanceClockForTest replaces the mutation clock — the one that stamps
// UpdatedAt and the instant a usage-limit wall is sighted — for a test in
// another package, and returns the restore. A daemon test that freezes its own
// clock uses it so sightings and the scheduler read the same time. Not for
// parallel tests.
func SetInstanceClockForTest(now func() time.Time) (restore func()) {
	previous := instanceNow
	instanceNow = now
	return func() { instanceNow = previous }
}

// touchLocked records a session state mutation. Caller holds i.mu for writing.
// Cache refreshes and derived projections must not call it.
func (i *Instance) touchLocked() {
	i.UpdatedAt = instanceNow()
}
