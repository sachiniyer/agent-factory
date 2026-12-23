package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// A swap that requires carry never starts fresh after the checkpoint (#6776,
// comment of 11-14 item 2, R8): every path that would demote it to a fresh
// conversation refuses instead, and the session goes back to the account and
// conversation it left.

// requireCarryClaudeSwap is a limit-blocked ambient Claude session whose
// conversation is filed in its home, admitted under require_carry to "work"
// and committed, with a tmux double recording what each launch runs.
func requireCarryClaudeSwap(t *testing.T, name string) (inst *Instance, source string, spawns *[]string) {
	t.Helper()
	log.Initialize(false)
	t.Cleanup(log.Close)
	home := carryAmbientProviderHomes(t)
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{tmux.ProgramClaude: "claude"}
	require.NoError(t, config.SaveConfig(cfg))
	registerAccount(t, tmux.ProgramClaude, "work")

	var newSessions int
	spawns = &[]string{}
	inst = lostInstanceForRecover(t, name, name+tmuxTabSeparator+shellTabName,
		recordingExec(map[string]bool{}, &newSessions, spawns))
	processSiblingForSwap(inst)
	inst.Path = initTempGitRepo(t)
	recordOutgoingConversation(t, inst, tmux.ProgramClaude, carryTestID)
	source = writeCarryFile(t, filepath.Join(home, ".claude"), claudeTranscriptRel(inst.GetWorktreePath(), carryTestID), "{}\n")
	inst.SetLimitReached(time.Time{})
	require.NoError(t, inst.BeginLimitResume())
	require.NoError(t, inst.ValidateAccountSwapRequiringCarry("work", false))
	_, err := inst.SelectAccountAutomatically("", "work")
	require.NoError(t, err)
	return inst, source, spawns
}

// A carried launch that died is not abandoned to a fresh start under
// require_carry; the revert puts the session back on its own account with its
// own conversation, and the next ordinary launch resumes that conversation by
// exact id. Before the fix the abandon re-planned with requireCarry=false and
// the record named a fresh conversation.
func TestRequireCarryFailedCarriedLaunchGoesBackToItsOwnConversation(t *testing.T) {
	inst, _, spawns := requireCarryClaudeSwap(t, "af_require_carry_launch_dies")
	inst.markCarriedLaunchStarted("work") // the carried replacement launched, then died

	err := inst.AbandonCarriedConversationAfterFailedLaunch("work")
	var required *CarryRequiredError
	require.ErrorAs(t, err, &required, "a require_carry swap must refuse the fresh start")
	pending := inst.ToInstanceData().PendingAccountSwap
	require.Equal(t, carryTestID, pending.CarriedConversationID, "the refusal plans nothing fresh")
	require.Empty(t, pending.ConversationID)

	reverted, err := inst.RevertRequiredCarry()
	require.NoError(t, err)
	require.True(t, reverted)
	account, _ := inst.AccountSelection()
	require.Equal(t, "", account, "back on the ambient identity it left")
	require.Nil(t, inst.ToInstanceData().PendingAccountSwap, "the swap is over, never half-done")
	require.Nil(t, inst.accountSwapLaunch)
	require.Equal(t, carryTestID, inst.AgentConversation().ID)

	require.NoError(t, inst.Respawn())
	require.Len(t, *spawns, 1, "exactly one agent is launched")
	require.Contains(t, (*spawns)[0], "--resume "+carryTestID, "the old account resumes its own conversation")
	require.NotContains(t, (*spawns)[0], "--session-id")
}

// The copy-time check at the respawn refuses too, before any pane starts,
// where it used to demote the record to a fresh start and launch it.
func TestRequireCarryCopyThatCannotLandAtTheRespawnLaunchesNothing(t *testing.T) {
	inst, source, spawns := requireCarryClaudeSwap(t, "af_require_carry_copy_fails")
	require.NoError(t, os.Remove(source)) // the copy never landed and the source is gone

	_, err := inst.RespawnForAccountSwapWithLiveBoundary(nil)
	var required *CarryRequiredError
	require.ErrorAs(t, err, &required)
	require.Empty(t, *spawns, "no fresh replacement is launched")
	pending := inst.ToInstanceData().PendingAccountSwap
	require.Equal(t, carryTestID, pending.CarriedConversationID)
	require.Empty(t, pending.ConversationID)
	require.Empty(t, pending.CarryFallback)
}

