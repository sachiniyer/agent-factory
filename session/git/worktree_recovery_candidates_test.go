package git

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// candidateRecordWorktree builds a GitWorktree bound to primary whose recorded
// worktree path is primary (no real git repository is required: the recovery
// probe only stats the recorded path), mirroring stalledRecoveryWorktree.
func candidateRecordWorktree(t *testing.T, primary string) *GitWorktree {
	t.Helper()
	root := testguard.CanonicalTempDir(t)
	gw, err := NewGitWorktreeFromStorage(
		filepath.Join(root, "repo"), primary, "cand", "af/cand", "", false, true,
	)
	require.NoError(t, err)
	return gw
}

// captureDirIdentity stats a real directory at dir and returns the
// RelocationRecovery identity fields (device, inode, fileType). The caller
// typically removes dir afterward so a record installed over its path carries
// an identity nothing there can match — the shape an identity-qualified
// move_unknown/claim_stale record takes when both candidates were wiped
// outside af.
func captureDirIdentity(t *testing.T, dir string) (uint64, uint64, uint32) {
	t.Helper()
	require.NoError(t, os.Mkdir(dir, 0o755))
	info, err := os.Stat(dir)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok, "stat must expose syscall identity")
	return uint64(stat.Dev), uint64(stat.Ino), uint32(stat.Mode & syscall.S_IFMT)
}

// TestResolveCandidateRecord_ClaimStaleNoAlternatePrimaryAbsentDischarges is
// the core regression from the bug report: a claim_stale record with no
// alternate whose only candidate is conclusively absent (ENOENT) must
// DISCHARGE the durable record and give a bare record-free ENOENT — not the
// ErrRelocateStateUnknown-joined refusal every consumer wraps forever. Before
// the fix every retry returned byte-identical "cannot resolve stale relocation
// claim: <path> no longer identifies the original worktree" and the record
// survived, leaving the row permanently undeletable (#6333 twin).
func TestResolveCandidateRecord_ClaimStaleNoAlternatePrimaryAbsentDischarges(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	primary := filepath.Join(root, "primary")
	device, inode, fileType := captureDirIdentity(t, primary)
	require.NoError(t, os.RemoveAll(primary), "both candidates wiped outside af")

	gw := candidateRecordWorktree(t, primary)
	require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
		State:         RelocationRecoveryClaimStale,
		IdentityKnown: true,
		Device:        device,
		Inode:         inode,
		FileType:      fileType,
	}))

	_, err := gw.ClaimRelocationSource()
	require.Error(t, err)
	assert.ErrorIs(t, err, os.ErrNotExist,
		"a conclusively absent sole candidate must give a bare ENOENT")
	assert.NotErrorIs(t, err, ErrRelocateStateUnknown,
		"a discharged record must not be joined with ErrRelocateStateUnknown — that is what strands every caller")

	if _, retained := gw.GetRelocationRecovery(); retained {
		t.Fatal("the discharge must clear the durable claim_stale record, not leave it fenced")
	}
	// A second claim behaves as record-free: the same bare ENOENT, not the
	// byte-identical ErrRelocateStateUnknown refusal the bug produced. This is
	// the shape restore's rebuild arm, kill's record-free cleanup, and prune's
	// skip logic all require.
	_, retryErr := gw.ClaimRelocationSource()
	require.Error(t, retryErr)
	assert.ErrorIs(t, retryErr, os.ErrNotExist)
	assert.NotErrorIs(t, retryErr, ErrRelocateStateUnknown)
}

// TestResolveCandidateRecord_MoveUnknownBothCandidatesAbsentDischarges is the
// two-candidate twin: a move_unknown record whose primary AND alternate are
// both conclusively absent (ENOENT) guards nothing — neither path can ever
// re-establish the captured identity — so the record must discharge to a bare
// ENOENT instead of the "neither candidate was established" refusal that never
// cleared.
func TestResolveCandidateRecord_MoveUnknownBothCandidatesAbsentDischarges(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	primary := filepath.Join(root, "primary")
	alternate := filepath.Join(root, "alternate")
	device, inode, fileType := captureDirIdentity(t, primary)
	require.NoError(t, os.RemoveAll(primary), "primary wiped outside af")
	// The alternate is never created, so it is conclusively ENOENT too.

	gw := candidateRecordWorktree(t, primary)
	require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
		State:         RelocationRecoveryMoveUnknown,
		AlternatePath: alternate,
		IdentityKnown: true,
		Device:        device,
		Inode:         inode,
		FileType:      fileType,
	}))

	_, err := gw.ClaimRelocationSource()
	require.Error(t, err)
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.NotErrorIs(t, err, ErrRelocateStateUnknown,
		"both candidates conclusively absent must discharge, not refuse forever")

	if _, retained := gw.GetRelocationRecovery(); retained {
		t.Fatal("the discharge must clear the durable move_unknown record")
	}
	// The original primary was discharged; the worktree path stays at primary
	// (no alternate was selected), so a record-free retry probes primary and
	// answers the same bare ENOENT.
	assert.Equal(t, primary, gw.GetWorktreePath())
	_, retryErr := gw.ClaimRelocationSource()
	require.Error(t, retryErr)
	assert.ErrorIs(t, retryErr, os.ErrNotExist)
	assert.NotErrorIs(t, retryErr, ErrRelocateStateUnknown)
}

