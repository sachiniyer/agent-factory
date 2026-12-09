package git

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// These tests pin the worktree-side counterpart of the daemonLaunchCwd resolution
// the git runners (worktree_git.go) and the branch probe (branch_prune.go,
// worktree_add_probe.go) already apply. After chdirToNeutralHome moves the daemon
// onto the AF home, every filesystem observation and the positional `worktree add`
// argument in the Setup/rebuild flow must resolve a relative persisted worktreePath
// against daemonLaunchCwd — exactly as the git commands in the same sequence resolve
// their `-C` repoPath. Without the resolution the ownership gate stats the raw
// relative path against the post-chdir process cwd (the AF home) while the git
// commands target the launch-cwd spelling, violating the contract "the stats and
// the git commands must agree on the directory they observe" (#8082), and
// `worktree add <rel>` resolves the positional against cmd.Dir=<repoPath> — creating
// the checkout inside the repository while the record still names the launch-cwd
// path.
//
// TestSetup_RelativeRepoPathResolvesAgainstDaemonLaunchCwd pins the repoPath side
// (ef0ce70d). These tests pin the worktreePath side.

// withDaemonLaunchCwd sets daemonLaunchCwd for the test and restores the previous
// value on cleanup, mirroring the pattern TestSetup_RelativeRepoPathResolvesAgainstDaemonLaunchCwd
// established.
func withDaemonLaunchCwd(t *testing.T, cwd string) {
	t.Helper()
	prev := daemonLaunchCwd
	daemonLaunchCwd = cwd
	t.Cleanup(func() { daemonLaunchCwd = prev })
}

// assertNoStrayWorktreeInsideRepo verifies the bug's harmful case did not occur: the
// `worktree add` positional must resolve against daemonLaunchCwd, not cmd.Dir=<repoPath>,
// so no checkout was created inside the repository directory.
func assertNoStrayWorktreeInsideRepo(t *testing.T, repoRoot, relWorktree string) {
	t.Helper()
	inRepo := filepath.Join(repoRoot, relWorktree)
	if _, err := os.Stat(inRepo); !os.IsNotExist(err) {
		t.Errorf("the worktree must not be created inside the repo at %s; the positional "+
			"`worktree add` argument must resolve against daemonLaunchCwd, not cmd.Dir=<repoPath>", inRepo)
	}
}

// TestResolveAgainstDaemonLaunchCwd pins the shared helper that mirrors the git
// runner's relative-path resolution (runGitCommandContextWithEnvironment) for the
// worktree-side gates. Empty daemonLaunchCwd leaves a relative path untouched so
// non-daemon callers (tests, CLI/TUI) resolve against the current cwd as before.
func TestResolveAgainstDaemonLaunchCwd(t *testing.T) {
	prev := daemonLaunchCwd
	t.Cleanup(func() { daemonLaunchCwd = prev })

	daemonLaunchCwd = ""
	assert.Equal(t, "rel/path", resolveAgainstDaemonLaunchCwd("rel/path"),
		"empty daemonLaunchCwd must leave a relative path untouched")
	assert.Equal(t, "/abs/path", resolveAgainstDaemonLaunchCwd("/abs/path"),
		"an absolute path is never re-resolved")

	daemonLaunchCwd = "/launch"
	assert.Equal(t, "/launch/rel/path", resolveAgainstDaemonLaunchCwd("rel/path"),
		"a relative path joins onto daemonLaunchCwd")
	assert.Equal(t, "/abs/path", resolveAgainstDaemonLaunchCwd("/abs/path"),
		"an absolute path is never re-resolved")
}

// TestSetup_RelativeWorktreePathResolvesAgainstDaemonLaunchCwd is the core pin: a
// session restored with a RELATIVE persisted worktreePath must create the worktree at
// the daemonLaunchCwd-resolved location. Without the fix `worktree add <rel>` resolves
// the positional against cmd.Dir=<repoPath> and creates the checkout INSIDE the
// repository while the record still names the launch-cwd path that no longer exists.
func TestSetup_RelativeWorktreePathResolvesAgainstDaemonLaunchCwd(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-probe/rel-wt"

	launchCwd := testguard.CanonicalTempDir(t)
	absWorktree := filepath.Join(launchCwd, "wt-sub", "wt")
	relWorktree := relPathFrom(t, launchCwd, absWorktree)

	withDaemonLaunchCwd(t, launchCwd)

	gw, err := NewGitWorktreeFromStorage(repoRoot, relWorktree, "rel-wt", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup),
		"the worktree-side gates must resolve a relative worktree path against the daemon "+
			"launch cwd exactly as the git commands do")

	assert.True(t, worktreeRegistered(t, realGit, repoRoot, absWorktree),
		"the worktree must be registered at %s, the daemonLaunchCwd-resolved location", absWorktree)
	assert.DirExists(t, absWorktree,
		"the checkout must land at the launch-cwd-resolved location")
	assertNoStrayWorktreeInsideRepo(t, repoRoot, relWorktree)
	assert.Equal(t, relWorktree, gw.GetWorktreePath(),
		"GetWorktreePath must return the persisted relative spelling, not the resolved one")
}

