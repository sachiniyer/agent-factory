package git

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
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

// TestSetupNewWorktree_LeftoverBranchIsRefusedAndPreserved pins the
// create's refusal of a branch af cannot adopt: a leftover branch checked
// out in a linked worktree elsewhere is reached by setupNewWorktree only
// when nothing verified it — and after a determinate-absent verdict this
// path performs NO ref deletion at all (#8037 review S3). The refusal is
// git's own `git branch` declining to clobber the existing ref, so
// the branch survives at its own commit AND is never marked af-created:
// branchCreatedByUs may flip only when af's own ref-create command made
// the ref (S2), never on entry where a later refusal could hand a
// subsequent Cleanup() deletion authority over a user's branch.
func TestSetupNewWorktree_LeftoverBranchIsRefusedAndPreserved(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-leftover/checked-out"
	// A leftover branch af cannot adopt: it is checked out in a linked
	// worktree elsewhere.
	other := filepath.Join(t.TempDir(), "other-wt")
	runGit(t, repoRoot, "worktree", "add", "-b", branch, other)
	head := gitOut(t, realGit, repoRoot, "rev-parse", branch)

	worktreePath := filepath.Join(t.TempDir(), "wt")
	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "probe-leftover", branch, "", false, false)
	require.NoError(t, err)

	setupErr := runBounded(t, 60*time.Second, "setupNewWorktree", gw.setupNewWorktree)
	require.Error(t, setupErr,
		"a leftover branch af cannot adopt must refuse the create")
	assert.Contains(t, setupErr.Error(), branch,
		"the refusal must name the branch af cannot adopt")

	assert.False(t, gw.BranchCreatedByUs(),
		"a branch af did not create must never be marked af-created — the flag authorizes "+
			"a later Cleanup() to `branch -D` it")
	assert.Equal(t, head, gitOut(t, realGit, repoRoot, "rev-parse", branch),
		"the leftover branch must survive untouched at its own commit")
	assert.False(t, worktreeRegistered(t, realGit, repoRoot, worktreePath),
		"no worktree may be registered when the create was refused")
}

// TestSetupNewWorktree_RefusalThenCleanupLeavesTheBranchIntact is the S2 pin
// end to end: branchCreatedByUs flips only when af's own ref-create command
// makes the ref, so a refused create leaves it false — and the Cleanup()
// that follows the failure must NOT `branch -D` the user's branch. The
// leftover is deliberately NOT checked out anywhere: that is the case where
// `branch -D` actually succeeds, so on the old flag-on-entry ordering this
// Cleanup() really did delete it.
func TestSetupNewWorktree_RefusalThenCleanupLeavesTheBranchIntact(t *testing.T) {
	const branch = "af-leftover/cleanup"
	repoRoot, unique, realGit := repoWithBranchHoldingAUniqueCommit(t, branch)

	worktreePath := filepath.Join(t.TempDir(), "wt")
	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "probe-cleanleftover", branch, "", false, false)
	require.NoError(t, err)

	require.Error(t, runBounded(t, 60*time.Second, "setupNewWorktree", gw.setupNewWorktree),
		"the leftover branch must refuse the create")
	_, cleanupErr := gw.Cleanup()
	assert.NoError(t, cleanupErr,
		"Cleanup() on a refused create removes nothing it did not place")
	assert.False(t, gw.BranchCreatedByUs())
	assert.Equal(t, unique, gitOut(t, realGit, repoRoot, "rev-parse", branch),
		"Cleanup() after a refused create must not `branch -D` a branch af never "+
			"created — that authority comes only from af's own ref creation")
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

