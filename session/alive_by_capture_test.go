package session

import "testing"

// provingBackend is a capture-aware backend whose capture answers captured and
// whose liveness proof is scripted (#6976).
type provingBackend struct {
	*FakeBackend
	captured, proved bool
}

func (b *provingBackend) HasUpdatedObserved(*Instance) (bool, bool, string, bool, bool, bool) {
	return false, false, "idle pane", false, b.captured, false
}

func (b *provingBackend) CaptureProvedLive(*Instance) bool { return b.proved }

// AliveByCapture is set only by a backend that can prove it, and only for a
// capture that ran; everything else leaves the daemon's Alive probe in place.
func TestSnapshotAliveByCapture(t *testing.T) {
	for _, tc := range []struct {
		name    string
		backend Backend
		want    bool
	}{
		{"proved capture", &provingBackend{FakeBackend: NewFakeBackend(), captured: true, proved: true}, true},
		{"unproved capture", &provingBackend{FakeBackend: NewFakeBackend(), captured: true}, false},
		{"failed capture never proves", &provingBackend{FakeBackend: NewFakeBackend(), proved: true}, false},
		{"backend without the proof", &uncapturedProbeBackend{FakeBackend: NewFakeBackend()}, false},
		{"narrow backend", NewFakeBackend(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst, err := NewInstance(InstanceOptions{Title: "proof", Path: t.TempDir(), Program: "claude"})
			if err != nil {
				t.Fatal(err)
			}
			inst.SetBackend(tc.backend)
			obs, _, _, _, _, err := inst.SnapshotAgent()
			if err != nil {
				t.Fatal(err)
			}
			if obs.AliveByCapture != tc.want {
				t.Fatalf("AliveByCapture = %v, want %v", obs.AliveByCapture, tc.want)
			}
		})
	}
}
