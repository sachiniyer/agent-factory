package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"golang.org/x/sys/unix"
)

// cleanupReadyDirectoryWithGeneration creates a real directory carrying a
// durable cleanup-generation xattr (the durable identity a cleanup_ready record
// authorizes the kill path to delete) and returns its on-disk identity together
// with the installed generation. It is the on-disk precondition every
// generation-check regression below consumes.
func cleanupReadyDirectoryWithGeneration(t *testing.T, name string) (dir string, identity pathIdentity, generation string) {
	t.Helper()
	root := testguard.CanonicalTempDir(t)
	dir = filepath.Join(root, name)
	require.NoError(t, os.Mkdir(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "work.txt"), []byte("archived work"), 0o644))
	observed, err := inspectRelocationPathIdentity(dir)
	require.NoError(t, err)
	identity = observed
	installed, err := installCleanupGeneration(dir, observed)
	require.NoError(t, err)
	generation = installed
	return dir, identity, generation
}

// restoreCleanupReadyRecord loads a fresh worktree handle over path whose
// durable relocation record is cleanup_ready for identity/generation, with an
// optional alternate candidate path. It mirrors the record shape a repo-gone
// kill leaves for the kill path to consume.
func restoreCleanupReadyRecord(
	t *testing.T, repoPath, worktreePath string, identity pathIdentity, generation, alternate string,
) *GitWorktree {
	t.Helper()
	gw, err := NewGitWorktreeFromStorage(repoPath, worktreePath, "repo-gone", "af/repo-gone", "", false, true)
	require.NoError(t, err)
	require.NoError(t, gw.RestoreRelocationRecovery(RelocationRecovery{
		State:             RelocationRecoveryCleanupReady,
		IdentityKnown:     true,
		Device:            identity.device,
		Inode:             identity.inode,
		FileType:          identity.fileType,
		CleanupGeneration: generation,
		AlternatePath:     alternate,
	}))
	return gw
}

// assertCleanupStalledAfterGate pins the core regression at one gate: a
// context.DeadlineExceeded returned by requireCleanupPathIdentity must park the
// durable record as cleanup_stalled (NOT claim_stale), preserving the identity
// and generation so a fresh daemon restores it as cleanup_ready. It returns the
// captured cleanup_stalled record for any caller that wants to drive the
// restart re-arm and a follow-up claim.
func assertCleanupStalledAfterGate(
	t *testing.T, gw *GitWorktree, gateErr error, dir string, identity pathIdentity, generation string,
) RelocationRecovery {
	t.Helper()
	require.ErrorIs(t, gateErr, context.DeadlineExceeded,
		"a generation-check timeout must surface the deadline sentinel for the caller to retry")
	require.ErrorIs(t, gateErr, ErrRelocateStateUnknown,
		"a generation-check timeout is an unknown, fail-closed answer, not a settled cleanup")
	recovery, retained := gw.GetRelocationRecovery()
	require.True(t, retained, "a generation-check timeout must not drop the durable recovery record")
	require.Equal(t, RelocationRecoveryCleanupStalled, recovery.State,
		"a transient generation-check timeout must park as cleanup_stalled, never downgrade to claim_stale")
	require.True(t, recovery.IdentityKnown, "the stalled record must keep the cleanup-ready identity")
	require.Equal(t, generation, recovery.CleanupGeneration,
		"the stalled record must keep the durable cleanup generation")
	require.Equal(t, identity.device, recovery.Device)
	require.Equal(t, identity.inode, recovery.Inode)
	require.Equal(t, identity.fileType, recovery.FileType)
	return recovery
}

// assertRestartReArmsCleanupReady proves the durable half of the contract: an
// identity-qualified cleanup_stalled record restores as cleanup_ready when a
// fresh daemon loads it, so the kill path may retry the exact claimed archive
// — the behavior claim_stale permanently destroys.
func assertRestartReArmsCleanupReady(t *testing.T, repoPath, dir string, stalled RelocationRecovery) *GitWorktree {
	t.Helper()
	reloaded, err := NewGitWorktreeFromStorage(repoPath, dir, "repo-gone", "af/repo-gone", "", false, true)
	require.NoError(t, err)
	require.NoError(t, reloaded.RestoreRelocationRecovery(stalled),
		"an identity-qualified cleanup_stalled record must reload on restart")
	_, restored, ok := reloaded.RelocationSnapshot()
	require.True(t, ok)
	require.Equal(t, RelocationRecoveryCleanupReady, restored.State,
		"a fresh daemon must re-arm the exact cleanup obligation as cleanup_ready")
	require.Equal(t, stalled.CleanupGeneration, restored.CleanupGeneration)
	return reloaded
}

