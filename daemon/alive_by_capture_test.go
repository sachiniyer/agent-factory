package daemon

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// captureProofBackend scripts one capture-aware observation and whether that
// capture proved the session live (#6976), and counts the has-session the
// idle branch would otherwise fork.
type captureProofBackend struct {
	*session.FakeBackend
	updated, hasPrompt, captured, proved, alive bool
	content                                     string
	aliveCalls                                  *atomic.Int32
}

func (b captureProofBackend) HasUpdatedObserved(*session.Instance) (bool, bool, string, bool, bool, bool) {
	return b.updated, b.hasPrompt, b.content, false, b.captured, false
}

func (b captureProofBackend) CaptureProvedLive(*session.Instance) bool { return b.proved }

func (b captureProofBackend) IsAlive(*session.Instance) (bool, error) {
	b.aliveCalls.Add(1)
	return b.alive, nil
}

// A capture that proved the session live answers the idle branch's liveness
// question, so the poll forks no has-session for it. It changes nothing else:
// a finished turn, a limit banner, an attention prompt and a vanished session
// each land on the same tick, in the same state, as on a backend that proves
// nothing and is asked.
func TestIdlePollTrustsACaptureThatProvedTheSessionLive(t *testing.T) {
	for _, tc := range []struct {
		name string
		obs  captureProofBackend
		// wantProbeWithoutProof is whether the unproven twin is asked.
		wantProbeWithoutProof bool
		want                  session.Liveness
	}{
		{name: "finished turn settles Ready", obs: captureProofBackend{captured: true, alive: true, content: "idle composer"},
			wantProbeWithoutProof: true, want: session.LiveReady},
		{name: "limit banner parks the row", obs: captureProofBackend{captured: true, alive: true, content: claudeLimitBanner},
			wantProbeWithoutProof: true, want: session.LiveLimitReached},
		{name: "attention prompt keeps the row", obs: captureProofBackend{captured: true, alive: true, hasPrompt: true, content: "No, and tell Claude what to do differently"},
			want: session.LiveRunning},
		{name: "new output stays Running", obs: captureProofBackend{captured: true, alive: true, updated: true, content: "working"},
			want: session.LiveRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			results := map[bool]session.Liveness{}
			for _, proved := range []bool{false, true} {
				manager, repoID, repoPath := newStatusTestManager(t)
				backend := tc.obs
				backend.FakeBackend = session.NewFakeBackend()
				backend.proved = proved
				backend.aliveCalls = &atomic.Int32{}
				inst := registerStarted(t, manager, repoID, repoPath, "proof", backend, true, session.Running)

				manager.refreshInstanceStatus(repoID, inst)

				results[proved] = inst.GetLiveness()
				wantCalls := int32(0)
				if !proved && tc.wantProbeWithoutProof {
					wantCalls = 1
				}
				require.Equal(t, wantCalls, backend.aliveCalls.Load(), "proved=%v: has-session probes", proved)
			}
			require.Equal(t, tc.want, results[false], "the unproven poll")
			require.Equal(t, results[false], results[true], "a proved capture must land the same state on the same tick")
		})
	}
}

// A capture that failed — the shape a vanished session produces — proves
// nothing, even from a backend that would otherwise vouch: the probe runs and
// marks the row Lost on this tick, as before.
func TestIdlePollStillProbesAFailedCapture(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	calls := &atomic.Int32{}
	backend := captureProofBackend{FakeBackend: session.NewFakeBackend(), proved: true, aliveCalls: calls}
	inst := registerStarted(t, manager, repoID, repoPath, "vanished", backend, true, session.Running)

	manager.refreshInstanceStatus(repoID, inst)

	require.Equal(t, int32(1), calls.Load(), "a failed capture must be followed by the has-session probe")
	require.Equal(t, session.LiveLost, inst.GetLiveness(), "a vanished session is Lost on the tick that sees it")
}
