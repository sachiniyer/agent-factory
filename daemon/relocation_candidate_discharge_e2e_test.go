package daemon

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
)

// TestKillSession_MoveUnknownOverAbsentCandidatesDischargesAndSettles is the
// daemon-level regression for the identity-qualified two-candidate strand: a
// move_unknown relocation-recovery record (the shape a restore cut off
// mid-relocate leaves) whose primary AND alternate paths are both conclusively
// absent must discharge at kill admission and let the kill settle — not strand
// the archived row forever with "retry archive or restore before destructive
// cleanup", an instruction that cannot succeed. Before the fix every retry
// wrapped the same dual ENOENT in ErrRelocateStateUnknown and the row was
// permanently undeletable (#6333 twin for move_unknown/claim_stale).
func TestKillSession_MoveUnknownOverAbsentCandidatesDischargesAndSettles(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	title := "direct-move-unknown-absent"
	inst, _ := registerArchivable(t, manager, repoID, repoPath, title)
	inst.SetBackend(&recoverFakeBackend{FakeBackend: session.NewFakeBackend()})
	gw, err := inst.GetGitWorktree()
	require.NoError(t, err)
	_, _, err = manager.ArchiveSession(ArchiveSessionRequest{Title: title, RepoID: repoID})
	require.NoError(t, err)
	archivedPath := inst.GetWorktreePath()
	require.Nil(t, recordFor(t, repoID, title).Worktree.RelocationRecovery,
		"the archive must start record-free")

	// Install the durable move_unknown record a restore cut off mid-relocate
	// leaves behind: the restore-destination path as primary, the archive path
	// as alternate, and one captured device/inode identity. Use the real
	// archived directory's identity (then remove both candidates) so the record
	// carries an identity nothing at either path can ever match again.
	info, err := os.Stat(archivedPath)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	alternate := filepath.Join(filepath.Dir(archivedPath), title+"-alt-candidate")
	require.NoError(t, gw.RestoreRelocationRecovery(sessiongit.RelocationRecovery{
		State:         sessiongit.RelocationRecoveryMoveUnknown,
		AlternatePath: alternate,
		IdentityKnown: true,
		Device:        uint64(stat.Dev),
		Inode:         uint64(stat.Ino),
		FileType:      uint32(stat.Mode & syscall.S_IFMT),
	}))
	require.NoError(t, persistInstanceData(repoID, inst.ToInstanceData()))
	require.NotNil(t, recordFor(t, repoID, title).Worktree.RelocationRecovery,
		"the move_unknown record must be durable")

	// Both candidate paths are wiped outside af — the precondition for the
	// discharge. The archived directory is gone, and the alternate candidate
	// never existed (or was removed too).
	require.NoError(t, os.RemoveAll(repoPath))
	require.NoError(t, os.RemoveAll(archivedPath))
	require.False(t, exists(alternate), "premise: the alternate candidate is also gone")

	// A direct kill of the wedged archived row must now discharge the record
	// and settle the missing path, instead of refusing forever.
	inst.SetBackend(&session.LocalBackend{})
	_, err = manager.KillSession(KillSessionRequest{Title: title, RepoID: repoID})
	require.NoError(t, err,
		"a move_unknown record whose candidates are both conclusively absent must discharge and let the kill settle")
	assert.True(t, inst.UserKilled(), "the discharged admission must reach the kill tombstone")
	assert.Nil(t, recordFor(t, repoID, title),
		"the settled kill must delete the permanently-stuck row")
	assert.False(t, exists(archivedPath), "nothing recreated the archived directory")
}

