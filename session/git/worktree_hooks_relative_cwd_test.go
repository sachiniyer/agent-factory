package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests pin the post-worktree hook runner's cwd after chdirToNeutralHome
// moved the daemon onto the AF home: a session restored with a RELATIVE
// persisted worktreePath must run its post_worktree_commands with cwd at the
// daemonLaunchCwd-resolved checkout — the same directory the `worktree add`
// positional targeted and the ownership gate observed. Before the fix,
// runHooks forwarded the raw g.worktreePath to the hook runner, which set
// cmd.Dir = run.worktreePath unresolved; the relative path resolved against the
// post-chdir AF home (where no checkout existed), so the hook either failed to
// start (chdir ENOENT) or silently ran against a decoy directory.
//
// The siblings in worktree_setup_relative_worktree_test.go pin the worktree-side
// filesystem gates and the `worktree add` positional for the same frame (#8127);
// these pin the one consumer in that sequence that was left on the raw spelling.

// hookCwdRepo builds a real repo whose single post-worktree hook records its
// process cwd (via pwd) to an ABSOLUTE marker path outside the worktree. The
// marker lets a test assert WHICH directory the hook child started in: the
// checkout's daemonLaunchCwd-resolved location (the fix) or the post-chdir AF
// home (the bug). Returns the repo root and the cwd marker path.
func hookCwdRepo(t *testing.T) (repoRoot, cwdMarker string) {
	t.Helper()
	sandboxHome(t)
	repoRoot = createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	cwdMarker = filepath.Join(t.TempDir(), "hook-cwd")
	repoID := config.RepoIDFromRoot(repoRoot)
	writeLegacyRepoConfig(t, repoID, &config.RepoConfig{
		PostWorktreeCommands: []string{"pwd > " + shellQuoteForShim(cwdMarker)},
	})
	cfg := config.DefaultConfig()
	cfg.BranchPrefix = "test/"
	require.NoError(t, config.SaveConfig(cfg))
	return repoRoot, cwdMarker
}

// readHookCwd waits for the marker file written by a `pwd > marker` hook and
// returns the trimmed cwd. It fails the test if the marker is missing — which is
// itself the bug's rawest form: a hook that could not chdir to its (wrong) cwd
// never starts and never writes the marker.
func readHookCwd(t *testing.T, marker string) string {
	t.Helper()
	if !waitForFile(t, marker, 20*time.Second) {
		t.Fatalf("the post-worktree hook never wrote its cwd marker %s — it failed to start "+
			"(the bug: chdir ENOENT on a relative cmd.Dir under the post-chdir AF home) or never ran", marker)
	}
	return strings.TrimSpace(readFile(t, marker))
}

// relativeWorktreeWithPostChdirHome models the post-chdirToNeutralHome daemon:
// daemonLaunchCwd is set to the launch cwd, and the test process is chdir'd to a
// separate "AF home" directory, so a relative cmd.Dir (the bug) resolves beneath
// the AF home rather than the launch cwd. Returns the launch cwd, the absolute
// worktree path under it, the relative persisted spelling, and the post-chdir
// home (where the bug's cwd would land).
func relativeWorktreeWithPostChdirHome(t *testing.T, worktreeLeaf string) (
	launchCwd, absWorktree, relWorktree, postChdirHome string,
) {
	t.Helper()
	launchCwd = testguard.CanonicalTempDir(t)
	absWorktree = filepath.Join(launchCwd, worktreeLeaf)
	relWorktree = relPathFrom(t, launchCwd, absWorktree)
	postChdirHome = testguard.CanonicalTempDir(t)
	t.Chdir(postChdirHome)
	withDaemonLaunchCwd(t, launchCwd)
	return launchCwd, absWorktree, relWorktree, postChdirHome
}

// decoyUnderPostChdirHome creates a directory at <postChdirHome>/<relWorktree>
// (the location the buggy hook child would chdir into) containing a witness
// file, so the test can verify the hook did NOT run there. Returns the decoy
// path and the witness file path.
func decoyUnderPostChdirHome(t *testing.T, postChdirHome, relWorktree string) (decoyDir, witness string) {
	t.Helper()
	decoyDir = filepath.Join(postChdirHome, relWorktree)
	require.NoError(t, os.MkdirAll(decoyDir, 0o755))
	witness = filepath.Join(decoyDir, "hookcwd-witness")
	require.NoError(t, os.WriteFile(witness, []byte("decoy under post-chdir AF home"), 0o644))
	return decoyDir, witness
}

