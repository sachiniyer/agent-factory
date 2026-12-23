package session

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A confirmed outage owes report_to one mail when it is confirmed and one when
// it ends, and the mark survives a daemon restart so neither repeats (#8672).
func TestConfirmedOutageOwesOneNoticeEachWayAcrossARestart(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	inst, err := NewInstance(InstanceOptions{Title: "silent", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.SetStartedForTest(true)
	require.NoError(t, inst.Transition(ObserveLiveness(LiveLost)))

	inst.ConfirmUnreachable()
	require.Nil(t, inst.TakeOutageNotice(), "there is nothing to confirm without an outage")

	inst.SetUnreachable(errors.New("connection reset by peer"))
	inst.ConfirmUnreachable()
	down := inst.TakeOutageNotice()
	require.NotNil(t, down)
	assert.False(t, down.Ended)
	assert.Equal(t, "connection reset by peer", down.Error)
	assert.Equal(t, inst.UnreachableSnapshot().Since, down.Since)
	require.Nil(t, inst.TakeOutageNotice(), "a notice is taken once")

	inst.ConfirmUnreachable()
	require.Nil(t, inst.TakeOutageNotice(), "a later confirmation of the same outage owes nothing")

	// The daemon restarts: the flag is scrubbed, the mark is not.
	data := inst.ToInstanceData()
	require.False(t, data.UnreachableConfirmedAt.IsZero())
	stored := data.ForStorage()
	require.Nil(t, stored.Unreachable)
	require.Equal(t, data.UnreachableConfirmedAt, stored.UnreachableConfirmedAt)
	stored.Worktree = GitWorktreeData{RepoPath: stored.Path, WorktreePath: stored.Path, SessionName: stored.Title, ExternalWorktree: true}
	payload, err := json.Marshal(stored)
	require.NoError(t, err)
	var decoded InstanceData
	require.NoError(t, json.Unmarshal(payload, &decoded))
	reloaded, err := FromInstanceData(decoded)
	require.NoError(t, err)

	reloaded.SetUnreachable(errors.New("connection reset by peer"))
	reloaded.ConfirmUnreachable()
	require.Nil(t, reloaded.TakeOutageNotice(), "a restarted daemon does not mail the same outage again")

	gen := reloaded.agentObservationTarget().runtime.generation
	require.True(t, reloaded.ClearUnreachableAtObservation(gen))
	up := reloaded.TakeOutageNotice()
	require.NotNil(t, up, "the answer that ends a confirmed outage is owed")
	assert.True(t, up.Ended)
	assert.True(t, up.ConfirmedAt.Equal(data.UnreachableConfirmedAt))
	assert.True(t, reloaded.ToInstanceData().UnreachableConfirmedAt.IsZero())

	reloaded.ClearUnreachableAtObservation(gen)
	require.Nil(t, reloaded.TakeOutageNotice(), "an outage ends once")
}

func TestOutageThatEndsBeforeItsNoticeIsMailedOwesNothing(t *testing.T) {
	inst, err := NewInstance(InstanceOptions{Title: "blip", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.SetUnreachable(errors.New("down"))
	inst.ConfirmUnreachable()

	require.True(t, inst.ClearUnreachableAtObservation(inst.agentObservationTarget().runtime.generation))
	require.Nil(t, inst.TakeOutageNotice())
}

func TestOnlyAnAnsweredProbeEndsAConfirmedOutage(t *testing.T) {
	inst, err := NewInstance(InstanceOptions{Title: "attached", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.SetUnreachable(errors.New("down"))
	inst.ConfirmUnreachable()
	require.NotNil(t, inst.TakeOutageNotice())

	// A skipped tick (an attach, an op in flight) drops the flag, but it is no
	// answer: the outage is still the confirmed one.
	require.True(t, inst.ClearUnreachable())
	inst.SetUnreachable(errors.New("down"))
	inst.ConfirmUnreachable()
	require.Nil(t, inst.TakeOutageNotice())
	require.False(t, inst.ToInstanceData().UnreachableConfirmedAt.IsZero())
}

// identityProbeAnswers is a provision_cmd host that answers ssh, and answers the
// agent-server identity probe with mark.
func identityProbeAnswers(sp *sandboxProvisioner, mark string, probes *atomic.Int32) {
	sp.runCommandFn = func(_ time.Duration, script string, _ io.Reader, _ bool) ([]byte, error) {
		if strings.Contains(script, "matches_session") {
			probes.Add(1)
			return []byte(mark + "\n"), nil
		}
		return nil, nil
	}
}

// The incident in #8672: the sandbox's agent-server died with the unit it ran
// in, ssh came back, and restore refused. Without proof the restore still
// refuses, and touches nothing.
func TestRestartDeadAgentServerRefusesWithoutProofAndTouchesNothing(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst, sp := wokenProvisionInstance(t, fx)
	var probes atomic.Int32
	identityProbeAnswers(sp, agentServerAliveMark, &probes)
	inst.mu.RLock()
	before := inst.remoteClient
	inst.mu.RUnlock()

	err := inst.RestartDeadAgentServer(t.Context(), func(*Instance) error {
		t.Error("a refusal persists nothing")
		return nil
	})

	require.ErrorIs(t, err, errAgentServerNotRestartable)
	assert.Contains(t, err.Error(), "still running but did not answer")
	assert.Equal(t, 1, fx.runCount(t, "resume-ran.log"), "resume_cmd runs first, as for any unexplained outage")
	assert.Equal(t, int32(1), probes.Load())
	assert.False(t, inst.IsPaused())
	assert.False(t, inst.IsResuming())
	assert.False(t, sp.paused, "the transport was not cut")
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	assert.Same(t, before, inst.remoteClient)
	assert.False(t, fx.ran(t, "delete-ran.log"), "nothing is ever replaced")
}

func TestRestartDeadAgentServerRebuildsInPlaceOnceTheHostProvesItGone(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst, sp := wokenProvisionInstance(t, fx)
	var probes atomic.Int32
	identityProbeAnswers(sp, agentServerProvedDead, &probes)
	inst.SetUnreachable(errors.New("connection reset by peer"))
	inst.mu.RLock()
	before := inst.remoteClient
	inst.mu.RUnlock()
	var markers []bool
	persist := func(i *Instance) error { markers = append(markers, i.ToInstanceData().Paused != nil); return nil }

	require.NoError(t, inst.RestartDeadAgentServer(t.Context(), persist))

	assert.Positive(t, probes.Load(), "the restart is licensed by the host's proof")
	require.NotEmpty(t, markers)
	assert.True(t, markers[0], "the marker is durable before the client is dropped")
	assert.False(t, inst.IsPaused())
	assert.Nil(t, inst.UnreachableSnapshot())
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	assert.NotNil(t, inst.remoteClient)
	assert.NotSame(t, before, inst.remoteClient)
	assert.False(t, fx.ran(t, "delete-ran.log"), "nothing is ever replaced")
}

func TestRestartDeadAgentServerNeedsATransportOfAfsOwn(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst := fx.launchStyleInstance(t, sleepingServer(t, func() bool { return false }))

	err := inst.RestartDeadAgentServer(t.Context(), nil)

	require.ErrorIs(t, err, errAgentServerNotRestartable)
	assert.False(t, fx.ran(t, "resume-ran.log"))
}
