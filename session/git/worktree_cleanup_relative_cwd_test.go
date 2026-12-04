package git

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests pin the cleanup-side counterpart of the daemonLaunchCwd resolution
// the git runners (worktree_git.go), the branch probe (branch_prune.go,
// worktree_add_probe.go), the setup/rebuild gates (#8127, worktree_setup_*),
// and the post-worktree hook runner (#8152, worktree_hooks_*) already apply.
//
// chdirToNeutralHome moves the daemon onto the AF home after capturing the
// pre-chdir cwd via SetDaemonLaunchCwd. A session restored with a RELATIVE
// persisted worktreePath must resolve that spelling against daemonLaunchCwd at
// every cleanup-side filesystem observation and `worktree`/`branch` positional —
// not against the post-chdir process cwd (the AF home). #8136/#8159 converted
// Setup, rebuild and hooks to resolvedWorktreePath(); these pin the leftover
// cleanup consumers (probeCleanupWorktreePath, reapWorktreeWriters, the
// `worktree remove -f` positional, the removeDir fallback, and the registration
// comparisons registered()/isWorktreeRegistered call) that the doctrine commits
// left on the raw persisted spelling.
//
// The siblings in worktree_setup_relative_worktree_test.go pin the Setup/rebuild
// side; these pin Cleanup, the unconverted leftover.

// runCleanupBounded runs Cleanup on its own goroutine so a regression that hangs
// a git command fails THIS test instead of wedging the whole package. Cleanup
// bounds every git command it issues (localGitTimeout via r.git/r.destructive),
// so a healthy run returns in well under the bound.
func runCleanupBounded(t *testing.T, gw *GitWorktree) (state CleanupState, err error) {
	t.Helper()
	require.NoError(t, runBounded(t, 60*time.Second, "Cleanup", func() error {
		state, err = gw.Cleanup()
		return nil
	}), "Cleanup must not hang on a bounded git command")
	return state, err
}

// TestCleanup_RelativeWorktreePathResolvesAgainstDaemonLaunchCwd is the core pin: a
// session restored with a RELATIVE persisted worktreePath, run under a daemon that
// chdirToNeutralHome moved onto a separate AF home, must clean up the worktree at
// the daemonLaunchCwd-resolved location — the same location Setup placed it.
//
// Without the fix, probeCleanupWorktreePath stats the raw relative spelling, which
// resolves against the post-chdir AF home (the process cwd) and answers a false
// ENOENT for a worktree that still exists under the launch cwd. The removal branch
// is skipped entirely, `git worktree prune` is a no-op because the checkout still
// exists, and `git branch -D` refuses with "branch is checked out"; Cleanup returns
// (CleanupSettled, non-nil error). Per the caller contract (gated on state, not
// error) the manager deletes the session record while the worktree directory, its
// git registration and its branch all survive — orphaning them with no record left
// to retry.
func TestCleanup_RelativeWorktreePathResolvesAgainstDaemonLaunchCwd(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-probe/rel-cleanup-cwd"

	// Model the post-chdirToNeutralHome daemon: daemonLaunchCwd is the pre-chdir
	// launch cwd, and the process is chdir'd onto a separate AF home so a raw
	// relative worktreePath resolves beneath the AF home, not the launch cwd.
	// Multi-segment path also exercises ensureWorktreeParent's parent creation.
	launchCwd, absWorktree, relWorktree, postChdirHome :=
		relativeWorktreeWithPostChdirHome(t, filepath.Join("wt-rel-cleanup", "branch-a"))
	_ = launchCwd // captured for readability; resolution is pinned by the helper.

	gw, err := NewGitWorktreeFromStorage(repoRoot, relWorktree, "rel-cleanup-cwd", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup),
		"Setup must resolve the relative worktree path against daemonLaunchCwd and land the checkout there")

	// Setup prerequisite: the checkout lives under the launch cwd, not the AF home.
	// This proves Setup resolves (already fixed by #8136) and isolates the
	// cleanup-side defect this test exists to pin.
	assert.True(t, worktreeRegistered(t, realGit, repoRoot, absWorktree),
		"Setup must register the worktree at the daemonLaunchCwd-resolved location")
	assert.DirExists(t, absWorktree, "the checkout must exist at the launch-cwd location")
	assert.NoDirExists(t, filepath.Join(postChdirHome, relWorktree),
		"Setup must not create anything at the post-chdir AF-home spelling")

	state, cleanupErr := runCleanupBounded(t, gw)

	require.NoError(t, cleanupErr,
		"Cleanup must remove a daemonLaunchCwd-resolved relative worktree cleanly; the "+
			"bug returns (CleanupSettled, non-nil error), which the caller contract deletes the "+
			"session record on — orphaning the worktree, registration and branch with no record to retry")
	require.Equal(t, CleanupSettled, state,
		"a clean removal establishes its outcome so the caller may safely drop the record")

	assert.NoDirExists(t, absWorktree,
		"the worktree directory must be removed from the launch-cwd location")
	assert.False(t, worktreeRegistered(t, realGit, repoRoot, absWorktree),
		"git must no longer register the worktree after Cleanup")
	assert.False(t, branchExists(t, realGit, repoRoot, branch),
		"the session's branch must be deleted once the checkout it was checked out in is removed")
	assert.Equal(t, relWorktree, gw.GetWorktreePath(),
		"GetWorktreePath must return the persisted relative spelling, not the resolved one — "+
			"resolution is operational only and must not leak into the record identity")
	// Nothing was created or removed under the post-chdir AF home: every cleanup
	// observation targeted the launch-cwd frame.
	assert.NoDirExists(t, filepath.Join(postChdirHome, relWorktree),
		"Cleanup must not observe, create or remove anything at the post-chdir AF-home spelling")
}