// TestSetup_RelativeWorktreePath_HookCwdIsResolvedLocation is the core pin: a
// session restored with a RELATIVE persisted worktreePath must run its
// post-worktree hooks with cwd at the daemonLaunchCwd-resolved checkout, not
// under the post-chdir AF home where no checkout was created. A decoy directory
// is pre-created under the AF home at the relative spelling so the bug's failure
// mode (hook runs against the decoy) is detectable rather than a silent chdir
// ENOENT.
func TestSetup_RelativeWorktreePath_HookCwdIsResolvedLocation(t *testing.T) {
	repoRoot, cwdMarker := hookCwdRepo(t)
	const branch = "af-probe/rel-wt-hook-cwd"

	_, absWorktree, relWorktree, postChdirHome := relativeWorktreeWithPostChdirHome(t, "wt-hook-cwd")
	decoyDir, witness := decoyUnderPostChdirHome(t, postChdirHome, relWorktree)

	gw, err := NewGitWorktreeFromStorage(repoRoot, relWorktree, "rel-wt-hook-cwd", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup))
	require.True(t, closed(gw.HooksDone(), 20*time.Second),
		"the post-worktree hook never finished")

	hookCwd := readHookCwd(t, cwdMarker)
	assert.Equal(t, absWorktree, hookCwd,
		"the post-worktree hook child's cwd must be the checkout's "+
			"daemonLaunchCwd-resolved location, not the post-chdir AF home where no "+
			"checkout was created")
	assert.Equal(t, relWorktree, gw.GetWorktreePath(),
		"GetWorktreePath must return the persisted relative spelling, not the resolved one")
	assert.FileExists(t, witness,
		"the decoy under the post-chdir AF home must be untouched — the hook must not have run there")
	// No hook-created artefacts in the decoy: the hook ran in the checkout.
	entries, err := os.ReadDir(decoyDir)
	require.NoError(t, err)
	assert.Len(t, entries, 1,
		"the decoy directory under the post-chdir AF home must contain only the pre-created "+
			"witness (1 entry); extra entries mean the hook ran in the decoy")
}

// TestSetup_RelativeWorktreePath_HookStartsWithoutDecoyUnderAFHome verifies the
// bug's other failure mode: without a pre-created decoy, the buggy hook child
// tries to chdir to a nonexistent directory under the post-chdir AF home and
// fails to start entirely (chdir ENOENT). With the fix the hook starts in the
// checkout and writes its cwd. The test asserts the marker is written with the
// resolved checkout path — proving the hook ran at all, and in the right place.
func TestSetup_RelativeWorktreePath_HookStartsWithoutDecoyUnderAFHome(t *testing.T) {
	repoRoot, cwdMarker := hookCwdRepo(t)
	const branch = "af-probe/rel-wt-hook-nodecoy"

	_, absWorktree, relWorktree, _ := relativeWorktreeWithPostChdirHome(t, "wt-hook-nodecoy")

	gw, err := NewGitWorktreeFromStorage(repoRoot, relWorktree, "rel-wt-hook-nodecoy", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup))
	require.True(t, closed(gw.HooksDone(), 20*time.Second),
		"the post-worktree hook never finished")

	hookCwd := readHookCwd(t, cwdMarker)
	assert.Equal(t, absWorktree, hookCwd,
		"the post-worktree hook must start in the checkout's resolved location even when no "+
			"directory exists under the post-chdir AF home — without the fix the relative "+
			"cmd.Dir resolves beneath the AF home (chdir ENOENT) and the hook never starts")
	assert.Equal(t, relWorktree, gw.GetWorktreePath())
}

