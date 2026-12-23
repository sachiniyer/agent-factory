package session

import "testing"

// gateCountingBackend counts the trust gate wherever it runs: Snapshot's own
// call, or — for a backend marked trustInObservation — inside the observation.
type gateCountingBackend struct {
	*FakeBackend
	gates int
}

func (b *gateCountingBackend) CheckAndHandleTrustPrompt(*Instance) bool {
	b.gates++
	return false
}

func (b *gateCountingBackend) HasUpdatedObserved(*Instance) (bool, bool, string, bool, bool, bool) {
	return false, false, "idle pane", false, true, false
}

// gateInObservationBackend runs the gate inside its observation, as
// LocalBackend does (#8761).
type gateInObservationBackend struct{ gateCountingBackend }

func (b *gateInObservationBackend) HasUpdatedObserved(i *Instance) (bool, bool, string, bool, bool, bool) {
	b.gates++
	return b.gateCountingBackend.HasUpdatedObserved(i)
}

func (b *gateInObservationBackend) trustInObservation() {}

var _ trustInObservationBackend = (*LocalBackend)(nil)

// TestSnapshotRunsTheTrustGateOncePerTick (#8761 review, P3): a backend that
// runs the gate inside its observation is not gated a second time by
// Snapshot, and every other backend is gated by Snapshot exactly as before.
func TestSnapshotRunsTheTrustGateOncePerTick(t *testing.T) {
	inObservation := &gateInObservationBackend{gateCountingBackend{FakeBackend: NewFakeBackend()}}
	separate := &gateCountingBackend{FakeBackend: NewFakeBackend()}
	for _, tc := range []struct {
		name    string
		backend Backend
		gates   func() int
	}{
		{"gate inside the observation", inObservation, func() int { return inObservation.gates }},
		{"gate run by Snapshot", separate, func() int { return separate.gates }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst, err := NewInstance(InstanceOptions{Title: "gate", Path: t.TempDir(), Program: "claude"})
			if err != nil {
				t.Fatal(err)
			}
			inst.SetBackend(tc.backend)
			for tick := 1; tick <= 3; tick++ {
				if _, _, _, _, _, err := inst.SnapshotAgent(); err != nil {
					t.Fatal(err)
				}
				if got := tc.gates(); got != tick {
					t.Fatalf("after %d ticks the gate ran %d times, want once per tick", tick, got)
				}
			}
		})
	}
}