// TestCleanup_RelativeWorktreePathProbeDoesNotTargetPostChdirDecoy pins the
// collision corner the bug report names: when an entry happens to exist at the
// post-chdir AF-home spelling of a relative worktreePath, Cleanup must not let it
// derail the probe. With the fix, probeCleanupWorktreePath stats the
// daemonLaunchCwd-resolved worktree (the real checkout under the launch cwd), so a
// symlink planted at the post-chdir spelling is never observed and the real
// worktree is removed cleanly.
//
// The decoy here is a SYMBOLIC LINK, not a directory, so the bug's failure mode is
// observable rather than masked: the buggy probe stats the raw relative spelling,
// which resolves against the post-chdir process cwd (the AF home) onto the decoy
// symlink. cleanupWorktreeStat is a no-follow BoundedLstat, so it sees ModeSymlink
// and REFUSES — latching the run unknown and returning (CleanupStateUnknown, error)
// without touching the real worktree. The real checkout, its registration and its
// branch all survive behind a settled-with-error verdict the caller contract
// deletes the record on — orphaning them. (A plain-directory decoy masks the bug:
// git's `worktree remove` does suffix-path matching that happens to land on the real
// registered worktree even from the raw positional, so the removal still succeeds.
// The symlink decoy exposes the probe as the load-bearing wrong-frame consumer.)
func TestCleanup_RelativeWorktreePathProbeDoesNotTargetPostChdirDecoy(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-probe/rel-cleanup-decoy"

	_, absWorktree, relWorktree, postChdirHome :=
		relativeWorktreeWithPostChdirHome(t, "wt-rel-cleanup-decoy")
	// Plant a SYMLINK decoy at <postChdirHome>/<relWorktree> — the location the
	// buggy raw-spelling probe would stat. Dangling link: the no-follow Lstat
	// sees ModeSymlink regardless of whether the target exists.
	decoyLink := filepath.Join(postChdirHome, relWorktree)
	require.NoError(t, os.MkdirAll(filepath.Dir(decoyLink), 0o755))
	require.NoError(t, os.Symlink("/nonexistent-cleanup-decoy-target", decoyLink))

	gw, err := NewGitWorktreeFromStorage(repoRoot, relWorktree, "rel-cleanup-decoy", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup))
	assert.True(t, worktreeRegistered(t, realGit, repoRoot, absWorktree),
		"Setup must register the real worktree at the launch-cwd location, not the decoy")
	assert.DirExists(t, absWorktree)

	state, cleanupErr := runCleanupBounded(t, gw)

	require.NoError(t, cleanupErr,
		"Cleanup must remove the real worktree at the launch-cwd location; the bug refuses on "+
			"the post-chdir symlink decoy and returns (CleanupStateUnknown, error), orphaning the real worktree")
	require.Equal(t, CleanupSettled, state,
		"a clean removal establishes its outcome so the caller may safely drop the record")

	assert.NoDirExists(t, absWorktree, "the real worktree must be removed from the launch cwd")
	assert.False(t, worktreeRegistered(t, realGit, repoRoot, absWorktree),
		"git must no longer register the real worktree")
	assert.False(t, branchExists(t, realGit, repoRoot, branch),
		"the real worktree's branch must be deleted once its checkout is removed")

	// The decoy symlink under the post-chdir AF home must survive untouched:
	// cleanup resolved every observation against daemonLaunchCwd and never
	// observed the raw spelling's location.
	fi, lerr := os.Lstat(decoyLink)
	require.NoError(t, lerr, "the decoy symlink must still exist")
	assert.True(t, fi.Mode()&os.ModeSymlink != 0,
		"the decoy symlink must be untouched (still a symlink, not followed or removed)")
	assert.Equal(t, relWorktree, gw.GetWorktreePath(),
		"GetWorktreePath must return the persisted relative spelling unchanged")
}

// TestCleanup_AbsoluteWorktreePathUnaffectedByDaemonLaunchCwd is the no-regression
// guard: resolvedWorktreePath leaves an ABSOLUTE path untouched, so an unrelated
// daemonLaunchCwd must not change Cleanup's behavior for the absolute-path sessions
// that every pre-existing TestCleanup_* exercises. This pins the "the fix is a
// no-op for the common case" half of the contract.
func TestCleanup_AbsoluteWorktreePathUnaffectedByDaemonLaunchCwd(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-probe/abs-cleanup-cwd"

	// daemonLaunchCwd is set to a directory unrelated to the absolute worktree
	// path; an absolute path must never be re-resolved, so cleanup observes the
	// recorded spelling verbatim regardless.
	withDaemonLaunchCwd(t, testguard.CanonicalTempDir(t))
	absWorktree := filepath.Join(testguard.CanonicalTempDir(t), "wt-abs-cleanup-cwd")

	gw, err := NewGitWorktreeFromStorage(repoRoot, absWorktree, "abs-cleanup-cwd", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup))
	assert.True(t, worktreeRegistered(t, realGit, repoRoot, absWorktree))

	state, cleanupErr := runCleanupBounded(t, gw)

	require.NoError(t, cleanupErr)
	require.Equal(t, CleanupSettled, state)
	assert.NoDirExists(t, absWorktree, "the absolute worktree must still be removed")
	assert.False(t, worktreeRegistered(t, realGit, repoRoot, absWorktree))
	assert.False(t, branchExists(t, realGit, repoRoot, branch))
	assert.Equal(t, absWorktree, gw.GetWorktreePath(),
		"GetWorktreePath must return the persisted absolute spelling unchanged")
}
