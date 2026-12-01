package git

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests pin the #8066 crash-window fix: af's `git branch` makes the ref
// durable, and branchCreatedByUs — which authorizes Cleanup() to `branch -D`
// that ref — must be made durable on that same success, BEFORE the unbounded
// `worktree add` opens the window in which a SIGKILL/OOM can strand a durable
// ref beside a persisted `false`. The reload (RebuildFromExistingBranch) has no
// self-healing by design ("DESTRUCTION REQUIRES POSITIVE EVIDENCE"), so a lost
// known-true fact is uncorrectable: a same-title retry adopts the branch as
// foreign, and neither kill, `af reset`, nor any later Cleanup() ever deletes
// it — the orphan/leak the project already fixed for every Go-visible failure
// shape, now reachable through process death alone.
//
// The crash itself is simulated through the durable seam the daemon uses: the
// notify callback is the whole-row persist af fires after `git branch` success.
// A failing `worktree add` (an occupied destination, exactly the create-then-fail
// shape #8064 T1 already pins) plays the role of "the add never completed" — the
// ref is durable, the worktree is not — and the reloaded handle is reconstructed
// from whatever the durable record says, the way instance_data.go reloads it.

// freshRebuildFixture is the common shard of the crash-window repro: a real repo
// with an initial commit, plus a GitWorktree handle for a vanished worktree whose
// recorded branch is also gone (the Lost-recovery fresh-rebuild state). It
// returns the handle, the worktree path, the branch name and the real git binary
// (used so a shadowed PATH cannot mask the ref/worktree assertions).
func freshRebuildFixture(t *testing.T, branch string) (*GitWorktree, string, string, string) {
	t.Helper()
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	worktreePath := filepath.Join(t.TempDir(), "wt")
	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "crash-window", branch, "", false, false)
	require.NoError(t, err)
	return gw, worktreePath, branch, realGit
}

// occupyWorktreePath places a non-empty directory at path so `git worktree add`
// refuses AFTER af's `git branch` has already created the ref — the
// create-then-fail shape that exposes the crash window without an actual
// SIGKILL. It mirrors TestSetup_OccupiedDestinationStillDeletesTheCreatedBranch's
// fixture.
func occupyWorktreePath(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(path, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(path, "occupant.txt"),
		[]byte("pre-existing"), 0o644))
}

// TestRebuildFreshFromRecordedBase_ArmsBranchOwnershipBeforeWorktreeAdd pins the
// ORDERING the fix lives or dies by: the durable row-persist notify must fire in
// the window between `git branch` success (the ref is durable) and `worktree add`
// (the worktree does not yet exist). Firing after the add would leave the whole
// unbounded add as the crash window; firing before `git branch` would persist
// ownership of a ref af has not yet proved it created. The notify runs the
// assertions itself, so a later reordering that moves the arm out of the window
// fails at the moment the durability claim is wrong.
func TestRebuildFreshFromRecordedBase_ArmsBranchOwnershipBeforeWorktreeAdd(t *testing.T) {
	gw, _, branch, realGit := freshRebuildFixture(t, "af/crash-window/ordering")
	repoRoot := gw.repoPath

	var captured bool
	gw.SetBranchOwnershipNotify(func() error {
		// The ref exists because `git branch -- <b> <base>` already ran.
		assert.True(t, branchExists(t, realGit, repoRoot, branch),
			"the durable arm must fire AFTER git branch created the ref")
		// The worktree does NOT exist yet: worktree add has not run. This is the
		// crash window the arm exists to close, so asserting it here proves the
		// arm lands inside the window rather than after the add completes.
		_, statErr := os.Stat(gw.worktreePath)
		assert.True(t, os.IsNotExist(statErr),
			"the durable arm must fire BEFORE worktree add; the worktree should not exist yet: %v", statErr)
		captured = gw.BranchCreatedByUs()
		return nil
	})

	// A successful rebuild: the notify fires inside the window (ref durable,
	// worktree not yet created), then `worktree add` places it. Asserting the
	// worktree is missing AT notify time is what proves the arm precedes the add.
	require.NoError(t, runBounded(t, 60*time.Second, "RebuildFreshFromRecordedBase", gw.RebuildFreshFromRecordedBase),
		"the rebuild must succeed when the add is unobstructed")

	require.True(t, captured,
		"the durable arm must have fired with the in-memory flag already true, inside the crash window")
	assert.True(t, gw.BranchCreatedByUs(),
		"the in-memory flag must hold the success af's git branch command proved")
	_, statErr := os.Stat(gw.worktreePath)
	require.NoError(t, statErr,
		"the worktree must exist once the rebuild's worktree add has run")
	// Clean up the placement so the shared repo dir stays tidy.
	_, _ = runBoundedCleanup(t, gw)
}