// TestSetup_RelativeWorktreePath_HookWritesIntoCheckout verifies the hook's side
// effects land in the checkout, not the decoy: a hook that touches a relative
// file relative to its cwd must create it inside the checkout (the resolved
// location), not inside the decoy under the AF home.
func TestSetup_RelativeWorktreePath_HookWritesIntoCheckout(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-probe/rel-wt-hook-write"

	_, absWorktree, relWorktree, postChdirHome := relativeWorktreeWithPostChdirHome(t, "wt-hook-write")
	decoyDir, _ := decoyUnderPostChdirHome(t, postChdirHome, relWorktree)

	repoID := config.RepoIDFromRoot(repoRoot)
	writeLegacyRepoConfig(t, repoID, &config.RepoConfig{
		PostWorktreeCommands: []string{"touch hook-side-effect"},
	})
	cfg := config.DefaultConfig()
	cfg.BranchPrefix = "test/"
	require.NoError(t, config.SaveConfig(cfg))

	gw, err := NewGitWorktreeFromStorage(repoRoot, relWorktree, "rel-wt-hook-write", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup))
	require.True(t, closed(gw.HooksDone(), 20*time.Second),
		"the post-worktree hook never finished")

	assert.FileExists(t, filepath.Join(absWorktree, "hook-side-effect"),
		"the hook's relative-path side effect must land in the checkout (the resolved location)")
	assert.NoFileExists(t, filepath.Join(decoyDir, "hook-side-effect"),
		"the hook's relative-path side effect must NOT land in the decoy under the post-chdir AF home")
	assert.Equal(t, relWorktree, gw.GetWorktreePath())
}

// TestRebuildFromExistingBranch_RelativeWorktreePath_HookCwdIsResolvedLocation
// pins the lost-recovery rebuild path: a relative persisted worktreePath must
// run the rebuilt worktree's post-worktree hooks with cwd at the resolved
// location. The rebuild calls startHooks() -> runHooks() after recreating the
// checkout, so the same fix applies.
func TestRebuildFromExistingBranch_RelativeWorktreePath_HookCwdIsResolvedLocation(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-probe/rel-wt-hook-rebuild"
	runGit(t, repoRoot, "branch", branch)

	_, absWorktree, relWorktree, _ := relativeWorktreeWithPostChdirHome(t, "wt-hook-rebuild")

	cwdMarker := filepath.Join(t.TempDir(), "hook-cwd-rebuild")
	repoID := config.RepoIDFromRoot(repoRoot)
	writeLegacyRepoConfig(t, repoID, &config.RepoConfig{
		PostWorktreeCommands: []string{"pwd > " + shellQuoteForShim(cwdMarker)},
	})
	cfg := config.DefaultConfig()
	cfg.BranchPrefix = "test/"
	require.NoError(t, config.SaveConfig(cfg))

	gw, err := NewGitWorktreeFromStorage(repoRoot, relWorktree, "rel-wt-hook-rebuild", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "RebuildFromExistingBranch", gw.RebuildFromExistingBranch))
	require.True(t, closed(gw.HooksDone(), 20*time.Second),
		"the rebuilt worktree's hook never finished")

	assert.True(t, worktreeRegistered(t, realGit, repoRoot, absWorktree),
		"the rebuilt worktree must be registered at the resolved location")
	hookCwd := readHookCwd(t, cwdMarker)
	assert.Equal(t, absWorktree, hookCwd,
		"the rebuilt worktree's post-worktree hook must run at the resolved checkout location")
	assert.Equal(t, relWorktree, gw.GetWorktreePath())
}