// TestSetup_RelativeWorktreePathReclaimsOwnStaleAtResolvedLocation pins the harmful
// case end to end: a real worktree registered at the launch-cwd-resolved location is
// force-removed by the reclaim, and the replacement checkout must land at the SAME
// resolved location — not inside the repository. Without the fix the gate's filesystem
// observation targets the post-chdir cwd (nonexistent) while git's listing provides the
// registration; `worktree remove -f` reclaims the real worktree, and `worktree add <rel>`
// recreates it inside the repo, leaving the record pointing at a path that no longer exists.
func TestSetup_RelativeWorktreePathReclaimsOwnStaleAtResolvedLocation(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-probe/rel-wt-reclaim"

	launchCwd := testguard.CanonicalTempDir(t)
	absWorktree := filepath.Join(launchCwd, "wt-reclaim")
	relWorktree := relPathFrom(t, launchCwd, absWorktree)

	// Register a stale worktree at the resolved location on this create's branch.
	runGit(t, repoRoot, "worktree", "add", "-b", branch, absWorktree)
	stale := filepath.Join(absWorktree, "stale.txt")
	require.NoError(t, os.WriteFile(stale, []byte("left by a failed attempt"), 0o644))

	withDaemonLaunchCwd(t, launchCwd)

	gw, err := NewGitWorktreeFromStorage(repoRoot, relWorktree, "rel-wt-reclaim", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup),
		"the gate must reclaim this create's own stale registration at the resolved location")

	assert.True(t, worktreeRegistered(t, realGit, repoRoot, absWorktree),
		"after reclaim the worktree must be re-registered at the launch-cwd-resolved "+
			"location %s, not inside the repo", absWorktree)
	assert.DirExists(t, absWorktree,
		"the recreated checkout must land at the resolved location")
	assert.NoFileExists(t, stale,
		"the reclaim replaces the stale checkout, as it always has")
	assertNoStrayWorktreeInsideRepo(t, repoRoot, relWorktree)
	assert.Equal(t, relWorktree, gw.GetWorktreePath())
	assert.False(t, gw.BranchCreatedByUs(),
		"a reused branch must not be claimed as af-created")
}

// TestSetup_RelativeWorktreePathDecoyUnderPostChdirCwdDoesNotRefuse pins the
// spurious-refusal case: after chdirToNeutralHome moves the daemon onto the AF home,
// a decoy file under the post-chdir process cwd must NOT produce a gate refusal.
// The gate must observe the daemonLaunchCwd-resolved location, not the post-chdir
// one — exactly as the branch probe's stats already do. Also verifies no stray
// parent directory is created under the post-chdir home.
func TestSetup_RelativeWorktreePathDecoyUnderPostChdirCwdDoesNotRefuse(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-probe/rel-wt-decoy"

	launchCwd := testguard.CanonicalTempDir(t)
	absWorktree := filepath.Join(launchCwd, "wt-decoy")
	relWorktree := relPathFrom(t, launchCwd, absWorktree)

	// The daemon chdir'd onto H (the AF home). t.Chdir models the post-chdir
	// process cwd so the raw relative path resolves against H, not launchCwd.
	postChdirHome := testguard.CanonicalTempDir(t)
	t.Chdir(postChdirHome)
	// Place a decoy file ONLY at H/<rel> — the location the buggy gate would
	// observe. The real candidate location <launchCwd>/<rel> is empty.
	decoy := filepath.Join(postChdirHome, relWorktree)
	require.NoError(t, os.MkdirAll(filepath.Dir(decoy), 0o755))
	require.NoError(t, os.WriteFile(decoy, []byte("decoy under post-chdir home"), 0o644))

	withDaemonLaunchCwd(t, launchCwd)

	gw, err := NewGitWorktreeFromStorage(repoRoot, relWorktree, "rel-wt-decoy", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup),
		"the gate must resolve a relative worktree path against daemonLaunchCwd, not the "+
			"post-chdir process cwd; a decoy under the post-chdir home must not produce a refusal")

	assert.True(t, worktreeRegistered(t, realGit, repoRoot, absWorktree),
		"the worktree must be registered at the launch-cwd-resolved location")
	assert.DirExists(t, absWorktree)
	assertNoStrayWorktreeInsideRepo(t, repoRoot, relWorktree)

	// The decoy must be untouched — the gate never observed it.
	assert.FileExists(t, decoy, "the decoy under the post-chdir home must be untouched")

	assert.Equal(t, relWorktree, gw.GetWorktreePath())
}

