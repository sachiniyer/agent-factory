package session

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The #8670 follow: af's SessionStart hook in the agent tab's Claude reports
// the conversation Claude is on, and the record follows it.

const (
	hookAgentTmux   = "af_hook_agent"
	hookGeneration  = "gen-1"
	hookOldID       = "92fab16e-1111-4111-8111-111111111111"
	hookNewID       = "995ea19a-2222-4222-8222-222222222222"
	hookNewerID     = "aa11bb22-3333-4333-8333-333333333333"
	hookShellTmuxID = "af_hook_agent_shell"
)

// hookTestInstance is a Claude session whose agent tab is recorded on
// hookOldID, as a launch or a carry left it, and whose pane generation is
// hookGeneration.
func hookTestInstance(t *testing.T) *Instance {
	t.Helper()
	prev := claudeHookPaneGeneration
	claudeHookPaneGeneration = func(ts *tmux.TmuxSession) (string, bool, error) {
		require.Equal(t, hookAgentTmux, ts.SanitizedName(), "only the agent tab's generation is read")
		return hookGeneration, true, nil
	}
	t.Cleanup(func() { claudeHookPaneGeneration = prev })
	inst := &Instance{Title: "hook"}
	inst.Tabs = []*Tab{{
		Name: "agent",
		tmux: tmux.NewTmuxSessionFromSanitizedNameWithDeps(hookAgentTmux, "claude", nil, nil),
		Conversation: AgentConversationData{
			Agent: tmux.ProgramClaude, ID: hookOldID, CaptureKind: ConversationCaptureInjected,
		},
	}}
	return inst
}

func hookReport(id, source string, at time.Time) ClaudeHookReport {
	return ClaudeHookReport{TmuxName: hookAgentTmux, Generation: hookGeneration, ConversationID: id, Source: source, StartedAt: at}
}

func TestClaudeHookFollowsAClearOrResumeInTheAgentTab(t *testing.T) {
	for _, source := range []string{"startup", "resume", "clear"} {
		t.Run(source, func(t *testing.T) {
			inst := hookTestInstance(t)
			at := time.Now()
			recorded, err := inst.FollowClaudeConversation(hookReport(hookNewID, source, at))
			require.NoError(t, err)
			require.True(t, recorded)
			conv := inst.AgentConversation()
			require.Equal(t, hookNewID, conv.ID)
			require.Equal(t, tmux.ProgramClaude, conv.Agent)
			require.Equal(t, ConversationCaptureClaudeHook, conv.CaptureKind)
			require.True(t, at.Equal(conv.CapturedAt), "the record is dated by when the hook began")
		})
	}
}

func TestClaudeHookRefusesWhatIsNotTheAgentTabsPane(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name   string
		report ClaudeHookReport
	}{
		{"a shell or process tab is its own tmux session", ClaudeHookReport{TmuxName: hookShellTmuxID, Generation: hookGeneration, ConversationID: hookNewID, Source: "startup", StartedAt: now}},
		{"a report from another pane generation", ClaudeHookReport{TmuxName: hookAgentTmux, Generation: "gen-0", ConversationID: hookNewID, Source: "clear", StartedAt: now}},
		{"a report with no generation", ClaudeHookReport{TmuxName: hookAgentTmux, ConversationID: hookNewID, Source: "clear", StartedAt: now}},
		{"an id that is not a Claude session id", hookReport("../../etc/passwd", "clear", now)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := hookTestInstance(t)
			recorded, err := inst.FollowClaudeConversation(tc.report)
			require.Error(t, err)
			require.False(t, errors.Is(err, ErrClaudeHookBusy), "a refusal of the report itself is final, not retried")
			require.False(t, recorded)
			require.Equal(t, hookOldID, inst.AgentConversation().ID)
		})
	}
}

func TestClaudeHookIgnoresCompactAndFork(t *testing.T) {
	for _, source := range []string{"compact", "fork", ""} {
		inst := hookTestInstance(t)
		recorded, err := inst.FollowClaudeConversation(hookReport(hookNewID, source, time.Now()))
		require.NoError(t, err, source)
		require.False(t, recorded, source)
		require.Equal(t, hookOldID, inst.AgentConversation().ID, source)
	}
}

// Two quick /clears can report out of order: the older report never replaces
// the newer one.
func TestClaudeHookIgnoresAReportOlderThanTheRecordedOne(t *testing.T) {
	inst := hookTestInstance(t)
	first := time.Now()
	second := first.Add(time.Second)
	recorded, err := inst.FollowClaudeConversation(hookReport(hookNewerID, "clear", second))
	require.NoError(t, err)
	require.True(t, recorded)
	recorded, err = inst.FollowClaudeConversation(hookReport(hookNewID, "clear", first))
	require.NoError(t, err)
	require.False(t, recorded, "the earlier /clear arrived late")
	require.Equal(t, hookNewerID, inst.AgentConversation().ID)
}

// A restore whose resume comes up under a new id: SessionStart fires while the
// restore still owns the record. The daemon answers busy, which the hook
// retries, and the retry after the restore settles records the new id.
func TestClaudeHookReportDuringARestoreIsRetriedNotLost(t *testing.T) {
	inst := hookTestInstance(t)
	inst.SetInFlightOpForTest(OpRestoring)
	report := hookReport(hookNewID, "resume", time.Now())

	recorded, err := inst.FollowClaudeConversation(report)
	require.ErrorIs(t, err, ErrClaudeHookBusy)
	require.False(t, recorded)
	require.True(t, ClaudeHookResultOf(recorded, err).Retry, "the hook is told to report again")
	require.Equal(t, hookOldID, inst.AgentConversation().ID)

	inst.SetInFlightOpForTest(OpNone)
	recorded, err = inst.FollowClaudeConversation(report)
	require.NoError(t, err)
	require.True(t, recorded)
	require.Equal(t, hookNewID, inst.AgentConversation().ID)
}
