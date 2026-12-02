package git

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests pin the #8066/#8075 crash-window contract: af's `git branch`
// makes the ref durable, and branchCreatedByUs — which authorizes Cleanup() to
// `branch -D` that ref — must be made durable on that same success, BEFORE the
// unbounded `worktree add` opens the window in which a SIGKILL/OOM can strand
// a durable ref beside a persisted `false`. And if that arm itself fails, the
// ref af just created is rolled back — one atomic compare-and-delete — so no
// state persists where an af-created ref sits beside a durable "not ours"
// (#8075). The reload (RebuildFromExistingBranch) has no self-healing by
// design ("DESTRUCTION REQUIRES POSITIVE EVIDENCE"), so a lost known-true fact
// is uncorrectable: a same-title retry adopts the branch as foreign, and
// neither kill, `af reset`, nor any later Cleanup() ever deletes it — the
// orphan/leak the project already fixed for every Go-visible failure shape,
// now reachable through process death alone.
//
// The crash itself is simulated through the durable seam the daemon uses: the
// notify callback is the whole-row persist af fires after `git branch` success
// — and again before every unbounded `worktree add` on a ref the flag already
// owns, including the RebuildFromExistingBranch retry. A failing `worktree
// add` (an occupied destination, exactly the create-then-fail shape #8064 T1
// already pins) plays the role of "the add never completed" — the ref is
// durable, the worktree is not — and the reloaded handle is reconstructed from
// whatever the durable record says, the way instance_data.go reloads it.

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

	// After the rebuild's gate, which since #8082 refuses an occupant already there.
	plantAfterSetupGateOnce(t, func() { occupyWorktreePath(t, worktreePath) })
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

// TestRebuildFreshFromRecordedBase_FailedOwnershipPersistRollsBackTheRef pins
// the #8075 fail-closed contract: a durable arm that cannot land must not
// proceed into the unbounded `worktree add`, and it must not leave the ref af
// just created beside the durable `false` the row still carries — that pair is
// the orphan a crash would otherwise reload. The ref is therefore rolled back
// as one atomic compare-and-delete: removed only while it still names the
// commit af created it at. The rebuild fails, the worktree is never added, the
// in-memory flag follows the rollback to false — and a retry rebuilds from the
// pre-attempt state rather than beside a stranded ref.
func TestRebuildFreshFromRecordedBase_FailedOwnershipPersistRollsBackTheRef(t *testing.T) {
	gw, worktreePath, branch, realGit := freshRebuildFixture(t, "af/crash-window/failclosed")
	repoRoot := gw.repoPath

	persistFailed := errors.New("disk full: cannot make branch ownership durable")
	gw.SetBranchOwnershipNotify(func() error { return persistFailed })

	rebuildErr := runBounded(t, 60*time.Second, "RebuildFreshFromRecordedBase", gw.RebuildFreshFromRecordedBase)
	require.ErrorIs(t, rebuildErr, persistFailed,
		"a failed durable arm must fail the rebuild closed before the unbounded add opens")
	assert.Contains(t, rebuildErr.Error(), "rolled back",
		"the error must say the ref af created was rolled back, so a retry's outcome is predictable")

	// `git branch` succeeded before the arm fired — and the rollback removed
	// exactly that ref: the durable `false` now faces no af-created ref to
	// orphan. The worktree add never ran.
	require.False(t, branchExists(t, realGit, repoRoot, branch),
		"the failed arm must roll back the ref af created — the row still says not-ours")
	_, statErr := os.Stat(worktreePath)
	assert.True(t, os.IsNotExist(statErr),
		"the unbounded worktree add must not run after the durable arm failed: %v", statErr)
	assert.False(t, gw.BranchCreatedByUs(),
		"the in-memory flag follows the rollback: nothing af owns survives")

	// The rollback restores the pre-attempt state: a retry through the same
	// fresh path — with the durable writer now healthy — recreates the branch
	// and arms it cleanly.
	gw.SetBranchOwnershipNotify(func() error { return nil })
	require.NoError(t, runBounded(t, 60*time.Second, "RebuildFreshFromRecordedBase", gw.RebuildFreshFromRecordedBase),
		"the retry after a rolled-back arm rebuilds from the pre-attempt state")
	assert.True(t, gw.BranchCreatedByUs(), "the retry owns the branch it creates")
	_, statErr = os.Stat(worktreePath)
	require.NoError(t, statErr, "the retry's worktree add must place the worktree")
	_, _ = runBoundedCleanup(t, gw)
}

