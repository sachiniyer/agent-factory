package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failedRemoteRestore is the shape a failed off-box restore leaves behind
// (#8561): started, bound to a remote agent-server, Lost, and an empty roster
// that only a provisioning Launch used to seed.
func failedRemoteRestore(op InFlightOp) *Instance {
	inst := &Instance{Title: "t", started: true, agentSrv: &remoteAgentServer{}}
	inst.liveness = LiveLost
	inst.inFlightOp = op
	inst.reportedConversation = AgentConversationData{Agent: "codex", ID: "conv-1"}
	return inst
}

func requireAgentSeeded(t *testing.T, inst *Instance) {
	t.Helper()
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	require.True(t, inst.agentTabReadyLocked(), "a live remote session must hold its agent tab in slot 0, or every tab admission refuses forever")
	require.Len(t, inst.Tabs, 1)
	assert.Equal(t, "conv-1", inst.Tabs[0].Conversation.ID, "the seeded tab carries the recorded resume handle")
}

// An in-place relaunch proves the runtime up without re-running Launch.
func TestRelaunchInPlaceSeedsTheRemoteAgentTab(t *testing.T) {
	inst := failedRemoteRestore(OpRestoring)
	require.NoError(t, decideRecovery(inst,
		func(*Instance) error { return nil },
		func(*Instance) error { t.Fatal("a successful relaunch must not re-provision"); return nil }))
	requireAgentSeeded(t, inst)
}

// The daemon's probe-alive heal (lost-restore loop and manual restore) clears
// Lost with an observation, again without Launch.
func TestProbeAliveHealSeedsTheRemoteAgentTab(t *testing.T) {
	inst := failedRemoteRestore(OpNone)
	require.NoError(t, inst.Transition(ObserveLiveness(LiveRunning)))
	requireAgentSeeded(t, inst)
}

// Only a started remote row going live is seeded: a local row's roster is the
// local backend's, and a not-yet-started row is still Launch's to seed.
func TestLiveEdgeLeavesOtherRostersAlone(t *testing.T) {
	local := failedRemoteRestore(OpNone)
	local.agentSrv = nil
	require.NoError(t, local.Transition(ObserveLiveness(LiveRunning)))
	assert.Empty(t, local.Tabs)

	unstarted := failedRemoteRestore(OpNone)
	unstarted.started = false
	require.NoError(t, unstarted.Transition(ObserveLiveness(LiveRunning)))
	assert.Empty(t, unstarted.Tabs)

	lost := failedRemoteRestore(OpNone)
	lost.liveness = LiveReady
	require.NoError(t, lost.Transition(ObserveLiveness(LiveLost)))
	assert.Empty(t, lost.Tabs, "a Lost observation is not a live edge")
}