// TestRebuildFreshFromRecordedBase_DurableArmPreventsCrashWindowOrphan is the
// end-to-end repro of the fix. af rebuilds the worktree fresh (git branch +
// worktree add); the durable row-persist notify fires before the add, recording
// branchCreatedByUs=true beside the durable ref. The add then fails (occupied
// destination — the create-then-fail shape that stands in for a SIGKILL mid-add:
// ref durable, worktree not). The daemon dies and reloads the row, which now says
// true; the existing-branch recovery preserves true; and Cleanup() deletes the
// af-created branch instead of orphaning it.
func TestRebuildFreshFromRecordedBase_DurableArmPreventsCrashWindowOrphan(t *testing.T) {
	gw, worktreePath, branch, realGit := freshRebuildFixture(t, "af/crash-window/arm")
	repoRoot := gw.repoPath

	// The daemon's whole-row persist: the notify records the freshly-flipped flag
	// the way persistInstanceData would, capturing it before the add opens.
	var persistedBranchCreatedByUs bool
	gw.SetBranchOwnershipNotify(func() error {
		persistedBranchCreatedByUs = gw.BranchCreatedByUs()
		return nil
	})

	occupyWorktreePath(t, worktreePath)
	rebuildErr := runBounded(t, 60*time.Second, "RebuildFreshFromRecordedBase", gw.RebuildFreshFromRecordedBase)
	require.Error(t, rebuildErr, "the occupied destination must fail the add after the ref was created")
	require.True(t, persistedBranchCreatedByUs,
		"the durable record must carry branchCreatedByUs=true before the add opened the crash window")
	require.True(t, branchExists(t, realGit, repoRoot, branch),
		"the ref af created with its own command must survive the failed add")

	// --- Simulate the daemon restart: reload the row from the durable record,
	// which now says true (the fix), against the ref that survived. ---
	require.NoError(t, os.RemoveAll(worktreePath), "clear the occupant to model the absent worktree on restart")
	reloaded, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "crash-window", branch, "", false, persistedBranchCreatedByUs)
	require.NoError(t, err)
	require.True(t, reloaded.BranchCreatedByUs(),
		"the reloaded handle must carry the durable true the notify armed")

	// The recovery routes to the existing-branch path (the ref exists), which
	// preserves — not re-derives — the persisted flag.
	require.NoError(t, runBounded(t, 60*time.Second, "RebuildFromExistingBranch", reloaded.RebuildFromExistingBranch),
		"the existing-branch recovery must recreate the worktree from the survived ref")
	assert.True(t, reloaded.BranchCreatedByUs(),
		"the existing-branch recovery must preserve the durable true — the reload path with no self-healing")

	// Cleanup() reads the preserved true as deletion authority and removes the
	// af-created branch. Without the durable arm this is exactly the orphan.
	_, cleanupErr := runBoundedCleanup(t, reloaded)
	require.NoError(t, cleanupErr)
	assert.False(t, branchExists(t, realGit, repoRoot, branch),
		"Cleanup() must `branch -D` the ref af created — the durable true arms it across the crash")
}