// TestRebuildFreshFromRecordedBase_FailedArmKeepsAMovedRef pins the "only
// while it still names the commit af created it at" half of the rollback: the
// compare-and-delete must REFUSE to remove a ref that moved off the recorded
// base — it may now carry work that is no longer af's to destroy. The rebuild
// still fails closed, the ref is kept, the flag drops (nothing may `branch -D`
// a ref af no longer provably owns), and the error names it for repair.
func TestRebuildFreshFromRecordedBase_FailedArmKeepsAMovedRef(t *testing.T) {
	gw, worktreePath, branch, realGit := freshRebuildFixture(t, "af/crash-window/moved")
	repoRoot := gw.repoPath

	persistFailed := errors.New("disk full: cannot make branch ownership durable")
	var movedSHA string
	gw.SetBranchOwnershipNotify(func() error {
		// A third party moves the ref off the commit af created it at — the
		// window the compare-and-delete exists to protect: between `git branch`
		// and the failed arm's rollback the ref stopped naming af's commit.
		runGit(t, repoRoot, "commit", "--allow-empty", "-m", "foreign work")
		runGit(t, repoRoot, "update-ref", "refs/heads/"+branch, "HEAD")
		movedSHA = gitOut(t, realGit, repoRoot, "rev-parse", "HEAD")
		return persistFailed
	})

	rebuildErr := runBounded(t, 60*time.Second, "RebuildFreshFromRecordedBase", gw.RebuildFreshFromRecordedBase)
	require.ErrorIs(t, rebuildErr, persistFailed)
	assert.Contains(t, rebuildErr.Error(), branch,
		"a kept ref must be named in the failure so an operator can repair it")
	assert.Contains(t, rebuildErr.Error(), "moved",
		"the failure must say WHY the ref was kept: it no longer names af's commit")

	require.True(t, branchExists(t, realGit, repoRoot, branch),
		"a ref that moved off the commit af created is kept, never force-deleted")
	assert.Equal(t, movedSHA, gitOut(t, realGit, repoRoot, "rev-parse", branch),
		"the kept ref still names the commit it moved to — af destroys nothing it cannot prove")
	_, statErr := os.Stat(worktreePath)
	assert.True(t, os.IsNotExist(statErr), "the add must not run after the durable arm failed")
	assert.False(t, gw.BranchCreatedByUs(),
		"a ref af cannot prove is still its own loses deletion authority entirely")
}

// TestRebuildFreshFromRecordedBase_FailedArmKeepsRefWhenDeleteFails covers the
// residual the compare-and-delete cannot close: the ref still names the commit
// af created it at, but the delete itself failed. The ref is kept — it is
// provably still af's — so the in-memory flag stays true and an in-process
// Cleanup() retains deletion authority over it; the durable record is
// re-armed by the next attempt's own pre-add checkpoint.
func TestRebuildFreshFromRecordedBase_FailedArmKeepsRefWhenDeleteFails(t *testing.T) {
	gw, _, branch, realGit := freshRebuildFixture(t, "af/crash-window/kept")
	repoRoot := gw.repoPath

	// update-ref fails (the compare-and-delete's only command) while every
	// other git command delegates to the real binary — a ref lock or an fs
	// error class that leaves the ref provably at the base af created it at.
	failUpdateRefOnPath(t)

	persistFailed := errors.New("disk full: cannot make branch ownership durable")
	gw.SetBranchOwnershipNotify(func() error { return persistFailed })

	rebuildErr := runBounded(t, 60*time.Second, "RebuildFreshFromRecordedBase", gw.RebuildFreshFromRecordedBase)
	require.ErrorIs(t, rebuildErr, persistFailed)
	assert.Contains(t, rebuildErr.Error(), branch,
		"a kept ref must be named in the failure so an operator can repair it")

	require.True(t, branchExists(t, realGit, repoRoot, branch),
		"a delete that failed while the ref still names af's commit keeps the ref — it is provably af's")
	assert.True(t, gw.BranchCreatedByUs(),
		"the ref is still exactly the one af made, so the in-memory flag keeps deletion authority")

	// The retained flag is the safety net: an in-process Cleanup() still
	// `branch -D`s the ref the failed arm could not record.
	_, cleanupErr := runBoundedCleanup(t, gw)
	require.NoError(t, cleanupErr)
	assert.False(t, branchExists(t, realGit, repoRoot, branch),
		"the in-process Cleanup removes the still-af-owned ref the rollback could not")
}

