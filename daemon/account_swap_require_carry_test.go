package daemon

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// A swap that requires carry and whose carried launch did not survive goes
// back to its own account and conversation, never to a fresh start (#6776,
// comment of 11-14 item 2, R8). The record is restored from a snapshot, as a
// daemon restart restores it, so this is also the restart in the middle of
// the swap: the durable require_carry is what decides. Without it this is
// TestResumeFromLimitAbandonsACarryWhoseLaunchDidNotSurvive's fresh start.
func TestResumeFromLimitReturnsARequireCarrySwapToItsOwnConversation(t *testing.T) {
	m, repo, inst, backend := newAutoResumeManager(t, "", false, "continue", time.Now().Add(time.Hour))
	// A worktree and an ambient Claude home, as carryHandoffFixture gives
	// them: the verdict re-plans the committed carry, which needs the
	// session's launch directory to find its transcripts. Without one af
	// cannot place either copy and rightly launches nothing. Here neither
	// home holds the conversation, so nothing ran on "work" to lose.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	require.NoError(t, os.Unsetenv("CLAUDE_CONFIG_DIR"))
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	configureLimitAccountCandidate(t, m, "work")
	own := session.AgentConversationData{Agent: tmux.ProgramClaude, ID: carryHandoffConversationID,
		CaptureKind: session.ConversationCaptureInjected}
	inst.ReconcileAccountHandoffSnapshot("work", "claude", true, &session.AccountSwapData{
		To:                    "work",
		CarriedConversationID: carryHandoffConversationID,
		CarriedLaunchStarted:  true,
		RequireCarry:          &session.AccountSwapOrigin{Auto: true, Conversation: own},
	})

	_, err = m.resumeFromLimitOutcome(ResumeFromLimitRequest{Title: inst.Title, RepoID: repo})
	var reverted *carryRevertedError
	require.ErrorAs(t, err, &reverted, "the move did not happen, and the resume says so")

	_, respawns, prompts := backend.snapshot()
	require.Equal(t, 1, respawns, "exactly one agent is relaunched: never none, never two")
	require.Empty(t, prompts, "nothing is delivered to an agent parked at its wall")
	account, auto := inst.AccountSelection()
	require.Equal(t, "", account, "back on the account it left")
	require.True(t, auto)
	require.Equal(t, carryHandoffConversationID, inst.AgentConversation().ID, "with its own conversation")
	_, _, pending := inst.PendingAccountSwap()
	require.False(t, pending)
	require.True(t, inst.LimitReached(), "re-parked at its wall")
}

// Before the checkpoint, a require_carry copy failure only drops the target's
// plan: no identity was selected, so the session keeps its own account. Any
// other error passes through untouched.
func TestRestoreOriginBeforeCheckpoint(t *testing.T) {
	_, _, inst, _ := newAutoResumeManager(t, "", false, "continue", time.Now().Add(time.Hour))
	require.NoError(t, inst.BeginLimitResume())
	t.Cleanup(func() { inst.EndLimitResume() })
	swap := &autoAccountSwap{previousAuto: true}

	other := errors.New("teardown refused")
	require.Same(t, other, restoreOriginBeforeCheckpoint(inst, swap, other))
	require.NoError(t, restoreOriginBeforeCheckpoint(inst, swap, nil))

	err := restoreOriginBeforeCheckpoint(inst, swap, &session.CarryRequiredError{Reason: "copy failed"})
	var reverted *carryRevertedError
	require.ErrorAs(t, err, &reverted)
	var required *session.CarryRequiredError
	require.ErrorAs(t, err, &required)
	account, _ := inst.AccountSelection()
	require.Equal(t, "", account)
}

// A carried launch that did work resumes on the new account, but each resume
// is charged against the committed swap's recovery budget before it launches:
// at the budget the swap stops with the turns kept on the new account rather
// than looping or going back (#8714 review).
func TestResumeGrownCarryIsBoundedByTheRecoveryBudget(t *testing.T) {
	m, repo, inst, _ := newAutoResumeManager(t, "", false, "continue", time.Now().Add(time.Hour))
	configureLimitAccountCandidate(t, m, "work")
	inst.ReconcileAccountHandoffSnapshot("work", "claude", true, &session.AccountSwapData{
		To:                    "work",
		CarriedConversationID: carryHandoffConversationID,
		CarriedLaunchStarted:  true,
		RecoveryFailures:      committedSwapRecoveryBudget - 1,
		RequireCarry:          &session.AccountSwapOrigin{Auto: true},
	})
	require.NoError(t, inst.BeginLimitResume())
	t.Cleanup(func() { inst.EndLimitResume() })
	swap := committedAccountSwap(inst)
	require.NotNil(t, swap)
	grew := &session.CarriedConversationGrewError{ID: carryHandoffConversationID, Account: "work"}

	err := m.resumeGrownCarry(repo, daemonInstanceKey(repo, inst.Title), inst.Title, inst, swap, grew)
	require.ErrorAs(t, err, new(*session.CarriedConversationGrewError))
	require.ErrorContains(t, err, "keeps stopping")
	_, _, pending := inst.PendingAccountSwap()
	require.False(t, pending, "at the budget the swap stops")
	account, _ := inst.AccountSelection()
	require.Equal(t, "work", account, "keeping the new account, where the turns are")
}

// A revert that cannot be applied is reported with the refusal, never
// swallowed (#8714 review).
func TestRevertRequiredCarryReportsAFailedRevert(t *testing.T) {
	m, repo, inst, _ := newAutoResumeManager(t, "", false, "continue", time.Now().Add(time.Hour))
	inst.ReconcileAccountHandoffSnapshot("work", "claude", true, &session.AccountSwapData{
		To: "work", CarriedConversationID: carryHandoffConversationID,
		RequireCarry: &session.AccountSwapOrigin{Auto: true},
	})
	cause := &session.CarryRequiredError{Reason: "copy failed"}
	// No limit-resume fence is held, so the revert itself is refused.
	reverted, err := m.revertRequiredCarry(repo, daemonInstanceKey(repo, inst.Title), inst, cause)
	require.False(t, reverted)
	require.ErrorAs(t, err, new(*session.CarryRequiredError))
	require.ErrorContains(t, err, "requires the limit-resume fence")
	_, _, pending := inst.PendingAccountSwap()
	require.True(t, pending)
}