// TestRebuildFreshFromRecordedBase_RelativeWorktreePath_HookCwdIsResolvedLocation
// pins the fresh-recovery rebuild path: both the branch and worktree are gone,
// and the rebuild recreates them from the recorded base commit. The hook must
// run at the resolved location.
func TestRebuildFreshFromRecordedBase_RelativeWorktreePath_HookCwdIsResolvedLocation(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	head := gitOut(t, realGit, repoRoot, "rev-parse", "HEAD")
	const branch = "af-probe/rel-wt-hook-fresh"

	_, absWorktree, relWorktree, _ := relativeWorktreeWithPostChdirHome(t, "wt-hook-fresh")

	cwdMarker := filepath.Join(t.TempDir(), "hook-cwd-fresh")
	repoID := config.RepoIDFromRoot(repoRoot)
	writeLegacyRepoConfig(t, repoID, &config.RepoConfig{
		PostWorktreeCommands: []string{"pwd > " + shellQuoteForShim(cwdMarker)},
	})
	cfg := config.DefaultConfig()
	cfg.BranchPrefix = "test/"
	require.NoError(t, config.SaveConfig(cfg))

	gw, err := NewGitWorktreeFromStorage(repoRoot, relWorktree, "rel-wt-hook-fresh", branch, head, false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "RebuildFreshFromRecordedBase", gw.RebuildFreshFromRecordedBase))
	require.True(t, closed(gw.HooksDone(), 20*time.Second),
		"the fresh-rebuilt worktree's hook never finished")

	assert.True(t, worktreeRegistered(t, realGit, repoRoot, absWorktree),
		"the fresh-rebuilt worktree must be registered at the resolved location")
	hookCwd := readHookCwd(t, cwdMarker)
	assert.Equal(t, absWorktree, hookCwd,
		"the fresh-rebuilt worktree's post-worktree hook must run at the resolved checkout location")
	assert.Equal(t, relWorktree, gw.GetWorktreePath())
}

