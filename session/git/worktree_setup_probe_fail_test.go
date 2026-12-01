package git

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// #8037: Setup() used to classify branch existence solely by `err == nil` on a
// raw `git show-ref --verify` probe. ANY failed probe — a silent exit 1 that a
// raw `err == nil` call site cannot tell from a genuine "no such ref", a loud
// non-zero exit, an unreadable loose ref, a transient fork/exec or IO failure,
// an OOM-killed probe — was read as "branch does not exist" and routed into
// setupNewWorktree(), whose deleteStaleSetupBranch() ran an unconditional
// `git branch -D` whose every non-deadline error was silently discarded. When
// the branch existed but was not checked out in any worktree, that delete
// SUCCEEDED, an empty replacement branch was created at the base commit,
// branchCreatedByUs flipped true (so a later Cleanup() treats the user's
// branch as disposable too), and the create returned success while the
// branch's unique unmerged commits became unreachable.
//
// The fix routes Setup on the determinate probe (localBranchExists, the same
// gate the reset/prune/recovery paths use since #3243/#3262) run under the
// SAME scoped environment the rest of the setup path's git commands use —
// gitCommandEnvironment / afGitScopedEnvironment — so an image's own global or
// system git config can neither change the answer nor fail the probe where the
// rest of setup succeeds (the #8045 regression: routing the probe through the
// os.Environ() base left the image's GIT_CONFIG_GLOBAL in place, and a
// malformed one failed EVERY new session). These tests pin all three halves of
// the contract: fail closed on an indeterminate probe, scoped-env probe, and
// no regression on either ordinary create.