// TestResolveCandidateRecord_ClaimStaleNoAlternateIdentityMismatchRetains
// pins the scope of the discharge: a primary that EXISTS but answers a
// different identity is a replacement directory, not conclusive absence, so the
// fence must stay armed for the ordinary claim resolution to arbitrate. Only a
// path that is provably gone (ENOENT) discharges.
func TestResolveCandidateRecord_ClaimStaleNoAlternateIdentityMismatchRetains(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	captured := filepath.Join(root, "captured")
	replacement := filepath.Join(root, "replacement")
	device, inode, fileType := captureDirIdentity(t, captured)
	// replacement is a different directory with a different inode.
	_, _, _ = captureDirIdentity(t, replacement)
	require.NoError(t, os.RemoveAll(captured))

	gw := candidateRecordWorktree(t, replacement)
	require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
		State:         RelocationRecoveryClaimStale,
		IdentityKnown: true,
		Device:        device,
		Inode:         inode,
		FileType:      fileType,
	}))

	_, err := gw.ClaimRelocationSource()
	require.ErrorIs(t, err, ErrRelocateStateUnknown,
		"a replacement directory is not conclusive absence; the fence must stay retryable")
	assert.NotErrorIs(t, err, os.ErrNotExist,
		"the path exists, so the refusal must not surface as a bare ENOENT")
	recovery, retained := gw.GetRelocationRecovery()
	require.True(t, retained, "the record must survive an identity mismatch")
	assert.Equal(t, RelocationRecoveryClaimStale, recovery.State)
}

// TestResolveCandidateRecord_MoveUnknownPrimaryAbsentAlternateMismatchRetains
// pins the two-candidate scope: when the primary is conclusively gone but the
// alternate EXISTS with a different identity, the alternate is a replacement
// the ordinary claim resolution must still arbitrate — not the "both
// conclusively absent" state that discharges.
func TestResolveCandidateRecord_MoveUnknownPrimaryAbsentAlternateMismatchRetains(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	primary := filepath.Join(root, "primary")
	alternate := filepath.Join(root, "alternate")
	// Capture primary's identity while both directories coexist, so the
	// alternate gets a distinct inode the filesystem cannot recycle from
	// primary (the bug an alternate-created-after-removal hits on tmpfs).
	device, inode, fileType := captureDirIdentity(t, primary)
	altDevice, altInode, altFileType := captureDirIdentity(t, alternate)
	assert.False(t, device == altDevice && inode == altInode && fileType == altFileType,
		"premise: the alternate must carry a different identity than the captured one")
	require.NoError(t, os.RemoveAll(primary), "primary wiped outside af")

	gw := candidateRecordWorktree(t, primary)
	require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
		State:         RelocationRecoveryMoveUnknown,
		AlternatePath: alternate,
		IdentityKnown: true,
		Device:        device,
		Inode:         inode,
		FileType:      fileType,
	}))

	_, err := gw.ClaimRelocationSource()
	require.ErrorIs(t, err, ErrRelocateStateUnknown,
		"a replacement alternate is not conclusive absence; the fence must stay retryable")
	recovery, retained := gw.GetRelocationRecovery()
	require.True(t, retained, "a replacement alternate must remain for claim arbitration")
	assert.Equal(t, alternate, recovery.AlternatePath)
}

// TestResolveCandidateRecord_MoveUnknownPrimaryTimeoutAlternateAbsentRetains
// pins the non-ENOENT guard for the primary: a timeout (or any non-ENOENT probe
// failure) is unknown rather than absent, so even when the alternate IS
// conclusively gone the record stays retryable — the primary may yet answer.
func TestResolveCandidateRecord_MoveUnknownPrimaryTimeoutAlternateAbsentRetains(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	primary := filepath.Join(root, "primary")
	alternate := filepath.Join(root, "alternate")
	device, inode, fileType := captureDirIdentity(t, primary)
	require.NoError(t, os.RemoveAll(primary))
	// alternate is never created → conclusively ENOENT.

	gw := candidateRecordWorktree(t, primary)
	require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
		State:         RelocationRecoveryMoveUnknown,
		AlternatePath: alternate,
		IdentityKnown: true,
		Device:        device,
		Inode:         inode,
		FileType:      fileType,
	}))
	t.Cleanup(SetRelocationIdentityErrorForTest(primary, context.DeadlineExceeded))

	_, err := gw.ClaimRelocationSource()
	require.ErrorIs(t, err, ErrRelocateStateUnknown,
		"a primary timeout is unknown, not absent; the record must stay retryable")
	if _, retained := gw.GetRelocationRecovery(); !retained {
		t.Fatal("a timed-out primary must not discharge the record")
	}
}