// recordBranchDeleteShim puts a `git` earlier on PATH that appends one line
// to logPath for every `branch -D` invocation it sees, then delegates to
// realGit. It pins that the determinate-absent create performs NO ref
// deletion at all (#8037 review S3): after the probe's verified-absent
// verdict there is nothing to delete, and a branch that materialized since
// is refused by `git branch` itself rather than destroyed.
func recordBranchDeleteShim(t *testing.T, logPath, realGit string) {
	t.Helper()
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
seenbranch=0
seendelete=0
for a in "$@"; do
  if [ "$a" = "branch" ]; then seenbranch=1; fi
  if [ "$a" = "-D" ]; then seendelete=1; fi
done
if [ "$seenbranch" = 1 ] && [ "$seendelete" = 1 ]; then
  printf '%%s\n' "$*" >> %q
fi
exec %q "$@"
`, logPath, realGit)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestSetup_AbsentVerdictIssuesNoRefDeletion pins S3's property end to end:
// after a determinate-absent verdict, the create performs no ref deletion —
// the only branch it could still touch is one that materialized after the
// probe, which is NOT af's to destroy. A `branch -D` shim records every
// attempt; a successful missing-branch create must leave the log empty.
func TestSetup_AbsentVerdictIssuesNoRefDeletion(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	worktreePath := filepath.Join(t.TempDir(), "wt")
	const branch = "af-probe/no-delete"
	logPath := filepath.Join(t.TempDir(), "branch-delete.log")

	recordBranchDeleteShim(t, logPath, realGit)
	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "probe-nodelete", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup),
		"a determinate-absent create must succeed without touching any ref deletion")
	assert.True(t, worktreeRegistered(t, realGit, repoRoot, worktreePath))
	assert.True(t, branchExists(t, realGit, repoRoot, branch))
	content, readErr := os.ReadFile(logPath)
	if readErr != nil {
		require.True(t, os.IsNotExist(readErr),
			"the `branch -D` shim log must not exist — no deletion may run on this path")
		return
	}
	assert.Empty(t, string(content),
		"no `branch -D` may run on the determinate-absent path — the probe proved "+
			"nothing exists to delete; logged: %s", content)
}

// TestSetup_NoRepositoryAtPathRefusesAndPreservesEnclosingBranch is the S1
// pin: a recorded repoPath that exists but holds no .git child and is no bare
// layout is a stat-only "absent" the old probe produced — yet `git -C` on
// that path resolves UPWARD into the enclosing repository, so an absent
// verdict there authorized a `branch -D` (and a `worktree add -b`) against a
// repository af never addressed. The no-repository arm must refuse the create
// with the ownership marker, and the enclosing repo's branch — holding a
// unique commit — must survive untouched.
func TestSetup_NoRepositoryAtPathRefusesAndPreservesEnclosingBranch(t *testing.T) {
	const branch = "af-probe/enclosing"
	repoRoot, unique, realGit := repoWithBranchHoldingAUniqueCommit(t, branch)
	sub := filepath.Join(repoRoot, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755),
		"the recorded path must exist as a plain directory inside the enclosing repo")
	worktreePath := filepath.Join(t.TempDir(), "wt")

	gw, err := NewGitWorktreeFromStorage(sub, worktreePath, "probe-subdir", branch, "", false, false)
	require.NoError(t, err)

	setupErr := runBounded(t, 60*time.Second, "Setup", gw.Setup)
	require.Error(t, setupErr,
		"a recorded path git cannot call a repository must refuse the create — `git -C` "+
			"on it discovers the enclosing repository, whose branch is not af's to touch")
	assert.ErrorIs(t, setupErr, ErrSetupRemovalOwnershipUnproven,
		"a pre-mutation refusal must carry the ownership marker")
	assert.Equal(t, unique, gitOut(t, realGit, repoRoot, "rev-parse", branch),
		"the enclosing repository's branch must survive — a stat-only absent verdict "+
			"must never authorize `git -C` operations that resolve to the enclosing repo")
	assert.False(t, worktreeRegistered(t, realGit, repoRoot, worktreePath))
}

// TestSetup_NoRepositoryAtPathLeavesEnclosingRepoUnchanged pins the S1 gap the
// branch-holding variant above cannot see (#8064, T3): when the enclosing
// repository does NOT carry the branch, a stat-only arm authorizing a create
// fabricates it there — `git -C` on the .git-less recorded root resolves
// upward, so `git branch` plus `worktree add` (and on master, `branch -D`)
// would act on refs af never addressed. The pin is that the refusal leaves
// the enclosing
// repository's ENTIRE ref set and its worktree registrations untouched — no
// created branch, no created worktree — rather than only a named branch
// surviving.
func TestSetup_NoRepositoryAtPathLeavesEnclosingRepoUnchanged(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	refsBefore := gitOut(t, realGit, repoRoot, "for-each-ref", "--format=%(refname)", "refs/")
	worktreesBefore := gitOut(t, realGit, repoRoot, "worktree", "list", "--porcelain")
	sub := filepath.Join(repoRoot, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755),
		"the recorded path must exist as a plain directory inside the enclosing repo")
	worktreePath := filepath.Join(t.TempDir(), "wt")
	const branch = "af-probe/not-in-enclosing"

	gw, err := NewGitWorktreeFromStorage(sub, worktreePath, "probe-subdir-absent", branch, "", false, false)
	require.NoError(t, err)

	setupErr := runBounded(t, 60*time.Second, "Setup", gw.Setup)
	require.Error(t, setupErr,
		"a recorded path git cannot call a repository must refuse the create — `git -C` "+
			"on it discovers the enclosing repository and would fabricate the branch there")
	assert.ErrorIs(t, setupErr, ErrSetupRemovalOwnershipUnproven,
		"a pre-mutation refusal must carry the ownership marker")
	assert.False(t, gw.BranchCreatedByUs(),
		"nothing af created exists, so nothing may be flagged af-created")
	assert.False(t, branchExists(t, realGit, repoRoot, branch),
		"the create must not fabricate the branch in the enclosing repository — a "+
			"stat-only verdict never authorizes `git -C` operations that resolve upward")
	assert.Equal(t, refsBefore, gitOut(t, realGit, repoRoot, "for-each-ref", "--format=%(refname)", "refs/"),
		"the enclosing repository's refs must be unchanged")
	assert.Equal(t, worktreesBefore, gitOut(t, realGit, repoRoot, "worktree", "list", "--porcelain"),
		"the enclosing repository's worktree registrations must be unchanged")
	if _, statErr := os.Stat(worktreePath); !os.IsNotExist(statErr) {
		t.Errorf("Setup must not leave a checkout behind at %s when it refused the create", worktreePath)
	}
}

// TestSetup_SeparateGitDirResolvedRootRefusesAndPreservesEnclosingBranch pins
// the S1 reach the reviewer verified: ResolveMainRepoRoot on a linked
// worktree of a --separate-git-dir repository returns the directory holding
// the gitdir — a root with no .git child and no bare layout whose `git -C`
// commands discover whatever repository encloses it. The create must refuse,
// not delete the enclosing repository's same-named branch.
func TestSetup_SeparateGitDirResolvedRootRefusesAndPreservesEnclosingBranch(t *testing.T) {
	const branch = "af-probe/sgd-enclosing"
	repoRoot, unique, realGit := repoWithBranchHoldingAUniqueCommit(t, branch)

	// A --separate-git-dir project nested inside the enclosing repository:
	// the linked worktree's ResolveMainRepoRoot lands on the gitdir's parent,
	// which carries no .git of its own.
	sgd := filepath.Join(repoRoot, "sgd")
	gitdir := filepath.Join(sgd, "gitdir")
	wt := filepath.Join(sgd, "wt")
	require.NoError(t, os.MkdirAll(sgd, 0o755))
	runGit(t, sgd, "init", "--separate-git-dir", gitdir, wt)
	runGit(t, wt, "commit", "--allow-empty", "-m", "sgd-init")
	linked := filepath.Join(sgd, "linked")
	runGit(t, wt, "worktree", "add", "-b", "sgd-side", linked)

	resolved, err := config.ResolveMainRepoRoot(linked)
	require.NoError(t, err)
	require.Equal(t, sgd, resolved,
		"the fixture must produce the no-.git root ResolveMainRepoRoot returns for a "+
			"--separate-git-dir linked worktree")
	worktreePath := filepath.Join(t.TempDir(), "wt")
	gw, err := NewGitWorktreeFromStorage(resolved, worktreePath, "probe-sgd", branch, "", false, false)
	require.NoError(t, err)

	setupErr := runBounded(t, 60*time.Second, "Setup", gw.Setup)
	require.Error(t, setupErr,
		"a resolved root that is not a repository must refuse the create rather than "+
			"let `git -C` discover the enclosing repository")
	assert.ErrorIs(t, setupErr, ErrSetupRemovalOwnershipUnproven)
	assert.Equal(t, unique, gitOut(t, realGit, repoRoot, "rev-parse", branch),
		"the enclosing repository's branch must survive — `git -C` on the resolved root "+
			"would discover the enclosing repo and `branch -D` would delete it")
	assert.False(t, worktreeRegistered(t, realGit, repoRoot, worktreePath))
}

// TestSetup_CheckoutRefSyntaxBranchNameCannotDeleteTheResolvedBranch pins the
// @{-N} mismatch S3's removal closes: `show-ref --verify refs/heads/@{-1}`
// reads absent (silent exit 1) while `git branch -D @{-1}` resolves the name
// through the HEAD reflog and deletes the branch it names — a DIFFERENT ref
// than the probe answered about, carrying a unique commit. With no ref
// deletion on the absent path, `git branch` resolves the same name to
// an existing branch and refuses it, so the resolved branch survives intact.
func TestSetup_CheckoutRefSyntaxBranchNameCannotDeleteTheResolvedBranch(t *testing.T) {
	const branch = "user-work"
	repoRoot, unique, realGit := repoWithBranchHoldingAUniqueCommit(t, branch)
	// The fixture leaves the default branch checked out after user-work, so
	// `@{-1}` resolves to user-work through the HEAD reflog.
	worktreePath := filepath.Join(t.TempDir(), "wt")

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "probe-atdash", "@{-1}", "", false, false)
	require.NoError(t, err)

	setupErr := runBounded(t, 60*time.Second, "Setup", gw.Setup)
	require.Error(t, setupErr,
		"a create whose branch name is reflog syntax must be refused — `git branch` "+
			"resolves @{-1} to an existing branch it cannot clobber")
	assert.False(t, gw.BranchCreatedByUs(),
		"a resolved branch af did not create must not be marked af-created")
	assert.Equal(t, unique, gitOut(t, realGit, repoRoot, "rev-parse", branch),
		"the branch @{-1} resolves to must survive — `branch -D @{-1}` deleted it while "+
			"`show-ref` answered absent, the mismatch the no-deletion path closes")
	assert.False(t, worktreeRegistered(t, realGit, repoRoot, worktreePath),
		"the refused create must not leave a registered worktree")
}
