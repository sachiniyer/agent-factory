package session

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lostUnderRestoreFence puts a crashed hook row in the shape restore's Lost arm
// holds it in (#8672): marked Lost, with the OpRestoring fence that arm raised.
func lostUnderRestoreFence(inst *Instance) {
	inst.mu.Lock()
	inst.liveness = LiveLost
	inst.inFlightOp = OpRestoring
	inst.mu.Unlock()
}

func (h *crashedHost) count(sub string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, s := range h.scripts {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

// The fence the Lost arm raised is the one door: passed as held it lets the
// restart through, and the same row without it is refused, starting nothing.
func TestRestartDeadAgentServerPassesOnlyTheFenceItsCallerHolds(t *testing.T) {
	shrinkHostWakeWait(t)

	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst, h := crashedHookHost(t, fx)
	lostUnderRestoreFence(inst)
	_, err := inst.RestartDeadAgentServer(t.Context(), func(*Instance) error { return nil }, OpNone)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "another operation is using the session's transport")
	assert.Zero(t, h.count("echo relaunched"), "a fence the caller does not hold is never passed")

	fx = newPauseFixture(t, "exit 0", "exit 0")
	inst, h = crashedHookHost(t, fx)
	lostUnderRestoreFence(inst)
	outcome, err := inst.RestartDeadAgentServer(t.Context(), func(*Instance) error { return nil }, OpRestoring)
	require.NoError(t, err)
	assert.Equal(t, RecoveryAgentRelaunched, outcome)
	assert.Equal(t, 1, h.count("echo relaunched"), "the proven-dead server is restarted in place")
	assert.False(t, fx.ran(t, "delete-ran.log"), "nothing is ever replaced")
}

// resume_cmd and the ssh proof take time, and the row can change hands meanwhile.
// A kill or an archive that supersedes the restore's fence before the rebuild,
// or between the proof and the spawn, starts nothing.
func TestRestartDeadAgentServerStartsNothingOnceTheFenceChangesHands(t *testing.T) {
	for _, tc := range []struct {
		name string
		// atProbe is which identity probe the row changes hands during: the
		// first is restore's own proof, the second the restart's, just before
		// it would spawn.
		atProbe int
		take    func(*Instance)
	}{
		{"killed before the rebuild", 1, func(i *Instance) { i.userKilled = true }},
		{"archived before the rebuild", 1, func(i *Instance) { i.inFlightOp = OpArchiving }},
		{"killed before the spawn", 2, func(i *Instance) { i.userKilled = true }},
		{"archived before the spawn", 2, func(i *Instance) { i.inFlightOp = OpArchiving }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shrinkHostWakeWait(t)
			fx := newPauseFixture(t, "exit 0", "exit 0")
			inst, h := crashedHookHost(t, fx)
			lostUnderRestoreFence(inst)
			p := inst.backend.(*HookBackend).sandbox
			run, probes := p.runCommandFn, 0
			p.runCommandFn = func(d time.Duration, script string, in io.Reader, quiet bool) ([]byte, error) {
				if strings.Contains(script, "matches_session") {
					if probes++; probes == tc.atProbe {
						inst.mu.Lock()
						tc.take(inst)
						inst.mu.Unlock()
					}
				}
				return run(d, script, in, quiet)
			}

			_, err := inst.RestartDeadAgentServer(t.Context(), func(*Instance) error { return nil }, OpRestoring)

			require.Error(t, err)
			assert.GreaterOrEqual(t, probes, tc.atProbe, "fixture: the row changed hands")
			assert.Zero(t, h.count("echo relaunched"), "nothing is started for a row another operation took")
			assert.False(t, fx.ran(t, "delete-ran.log"))
		})
	}
}

// A restart that spawned but whose rebind failed (the server refused the
// adoption) leaves exactly one agent-server, recorded with the adoption it owes,
// so the retry re-dials and adopts it instead of starting a second.
func TestRestartWhoseRebindFailedLeavesOneRecordedServerTheNextRestoreRedials(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst, h := crashedHookHost(t, fx)
	lostUnderRestoreFence(inst)
	h.failRoute = "provision"
	p := inst.backend.(*HookBackend).sandbox
	var persisted []InstanceData
	persist := func(i *Instance) error { persisted = append(persisted, i.ToInstanceData()); return nil }

	_, err := inst.RestartDeadAgentServer(t.Context(), persist, OpRestoring)
	require.Error(t, err)
	assert.Equal(t, 1, h.count("echo relaunched"))
	assert.Equal(t, "4343", p.remotePID, "the spawned server is the one the row names")
	assert.True(t, p.adoptPending, "with the adoption it still owes")
	require.NotEmpty(t, persisted, "and both are written durably")
	assert.True(t, inst.PausedSnapshot() != nil && inst.PausedSnapshot().ReconnectOwed, "the reconnect sweep owns a retry")

	// The restore ends and lowers its fence. The paused row's retry is the
	// reconnect sweep's (a restore refuses a paused row), and it must find the
	// recorded server rather than prove anything dead again.
	inst.mu.Lock()
	inst.inFlightOp = OpNone
	inst.mu.Unlock()
	h.mu.Lock()
	h.failRoute = ""
	h.mu.Unlock()
	require.NoError(t, inst.EnsureRemoteAwake(t.Context(), persist))
	assert.Equal(t, 1, h.count("echo relaunched"), "the recorded server is re-dialed, never joined by a second")
	assert.False(t, p.adoptPending, "and its owed adoption is completed")
	assert.False(t, inst.IsPaused())
}

// A daemon that stops during the rebind reloads the row from the marker written
// before it. That marker already owes the reconnect, so owePausedReconnect
// re-arms the sweep from disk; a landed rebind clears it with the marker.
func TestRebuildMarkerOwesTheReconnectBeforeTheRebindRuns(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst, _ := crashedHookHost(t, fx)
	lostUnderRestoreFence(inst)
	var persisted []InstanceData
	persist := func(i *Instance) error { persisted = append(persisted, i.ToInstanceData()); return nil }

	_, err := inst.RestartDeadAgentServer(t.Context(), persist, OpRestoring)
	require.NoError(t, err)

	require.NotEmpty(t, persisted)
	payload, err := json.Marshal(persisted[0].ForStorage())
	require.NoError(t, err)
	var reloaded InstanceData
	require.NoError(t, json.Unmarshal(payload, &reloaded))
	require.NotNil(t, reloaded.Paused, "the first write is the marker, before the rebind")
	assert.True(t, reloaded.Paused.ReconnectOwed, "a daemon stopped mid-rebind reloads a row the sweep retries")

	assert.Nil(t, persisted[len(persisted)-1].Paused, "the landed rebind clears the marker, and the flag with it")
	assert.False(t, inst.IsPaused())
}