// TestResolveCandidateRecord_MoveUnknownPrimaryAbsentAlternateTimeoutRetains
// pins the non-ENOENT guard for the alternate: a conclusive ENOENT on the
// primary alone is not enough to discharge when the alternate probe is unknown
// (a timeout) — the alternate may yet answer with the captured identity.
func TestResolveCandidateRecord_MoveUnknownPrimaryAbsentAlternateTimeoutRetains(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	primary := filepath.Join(root, "primary")
	alternate := filepath.Join(root, "alternate")
	device, inode, fileType := captureDirIdentity(t, primary)
	require.NoError(t, os.RemoveAll(primary), "primary conclusively gone")

	gw := candidateRecordWorktree(t, primary)
	require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
		State:         RelocationRecoveryMoveUnknown,
		AlternatePath: alternate,
		IdentityKnown: true,
		Device:        device,
		Inode:         inode,
		FileType:      fileType,
	}))
	t.Cleanup(SetRelocationIdentityErrorForTest(alternate, context.DeadlineExceeded))

	_, err := gw.ClaimRelocationSource()
	require.ErrorIs(t, err, ErrRelocateStateUnknown,
		"an unknown alternate must not let a gone primary discharge the record")
	if _, retained := gw.GetRelocationRecovery(); !retained {
		t.Fatal("a timed-out alternate must not discharge the record")
	}
}

// TestResolveCandidateRecord_ClaimStaleNoAlternateNonENOENTFailureRetains
// pins the no-alternate non-ENOENT guard: a primary probe that fails for a
// non-ENOENT reason stays retryable, exactly as before the fix.
func TestResolveCandidateRecord_ClaimStaleNoAlternateNonENOENTFailureRetains(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	primary := filepath.Join(root, "primary")
	device, inode, fileType := captureDirIdentity(t, primary)
	require.NoError(t, os.RemoveAll(primary))

	gw := candidateRecordWorktree(t, primary)
	require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
		State:         RelocationRecoveryClaimStale,
		IdentityKnown: true,
		Device:        device,
		Inode:         inode,
		FileType:      fileType,
	}))
	t.Cleanup(SetRelocationIdentityErrorForTest(primary, context.DeadlineExceeded))

	_, err := gw.ClaimRelocationSource()
	require.ErrorIs(t, err, ErrRelocateStateUnknown)
	assert.NotErrorIs(t, err, os.ErrNotExist)
	if _, retained := gw.GetRelocationRecovery(); !retained {
		t.Fatal("a non-ENOENT primary failure must not discharge the record")
	}
}

// TestSettleAbsentCandidateRecord_DischargesBothCandidates is the kill-admission
// analogue of the claim-path discharge: SettleAbsentCandidateRecord clears a
// move_unknown/claim_stale record whose candidates are both conclusively
// absent, mirroring the #6333 cleanup_ready discharge and the identity-unknown
// stall settle. Kill admission runs it before refusing.
func TestSettleAbsentCandidateRecord_DischargesBothCandidates(t *testing.T) {
	t.Run("move_unknown both absent", func(t *testing.T) {
		root := testguard.CanonicalTempDir(t)
		primary := filepath.Join(root, "primary")
		alternate := filepath.Join(root, "alternate")
		device, inode, fileType := captureDirIdentity(t, primary)
		require.NoError(t, os.RemoveAll(primary))

		gw := candidateRecordWorktree(t, primary)
		require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
			State:         RelocationRecoveryMoveUnknown,
			AlternatePath: alternate,
			IdentityKnown: true,
			Device:        device,
			Inode:         inode,
			FileType:      fileType,
		}))

		assert.True(t, gw.SettleAbsentCandidateRecord(),
			"both candidates conclusively absent must discharge")
		assert.False(t, gw.HasUnresolvedRelocation(), "the record must clear")
	})

	t.Run("claim_stale no alternate primary absent", func(t *testing.T) {
		root := testguard.CanonicalTempDir(t)
		primary := filepath.Join(root, "primary")
		device, inode, fileType := captureDirIdentity(t, primary)
		require.NoError(t, os.RemoveAll(primary))

		gw := candidateRecordWorktree(t, primary)
		require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
			State:         RelocationRecoveryClaimStale,
			IdentityKnown: true,
			Device:        device,
			Inode:         inode,
			FileType:      fileType,
		}))

		assert.True(t, gw.SettleAbsentCandidateRecord(),
			"a sole conclusively-absent candidate must discharge")
		assert.False(t, gw.HasUnresolvedRelocation())
	})
}