// TestSetup_AbsoluteWorktreePath_HookCwdIsWorktree is the no-regression guard:
// an ABSOLUTE persisted worktreePath (the common case for af's own create paths)
// must run the hook in the checkout exactly as before. resolvedWorktreePath()
// returns an absolute path unchanged, so the fix is a no-op here.
func TestSetup_AbsoluteWorktreePath_HookCwdIsWorktree(t *testing.T) {
	sandboxHome(t)
	realGit := realGitPath(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-probe/abs-wt-hook"

	// Absolute worktree path; daemonLaunchCwd is NOT set (non-daemon caller).
	// resolvedWorktreePath() must return it unchanged so the hook runs there.
	absWorktree := filepath.Join(testguard.CanonicalTempDir(t), "wt-abs-hook")

	cwdMarker := filepath.Join(t.TempDir(), "hook-cwd-abs")
	repoID := config.RepoIDFromRoot(repoRoot)
	writeLegacyRepoConfig(t, repoID, &config.RepoConfig{
		PostWorktreeCommands: []string{"pwd > " + shellQuoteForShim(cwdMarker)},
	})
	cfg := config.DefaultConfig()
	cfg.BranchPrefix = "test/"
	require.NoError(t, config.SaveConfig(cfg))

	gw, err := NewGitWorktreeFromStorage(repoRoot, absWorktree, "abs-wt-hook", branch, "", false, false)
	require.NoError(t, err)

	require.NoError(t, runBounded(t, 60*time.Second, "Setup", gw.Setup))
	require.True(t, closed(gw.HooksDone(), 20*time.Second),
		"the post-worktree hook never finished")

	assert.True(t, worktreeRegistered(t, realGit, repoRoot, absWorktree))
	hookCwd := readHookCwd(t, cwdMarker)
	assert.Equal(t, absWorktree, hookCwd,
		"an absolute worktreePath must run the hook in the checkout — the fix is a no-op for absolute paths")
	assert.Equal(t, absWorktree, gw.GetWorktreePath(),
		"GetWorktreePath must return the absolute path as persisted")
}

// TestResolveHookConfig_ProbeResolvesAgainstDaemonLaunchCwd verifies the
// config probe's consistency fix: resolveHookConfig resolves the worktree path
// against daemonLaunchCwd before probing config.RepoFromPath, so the probe
// observes the same checkout the Setup/rebuild sequence created. With a relative
// worktreePath and daemonLaunchCwd set, the probe locates the checkout at the
// resolved location; the raw spelling would fall back to config.ResolveConfig(repoPath).
func TestResolveHookConfig_ProbeResolvesAgainstDaemonLaunchCwd(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	launchCwd := testguard.CanonicalTempDir(t)
	absWorktree := filepath.Join(launchCwd, "wt-cfg-probe")
	relWorktree := relPathFrom(t, launchCwd, absWorktree)

	// Create the checkout at the resolved location so config.RepoFromPath can
	// locate a checked-out repo there.
	const branch = "af-probe/cfg-probe"
	runGit(t, repoRoot, "branch", branch)
	runGit(t, repoRoot, "worktree", "add", absWorktree, branch)
	t.Cleanup(func() {
		_ = os.RemoveAll(absWorktree)
		cmd := exec.Command("git", "-C", repoRoot, "worktree", "prune")
		_ = cmd.Run()
	})

	postChdirHome := testguard.CanonicalTempDir(t)
	t.Chdir(postChdirHome)
	withDaemonLaunchCwd(t, launchCwd)

	// resolveHookConfig with a relative worktreePath must resolve the probe path
	// against daemonLaunchCwd. The raw spelling would probe <postChdirHome>/<rel>,
	// where no checkout exists, and fall back to config.ResolveConfig(repoPath).
	// The resolved spelling probes <launchCwd>/<rel>, where the checkout lives.
	cfg, _, err := resolveHookConfig(hookRun{
		repoPath:     repoRoot,
		worktreePath: relWorktree,
	})
	require.NoError(t, err, "resolveHookConfig must resolve the worktree path against "+
		"daemonLaunchCwd so the probe locates the checkout")
	require.NotNil(t, cfg)
}

// TestVerifyHookResumeWorktree_RelativeWorktreePathResolvesAgainstDaemonLaunchCwd
// pins the resume-time verification the adoption loop runs on a daemon restart:
// with daemonLaunchCwd set and a RELATIVE persisted worktreePath, the identity
// marker was recorded at the resolved checkout location (newHookProgress probes
// resolveAgainstDaemonLaunchCwd(run.worktreePath)), so verifyHookResumeWorktree
// must receive that same resolved spelling — exactly what startHookProgressAdoption
// now passes. Without the resolution, adoption forwards the raw relative
// p.Worktree; readHookWorktreeIdentity probes beneath the post-chdir AF home
// (where no checkout exists), so verification retries forever instead of
// resuming the unstarted command suffix.
func TestVerifyHookResumeWorktree_RelativeWorktreePathResolvesAgainstDaemonLaunchCwd(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af-probe/cfg-resume-verify"
	runGit(t, repoRoot, "branch", branch)

	launchCwd := testguard.CanonicalTempDir(t)
	absWorktree := filepath.Join(launchCwd, "wt-resume-verify")
	relWorktree := relPathFrom(t, launchCwd, absWorktree)

	// Register the worktree at the resolved location — the same positional
	// Setup/rebuild resolve against daemonLaunchCwd (#8127).
	runGit(t, repoRoot, "worktree", "add", absWorktree, branch)
	t.Cleanup(func() {
		_ = os.RemoveAll(absWorktree)
		_ = exec.Command("git", "-C", repoRoot, "worktree", "prune").Run()
	})

	postChdirHome := testguard.CanonicalTempDir(t)
	t.Chdir(postChdirHome)
	withDaemonLaunchCwd(t, launchCwd)

	// Record the identity at the resolved checkout location, exactly as
	// newHookProgress does: boundedRecordHookWorktreeIdentity(repoPath,
	// resolveAgainstDaemonLaunchCwd(run.worktreePath)).
	identity, err := recordHookWorktreeIdentity(repoRoot, resolveAgainstDaemonLaunchCwd(relWorktree))
	require.NoError(t, err, "the identity marker must install at the resolved checkout location")
	require.NotNil(t, identity, "a recorded identity must carry a token")

	// The fix: adoption passes resolveAgainstDaemonLaunchCwd(p.Worktree), so
	// the verification probe reaches the checkout and the recorded identity
	// verifies, unblocking resume of the unstarted suffix.
	require.NoError(t,
		verifyHookResumeWorktree(context.Background(), repoRoot, resolveAgainstDaemonLaunchCwd(relWorktree), branch, identity),
		"the recorded identity must verify when adoption resolves the relative persisted path against daemonLaunchCwd")

	// The bug this closes: the raw relative spelling probes beneath the
	// post-chdir AF home, where no checkout exists, so verification cannot read
	// the identity and would retry indefinitely.
	verifyErr := verifyHookResumeWorktree(context.Background(), repoRoot, relWorktree, branch, identity)
	require.Error(t, verifyErr,
		"the raw relative spelling probes beneath the post-chdir AF home — pinning the bug the fix closes")
}
