package git

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Setup() used to classify branch existence solely by `err == nil` on a raw
// `git show-ref --verify` probe. ANY failed probe — a silent exit 1 that a raw
// `err == nil` site cannot tell from a genuine "no such ref", a transient
// fork/exec or IO failure, an OOM-killed probe, a loud non-zero exit — was read
// as "branch does not exist" and routed into setupNewWorktree(), whose
// deleteStaleSetupBranch() runs an unconditional `git branch -D` whose every
// non-deadline error setupCleanupGit silently discards. When the branch exists
// but is not checked out in any worktree, that delete SUCCEEDS, an empty
// replacement branch is created at the base commit, branchCreatedByUs is flipped
// true (so a later Cleanup() treats the user's branch as disposable too), and
// the create returns success while the branch's unique unmerged commits become
// unreachable.
//
// The fix routes Setup on the determinate probe (LocalBranchExists) and fails
// closed when existence could not be established, mirroring RebuildFromExistingBranch
// and every other destructive caller of the probe (#3243/#3262). These tests pin
// both halves of that contract.

// failShowRefVerifyShim puts a `git` earlier on PATH that delegates every
// invocation to realGit EXCEPT a `show-ref --verify ... refs/heads/<branch>`
// probe, which exits 1 with EMPTY stderr. That silent-exit-1 shape is exactly
// what a raw `err == nil` call site cannot tell from a genuine "no such ref"
// (branch_prune.go documents it as the fold show-ref produces for an unreadable
// loose ref on some git versions), and it is the indeterminate-outcome class
// the determinate probe exists to keep away from `branch -D`. For an EXISTING
// branch that holds a loose ref file, LocalBranchExists confirms the absence
// claim by direct observation of the loose-ref path, sees the file is present,
// and surfaces a FAILED-PROBE error instead of fabricated absence — which is
// what makes Setup fail closed here.
func failShowRefVerifyShim(t *testing.T, branch, realGit string) {
	t.Helper()
	dir := t.TempDir()
	ref := "refs/heads/" + branch
	script := fmt.Sprintf(`#!/bin/sh
verify=0
forref=0
for a in "$@"; do
  if [ "$a" = "--verify" ]; then verify=1; fi
  if [ "$a" = %q ]; then forref=1; fi
done
if [ "$verify" = 1 ] && [ "$forref" = 1 ]; then
  # Silent exit 1: indistinguishable from "no such ref" at an err == nil call
  # site, and the indeterminate-outcome class the determinate probe must route
  # away from a destructive branch -D. Empty stderr so the show-ref probe's
  # silent-exit-1 arm is taken.
  exit 1
fi
exec %q "$@"
`, ref, realGit)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// repoWithBranchHoldingAUniqueCommit builds a repo whose default branch is at
// "initial" and whose `branch` carries one commit that exists nowhere else, then
// leaves the default branch checked out so `branch` is NOT checked out in any
// worktree (the precondition for `git branch -D` to succeed against it). It
// returns the repo root, the unique commit SHA the branch points at, and the
// real git binary path for out-of-band assertions.
func repoWithBranchHoldingAUniqueCommit(t *testing.T, branch string) (repoRoot, unique, realGit string) {
	t.Helper()
	sandboxHome(t)
	realGit = realGitPath(t)
	repoRoot = createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	defaultBranch := gitOut(t, realGit, repoRoot, "symbolic-ref", "--short", "HEAD")
	runGit(t, repoRoot, "checkout", "-b", branch)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "unique-on-branch")
	unique = gitOut(t, realGit, repoRoot, "rev-parse", branch)
	runGit(t, repoRoot, "checkout", defaultBranch)
	return repoRoot, unique, realGit
}

// TestSetupProbeFailure_FailsClosedAndPreservesExistingBranch is the core
// regression. With the probe failing for an existing branch that carries unique
// unmerged commits, Setup must NOT route into the branch-destroying fresh-worktree
// path: it must return an error and leave the branch, its commit, and the
// branchCreatedByUs ownership marker untouched.
func TestSetupProbeFailure_FailsClosedAndPreservesExistingBranch(t *testing.T) {
	const branch = "probe-fail/existing-work"
	repoRoot, unique, realGit := repoWithBranchHoldingAUniqueCommit(t, branch)
	worktreePath := filepath.Join(t.TempDir(), "wt")

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "probe-fail-session", branch, "", false, false)
	require.NoError(t, err)

	// Shim the branch-existence probe to fail with a silent exit 1.
	failShowRefVerifyShim(t, branch, realGit)

	setupErr := runBounded(t, 60*time.Second, "Setup", gw.Setup)
	require.Error(t, setupErr,
		"Setup must fail closed when branch existence cannot be established, not route into "+
			"the branch-destroying fresh-worktree path on an indeterminate probe")
	assert.Contains(t, setupErr.Error(), branch,
		"the failure must name the branch whose existence could not be established")

	// The ownership marker must NOT flip: a failed probe must not authorize a
	// later Cleanup() to delete the user's branch as if af had created it.
	assert.False(t, gw.BranchCreatedByUs(),
		"a failed probe must not flip branchCreatedByUs; that authorizes a later Cleanup() "+
			"to delete the user's branch as disposable")

	// The branch must survive INTACT — not force-deleted, not recreated at the
	// base commit. The unique commit must still be reachable from it.
	require.True(t, branchExists(t, realGit, repoRoot, branch),
		"the existing branch must not be destroyed on an indeterminate probe")
	assert.Equal(t, unique, gitOut(t, realGit, repoRoot, "rev-parse", branch),
		"the existing branch must still point at its unique commit, not at an empty "+
			"base replacement")
	assert.False(t, worktreeRegistered(t, realGit, repoRoot, worktreePath),
		"no worktree may be registered when Setup failed before placing one")
	if _, statErr := os.Stat(worktreePath); !os.IsNotExist(statErr) {
		t.Errorf("Setup must not leave a checkout behind at %s when it failed at the probe", worktreePath)
	}
}