// failUpdateRefOnPath puts a `git` earlier on PATH that fails only
// `update-ref` — the compare-and-delete the failed arm's rollback runs — and
// delegates everything else, so the rollback sees a ref it still owns but
// cannot remove. Mirrors stallGitSubcommand's delegation pattern.
func failUpdateRefOnPath(t *testing.T) {
	t.Helper()
	realGit := realGitPath(t)
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
for a in "$@"; do
  if [ "$a" = "update-ref" ]; then
    echo "forced update-ref failure" >&2
    exit 1
  fi
done
exec %q "$@"
`, realGit)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestRebuildFromExistingBranch_ReArmsOwnershipBeforeWorktreeAdd pins the
// second half of the property: ownership must be durable before EVERY
// unbounded `worktree add` on a ref af owns, including the retry through
// RebuildFromExistingBranch. The retry shape is an in-memory true beside a
// durable `false` — what a failed fresh-rebuild arm leaves behind when its
// ref was kept — so the same checkpoint must re-fire here before the add.
func TestRebuildFromExistingBranch_ReArmsOwnershipBeforeWorktreeAdd(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	worktreePath := filepath.Join(t.TempDir(), "wt")
	const branch = "af/crash-window/rearm"
	// The ref af's earlier `git branch` made: it exists, and the in-memory
	// flag reads true — the durable record behind it may still say false,
	// which is exactly what this arm re-asserts.
	runGit(t, repoRoot, "branch", "--", branch, "HEAD")
	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "crash-window", branch, "", false, true)
	require.NoError(t, err)

	var fired, captured bool
	gw.SetBranchOwnershipNotify(func() error {
		fired = true
		_, statErr := os.Stat(worktreePath)
		assert.True(t, os.IsNotExist(statErr),
			"the re-arm must fire BEFORE the existing-branch path's worktree add: %v", statErr)
		captured = gw.BranchCreatedByUs()
		return nil
	})

	require.NoError(t, runBounded(t, 60*time.Second, "RebuildFromExistingBranch", gw.RebuildFromExistingBranch))
	require.True(t, fired,
		"the durable arm must fire on the existing-branch path for an af-owned ref")
	assert.True(t, captured,
		"the arm must observe the in-memory true, re-arming the durable record")
	assert.True(t, gw.BranchCreatedByUs(), "the rebuild preserves the af-owned flag")
	_, _ = runBoundedCleanup(t, gw)
}

// TestRebuildFromExistingBranch_FailedArmFailsClosedKeepsRef pins the asymmetry
// with the fresh path: a failed arm here fails the rebuild closed but NEVER
// rolls the ref back — this ref predates the attempt and may carry the agent's
// own commits, so keeping it is the only honest outcome. The flag stays true:
// it is still af's ref.
func TestRebuildFromExistingBranch_FailedArmFailsClosedKeepsRef(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	worktreePath := filepath.Join(t.TempDir(), "wt")
	const branch = "af/crash-window/keep-existing"
	runGit(t, repoRoot, "branch", "--", branch, "HEAD")
	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "crash-window", branch, "", false, true)
	require.NoError(t, err)

	persistFailed := errors.New("disk full: cannot make branch ownership durable")
	gw.SetBranchOwnershipNotify(func() error { return persistFailed })

	rebuildErr := runBounded(t, 60*time.Second, "RebuildFromExistingBranch", gw.RebuildFromExistingBranch)
	require.ErrorIs(t, rebuildErr, persistFailed,
		"a failed durable arm must fail the rebuild closed before the unbounded add opens")
	require.True(t, branchExists(t, realGit, repoRoot, branch),
		"the pre-existing ref is kept — rollback only ever removes a ref af created moments earlier")
	_, statErr := os.Stat(worktreePath)
	assert.True(t, os.IsNotExist(statErr),
		"the unbounded worktree add must not run after the durable arm failed: %v", statErr)
	assert.True(t, gw.BranchCreatedByUs(),
		"the flag stays true — the ref is still af's, so in-process authority and the retry both keep it")
}

// TestRebuildFromExistingBranch_ForeignRefSkipsTheArm pins the negative half:
// a ref the durable record says af does NOT own gets no arm at all — there is
// no ownership fact to re-assert — and the rebuild proceeds on the record's
// authority alone, exactly as before.
func TestRebuildFromExistingBranch_ForeignRefSkipsTheArm(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	worktreePath := filepath.Join(t.TempDir(), "wt")
	const branch = "af/crash-window/foreign"
	runGit(t, repoRoot, "branch", "--", branch, "HEAD")
	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "crash-window", branch, "", false, false)
	require.NoError(t, err)

	fired := false
	gw.SetBranchOwnershipNotify(func() error {
		fired = true
		return nil
	})

	require.NoError(t, runBounded(t, 60*time.Second, "RebuildFromExistingBranch", gw.RebuildFromExistingBranch))
	assert.False(t, fired, "a ref the record says is not af's gets no ownership arm")
	_, statErr := os.Stat(worktreePath)
	require.NoError(t, statErr, "the rebuild must still place the worktree")
	_, _ = runBoundedCleanup(t, gw)
}

// TestSetup_FreshCreateArmsBranchOwnershipBeforeWorktreeAdd pins the sibling
// call site (#8066 applied the identical git branch + flag-flip split to
// setupNewWorktree): the arm fires inside the crash window on the create path
// too when a writer is installed. No production create path installs one — the
// entry points that do are the recover/respawn ones — so this test installs
// its own to keep the ordering contract pinned where it is enforced.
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
