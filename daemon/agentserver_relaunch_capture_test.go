package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// relaunchStub plays the in-sandbox relaunch's respawn: it mints the rollout a
// fresh Codex conversation writes, or records the resumed id when it carried.
type relaunchStub struct {
	session.AgentServer
	inst    *session.Instance
	carried bool
	mint    func()
}

func (s *relaunchStub) RelaunchReporting() (*session.RelaunchConversationReport, error) {
	s.mint()
	if s.carried {
		conv := session.AgentConversationData{Agent: tmux.ProgramCodex, ID: adoptedRecordedID}
		s.inst.SetAgentConversation(conv)
		return &session.RelaunchConversationReport{Carried: true, Conversation: conv}, nil
	}
	return &session.RelaunchConversationReport{CarryFailure: "the store does not hold it"}, nil
}

func relaunchCodexFixture(t *testing.T, carried bool) *headlessServer {
	t.Helper()
	hs, codexHome, workDir := adoptedCodexFixture(t)
	hs.as = &relaunchStub{inst: hs.inst, carried: carried, mint: func() {
		writeDaemonCodexRolloutFileWithCwd(t, codexHome,
			"rollout-2026-11-11T13-49-03-"+adoptedFreshID+".jsonl", workDir)
	}}
	return hs
}

// A sandbox relaunch whose respawn starts a fresh Codex conversation must
// record that conversation's id, exactly as a launch that fresh-starts does:
// the in-sandbox server is the only process that can name it (#8581). Before
// the fix the relaunch route armed no capture and the id was never recorded.
func TestCodexRelaunchCapturesTheFreshConversationID(t *testing.T) {
	hs := relaunchCodexFixture(t, false)
	var resp agentRelaunchResponse
	require.NoError(t, hs.Relaunch(struct{}{}, &resp))
	require.True(t, resp.OK)
	require.Eventually(t, func() bool {
		return hs.inst.AgentConversation().ID == adoptedFreshID
	}, 5*time.Second, 10*time.Millisecond,
		"the relaunch must capture and record the fresh Codex conversation id")
}

// A relaunch that resumed the recorded conversation arms no capture, so a
// rollout in the store never replaces the id the row already names.
func TestCodexRelaunchThatCarriedArmsNoCapture(t *testing.T) {
	hs := relaunchCodexFixture(t, true)
	var resp agentRelaunchResponse
	require.NoError(t, hs.Relaunch(struct{}{}, &resp))
	require.True(t, resp.OK)
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		require.Equal(t, adoptedRecordedID, hs.inst.AgentConversation().ID)
		time.Sleep(25 * time.Millisecond)
	}
}