// TestKillSession_ClaimStaleNoAlternateOverAbsentArchiveDischargesAndSettles
// is the no-alternate twin: a claim_stale record with no alternate whose sole
// candidate is conclusively absent must discharge at kill admission and let the
// kill settle. This is the shape the bug report's "cannot resolve stale
// relocation claim: <path> no longer identifies the original worktree" refusal
// produced forever before the fix.
func TestKillSession_ClaimStaleNoAlternateOverAbsentArchiveDischargesAndSettles(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	title := "direct-claim-stale-absent"
	inst, _ := registerArchivable(t, manager, repoID, repoPath, title)
	inst.SetBackend(&recoverFakeBackend{FakeBackend: session.NewFakeBackend()})
	gw, err := inst.GetGitWorktree()
	require.NoError(t, err)
	_, _, err = manager.ArchiveSession(ArchiveSessionRequest{Title: title, RepoID: repoID})
	require.NoError(t, err)
	archivedPath := inst.GetWorktreePath()
	require.Nil(t, recordFor(t, repoID, title).Worktree.RelocationRecovery,
		"the archive must start record-free")

	info, err := os.Stat(archivedPath)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	require.NoError(t, gw.RestoreRelocationRecovery(sessiongit.RelocationRecovery{
		State:         sessiongit.RelocationRecoveryClaimStale,
		IdentityKnown: true,
		Device:        uint64(stat.Dev),
		Inode:         uint64(stat.Ino),
		FileType:      uint32(stat.Mode & syscall.S_IFMT),
	}))
	require.NoError(t, persistInstanceData(repoID, inst.ToInstanceData()))
	require.NotNil(t, recordFor(t, repoID, title).Worktree.RelocationRecovery,
		"the claim_stale record must be durable")

	require.NoError(t, os.RemoveAll(repoPath))
	require.NoError(t, os.RemoveAll(archivedPath))

	inst.SetBackend(&session.LocalBackend{})
	_, err = manager.KillSession(KillSessionRequest{Title: title, RepoID: repoID})
	require.NoError(t, err,
		"a claim_stale record with no alternate over a conclusively absent archive must discharge and let the kill settle")
	assert.True(t, inst.UserKilled(), "the discharged admission must reach the kill tombstone")
	assert.Nil(t, recordFor(t, repoID, title),
		"the settled kill must delete the permanently-stuck row")
}

// TestKillSession_MoveUnknownRetainsWithReplacementAlternate pins the daemon
// scope: a move_unknown record whose alternate still EXISTS (a replacement) is
// NOT discharged — the ordinary claim resolution must still arbitrate the
// alternate. Kill admission refuses pre-tombstone, which is accurate because
// the alternate may yet resolve.
func TestKillSession_MoveUnknownRetainsWithReplacementAlternate(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	title := "direct-move-unknown-alternate"
	inst, _ := registerArchivable(t, manager, repoID, repoPath, title)
	inst.SetBackend(&recoverFakeBackend{FakeBackend: session.NewFakeBackend()})
	gw, err := inst.GetGitWorktree()
	require.NoError(t, err)
	_, _, err = manager.ArchiveSession(ArchiveSessionRequest{Title: title, RepoID: repoID})
	require.NoError(t, err)
	archivedPath := inst.GetWorktreePath()

	info, err := os.Stat(archivedPath)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	// The alternate is a real replacement directory with a fresh identity.
	alternate := filepath.Join(filepath.Dir(archivedPath), title+"-replacement")
	require.NoError(t, os.Mkdir(alternate, 0o755))
	require.NoError(t, gw.RestoreRelocationRecovery(sessiongit.RelocationRecovery{
		State:         sessiongit.RelocationRecoveryMoveUnknown,
		AlternatePath: alternate,
		IdentityKnown: true,
		Device:        uint64(stat.Dev),
		Inode:         uint64(stat.Ino),
		FileType:      uint32(stat.Mode & syscall.S_IFMT),
	}))
	require.NoError(t, persistInstanceData(repoID, inst.ToInstanceData()))
	require.NotNil(t, recordFor(t, repoID, title).Worktree.RelocationRecovery,
		"the move_unknown+alternate record must be durable")

	require.NoError(t, os.RemoveAll(archivedPath), "primary gone; alternate is a replacement")

	inst.SetBackend(&session.LocalBackend{})
	_, err = manager.KillSession(KillSessionRequest{Title: title, RepoID: repoID})
	require.Error(t, err, "a move_unknown record with a replacement alternate must not discharge")
	assert.False(t, inst.UserKilled(), "the refusal must land before the kill tombstone")
	assert.True(t, exists(alternate), "the replacement alternate must remain for claim arbitration")
	recovery, unresolved := inst.WorktreeRelocationRecovery()
	require.True(t, unresolved, "the record must survive so a restore retry can still arbitrate the alternate")
	require.NotEmpty(t, recovery.AlternatePath)
}