// TestSettleAbsentCandidateRecord_Guards pins the precondition gate: the
// settle must not discharge when the record shape is not a candidate record,
// when no record exists, or when either candidate is not conclusively absent.
func TestSettleAbsentCandidateRecord_Guards(t *testing.T) {
	t.Run("no record", func(t *testing.T) {
		gw := candidateRecordWorktree(t, filepath.Join(testguard.CanonicalTempDir(t), "none"))
		assert.False(t, gw.SettleAbsentCandidateRecord())
		assert.False(t, gw.HasUnresolvedRelocation())
	})

	t.Run("cleanup_ready is not a candidate record", func(t *testing.T) {
		root := testguard.CanonicalTempDir(t)
		primary := filepath.Join(root, "primary")
		device, inode, fileType := captureDirIdentity(t, primary)
		require.NoError(t, os.RemoveAll(primary))
		gw := candidateRecordWorktree(t, primary)
		require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
			State:             RelocationRecoveryCleanupReady,
			IdentityKnown:     true,
			Device:            device,
			Inode:             inode,
			FileType:          fileType,
			CleanupGeneration: "0123456789abcdef0123456789abcdef",
		}))
		assert.False(t, gw.SettleAbsentCandidateRecord(),
			"cleanup_ready is owned by ValidateRelocationCleanupAdmission, not this settle")
		assert.True(t, gw.HasUnresolvedRelocation(), "the cleanup_ready record must stay")
	})

	t.Run("identity-unknown stall is owned by its own settle", func(t *testing.T) {
		root := testguard.CanonicalTempDir(t)
		primary := filepath.Join(root, "primary")
		gw := candidateRecordWorktree(t, primary)
		require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
			State: RelocationRecoveryStalled,
		}))
		assert.False(t, gw.SettleAbsentCandidateRecord(),
			"a bare identity-unknown stall is not a candidate record")
		assert.True(t, gw.HasUnresolvedRelocation())
	})

	t.Run("primary exists must not discharge", func(t *testing.T) {
		root := testguard.CanonicalTempDir(t)
		primary := filepath.Join(root, "primary")
		alternate := filepath.Join(root, "alternate")
		device, inode, fileType := captureDirIdentity(t, primary)
		// primary still exists; alternate never created.
		gw := candidateRecordWorktree(t, primary)
		require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
			State:         RelocationRecoveryMoveUnknown,
			AlternatePath: alternate,
			IdentityKnown: true,
			Device:        device,
			Inode:         inode,
			FileType:      fileType,
		}))
		assert.False(t, gw.SettleAbsentCandidateRecord(),
			"a present primary must not discharge even if identity mismatches")
		assert.True(t, gw.HasUnresolvedRelocation())
	})

	t.Run("primary absent but alternate exists must not discharge", func(t *testing.T) {
		root := testguard.CanonicalTempDir(t)
		primary := filepath.Join(root, "primary")
		alternate := filepath.Join(root, "alternate")
		device, inode, fileType := captureDirIdentity(t, primary)
		require.NoError(t, os.RemoveAll(primary))
		// alternate is a real directory (replacement), so it is not conclusively absent.
		_, _, _ = captureDirIdentity(t, alternate)
		gw := candidateRecordWorktree(t, primary)
		require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
			State:         RelocationRecoveryMoveUnknown,
			AlternatePath: alternate,
			IdentityKnown: true,
			Device:        device,
			Inode:         inode,
			FileType:      fileType,
		}))
		assert.False(t, gw.SettleAbsentCandidateRecord(),
			"a present alternate must not discharge even when the primary is gone")
		assert.True(t, gw.HasUnresolvedRelocation())
	})

	t.Run("non-ENOENT primary failure must not discharge", func(t *testing.T) {
		root := testguard.CanonicalTempDir(t)
		primary := filepath.Join(root, "primary")
		alternate := filepath.Join(root, "alternate")
		device, inode, fileType := captureDirIdentity(t, primary)
		require.NoError(t, os.RemoveAll(primary))
		gw := candidateRecordWorktree(t, primary)
		require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
			State:         RelocationRecoveryMoveUnknown,
			AlternatePath: alternate,
			IdentityKnown: true,
			Device:        device,
			Inode:         inode,
			FileType:      fileType,
		}))
		t.Cleanup(SetRelocationIdentityErrorForTest(primary, context.DeadlineExceeded))
		assert.False(t, gw.SettleAbsentCandidateRecord(),
			"a timed-out primary is unknown, not absent")
		assert.True(t, gw.HasUnresolvedRelocation())
	})
}
