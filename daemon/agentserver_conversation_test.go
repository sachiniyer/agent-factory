package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// shrinkAgentServerCaptureForTest shortens the in-sandbox capture's three
// clocks so a re-ask cycle runs inside an Eventually window.
func shrinkAgentServerCaptureForTest(t *testing.T) {
	t.Helper()
	oldFirst, oldRearm, oldRetry := agentServerCaptureTimeout, agentServerCaptureRearm, agentServerCaptureRetryTimeout
	agentServerCaptureTimeout = 100 * time.Millisecond
	agentServerCaptureRearm = 50 * time.Millisecond
	agentServerCaptureRetryTimeout = 100 * time.Millisecond
	t.Cleanup(func() {
		agentServerCaptureTimeout, agentServerCaptureRearm, agentServerCaptureRetryTimeout = oldFirst, oldRearm, oldRetry
	})
}

// captureTestServer is an in-sandbox agent-server over inst whose capture
// loops end with the test.
func captureTestServer(t *testing.T, inst *session.Instance) *headlessServer {
	t.Helper()
	hs := &headlessServer{inst: inst, captureStop: make(chan struct{})}
	t.Cleanup(hs.stopConversationCaptures)
	return hs
}

// #8341: codex writes the rollout that names its conversation only when the
// first prompt lands, so a remote session created without one — or prompted
// after the in-sandbox capture's first window — minted it after a one-shot
// capture had given up, and its id was never recorded: an archived remote
// codex session restored onto a fresh conversation. The capture now re-asks
// until it records one.
func TestAgentServerCaptureRecordsARolloutMintedAfterItsFirstWindow(t *testing.T) {
	shrinkConversationCaptureForTest(t)
	shrinkAgentServerCaptureForTest(t)
	_, inst, _, _, codexHome := codexLoopTestInstance(t)
	hs := captureTestServer(t, inst)

	hs.captureCodexConversation(session.BeginConversationCapture())
	// Well past the first window and several re-asks: nothing to find yet.
	time.Sleep(5 * agentServerCaptureTimeout)
	require.False(t, inst.AgentConversation().HasID(), "no prompt, no rollout, no id")

	// The first prompt lands minutes later; codex mints its rollout.
	writeDaemonCodexRolloutFile(t, codexHome,
		"rollout-2026-12-11T10-17-35-019f386f-7206-7fc2-803b-f7045e07a242.jsonl")
	require.Eventually(t, func() bool {
		return inst.AgentConversation().ID == "019f386f-7206-7fc2-803b-f7045e07a242"
	}, 5*time.Second, 10*time.Millisecond, "a rollout minted after the first window must still be recorded")
}

// The capture ends when its server stops, so a shut-down agent-server leaves
// no loop behind to record into the instance it served.
func TestAgentServerCaptureEndsWhenTheServerStops(t *testing.T) {
	shrinkConversationCaptureForTest(t)
	shrinkAgentServerCaptureForTest(t)
	_, inst, _, _, codexHome := codexLoopTestInstance(t)
	hs := captureTestServer(t, inst)

	hs.captureCodexConversation(session.BeginConversationCapture())
	time.Sleep(3 * agentServerCaptureTimeout)
	hs.stopConversationCaptures()
	hs.stopConversationCaptures() // idempotent
	time.Sleep(3 * agentServerCaptureTimeout)

	writeDaemonCodexRolloutFile(t, codexHome,
		"rollout-2026-12-11T10-17-35-019f386f-7206-7fc2-803b-f7045e07a243.jsonl")
	time.Sleep(10 * agentServerCaptureRearm)
	require.False(t, inst.AgentConversation().HasID(), "a stopped capture records nothing")
}

// A remote row's conversation is captured in its sandbox and reported through
// Snapshot; the daemon has no store or process to read for it. Its own loop
// is not armed — at create, or by the deferred pass — so it neither asks
// every ten seconds nor warns that af has no launch record of an agent that
// was never launched on this host (the conversation_capture.go:161 line
// #8341 quoted).
func TestDaemonArmsNoCaptureLoopForARemoteRow(t *testing.T) {
	shrinkConversationCaptureForTest(t)
	manager, inst, repoID, key, _ := codexLoopTestInstance(t)
	inst.SetBackend(remoteTypeBackend{session.NewFakeBackend()})
	warnings := captureWarnings(t)

	manager.captureAgentConversationAsync(repoID, key, inst, session.BeginConversationCapture())
	_, armed := armedConversationToken(t, manager, inst)
	require.False(t, armed, "a remote row arms no daemon capture at create")
	require.Zero(t, pendingConversationCaptureCount(manager, inst))

	manager.ArmConversationCaptures()
	_, armed = armedConversationToken(t, manager, inst)
	require.False(t, armed, "nor in the deferred pass")

	time.Sleep(5 * conversationCaptureRearmInterval)
	require.NotContains(t, warnings.String(), "keeps failing")
	require.False(t, strings.Contains(warnings.String(), "set-conversation"), "no repair is named that the host refuses off-host")
}
