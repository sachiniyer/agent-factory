package daemon

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// relaunchStoppedID is the conversation the agent a relaunch stops was running:
// its rollout lands in the store while the relaunch is under way. A valid UUID,
// distinct from adoptedFreshID (the replacement's) and adoptedRecordedID.
const relaunchStoppedID = "01a1cc99-99b0-7099-9909-0dec0dec0dea"

// relaunchStub plays the in-sandbox relaunch (relaunchLocalAgentReporting) in
// the order it runs: refuse before or at the stop, or stop the agent, retire
// its generation once the stop is confirmed (as stopThenRespawn does), plan,
// respawn and advance the generation again for the replacement.
type relaunchStub struct {
	session.AgentServer
	inst    *session.Instance
	refuse  error
	carried bool
	// afterStop runs between the confirmed stop and the respawn; respawn
	// plays the replacement coming up.
	afterStop, respawn func()
}

func (s *relaunchStub) RelaunchReporting() (*session.RelaunchConversationReport, error) {
	if s.refuse != nil {
		return nil, s.refuse
	}
	s.inst.MarkAgentRuntimeReplacedForTest(true) // the retire after the confirmed stop
	if s.afterStop != nil {
		s.afterStop()
	}
	if s.carried {
		conv := session.AgentConversationData{Agent: tmux.ProgramCodex, ID: adoptedRecordedID}
		s.inst.SetAgentConversation(conv)
		s.inst.MarkAgentRuntimeReplacedForTest(true)
		return &session.RelaunchConversationReport{Carried: true, Conversation: conv}, nil
	}
	if s.respawn != nil {
		s.respawn()
	}
	s.inst.MarkAgentRuntimeReplacedForTest(true)
	return &session.RelaunchConversationReport{CarryFailure: "the store does not hold it"}, nil
}

// relaunchCaptureFixture is an in-sandbox Codex server whose launch came up on
// no recorded conversation, so the launch's capture is still running when the
// relaunch arrives.
func relaunchCaptureFixture(t *testing.T) (hs *headlessServer, stub *relaunchStub, rollout func(id string) string) {
	t.Helper()
	shrinkAgentServerCaptureForTest(t)
	hs, codexHome, workDir := adoptedCodexFixture(t)
	hs.captureStop = make(chan struct{})
	t.Cleanup(hs.stopConversationCaptures)
	stub = &relaunchStub{inst: hs.inst}
	hs.as = stub
	rollout = func(id string) string {
		name := "rollout-2026-11-11T13-49-03-" + id + ".jsonl"
		writeDaemonCodexRolloutFileWithCwd(t, codexHome, name, workDir)
		return filepath.Join(configAgentCodexDayDir(codexHome, time.Now()), name)
	}
	snap, codex := hs.beginCodexCapture()
	require.True(t, codex)
	hs.captureCodexConversation(snap) // the launch's capture
	return hs, stub, rollout
}

// holdOnly makes the runtime hold exactly one rollout open, as the replacement
// Codex holds only the conversation it started.
func holdOnly(path string) func() (map[string]struct{}, error) {
	return func() (map[string]struct{}, error) { return map[string]struct{}{path: {}}, nil }
}

// A relaunch whose respawn starts a fresh Codex conversation must record the
// replacement's id, even when the stopped agent's rollout lands mid-relaunch
// while the launch's capture is still polling. Once the relaunch has stopped
// the old agent nothing that capture finds may be recorded, and the relaunch
// arms its own capture for the replacement (#8581).
func TestCodexRelaunchRecordsTheReplacementNotTheStoppedConversation(t *testing.T) {
	hs, stub, rollout := relaunchCaptureFixture(t)
	stub.afterStop = func() {
		rollout(relaunchStoppedID)
		// Give the launch's capture several polls at the stopped rollout.
		time.Sleep(4 * agentServerCaptureRearm)
	}
	stub.respawn = func() {
		hs.inst.SetCodexRuntimeHeldOverrideForTest(holdOnly(rollout(adoptedFreshID)))
	}

	var resp agentRelaunchResponse
	require.NoError(t, hs.Relaunch(struct{}{}, &resp))
	require.True(t, resp.OK)
	require.NotEqual(t, relaunchStoppedID, hs.inst.AgentConversation().ID,
		"the launch's capture recorded the stopped agent's conversation after the relaunch stopped it")
	require.Eventually(t, func() bool {
		return hs.inst.AgentConversation().ID == adoptedFreshID
	}, 5*time.Second, 10*time.Millisecond,
		"the relaunch must capture and record the replacement's fresh Codex conversation")
}

// A relaunch refused before or at the stop leaves the live agent and its
// capture alone: the launch's capture still records that agent's conversation.
func TestRefusedCodexRelaunchLeavesTheLaunchCaptureRunning(t *testing.T) {
	hs, stub, rollout := relaunchCaptureFixture(t)
	stub.refuse = errors.New("relaunch: cannot tell whether the agent is running")

	var resp agentRelaunchResponse
	require.Error(t, hs.Relaunch(struct{}{}, &resp))
	require.False(t, resp.OK)
	rollout(relaunchStoppedID)
	require.Eventually(t, func() bool {
		return hs.inst.AgentConversation().ID == relaunchStoppedID
	}, 5*time.Second, 10*time.Millisecond,
		"the running agent's capture must still complete after a refused relaunch")
}

// A relaunch that resumed the recorded conversation arms no capture, so a
// rollout in the store never replaces the id the row already names.
func TestCodexRelaunchThatCarriedArmsNoCapture(t *testing.T) {
	hs, stub, rollout := relaunchCaptureFixture(t)
	stub.carried = true
	var resp agentRelaunchResponse
	require.NoError(t, hs.Relaunch(struct{}{}, &resp))
	require.True(t, resp.OK)
	rollout(adoptedFreshID)
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		require.Equal(t, adoptedRecordedID, hs.inst.AgentConversation().ID)
		time.Sleep(25 * time.Millisecond)
	}
}