// The copy before the checkpoint refuses rather than re-plan a fresh start, so
// the caller can drop the target's plan with no identity selected.
func TestRequireCarryCopyBeforeTheCheckpointRefusesAFreshPlan(t *testing.T) {
	home := carryAmbientProviderHomes(t)
	inst, _ := carrySwapInstance(t, tmux.ProgramClaude)
	recordOutgoingConversation(t, inst, tmux.ProgramClaude, carryTestID)
	source := writeCarryFile(t, filepath.Join(home, ".claude"), claudeTranscriptRel(inst.GetWorktreePath(), carryTestID), "{}\n")
	require.NoError(t, inst.ValidateAccountSwapRequiringCarry("work", false))
	require.NoError(t, os.Remove(source))

	err := inst.CarryAccountSwapConversation()
	var required *CarryRequiredError
	require.ErrorAs(t, err, &required)
	require.NotNil(t, inst.accountSwapLaunch.carry, "no fresh plan replaced the carry")

	// Without require_carry the same failure keeps today's stated fresh start.
	writeCarryFile(t, filepath.Join(home, ".claude"), claudeTranscriptRel(inst.GetWorktreePath(), carryTestID), "{}\n")
	require.NoError(t, inst.ValidateAccountSwap("work"))
	require.NoError(t, os.Remove(source))
	require.NoError(t, inst.CarryAccountSwapConversation())
	require.Nil(t, inst.accountSwapLaunch.carry)
}

// require_carry is durable: a daemon restart between the checkpoint and the
// failed carried launch still refuses the fresh start and returns the session
// to the pin it came from, with its own conversation.
func TestRequireCarrySurvivesARestartMidSwap(t *testing.T) {
	inst, _ := requireCarryInstance(t)
	inst.accountAutoSelected = false // "old" is a pin the move consumes under include_pinned
	require.NoError(t, inst.ValidateAccountSwapRequiringCarry("work", true))
	require.NoError(t, inst.CarryAccountSwapConversation())
	outgoing := inst.AgentConversation()
	_, err := inst.SelectAccountAutomatically("old", "work")
	require.NoError(t, err)
	require.Equal(t, &AccountSwapOrigin{Account: "old", AccountAgent: tmux.ProgramCodex, Auto: false, Conversation: outgoing},
		inst.ToInstanceData().PendingAccountSwap.RequireCarry)
	inst.markCarriedLaunchStarted("work")
	require.True(t, inst.EndLimitResume())

	stored := inst.ToInstanceData().ForStorage()
	stored.Worktree = GitWorktreeData{
		RepoPath: inst.Path, WorktreePath: inst.Path,
		SessionName: inst.Title, BranchName: "main", ExternalWorktree: true,
	}
	encoded, err := json.Marshal(stored)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"require_carry":{`)
	var decoded InstanceData
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	restored, err := FromInstanceData(decoded)
	require.NoError(t, err)
	restored.SetGitWorktreeForTest(inst.gitWorktree)
	require.NoError(t, restored.BeginLimitResume())

	err = restored.AbandonCarriedConversationAfterFailedLaunch("work")
	var required *CarryRequiredError
	require.ErrorAs(t, err, &required, "the restarted daemon still honours require_carry")
	reverted, err := restored.RevertRequiredCarry()
	require.NoError(t, err)
	require.True(t, reverted)
	account, auto := restored.AccountSelection()
	require.Equal(t, "old", account)
	require.False(t, auto, "the consumed pin is restored with the account")
	require.Equal(t, tmux.ProgramCodex, restored.AccountAgent())
	require.Equal(t, carryTestID, restored.AgentConversation().ID)
	require.Nil(t, restored.ToInstanceData().PendingAccountSwap)
}

// A swap without require_carry records no origin and reverts nothing, so old
// records and the limit watcher's swaps keep today's fresh start.
func TestRevertRequiredCarryLeavesOtherSwapsAlone(t *testing.T) {
	inst, _ := requireCarryInstance(t)
	require.NoError(t, inst.ValidateAccountSwap("work"))
	_, err := inst.SelectAccountAutomatically("old", "work")
	require.NoError(t, err)
	require.Nil(t, inst.ToInstanceData().PendingAccountSwap.RequireCarry)
	reverted, err := inst.RevertRequiredCarry()
	require.NoError(t, err)
	require.False(t, reverted)
	account, _ := inst.AccountSelection()
	require.Equal(t, "work", account)
}
