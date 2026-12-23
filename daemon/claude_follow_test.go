package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

const (
	claudeFollowOldID = "92fab16e-1111-4111-8111-111111111111"
	claudeFollowNewID = "995ea19a-2222-4222-8222-222222222222"
)

// claudeFollowFixture is a tracked Claude row whose agent tab is recorded on
// claudeFollowOldID and whose pane generation reads "gen-1".
func claudeFollowFixture(t *testing.T) (*Manager, *session.Instance, string) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	t.Cleanup(session.SetClaudeHookPaneGenerationForTest("gen-1"))
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)
	manager, err := newManagerWithOptions(config.DefaultConfig(), managerOptions{})
	require.NoError(t, err)
	t.Cleanup(manager.stopAndWaitBackgroundMutationsForShutdown)
	inst, err := session.NewInstance(session.InstanceOptions{Title: "claude-worker", Path: repoPath, Program: tmux.ProgramClaude})
	require.NoError(t, err)
	inst.SetTmuxSession(tmux.NewTmuxSession("claude-worker", tmux.ProgramClaude))
	inst.SetStartedForTest(true)
	inst.SetAgentConversation(session.AgentConversationData{Agent: tmux.ProgramClaude, ID: claudeFollowOldID, CaptureKind: session.ConversationCaptureInjected})
	manager.mu.Lock()
	manager.instances[daemonInstanceKey(repo.ID, inst.Title)] = inst
	manager.mu.Unlock()
	require.NoError(t, appendInstanceData(repo.ID, inst.ToInstanceData()))
	return manager, inst, repo.ID
}

func claudeFollowReq(inst *session.Instance) FollowClaudeConversationRequest {
	return FollowClaudeConversationRequest{
		ID: inst.ID, TmuxName: inst.TabTmuxName(0), Generation: "gen-1",
		ConversationID: claudeFollowNewID, Source: "clear", StartedAt: time.Now(),
	}
}

// #8670: a /clear in the agent tab moves the record, and the move is saved.
func TestFollowClaudeConversationRecordsAndPersistsTheReport(t *testing.T) {
	manager, inst, repoID := claudeFollowFixture(t)
	var resp FollowClaudeConversationResponse
	require.NoError(t, manager.followClaudeConversation(claudeFollowReq(inst), &resp))
	require.True(t, resp.Recorded, "%+v", resp)
	require.Equal(t, claudeFollowNewID, inst.AgentConversation().ID)
	require.Equal(t, session.ConversationCaptureClaudeHook, inst.AgentConversation().CaptureKind)
	require.Equal(t, claudeFollowNewID, persistedConversationID(t, repoID))
}

// A report while a restore owns the record asks for a retry, and the record
// stays until the retry after it settles.
func TestFollowClaudeConversationAsksForARetryWhileARestoreIsInFlight(t *testing.T) {
	manager, inst, repoID := claudeFollowFixture(t)
	inst.SetInFlightOpForTest(session.OpRestoring)
	var resp FollowClaudeConversationResponse
	require.NoError(t, manager.followClaudeConversation(claudeFollowReq(inst), &resp))
	require.True(t, resp.Retry, "%+v", resp)
	require.Equal(t, claudeFollowOldID, persistedConversationID(t, repoID))

	inst.SetInFlightOpForTest(session.OpNone)
	require.NoError(t, manager.followClaudeConversation(claudeFollowReq(inst), &resp))
	require.True(t, resp.Recorded, "%+v", resp)
	require.Equal(t, claudeFollowNewID, persistedConversationID(t, repoID))
}

// A sandbox credential reports only for its own bound session.
func TestFollowClaudeConversationRefusesASandboxReportForAnotherSession(t *testing.T) {
	manager, inst, _ := claudeFollowFixture(t)
	cs := &controlServer{manager: manager}
	ctx := withSandboxOwner(context.Background(), "some-other-session")
	var resp FollowClaudeConversationResponse
	err := cs.followClaudeConversationScoped(ctx, claudeFollowReq(inst), &resp)
	require.ErrorContains(t, err, "only for its own session")
	require.Equal(t, claudeFollowOldID, inst.AgentConversation().ID)
}

// The local hook's whole path: the client call over the real control socket
// reaches the socket method and changes the record. A handler or HTTP-route
// test alone passed while the socket answered "method missing", which the
// client reads as an older daemon and settles in silence.
func TestFollowClaudeConversationOverTheControlSocket(t *testing.T) {
	manager, inst, repoID := claudeFollowFixture(t)
	manager.finishInstanceRestore()
	closeServer, err := startControlServer(manager, nil, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closeServer() })

	resp, err := FollowClaudeConversation(claudeFollowReq(inst))
	require.NoError(t, err)
	require.True(t, resp.Recorded, "%+v", resp)
	require.Equal(t, claudeFollowNewID, inst.AgentConversation().ID)
	require.Equal(t, claudeFollowNewID, persistedConversationID(t, repoID))
}
