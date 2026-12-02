package git

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #8064 T1: an af-created branch leaked when `worktree add -b` created the ref
// and THEN failed.
//
// #8060 moved branchCreatedByUs off entry-to-setupNewWorktree (where a refusal
// below it could hand Cleanup() deletion authority over a branch af never
// made) to after a successful `worktree add -b`. But `worktree add -b` creates
// the ref first and can still fail afterwards: a post-checkout hook's non-zero
// exit makes git 2.43 exit 3 AFTER creating both the branch and the worktree,
// and a non-empty directory at the destination makes it exit 128 after
// creating the branch. In both shapes the flag stayed false, so Cleanup()
// removed the worktree but kept the branch — and a same-title retry's probe
// then reported determinate-exists, reusing the branch as "not ours" so
// neither kill nor `af reset` ever deleted it.
//
// The fix creates the ref with `git branch <b> <base>` and flips the flag on
// THAT command's success — the ref either exists because af made it or the
// command refused and made nothing — then runs `worktree add <path> <b>`.
// These tests pin both halves of the contract through real git: a branch af's
// own command created is deleted by Cleanup() even though the create command
// failed afterwards, and a branch af did NOT create is never flagged or
// deleted through the identical failure shape.

// failingPostCheckoutHook installs a git post-checkout hook that always exits
// 3 into the repo's core.hooksPath. `worktree add` runs it after creating the
// ref and checking out the tree, reproducing the create-then-fail shape. Any
// checkout the fixture itself performs must run BEFORE this is installed —
// git runs the same hook for `git checkout`.
func failingPostCheckoutHook(t *testing.T, repoRoot string) {
	t.Helper()
	hooks := filepath.Join(repoRoot, "failing-hooks")
	require.NoError(t, os.MkdirAll(hooks, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(hooks, "post-checkout"),
		[]byte("#!/bin/sh\nexit 3\n"), 0o755))
	runGit(t, repoRoot, "config", "core.hooksPath", hooks)
}

// TestSetup_PostCheckoutHookFailureStillDeletesTheCreatedBranch is the T1 pin:
// the hook fails the add AFTER the ref exists, but the ref exists only because
// af's own command created it — the flag must be set on that command's
// success, not on the add's, so Cleanup() deletes the branch instead of
// leaking it into every later same-title create as a "not ours" reuse.
func TestSetup_PostCheckoutHookFailureStillDeletesTheCreatedBranch(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	failingPostCheckoutHook(t, repoRoot)
	worktreePath := filepath.Join(t.TempDir(), "wt")
	const branch = "af-8064/hook-fail"

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "hook-fail", branch, "", false, false)
	require.NoError(t, err)

	setupErr := runBounded(t, 60*time.Second, "Setup", gw.Setup)
	require.Error(t, setupErr,
		"a failing post-checkout hook must fail the create — git exits after the ref and the worktree exist")
	assert.True(t, gw.BranchCreatedByUs(),
		"the ref exists because af's own command created it; the flag must hold even though "+
			"the create failed afterwards — it is false only when af never made the ref")

	_, cleanupErr := gw.Cleanup()
	assert.NoError(t, cleanupErr,
		"Cleanup() on a failed create removes what the attempt placed")
	assert.False(t, branchExists(t, realGit, repoRoot, branch),
		"Cleanup() must `branch -D` the branch af created — a kept branch is read as "+
			"'not ours' by every same-title retry and is never deleted by kill or `af reset`")
	assert.False(t, worktreeRegistered(t, realGit, repoRoot, worktreePath))
	assert.NoDirExists(t, worktreePath,
		"the worktree git created before the hook failed must be removed too")
}

// TestSetup_PostCheckoutHookFailureNeverDeletesAPreExistingBranch is the S2
// half under the identical failure shape: the branch materialized before af —
// here by the fixture itself — and the create's refusal must leave BOTH the
// flag and the branch alone. The flag must never flip on a ref af did not
// create, or this Cleanup() would `branch -D` user work.
func TestSetup_PostCheckoutHookFailureNeverDeletesAPreExistingBranch(t *testing.T) {
	const branch = "hook-fail/existing-work"
	repoRoot, unique, realGit := repoWithBranchHoldingAUniqueCommit(t, branch)
	// After the fixture: its `checkout -b`/`checkout` commands run the same
	// post-checkout hook and must see a working tree, not an exit-3.
	failingPostCheckoutHook(t, repoRoot)
	worktreePath := filepath.Join(t.TempDir(), "wt")

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "hook-fail-existing", branch, "", false, false)
	require.NoError(t, err)

	setupErr := runBounded(t, 60*time.Second, "Setup", gw.Setup)
	require.Error(t, setupErr,
		"the reused branch's `worktree add` must fail under the hook the same way")
	assert.False(t, gw.BranchCreatedByUs(),
		"a pre-existing branch is not af's — the flag must stay false even though the "+
			"create failed after git built the worktree")

	_, cleanupErr := gw.Cleanup()
	assert.NoError(t, cleanupErr)
	assert.Equal(t, unique, gitOut(t, realGit, repoRoot, "rev-parse", branch),
		"Cleanup() must not `branch -D` a branch af never created — same failure shape "+
			"as the leak fix, opposite flag")
	assert.False(t, worktreeRegistered(t, realGit, repoRoot, worktreePath))
}

// TestSetup_OccupiedDestinationStillDeletesTheCreatedBranch pins the second T1
// setup: a non-empty directory already sitting at the worktree path makes
// `worktree add` refuse AFTER the ref was created (no worktree is registered —
// the failure reaches the create earlier than the hook variant). The flag must
// still be set: af's ref-creation command succeeded, so the branch is af's
// even though no worktree ever existed.
func TestSetup_OccupiedDestinationStillDeletesTheCreatedBranch(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	worktreePath := filepath.Join(t.TempDir(), "wt")
	// After Setup's gate, which since #8082 refuses an occupant already there.
	plantAfterSetupGateOnce(t, func() {
		require.NoError(t, os.MkdirAll(worktreePath, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(worktreePath, "occupant.txt"),
			[]byte("pre-existing"), 0o644))
	})
	const branch = "af-8064/occupied"

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "occupied", branch, "", false, false)
	require.NoError(t, err)

	setupErr := runBounded(t, 60*time.Second, "Setup", gw.Setup)
	require.Error(t, setupErr,
		"an occupied destination must fail the create after the ref exists")
	assert.True(t, gw.BranchCreatedByUs(),
		"af's command created the ref; the occupied-path refusal after it must not "+
			"leave the branch marked 'not ours'")

	_, cleanupErr := gw.Cleanup()
	assert.NoError(t, cleanupErr)
	assert.False(t, branchExists(t, realGit, repoRoot, branch),
		"Cleanup() must delete the branch af created — the leak T1 names")
	assert.False(t, worktreeRegistered(t, realGit, repoRoot, worktreePath))
}