// SetRelocationIdentityErrorAfterNForTest makes the n-th (1-indexed) identity
// probe of one exact path return err; earlier and later probes fall through to
// the real inspector. The generation-check regression below arms a DeadlineExceeded
// on the SECOND probe of the worktree path: the gate's own identity probe (the
// first call) still succeeds, while the generation inspection's internal
// relocationPathIdentity call (the second) answers the transient timeout. That is
// the same requireCleanupPathIdentity error the bounded xattr read produces when a
// FUSE/NFS mount stalls, carried through the identical call path.

// TestClaimRelocationSource_GenerationTimeoutPreservesCleanupAuthorization is
// the core regression for the claim gate's cleanup_ready branch: a transient
// DeadlineExceeded from the bounded cleanup-generation read must not destroy the
// durable cleanup authorization. Before the fix, ClaimRelocationSource
// downgraded the record to claim_stale and a later claim reported
// cleanupAuthorized=false even though the on-disk xattr was unchanged.
func TestClaimRelocationSource_GenerationTimeoutPreservesCleanupAuthorization(t *testing.T) {
	dir, identity, generation := cleanupReadyDirectoryWithGeneration(t, "archive")
	repoPath := filepath.Join(filepath.Dir(dir), "missing-repo")
	gw := restoreCleanupReadyRecord(t, repoPath, dir, identity, generation, "")

	// The gate's identity probe succeeds (call #1); the generation inspection
	// times out on the second probe of the same path.
	restore := SetRelocationIdentityErrorAfterNForTest(dir, context.DeadlineExceeded, 2)
	t.Cleanup(restore)

	_, err := gw.ClaimRelocationSource()
	stalled := assertCleanupStalledAfterGate(t, gw, err, dir, identity, generation)

	// The restart re-arm and a follow-up claim prove the authorization survived:
	// the on-disk xattr is unchanged and a fresh daemon re-claims it authorized.
	reloaded := assertRestartReArmsCleanupReady(t, repoPath, dir, stalled)
	claim, err := reloaded.ClaimRelocationSource()
	require.NoError(t, err)
	require.True(t, claim.cleanupAuthorized,
		"after restart re-arm a valid on-disk generation must be re-claimed authorized")
	require.Equal(t, generation, claim.cleanupGeneration)
}

// TestRevalidateRelocationClaim_GenerationTimeoutPreservesCleanupAuthorization
// pins the claim-revalidation gate: an authorized claim whose generation
// recheck times out at a use boundary must park as cleanup_stalled, matching
// the sibling identity-probe branch in the same function — not downgrade to
// claim_stale as the buggy generation branch did.
func TestRevalidateRelocationClaim_GenerationTimeoutPreservesCleanupAuthorization(t *testing.T) {
	dir, identity, generation := cleanupReadyDirectoryWithGeneration(t, "archive")
	repoPath := filepath.Join(filepath.Dir(dir), "missing-repo")
	gw := restoreCleanupReadyRecord(t, repoPath, dir, identity, generation, "")
	claim, err := gw.ClaimRelocationSource()
	require.NoError(t, err)
	require.True(t, claim.cleanupAuthorized, "premise: the claim carried cleanup authorization")

	restore := SetRelocationIdentityErrorAfterNForTest(dir, context.DeadlineExceeded, 2)
	t.Cleanup(restore)

	revalidateErr := gw.RevalidateRelocationClaim(claim)
	stalled := assertCleanupStalledAfterGate(t, gw, revalidateErr, dir, identity, generation)
	// Contrast with the identity-probe sibling: an identity-probe timeout in
	// the same revalidation function parks cleanup_stalled too. A generation-
	// probe timeout must not be the one branch that downgrades.
	assertRestartReArmsCleanupReady(t, repoPath, dir, stalled)
}

