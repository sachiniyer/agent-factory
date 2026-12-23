package api

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// stubClaudeSessionStart replaces the hook command's lookups and transport,
// and records each report it sends.
func stubClaudeSessionStart(t *testing.T, answer func(n int) (daemon.FollowClaudeConversationResponse, error)) *[]daemon.FollowClaudeConversationRequest {
	t.Helper()
	t.Setenv(tmux.EnvMarkerGeneration, "gen-1")
	var sent []daemon.FollowClaudeConversationRequest
	prevTmux, prevSelf, prevVia, prevSleep := currentTmuxName, claudeSessionStartSelf, followClaudeConversationVia, claudeSessionStartSleep
	currentTmuxName = func() (string, error) { return "af_agent", nil }
	claudeSessionStartSelf = func() (*session.InstanceData, error) { return &session.InstanceData{ID: "sess-1"}, nil }
	followClaudeConversationVia = func(req daemon.FollowClaudeConversationRequest) (daemon.FollowClaudeConversationResponse, error) {
		sent = append(sent, req)
		return answer(len(sent))
	}
	claudeSessionStartSleep = func(time.Duration) {}
	t.Cleanup(func() {
		currentTmuxName, claudeSessionStartSelf, followClaudeConversationVia, claudeSessionStartSleep = prevTmux, prevSelf, prevVia, prevSleep
	})
	return &sent
}

const hookInput = `{"session_id":"995ea19a-2222-4222-8222-222222222222","transcript_path":"/x.jsonl","cwd":"/w","hook_event_name":"SessionStart","source":"clear"}`

func TestClaudeSessionStartReportsThePanesConversation(t *testing.T) {
	sent := stubClaudeSessionStart(t, func(int) (daemon.FollowClaudeConversationResponse, error) {
		return daemon.FollowClaudeConversationResponse{Recorded: true}, nil
	})
	started := time.Now()
	reportClaudeSessionStart(strings.NewReader(hookInput), started)
	require.Len(t, *sent, 1)
	require.Equal(t, daemon.FollowClaudeConversationRequest{
		ID: "sess-1", TmuxName: "af_agent", Generation: "gen-1",
		ConversationID: "995ea19a-2222-4222-8222-222222222222", Source: "clear", StartedAt: started,
	}, (*sent)[0])
}

func TestClaudeSessionStartIgnoresASubagentAndAnythingOutsideAnAgentPane(t *testing.T) {
	sent := stubClaudeSessionStart(t, func(int) (daemon.FollowClaudeConversationResponse, error) {
		return daemon.FollowClaudeConversationResponse{}, nil
	})
	reportClaudeSessionStart(strings.NewReader(`{"session_id":"x","hook_event_name":"SessionStart","source":"startup","agent_id":"a1"}`), time.Now())
	reportClaudeSessionStart(strings.NewReader(`{"session_id":"x","hook_event_name":"Stop"}`), time.Now())
	reportClaudeSessionStart(strings.NewReader(`not json`), time.Now())
	t.Setenv(tmux.EnvMarkerGeneration, "")
	reportClaudeSessionStart(strings.NewReader(hookInput), time.Now())
	require.Empty(t, *sent)
}

// A busy daemon (an operation owns the record) asks for a retry, and the hook
// reports again until it is answered.
func TestClaudeSessionStartRetriesWhileTheDaemonIsBusy(t *testing.T) {
	sent := stubClaudeSessionStart(t, func(n int) (daemon.FollowClaudeConversationResponse, error) {
		if n < 3 {
			return daemon.FollowClaudeConversationResponse{Retry: true, Reason: "an operation (restore) is in flight"}, nil
		}
		return daemon.FollowClaudeConversationResponse{Recorded: true}, nil
	})
	reportClaudeSessionStart(strings.NewReader(hookInput), time.Now())
	require.Len(t, *sent, 3)
}

func TestClaudeSessionStartStopsAtADaemonWithoutTheRoute(t *testing.T) {
	sent := stubClaudeSessionStart(t, func(int) (daemon.FollowClaudeConversationResponse, error) {
		return daemon.FollowClaudeConversationResponse{}, &apiclient.RouteNotServedError{Route: "/v1/FollowClaudeConversation"}
	})
	reportClaudeSessionStart(strings.NewReader(hookInput), time.Now())
	require.Len(t, *sent, 1)
}

// An unreachable daemon is given a minute; a busy one keeps the hook asking
// past that, up to its own longer bound.
func TestClaudeSessionStartGivesABusyDaemonALongerBudget(t *testing.T) {
	sent := stubClaudeSessionStart(t, func(int) (daemon.FollowClaudeConversationResponse, error) {
		return daemon.FollowClaudeConversationResponse{}, errors.New("dial: connection refused")
	})
	reportClaudeSessionStart(strings.NewReader(hookInput), time.Now().Add(-claudeSessionStartDeadline))
	require.Len(t, *sent, 1, "an unreachable daemon past its minute: one try")

	sent = stubClaudeSessionStart(t, func(n int) (daemon.FollowClaudeConversationResponse, error) {
		if n < 4 {
			return daemon.FollowClaudeConversationResponse{Retry: true}, nil
		}
		return daemon.FollowClaudeConversationResponse{Recorded: true}, nil
	})
	reportClaudeSessionStart(strings.NewReader(hookInput), time.Now().Add(-2*claudeSessionStartDeadline))
	require.Len(t, *sent, 4, "a busy daemon past the unreachable minute is still asked again")

	sent = stubClaudeSessionStart(t, func(int) (daemon.FollowClaudeConversationResponse, error) {
		return daemon.FollowClaudeConversationResponse{Retry: true}, nil
	})
	reportClaudeSessionStart(strings.NewReader(hookInput), time.Now().Add(-claudeSessionStartBusyDeadline))
	require.Len(t, *sent, 1, "the busy budget is bounded too")
}