// TestSetup_RelativeWorktreePathMultiLevelParentCreatedUnderLaunchCwd pins that
// ensureWorktreeParent creates the parent directory under the launch cwd for a
// multi-level relative worktree path, not under the post-chdir process cwd — the
// "stray directories under the AF home" aspect of the bug.
func TestSetup_RelativeWorktreePathMultiLevelParentCreatedUnderLaunchCwd(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-probe/rel-wt-multi"

	launchCwd := testguard.CanonicalTempDir(t)
	absWorktree := filepath.Join(launchCwd, "wt-parent", "wt-leaf")
	relWorktree := relPathFrom(t, launchCwd, absWorktree)

	postChdirHome := testguard.CanonicalTempDir(t)
	t.Chdir(postChdirHome)

	withDaemonLaunchCwd(t, launchCwd)

	gw, err := NewGitWorktreeFromStorage(repoRoot, relWorktree, "rel-wt-multi", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup))

	assert.True(t, worktreeRegistered(t, realGit, repoRoot, absWorktree))
	assert.DirExists(t, absWorktree)
	assertNoStrayWorktreeInsideRepo(t, repoRoot, relWorktree)

	// No stray parent under the post-chdir home.
	strayParent := filepath.Join(postChdirHome, "wt-parent")
	if _, err := os.Stat(strayParent); !os.IsNotExist(err) {
		t.Errorf("ensureWorktreeParent must not create a stray parent at %s under the "+
			"post-chdir home; it must create it under the launch cwd", strayParent)
	}

	assert.Equal(t, relWorktree, gw.GetWorktreePath())
}

// TestRebuildFromExistingBranch_RelativeWorktreePathResolvesAgainstDaemonLaunchCwd
// pins the lost-recovery rebuild path: a relative persisted worktreePath resolves
// against daemonLaunchCwd in both the ownership gate and the `worktree add` positional,
// so the rebuilt checkout lands at the resolved location — not inside the repository.
func TestRebuildFromExistingBranch_RelativeWorktreePathResolvesAgainstDaemonLaunchCwd(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-probe/rel-wt-rebuild"
	// Create the branch without a worktree, as the lost-recovery path expects:
	// the branch survived but the worktree directory vanished.
	runGit(t, repoRoot, "branch", branch)

	launchCwd := testguard.CanonicalTempDir(t)
	absWorktree := filepath.Join(launchCwd, "wt-rebuild")
	relWorktree := relPathFrom(t, launchCwd, absWorktree)

	withDaemonLaunchCwd(t, launchCwd)

	gw, err := NewGitWorktreeFromStorage(repoRoot, relWorktree, "rel-wt-rebuild", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "RebuildFromExistingBranch", gw.RebuildFromExistingBranch),
		"the rebuild path must resolve a relative worktree path against the daemon launch cwd")

	assert.True(t, worktreeRegistered(t, realGit, repoRoot, absWorktree),
		"the rebuilt worktree must be registered at the launch-cwd-resolved location")
	assert.DirExists(t, absWorktree)
	assertNoStrayWorktreeInsideRepo(t, repoRoot, relWorktree)
	assert.Equal(t, relWorktree, gw.GetWorktreePath())
}

// TestRebuildFreshFromRecordedBase_RelativeWorktreePathResolvesAgainstDaemonLaunchCwd
// pins the fresh-recovery rebuild path: both the ownership gate and the `worktree add`
// positional resolve a relative worktreePath against daemonLaunchCwd.
func TestRebuildFreshFromRecordedBase_RelativeWorktreePathResolvesAgainstDaemonLaunchCwd(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	head := gitOut(t, realGit, repoRoot, "rev-parse", "HEAD")
	const branch = "af-probe/rel-wt-fresh"

	launchCwd := testguard.CanonicalTempDir(t)
	absWorktree := filepath.Join(launchCwd, "wt-fresh")
	relWorktree := relPathFrom(t, launchCwd, absWorktree)

	withDaemonLaunchCwd(t, launchCwd)

	gw, err := NewGitWorktreeFromStorage(repoRoot, relWorktree, "rel-wt-fresh", branch, head, false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "RebuildFreshFromRecordedBase", gw.RebuildFreshFromRecordedBase),
		"the fresh rebuild path must resolve a relative worktree path against the daemon launch cwd")

	assert.True(t, worktreeRegistered(t, realGit, repoRoot, absWorktree),
		"the fresh-rebuilt worktree must be registered at the launch-cwd-resolved location")
	assert.DirExists(t, absWorktree)
	assertNoStrayWorktreeInsideRepo(t, repoRoot, relWorktree)
	assert.True(t, branchExists(t, realGit, repoRoot, branch),
		"the fresh rebuild must create the branch")
	assert.True(t, gw.BranchCreatedByUs(),
		"a branch the fresh rebuild created must be marked af-created")
	assert.Equal(t, relWorktree, gw.GetWorktreePath())
}