// TestValidateRelocationCleanupAdmission_GenerationTimeoutPreservesCleanupAuthorization
// pins the admission gate's generation check. Before the fix the admission
// downgraded a still-valid cleanup_ready record to claim_stale on a transient
// xattr-read timeout, after which the kill refused forever and the archived
// directory was never reaped automatically.
func TestValidateRelocationCleanupAdmission_GenerationTimeoutPreservesCleanupAuthorization(t *testing.T) {
	dir, identity, generation := cleanupReadyDirectoryWithGeneration(t, "archive")
	repoPath := filepath.Join(filepath.Dir(dir), "missing-repo")
	gw := restoreCleanupReadyRecord(t, repoPath, dir, identity, generation, "")

	restore := SetRelocationIdentityErrorAfterNForTest(dir, context.DeadlineExceeded, 2)
	t.Cleanup(restore)

	admissionErr := gw.ValidateRelocationCleanupAdmission()
	stalled := assertCleanupStalledAfterGate(t, gw, admissionErr, dir, identity, generation)

	// After restart re-arm the on-disk xattr is still valid and the origin repo
	// is still gone, so admission succeeds — the end-to-end recovery the
	// claim_stale downgrade permanently blocked.
	reloaded := assertRestartReArmsCleanupReady(t, repoPath, dir, stalled)
	require.NoError(t, reloaded.ValidateRelocationCleanupAdmission(),
		"after restart re-arm a valid generation and gone origin must admit cleanup")
}

// TestClaimRelocationSource_CandidateResolutionGenerationTimeoutPreservesAuthorization
// pins the two cleanup_ready generation-check branches inside
// resolveCandidateRecordLocked (primary-match and alternate-selection). A
// transient generation-check timeout on either candidate must park as
// cleanup_stalled rather than downgrade the record to claim_stale, so the
// alternate remains for the next claim to arbitrate.
func TestClaimRelocationSource_CandidateResolutionGenerationTimeoutPreservesAuthorization(t *testing.T) {
	t.Run("primary match", func(t *testing.T) {
		dir, identity, generation := cleanupReadyDirectoryWithGeneration(t, "archive")
		repoPath := filepath.Join(filepath.Dir(dir), "missing-repo")
		alternate := filepath.Join(filepath.Dir(dir), "candidate-alternate")
		gw := restoreCleanupReadyRecord(t, repoPath, dir, identity, generation, alternate)

		restore := SetRelocationIdentityErrorAfterNForTest(dir, context.DeadlineExceeded, 2)
		t.Cleanup(restore)

		_, err := gw.ClaimRelocationSource()
		stalled := assertCleanupStalledAfterGate(t, gw, err, dir, identity, generation)
		require.Equal(t, alternate, stalled.AlternatePath,
			"the alternate candidate must survive a transient primary generation timeout")
		assertRestartReArmsCleanupReady(t, repoPath, dir, stalled)
	})

	t.Run("alternate selection", func(t *testing.T) {
		// The primary is conclusively absent; the identity-qualified alternate
		// carries the durable generation. ClaimRelocationSource selects the
		// alternate and runs its generation check — the exact branch site 3 of
		// the bug occupies.
		altDir, identity, generation := cleanupReadyDirectoryWithGeneration(t, "alternate")
		repoPath := filepath.Join(filepath.Dir(altDir), "missing-repo")
		primary := filepath.Join(filepath.Dir(altDir), "absent-primary")
		gw := restoreCleanupReadyRecord(t, repoPath, primary, identity, generation, altDir)

		restore := SetRelocationIdentityErrorAfterNForTest(altDir, context.DeadlineExceeded, 2)
		t.Cleanup(restore)

		_, err := gw.ClaimRelocationSource()
		stalled := assertCleanupStalledAfterGate(t, gw, err, altDir, identity, generation)
		require.Equal(t, primary, gw.GetWorktreePath(),
			"a transient alternate generation timeout must not switch the worktree path")
		assertRestartReArmsCleanupReady(t, repoPath, primary, stalled)
	})
}