// TestRestoreArchived_MoveUnknownBothCandidatesAbsentRebuildsFromBranch is the
// restore-path e2e regression for the two-candidate strand: a move_unknown
// record whose primary AND alternate are both conclusively absent must let
// restore reach its rebuild-from-branch arm (rebuildAbsentArchivedWorktree),
// instead of refusing forever with "cannot resolve archived worktree for
// session … ErrRelocateStateUnknown". Before the fix, the claim always joined
// ErrRelocateStateUnknown, so the rebuild arm (`ENOENT && !
// ErrRelocateStateUnknown`) was permanently excluded. The worktree is rebuilt
// from the kept branch and the session restores successfully.
func TestRestoreArchived_MoveUnknownBothCandidatesAbsentRebuildsFromBranch(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	title := "restore-move-unknown-absent"
	inst, _ := registerArchivable(t, manager, repoID, repoPath, title)
	inst.SetBackend(&recoverFakeBackend{FakeBackend: session.NewFakeBackend()})
	gw, err := inst.GetGitWorktree()
	require.NoError(t, err)
	_, _, err = manager.ArchiveSession(ArchiveSessionRequest{Title: title, RepoID: repoID})
	require.NoError(t, err)
	archivedPath := inst.GetWorktreePath()
	branch := "af/" + sanitizeArchiveTitle(title)

	// Install the durable move_unknown record a restore cut off mid-relocate
	// leaves behind, then wipe both candidate paths.
	info, err := os.Stat(archivedPath)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	alternate := filepath.Join(filepath.Dir(archivedPath), title+"-alt")
	require.NoError(t, gw.RestoreRelocationRecovery(sessiongit.RelocationRecovery{
		State:         sessiongit.RelocationRecoveryMoveUnknown,
		AlternatePath: alternate,
		IdentityKnown: true,
		Device:        uint64(stat.Dev),
		Inode:         uint64(stat.Ino),
		FileType:      uint32(stat.Mode & syscall.S_IFMT),
	}))
	require.NoError(t, persistInstanceData(repoID, inst.ToInstanceData()))
	require.NotNil(t, recordFor(t, repoID, title).Worktree.RelocationRecovery,
		"the move_unknown record must be durable before the candidates are wiped")
	require.False(t, exists(alternate), "premise: the alternate candidate never existed")

	// Both candidates are now conclusively absent: the archived directory is
	// removed, and the alternate never existed.
	require.NoError(t, os.RemoveAll(archivedPath))
	requireBranchExists(t, repoPath, branch)

	// Restore must reach the rebuild arm and rebuild the worktree from the
	// kept branch, rather than failing forever on the wedged record.
	inst.SetBackend(&recoverFakeBackend{FakeBackend: session.NewFakeBackend()})
	restoredPath, _, restoreErr := manager.RestoreArchived(RestoreArchivedRequest{Title: title, RepoID: repoID})
	require.NoError(t, restoreErr,
		"a move_unknown record whose candidates are both conclusively absent must let restore rebuild from the branch")
	assert.True(t, exists(restoredPath), "the rebuilt worktree must exist at the restore destination")
	assert.Equal(t, session.Running, inst.GetStatus(),
		"the restored session must be Running")
	// The discharged record-free state must reach disk.
	rec := recordFor(t, repoID, title)
	if rec != nil {
		assert.Nil(t, rec.Worktree.RelocationRecovery,
			"the discharged record-free state must be persisted")
	}
}

// TestRestoreArchived_ClaimStaleNoAlternateAbsentRebuildsFromBranch is the
// no-alternate restore-path twin: a claim_stale record with no alternate whose
// sole candidate is conclusively absent must let restore rebuild from the
// branch.
func TestRestoreArchived_ClaimStaleNoAlternateAbsentRebuildsFromBranch(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	title := "restore-claim-stale-absent"
	inst, _ := registerArchivable(t, manager, repoID, repoPath, title)
	inst.SetBackend(&recoverFakeBackend{FakeBackend: session.NewFakeBackend()})
	gw, err := inst.GetGitWorktree()
	require.NoError(t, err)
	_, _, err = manager.ArchiveSession(ArchiveSessionRequest{Title: title, RepoID: repoID})
	require.NoError(t, err)
	archivedPath := inst.GetWorktreePath()
	branch := "af/" + sanitizeArchiveTitle(title)

	info, err := os.Stat(archivedPath)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	require.NoError(t, gw.RestoreRelocationRecovery(sessiongit.RelocationRecovery{
		State:         sessiongit.RelocationRecoveryClaimStale,
		IdentityKnown: true,
		Device:        uint64(stat.Dev),
		Inode:         uint64(stat.Ino),
		FileType:      uint32(stat.Mode & syscall.S_IFMT),
	}))
	require.NoError(t, persistInstanceData(repoID, inst.ToInstanceData()))
	require.NotNil(t, recordFor(t, repoID, title).Worktree.RelocationRecovery)
	require.NoError(t, os.RemoveAll(archivedPath))
	requireBranchExists(t, repoPath, branch)

	inst.SetBackend(&recoverFakeBackend{FakeBackend: session.NewFakeBackend()})
	restoredPath, _, restoreErr := manager.RestoreArchived(RestoreArchivedRequest{Title: title, RepoID: repoID})
	require.NoError(t, restoreErr,
		"a claim_stale record with no alternate over a conclusively absent archive must let restore rebuild from the branch")
	assert.True(t, exists(restoredPath), "the rebuilt worktree must exist at the restore destination")
	assert.Equal(t, session.Running, inst.GetStatus())
}
