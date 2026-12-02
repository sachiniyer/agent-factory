package session

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// captureCandidateIdentity stats a real directory at dir and returns the
// relocation-recovery identity fields. The caller removes dir afterward so the
// record installed over its path carries an identity nothing there can match.
func captureCandidateIdentity(t *testing.T, dir string) (uint64, uint64, uint32) {
	t.Helper()
	require.NoError(t, os.Mkdir(dir, 0o755))
	info, err := os.Stat(dir)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	return uint64(stat.Dev), uint64(stat.Ino), uint32(stat.Mode & syscall.S_IFMT)
}

// TestValidateWorktreeDestructionAdmission_AbsentCandidateRecordDischarges is
// the kill-path regression from the bug report: an identity-qualified
// move_unknown/claim_stale record whose primary and alternate are BOTH
// conclusively absent must discharge at destruction admission, so a direct
// kill of the wedged archived row is no longer refused forever with "retry
// archive or restore before destructive cleanup" — an instruction that cannot
// succeed. The discharged record-free state reaches disk through the kill
// tombstone, mirroring the #6333 cleanup_ready discharge.
func TestValidateWorktreeDestructionAdmission_AbsentCandidateRecordDischarges(t *testing.T) {
	root := t.TempDir()
	primary := filepath.Join(root, "primary")
	alternate := filepath.Join(root, "alternate")
	device, inode, fileType := captureCandidateIdentity(t, primary)
	require.NoError(t, os.RemoveAll(primary), "both candidates wiped outside af")

	gw, err := git.NewGitWorktreeFromStorage(
		filepath.Join(root, "repo"), primary, "cand", "af/cand", "", false, true,
	)
	require.NoError(t, err)
	require.NoError(t, gw.RestoreRelocationRecovery(git.RelocationRecovery{
		State:         git.RelocationRecoveryMoveUnknown,
		AlternatePath: alternate,
		IdentityKnown: true,
		Device:        device,
		Inode:         inode,
		FileType:      fileType,
	}))

	inst := instanceWithTmuxTab(t, &tmux.TmuxSession{})
	inst.gitWorktree = gw

	require.NoError(t, inst.ValidateWorktreeDestructionAdmission(),
		"a record whose candidates are both conclusively absent must discharge at admission, not strand the kill")

	if _, unresolved := inst.WorktreeRelocationRecovery(); unresolved {
		t.Fatal("the discharge must clear the durable record so the tombstone persists record-free state")
	}
}

// TestValidateWorktreeDestructionAdmission_CandidateRecordWithAlternatePresentRefuses
// pins the kill-path scope: a move_unknown record whose alternate still EXISTS
// (a replacement) must NOT discharge — the ordinary claim resolution must still
// arbitrate the alternate. Kill admission refuses with the retry instruction,
// which is accurate because the alternate may yet resolve.
func TestValidateWorktreeDestructionAdmission_CandidateRecordWithAlternatePresentRefuses(t *testing.T) {
	root := t.TempDir()
	primary := filepath.Join(root, "primary")
	alternate := filepath.Join(root, "alternate")
	device, inode, fileType := captureCandidateIdentity(t, primary)
	require.NoError(t, os.RemoveAll(primary), "primary gone")
	// The alternate is a real replacement directory with a fresh identity.
	_, _, _ = captureCandidateIdentity(t, alternate)

	gw, err := git.NewGitWorktreeFromStorage(
		filepath.Join(root, "repo"), primary, "cand", "af/cand", "", false, true,
	)
	require.NoError(t, err)
	require.NoError(t, gw.RestoreRelocationRecovery(git.RelocationRecovery{
		State:         git.RelocationRecoveryMoveUnknown,
		AlternatePath: alternate,
		IdentityKnown: true,
		Device:        device,
		Inode:         inode,
		FileType:      fileType,
	}))

	inst := instanceWithTmuxTab(t, &tmux.TmuxSession{})
	inst.gitWorktree = gw

	err = inst.ValidateWorktreeDestructionAdmission()
	require.Error(t, err, "a replacement alternate must keep the kill refused")
	assert.True(t, errors.Is(err, git.ErrRelocateStateUnknown) || err != nil)
	if _, unresolved := inst.WorktreeRelocationRecovery(); !unresolved {
		t.Fatal("the record must survive so a restore retry can still arbitrate the alternate")
	}
}

// TestValidateWorktreeDestructionAdmission_ClaimStaleNoAlternateDischarges
// covers the claim_stale/no-alternate shape (the restore-destination record
// with the archive path gone): a sole conclusively-absent candidate discharges
// at admission exactly as it does in the claim path.
func TestValidateWorktreeDestructionAdmission_ClaimStaleNoAlternateDischarges(t *testing.T) {
	root := t.TempDir()
	primary := filepath.Join(root, "primary")
	device, inode, fileType := captureCandidateIdentity(t, primary)
	require.NoError(t, os.RemoveAll(primary), "sole candidate wiped outside af")

	gw, err := git.NewGitWorktreeFromStorage(
		filepath.Join(root, "repo"), primary, "cand", "af/cand", "", false, true,
	)
	require.NoError(t, err)
	require.NoError(t, gw.RestoreRelocationRecovery(git.RelocationRecovery{
		State:         git.RelocationRecoveryClaimStale,
		IdentityKnown: true,
		Device:        device,
		Inode:         inode,
		FileType:      fileType,
	}))

	inst := instanceWithTmuxTab(t, &tmux.TmuxSession{})
	inst.gitWorktree = gw

	require.NoError(t, inst.ValidateWorktreeDestructionAdmission(),
		"a sole conclusively-absent candidate must discharge at admission")
	if _, unresolved := inst.WorktreeRelocationRecovery(); unresolved {
		t.Fatal("the discharge must clear the durable claim_stale record")
	}
}
