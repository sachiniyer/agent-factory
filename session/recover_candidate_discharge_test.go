package session

import (
	"os"
	"syscall"
	"testing"

	"github.com/sachiniyer/agent-factory/log"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRecover_ClaimStaleAbsentCandidateReArmsDischargedRecord is the #8132
// regression for the respawn checkpoint's generic claim-error path. A
// no-alternate claim_stale record whose sole candidate is conclusively absent
// discharges inside the claim — clearing the in-memory record and returning a
// bare ENOENT — but the respawn returns on that error without persisting the
// discharge. Leaving the in-memory record cleared while the durable file still
// carries it would let a same-process retry see unresolved == false, skip this
// checkpoint, and rebuild/spawn ahead of the durable clear; a restart would
// reload the stale fence, and a path reappearing between attempts would bypass
// its identity check. The discharged record must be re-armed from the
// pre-claim snapshot so memory matches disk, mirroring the settle-persist
// failure path, and the attempt must refuse without spawning.
func TestRecover_ClaimStaleAbsentCandidateReArmsDischargedRecord(t *testing.T) {
	log.Initialize(false)
	defer log.Close()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())

	const agentName = "af_recover_claim_stale_absent"
	shellName := agentName + tmuxTabSeparator + shellTabName
	var newSessions int
	exec := countingExec(map[string]bool{}, &newSessions)
	restored := lostInstanceForRecover(t, agentName, shellName, exec)

	worktree, err := restored.GetGitWorktree()
	require.NoError(t, err)
	worktreePath, _, _ := worktree.RelocationSnapshot()

	// Install the durable claim_stale record an interrupted relocation leaves,
	// carrying the real worktree directory's identity, then wipe that directory
	// outside af so the record's only candidate is conclusively absent — the
	// discharge precondition.
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(worktreePath, &st))
	require.NoError(t, worktree.RestoreRelocationRecovery(sessiongit.RelocationRecovery{
		State:         sessiongit.RelocationRecoveryClaimStale,
		IdentityKnown: true,
		Device:        uint64(st.Dev),
		Inode:         uint64(st.Ino),
		FileType:      uint32(st.Mode & syscall.S_IFMT),
	}))
	require.NoError(t, os.RemoveAll(worktreePath), "sole candidate wiped outside af")

	err = restored.Recover()
	require.Error(t, err, "a claim_stale record over a conclusively absent worktree must refuse the respawn")
	assert.Contains(t, err.Error(), "unresolved worktree recovery state")
	assert.Equal(t, 0, newSessions, "the discharged record must refuse the respawn before any agent spawn")

	// The discharged record must be re-armed in memory so a same-process retry
	// re-enters the checkpoint instead of rebuilding/spawning ahead of the
	// durable clear.
	recovery, hasRecovery := worktree.GetRelocationRecovery()
	require.True(t, hasRecovery,
		"the discharged record must be re-armed so memory matches the durable file")
	assert.Equal(t, sessiongit.RelocationRecoveryClaimStale, recovery.State)

	// A second attempt must STILL refuse: the re-armed record re-enters the
	// checkpoint, discharges again, and is re-armed again — never spawning
	// ahead of the durable clear.
	err = restored.Recover()
	require.Error(t, err)
	assert.Equal(t, 0, newSessions, "the re-armed record must keep refusing the respawn")
	_, hasRecovery = worktree.GetRelocationRecovery()
	require.True(t, hasRecovery, "the record must survive a second refusal")
}