// failShowRefVerifyShim puts a `git` earlier on PATH that delegates every
// invocation to realGit EXCEPT a `show-ref --verify ... refs/heads/<branch>`
// probe, which exits exitCode (writing stderrText when non-empty). An exit 1
// with EMPTY stderr is the shape a raw `err == nil` call site cannot tell from
// a genuine "no such ref" — and the indeterminate class the determinate probe
// must route away from `branch -D`: for an EXISTING branch that holds a loose
// ref file, localBranchExists confirms the absence claim by direct observation
// of the loose-ref path, sees the file is present, and surfaces a FAILED-PROBE
// error instead of fabricated absence. Any other exit code is a loud failure
// the determinate probe reports outright.
func failShowRefVerifyShim(t *testing.T, branch, realGit string, exitCode int, stderrText string) {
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
  printf '%%s' %q >&2
  exit %d
fi
exec %q "$@"
`, ref, stderrText, exitCode, realGit)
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

// requireSetupProbeFailure asserts the whole fail-closed contract after a
// branch-existence probe that could not produce a determinate answer: Setup
// must return an error naming the branch, must not flip the ownership marker,
// and must leave the branch's unique commit reachable — nothing created,
// nothing destroyed.
func requireSetupProbeFailure(t *testing.T, gw *GitWorktree, realGit, repoRoot, branch, unique, worktreePath string) {
	t.Helper()
	setupErr := runBounded(t, 60*time.Second, "Setup", gw.Setup)
	require.Error(t, setupErr,
		"Setup must fail closed when branch existence cannot be established, not route into "+
			"the branch-destroying fresh-worktree path on an indeterminate probe")
	assert.Contains(t, setupErr.Error(), branch,
		"the failure must name the branch whose existence could not be established")
	assert.ErrorIs(t, setupErr, ErrSetupRemovalOwnershipUnproven,
		"a pre-mutation refusal must carry the ownership marker the failed-create caller gates "+
			"on: without it the deferred CleanupFailedCreate runs ordinary Cleanup, whose "+
			"unconditional `worktree remove -f` would delete an occupant Setup never proved ours")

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

// TestSetupProbeFailure_SilentExitOneFailsClosedAndPreservesBranch is the core
// regression. The probe fails with a silent exit 1 — indistinguishable from a
// genuine missing ref at a raw `err == nil` call site — for an existing branch
// carrying unique unmerged commits. The determinate probe confirms the absence
// claim by direct observation, finds the loose ref file present, and fails the
// create instead of letting `branch -D` run.
func TestSetupProbeFailure_SilentExitOneFailsClosedAndPreservesBranch(t *testing.T) {
	const branch = "probe-fail/existing-work"
	repoRoot, unique, realGit := repoWithBranchHoldingAUniqueCommit(t, branch)
	worktreePath := filepath.Join(t.TempDir(), "wt")

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "probe-fail-session", branch, "", false, false)
	require.NoError(t, err)

	failShowRefVerifyShim(t, branch, realGit, 1, "")
	requireSetupProbeFailure(t, gw, realGit, repoRoot, branch, unique, worktreePath)
}

// TestSetupProbeFailure_LoudProbeErrorFailsClosed covers a probe that fails
// loudly — a non-zero exit with stderr, the operational-failure class a
// missing-ref answer must never be folded into. Same preservation contract.
func TestSetupProbeFailure_LoudProbeErrorFailsClosed(t *testing.T) {
	const branch = "probe-fail/loud-work"
	repoRoot, unique, realGit := repoWithBranchHoldingAUniqueCommit(t, branch)
	worktreePath := filepath.Join(t.TempDir(), "wt")

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "probe-fail-loud", branch, "", false, false)
	require.NoError(t, err)

	failShowRefVerifyShim(t, branch, realGit, 128, "simulated show-ref operational failure")
	requireSetupProbeFailure(t, gw, realGit, repoRoot, branch, unique, worktreePath)
}

// TestSetup_MalformedImageGlobalGitConfigDoesNotFailCreate is the #8045
// regression guard: an image's own malformed GIT_CONFIG_GLOBAL makes every git
// invocation die with exit 128, including the existence probe — so routing the
// probe through the os.Environ() base failed EVERY new session. Under the
// scoped environment (afGitScopedEnvironment, engaged by the AF_GIT_CONFIG
// marker) the image's config route is dropped and af's own file pinned, so a
// normal create must succeed.
func TestSetup_MalformedImageGlobalGitConfigDoesNotFailCreate(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	worktreePath := filepath.Join(t.TempDir(), "wt")
	const branch = "af-probe/scoped-env"

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "probe-env", branch, "", false, false)
	require.NoError(t, err)

	imageGlobal := filepath.Join(t.TempDir(), "image-gitconfig")
	require.NoError(t, os.WriteFile(imageGlobal, []byte("[unclosed"), 0o644))
	afGlobal := filepath.Join(t.TempDir(), "af-gitconfig")
	require.NoError(t, os.WriteFile(afGlobal, []byte(""), 0o644))
	t.Setenv(afGitConfigEnvName, afGlobal)
	t.Setenv("GIT_CONFIG_GLOBAL", imageGlobal)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup),
		"a malformed image GIT_CONFIG_GLOBAL must not fail a normal create: the probe and every "+
			"other setup git command run under af's pinned config file, not the image's")

	// The assertions below run real git on the raw environment; repoint it at a
	// valid file first (the image config would fail them exactly as it would
	// have failed the probe under the #8045 regression).
	t.Setenv("GIT_CONFIG_GLOBAL", afGlobal)
	assert.True(t, gw.BranchCreatedByUs())
	assert.True(t, branchExists(t, realGit, repoRoot, branch))
	assert.True(t, worktreeRegistered(t, realGit, repoRoot, worktreePath))
	assert.DirExists(t, worktreePath)
}

// TestSetup_MissingBranchIsStillCreated pins the ordinary create on the
// determinate-absent route: a missing branch is created at the base commit and
// the worktree registered, exactly as before.
func TestSetup_MissingBranchIsStillCreated(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	head := gitOut(t, realGit, repoRoot, "rev-parse", "HEAD")
	worktreePath := filepath.Join(t.TempDir(), "wt")
	const branch = "af-probe/new"

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "probe-new", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup))
	assert.True(t, gw.BranchCreatedByUs(),
		"a branch Setup created itself must be marked af-created so Cleanup may delete it")
	assert.True(t, branchExists(t, realGit, repoRoot, branch))
	assert.Equal(t, head, gitOut(t, realGit, repoRoot, "rev-parse", branch),
		"with no origin remote the new branch is created at HEAD")
	assert.True(t, worktreeRegistered(t, realGit, repoRoot, worktreePath))
	assert.DirExists(t, worktreePath)
}

// TestSetup_ExistingBranchIsStillReused pins the determinate-exists route: an
// existing branch is checked out at the worktree, marked not-ours, and left
// pointing at its own commits.
func TestSetup_ExistingBranchIsStillReused(t *testing.T) {
	const branch = "probe/reused-work"
	repoRoot, unique, realGit := repoWithBranchHoldingAUniqueCommit(t, branch)
	worktreePath := filepath.Join(t.TempDir(), "wt")

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "probe-reuse", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup))
	assert.False(t, gw.BranchCreatedByUs(),
		"a reused branch must not be claimed as af-created — Cleanup would delete the user's work")
	assert.Equal(t, unique, gitOut(t, realGit, repoRoot, "rev-parse", branch),
		"the reused branch must still point at its own commit")
	assert.True(t, worktreeRegistered(t, realGit, repoRoot, worktreePath))
	assert.Equal(t, unique, gitOut(t, realGit, worktreePath, "rev-parse", "HEAD"),
		"the worktree must be checked out ON the reused branch")
}

// TestSetupNewWorktree_RefusedLeftoverDeleteFailsTheCreate pins the destructive
// step's remaining contract (#8037 property 3). A leftover branch git refuses
// to delete — here because it is checked out in a linked worktree — is a
// non-deadline `branch -D` failure that used to be silently discarded; the
// create would then walk into `worktree add -b` and report a bare "already
// exists". The delete's failure is now classified by the same determinate
// probe that gated it: the branch exists, it may hold commits af did not
// create, and the create fails while the branch survives intact.
func TestSetupNewWorktree_RefusedLeftoverDeleteFailsTheCreate(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-leftover/checked-out"
	// A leftover branch git REFUSES to delete: it is checked out in a linked
	// worktree elsewhere, so `git branch -D` fails non-deadline.
	other := filepath.Join(t.TempDir(), "other-wt")
	runGit(t, repoRoot, "worktree", "add", "-b", branch, other)
	head := gitOut(t, realGit, repoRoot, "rev-parse", branch)

	worktreePath := filepath.Join(t.TempDir(), "wt")
	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "probe-leftover", branch, "", false, false)
	require.NoError(t, err)

	setupErr := runBounded(t, 60*time.Second, "setupNewWorktree", gw.setupNewWorktree)
	require.Error(t, setupErr,
		"a leftover branch that could not be deleted must fail the create, not vanish "+
			"into the discarded-error path and resurface as 'already exists' at worktree add")
	assert.Contains(t, setupErr.Error(), branch,
		"the failure must name the branch whose delete was refused")

	assert.Equal(t, head, gitOut(t, realGit, repoRoot, "rev-parse", branch),
		"a branch git refused to delete must survive intact — it may hold commits af did not create")
	assert.False(t, worktreeRegistered(t, realGit, repoRoot, worktreePath),
		"no worktree may be registered when the create failed before `worktree add`")
}

// TestSetup_RelativeRepoPathResolvesAgainstDaemonLaunchCwd pins the
// restored-handle edge a filesystem-carrying probe has that the old
// `git show-ref` call site did not: a session persisted with a RELATIVE repo
// path is handed to NewGitWorktreeFromStorage after the daemon chdirs to the
// AF home. The git runners resolve a relative `-C` against daemonLaunchCwd,
// but the probe's bounded filesystem observations used to stat the path as
// spelled — under the post-chdir cwd. A miss there reads as determinate
// absence for a branch that verifiably exists, while the follow-on
// `branch -D`, which DOES resolve the path, still reaches the real repo:
// the #8037 destruction arriving through a different observation. The stats
// and the git commands inside the probe must agree on the directory they
// observe, which is the same daemonLaunchCwd resolution every runner in this
// package applies.
func TestSetup_RelativeRepoPathResolvesAgainstDaemonLaunchCwd(t *testing.T) {
	const branch = "probe/relative-repo"
	repoRoot, unique, realGit := repoWithBranchHoldingAUniqueCommit(t, branch)
	worktreePath := filepath.Join(t.TempDir(), "wt")

	launchCwd := testguard.CanonicalTempDir(t)
	relRepo := relPathFrom(t, launchCwd, repoRoot)
	prev := daemonLaunchCwd
	daemonLaunchCwd = launchCwd
	t.Cleanup(func() { daemonLaunchCwd = prev })

	gw, err := NewGitWorktreeFromStorage(relRepo, worktreePath, "probe-relative", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup),
		"the probe's filesystem observations must resolve a relative repo path against the "+
			"daemon launch cwd exactly as the git commands it drives do")
	assert.False(t, gw.BranchCreatedByUs(),
		"the existing branch must route to reuse, not be misread as absent and recreated")
	assert.Equal(t, unique, gitOut(t, realGit, repoRoot, "rev-parse", branch),
		"the existing branch must still point at its own commit — a cwd-relative stat miss "+
			"would have fabricated absence and let `branch -D` delete it")
	assert.True(t, worktreeRegistered(t, realGit, repoRoot, worktreePath))
	assert.Equal(t, unique, gitOut(t, realGit, worktreePath, "rev-parse", "HEAD"),
		"the worktree must be checked out ON the reused branch")
}

// TestSetupNewWorktree_MissingBranchDeleteFailureIsBenign pins the other half
// of the delete's classification: a `branch -D` against a branch the
// determinate probe confirms absent is the expected no-op — a missing branch
// is the common case and must NOT fail the create. Setup's end-to-end missing
// -branch test exercises the same route through the public entry point; this
// pins it at the unit it lives in so a regression cannot silently turn the
// classification back into a blanket discard or a blanket refusal.
func TestSetupNewWorktree_MissingBranchDeleteFailureIsBenign(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	worktreePath := filepath.Join(t.TempDir(), "wt")
	const branch = "af-probe/no-leftover"

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "probe-no-leftover", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "setupNewWorktree", gw.setupNewWorktree),
		"the `branch -D` no-op against a verifiably missing branch must not fail the create")
	assert.True(t, gw.BranchCreatedByUs())
	assert.True(t, branchExists(t, realGit, repoRoot, branch))
	assert.True(t, worktreeRegistered(t, realGit, repoRoot, worktreePath))
}