// TestRebuildFreshFromRecordedBase_FailedOwnershipPersistFailsRebuildClosed pins
// the fail-closed contract: a durable arm that cannot land must not proceed into
// the unbounded `worktree add` with the ownership fact still unstated on disk.
// The rebuild returns an error after `git branch` already succeeded (the ref is
// durable), the worktree is NOT created, and the in-memory flag stays true so an
// in-process Cleanup() still deletes the ref af just made — the retry's
// discharge checkpoint then re-arms the durable true on the next attempt.
func TestRebuildFreshFromRecordedBase_FailedOwnershipPersistFailsRebuildClosed(t *testing.T) {
	gw, worktreePath, branch, realGit := freshRebuildFixture(t, "af/crash-window/failclosed")
	repoRoot := gw.repoPath

	persistFailed := errors.New("disk full: cannot make branch ownership durable")
	gw.SetBranchOwnershipNotify(func() error { return persistFailed })

	rebuildErr := runBounded(t, 60*time.Second, "RebuildFreshFromRecordedBase", gw.RebuildFreshFromRecordedBase)
	require.ErrorIs(t, rebuildErr, persistFailed,
		"a failed durable arm must fail the rebuild closed before the unbounded add opens")

	// `git branch` succeeded before the arm fired, so the ref is durable; the
	// worktree add never ran (the rebuild returned before it).
	require.True(t, branchExists(t, realGit, repoRoot, branch),
		"the ref af created with its own command must survive the failed durable arm")
	_, statErr := os.Stat(worktreePath)
	assert.True(t, os.IsNotExist(statErr),
		"the unbounded worktree add must not run after the durable arm failed: %v", statErr)
	assert.True(t, gw.BranchCreatedByUs(),
		"the in-memory flag stays true (af's command succeeded) so an in-process Cleanup deletes the ref")

	// In-process Cleanup() reads the in-memory true and removes the af-created
	// ref — the retry's safety net while the durable arm is being retried.
	_, cleanupErr := runBoundedCleanup(t, gw)
	require.NoError(t, cleanupErr)
	assert.False(t, branchExists(t, realGit, repoRoot, branch),
		"the in-memory true arms an in-process Cleanup to delete the ref the failed arm could not record")
}

// TestSetup_FreshCreateArmsBranchOwnershipBeforeWorktreeAdd pins the sibling
// call site (#8066 applied the identical git branch + flag-flip split to
// setupNewWorktree): the durable arm fires inside the crash window on the create
// path too, so a daemon that has installed a writer (every recover/respawn entry
// point does) cannot strand an af-created branch through a SIGKILL during the
// create's `worktree add`.
func TestSetup_FreshCreateArmsBranchOwnershipBeforeWorktreeAdd(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	worktreePath := filepath.Join(t.TempDir(), "wt")
	const branch = "af/crash-window/create"

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "crash-window-create", branch, "", false, false)
	require.NoError(t, err)

	var fired, captured bool
	gw.SetBranchOwnershipNotify(func() error {
		fired = true
		// The ref exists (af's git branch ran) and the worktree does not yet
		// (worktree add has not run) — the arm lands inside the window.
		assert.True(t, branchExists(t, realGit, repoRoot, branch),
			"the durable arm must fire AFTER git branch created the ref on the create path too")
		_, statErr := os.Stat(worktreePath)
		assert.True(t, os.IsNotExist(statErr),
			"the durable arm must fire BEFORE worktree add on the create path: %v", statErr)
		captured = gw.BranchCreatedByUs()
		return nil
	})

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup))
	require.True(t, fired, "the durable arm must fire on the create path when a writer is installed")
	require.True(t, captured, "the arm must capture the in-memory true af's git branch proved")
	assert.True(t, gw.BranchCreatedByUs(), "Setup created the branch, so it owns it")
}

// runBoundedCleanup runs Cleanup under the bound used by the create/rebuild
// tests so a stalled git command cannot hang the test (#3424).
func runBoundedCleanup(t *testing.T, gw *GitWorktree) (CleanupState, error) {
	t.Helper()
	var state CleanupState
	var err error
	_ = runBounded(t, 60*time.Second, "Cleanup", func() error {
		state, err = gw.Cleanup()
		return err
	})
	return state, err
}
