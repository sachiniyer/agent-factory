package session

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// embeddedCodexResume is the only shape an af relaunch of a codex thread by its
// exact id may take: `-c check_for_update_on_startup=false` as codex's global
// option, ahead of `resume <id>`. codex-cli 0.163.0 runs a TUI launched with
// that override embedded, so its turn dies with af's pane; a plain `codex
// resume <id>` attaches to the per-home shared daemon instead, where the turn
// outlives the pane and keeps writing the thread after af has carried it
// (#6776, amendment after #6774). Each relaunch path reaches the flag through
// tmux.EnsureCodexUpdateCheckDisabled; these tests pin that none bypasses it.
func embeddedCodexResume(id string) string {
	return "codex -c check_for_update_on_startup=false resume " + id
}

// Recover's re-spawn of a session's own recorded thread.
func TestCodexExactResumeRespawnKeepsEmbeddedMode(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	inst := retireTestInstance(t)
	const id = "019f386f-7206-7fc2-803b-f7045e07a242"
	writeCodexRolloutFileWithCwd(t, codexHome, "rollout-2026-08-10T10-17-35-"+id+".jsonl", inst.Path)

	program, _, refusal, err := respawnLaunchProgram(inst, "codex", "codex", false, true, nil)
	require.NoError(t, err)
	require.Empty(t, refusal.ID)
	require.Equal(t, embeddedCodexResume(id), program)
}

// The account swap's carried launch, both when the swap is admitted and when
// a committed swap is re-launched after a restart.
func TestCodexCarriedRelaunchKeepsEmbeddedMode(t *testing.T) {
	carryAmbientProviderHomes(t)
	inst, _ := carrySwapInstance(t, tmux.ProgramCodex)
	source := registerAccount(t, tmux.ProgramCodex, "old")
	inst.Account, inst.accountAutoSelected = "old", true
	recordOutgoingConversation(t, inst, tmux.ProgramCodex, carryTestID)
	writeCarryFile(t, source, codexRolloutRel(carryTestID), codexRollout(inst.GetWorktreePath()))

	require.NoError(t, inst.ValidateAccountSwap("work"))
	require.NotNil(t, inst.accountSwapLaunch.carry, "fallback %q", inst.accountSwapLaunch.carryFallback)
	require.Equal(t, embeddedCodexResume(carryTestID), inst.accountSwapLaunch.program, "admission")

	require.NoError(t, inst.CarryAccountSwapConversation())
	_, err := inst.SelectAccountAutomatically("old", "work")
	require.NoError(t, err)
	require.NoError(t, inst.ValidateAccountSwap("work"))
	require.True(t, inst.accountSwapLaunch.carry.committed)
	require.Equal(t, embeddedCodexResume(carryTestID), inst.accountSwapLaunch.program, "committed re-launch")
}

// A require_carry swap that does not move relaunches the session's own thread
// on its old account (#6776): refused before the checkpoint — here by the
// orphan-turn guard — or reverted after it.
func TestCodexRequireCarryRevertRelaunchKeepsEmbeddedMode(t *testing.T) {
	inst, lockDir, _ := requireCarryCodexSwap(t)
	relaunch := func(why string) {
		t.Helper()
		account, _ := inst.AccountSelection()
		require.Equal(t, "old", account, why)
		program, _, refusal, err := respawnLaunchProgram(inst, tmux.ProgramCodex, tmux.ProgramCodex, false, true, nil)
		require.NoError(t, err, why)
		require.Empty(t, refusal.ID, why)
		require.Equal(t, embeddedCodexResume(carryTestID), program, why)
	}

	holder, err := os.OpenFile(writeCarryFile(t, lockDir, carryTestID+".lock", ""), os.O_RDWR, 0)
	require.NoError(t, err)
	require.NoError(t, unix.Flock(int(holder.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	require.ErrorAs(t, inst.CarryAccountSwapConversation(), new(*CarryRequiredError))
	// What the daemon's restoreOriginBeforeCheckpoint does with the refusal.
	require.NoError(t, inst.RestoreAccountSelectionUnderResumeFence("old", inst.AccountAgent(), true, inst.AgentConversation(), nil))
	relaunch("refused before the checkpoint")

	require.NoError(t, holder.Close())
	require.NoError(t, inst.ValidateAccountSwapRequiringCarry("work", false))
	require.NoError(t, inst.CarryAccountSwapConversation())
	_, err = inst.SelectAccountAutomatically("old", "work")
	require.NoError(t, err)
	reverted, err := inst.RevertRequiredCarry()
	require.NoError(t, err)
	require.True(t, reverted)
	relaunch("reverted after the checkpoint")
}