// installGenerationReadDeadlineForTest is the faithful reproduction of the bug:
// the cleanup-generation xattr read (the bounded operation whose
// context.DeadlineExceeded the cleanup_ready generation-check gates must
// classify as transient) blocks past the narrowed relocation-identity deadline,
// exactly like a stalled FUSE/NFS mount. The path-identity probe still
// succeeds, so only the generation read times out — the partial-mount wedge
// the bug targets. The returned releaseAndWait unblocks the stalled worker and
// waits for it to fully exit and unpublish its process-global flight, so a
// later gate on the same path probes afresh and the generation seam is
// restored race-free. t.Cleanup guarantees this even on a fatal that never
// reached releaseAndWait.
func installGenerationReadDeadlineForTest(t *testing.T, path string) (releaseAndWait func()) {
	t.Helper()
	useRelocationIdentityTimeoutForTest(t, 25*time.Millisecond)
	realRead := cleanupGenerationRead
	release := make(chan struct{})
	var started atomic.Bool
	var releaseOnce sync.Once
	cleanupGenerationRead = func(fd int, name string, dest []byte) (int, error) {
		if started.CompareAndSwap(false, true) {
			<-release
		}
		return realRead(fd, name, dest)
	}
	releaseAndWait = func() {
		// Grab the in-flight fence WHILE the worker is still blocked, so the
		// wait below synchronizes on the worker's full exit rather than racing
		// a fence that unpublishes between the grab and the receive.
		cleanupInspectionFlights.Lock()
		fence := cleanupInspectionFlights.byPath[path]
		cleanupInspectionFlights.Unlock()
		releaseOnce.Do(func() { close(release) })
		if fence != nil {
			<-fence.done
		}
	}
	t.Cleanup(func() {
		releaseAndWait()
		cleanupGenerationRead = realRead
	})
	return releaseAndWait
}

// TestClaimRelocationSource_GenerationReadDeadlinePreservesAuthorization is the
// faithful, end-to-end reproduction the bug report describes: the real bounded
// xattr-read timer fires (not a seam return), the DeadlineExceeded flows
// through requireCleanupPathIdentity, and the claim gate must park the record
// as cleanup_stalled. Across a restart the record re-arms as cleanup_ready and
// a follow-up claim re-obtains the authorization — proving the deadline path
// itself, not just its error sentinel.
func TestClaimRelocationSource_GenerationReadDeadlinePreservesAuthorization(t *testing.T) {
	dir, identity, generation := cleanupReadyDirectoryWithGeneration(t, "archive")
	repoPath := filepath.Join(filepath.Dir(dir), "missing-repo")
	gw := restoreCleanupReadyRecord(t, repoPath, dir, identity, generation, "")

	releaseAndWait := installGenerationReadDeadlineForTest(t, dir)

	_, err := gw.ClaimRelocationSource()
	stalled := assertCleanupStalledAfterGate(t, gw, err, dir, identity, generation)

	// Release the stalled worker and wait for its flight to unpublish so the
	// worktree path is probeable afresh on the restart-reloaded handle.
	releaseAndWait()
	// The on-disk xattr was never touched by the timeout.
	directory, derr := os.Open(dir)
	require.NoError(t, derr)
	stored, serr := cleanupGenerationFromFile(directory)
	directory.Close()
	require.NoError(t, serr)
	require.Equal(t, generation, stored, "the timeout must not mutate the durable generation xattr")

	reloaded := assertRestartReArmsCleanupReady(t, repoPath, dir, stalled)
	claim, err := reloaded.ClaimRelocationSource()
	require.NoError(t, err)
	require.True(t, claim.cleanupAuthorized,
		"after the stall clears and the record re-arms, the unchanged xattr must re-authorize cleanup")
	require.Equal(t, generation, claim.cleanupGeneration)
}

// TestValidateRelocationCleanupAdmission_ConclusiveGenerationChangeDowngradesClaimStale
// guards the scope of the fix: a CONCLUSIVE generation change (a different,
// valid on-disk generation xattr) is not a transient timeout and must still
// downgrade the record to claim_stale. Only context.DeadlineExceeded is
// classified as transient; the fix must not widen the preserve path to every
// generation-read failure.
func TestValidateRelocationCleanupAdmission_ConclusiveGenerationChangeDowngradesClaimStale(t *testing.T) {
	dir, identity, generation := cleanupReadyDirectoryWithGeneration(t, "archive")
	repoPath := filepath.Join(filepath.Dir(dir), "missing-repo")
	gw := restoreCleanupReadyRecord(t, repoPath, dir, identity, generation, "")

	const changed = "fedcba9876543210fedcba9876543210"
	if changed == generation {
		t.Skip("random installed generation collided with the test's fixed changed value")
	}
	require.NoError(t, unix.Setxattr(dir, cleanupGenerationXattr, []byte(changed), 0))

	err := gw.ValidateRelocationCleanupAdmission()
	require.ErrorIs(t, err, ErrRelocateStateUnknown)
	require.False(t, errors.Is(err, context.DeadlineExceeded),
		"a real generation change is not a transient timeout")
	recovery, retained := gw.GetRelocationRecovery()
	require.True(t, retained)
	assert.Equal(t, RelocationRecoveryClaimStale, recovery.State,
		"a conclusive generation change must still downgrade to claim_stale")
}
