package git

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSetup_ContinuesBranchThatExistsOnlyOnOrigin is #5571 W8.7 (LG-10/LG-23).
// An off-box workspace is a fresh clone, so a session branch that already
// exists on origin is there only as origin/<branch>. Setup used to probe only
// refs/heads/<branch> and start a NEW branch of that name from origin's default
// HEAD, so the agent worked beside the existing history and a later archive
// push met a non-fast-forward. The branch must be continued instead, exactly
// as a local branch of that name would be.
func TestSetup_ContinuesBranchThatExistsOnlyOnOrigin(t *testing.T) {
	sandboxHome(t)
	root := testguard.CanonicalTempDir(t)

	source := createGitRepo(t)
	runGit(t, source, "commit", "--allow-empty", "-m", "init")
	bare := filepath.Join(root, "origin.git")
	runGit(t, root, "clone", "-q", "--bare", source, bare)
	checkout := filepath.Join(root, "checkout")
	runGit(t, root, "clone", "-q", bare, checkout)

	gw, _, err := NewGitWorktree(checkout, "continued", branchPrefixForTest(t))
	require.NoError(t, err)
	branch := gw.GetBranchName()
	originMain := branchTip(t, checkout, "HEAD")

	// Someone (an earlier archive --push, another machine) put work on the
	// session's branch on origin after this checkout was cloned.
	pusher := filepath.Join(root, "pusher")
	runGit(t, root, "clone", "-q", bare, pusher)
	runGit(t, pusher, "checkout", "-q", "-b", branch)
	commitFile(t, pusher, "earlier.txt", "earlier work")
	runGit(t, pusher, "push", "-q", "origin", branch)
	earlier := branchTip(t, pusher, "HEAD")

	require.NoError(t, gw.Setup())
	wt := gw.GetWorktreePath()
	assert.Equal(t, earlier, branchTip(t, wt, "HEAD"),
		"the session must continue origin/%s, not start a new branch from origin's default HEAD", branch)
	assert.Equal(t, originMain, gw.GetBaseCommitSHA(),
		"the diff base is the merge-base with origin's default branch, as for a continued local branch")
	assert.True(t, gw.ContinuedOriginBranch(), "the create must be able to say it continued origin's branch")

	// The archive push is now a fast-forward.
	runGit(t, wt, "commit", "--allow-empty", "-m", "session work")
	runGit(t, wt, "push", "-q", "origin", branch)
	assert.Equal(t, branchTip(t, wt, "HEAD"), branchTip(t, bare, "refs/heads/"+branch))
}

// TestSetup_NoOriginBranchStillStartsFromOriginHead pins the unchanged path: a
// branch absent on origin is created from origin's default HEAD as before.
func TestSetup_NoOriginBranchStillStartsFromOriginHead(t *testing.T) {
	sandboxHome(t)
	root := testguard.CanonicalTempDir(t)

	source := createGitRepo(t)
	runGit(t, source, "commit", "--allow-empty", "-m", "init")
	bare := filepath.Join(root, "origin.git")
	runGit(t, root, "clone", "-q", "--bare", source, bare)
	checkout := filepath.Join(root, "checkout")
	runGit(t, root, "clone", "-q", bare, checkout)

	gw, _, err := NewGitWorktree(checkout, "fresh", branchPrefixForTest(t))
	require.NoError(t, err)
	require.NoError(t, gw.Setup())
	head := branchTip(t, checkout, "origin/HEAD")
	assert.Equal(t, head, branchTip(t, gw.GetWorktreePath(), "HEAD"))
	assert.Equal(t, head, gw.GetBaseCommitSHA())
	assert.False(t, gw.ContinuedOriginBranch())
}

// TestSetup_MergedOriginBranchStartsFromOriginHead pins the maintainer's rule
// for a leftover: an origin/<branch> that origin's default branch already
// contains is not continued, so an old merged branch never becomes the base.
func TestSetup_MergedOriginBranchStartsFromOriginHead(t *testing.T) {
	sandboxHome(t)
	root := testguard.CanonicalTempDir(t)

	source := createGitRepo(t)
	runGit(t, source, "commit", "--allow-empty", "-m", "init")
	bare := filepath.Join(root, "origin.git")
	runGit(t, root, "clone", "-q", "--bare", source, bare)
	checkout := filepath.Join(root, "checkout")
	runGit(t, root, "clone", "-q", bare, checkout)

	gw, _, err := NewGitWorktree(checkout, "leftover", branchPrefixForTest(t))
	require.NoError(t, err)
	branch := gw.GetBranchName()

	// The branch was pushed, merged, and main moved on past it.
	pusher := filepath.Join(root, "pusher")
	runGit(t, root, "clone", "-q", bare, pusher)
	defaultBranch := strings.TrimSpace(runGitOut(t, pusher, "rev-parse", "--abbrev-ref", "HEAD"))
	runGit(t, pusher, "checkout", "-q", "-b", branch)
	commitFile(t, pusher, "merged.txt", "merged work")
	runGit(t, pusher, "push", "-q", "origin", branch)
	runGit(t, pusher, "checkout", "-q", defaultBranch)
	runGit(t, pusher, "merge", "-q", "--ff-only", branch)
	runGit(t, pusher, "commit", "--allow-empty", "-m", "later on main")
	runGit(t, pusher, "push", "-q", "origin", defaultBranch)
	mainTip := branchTip(t, pusher, "HEAD")

	require.NoError(t, gw.Setup())
	assert.Equal(t, mainTip, branchTip(t, gw.GetWorktreePath(), "HEAD"),
		"a merged origin/%s must not become the base", branch)
	assert.False(t, gw.ContinuedOriginBranch())
}

// originBranchFixture is a bare origin, a daemon checkout cloned from it, the
// session's GitWorktree in that checkout, and a second clone ("pusher") that
// has put <branch> with one file change on origin and fetched into checkout.
func originBranchFixture(t *testing.T, title string) (gw *GitWorktree, bare, checkout, pusher, branch, defaultBranch string) {
	t.Helper()
	sandboxHome(t)
	root := testguard.CanonicalTempDir(t)
	source := createGitRepo(t)
	runGit(t, source, "commit", "--allow-empty", "-m", "init")
	bare = filepath.Join(root, "origin.git")
	runGit(t, root, "clone", "-q", "--bare", source, bare)
	checkout = filepath.Join(root, "checkout")
	runGit(t, root, "clone", "-q", bare, checkout)
	gw, _, err := NewGitWorktree(checkout, title, branchPrefixForTest(t))
	require.NoError(t, err)
	branch = gw.GetBranchName()
	pusher = filepath.Join(root, "pusher")
	runGit(t, root, "clone", "-q", bare, pusher)
	defaultBranch = strings.TrimSpace(runGitOut(t, pusher, "rev-parse", "--abbrev-ref", "HEAD"))
	runGit(t, pusher, "checkout", "-q", "-b", branch)
	commitFile(t, pusher, "feature.txt", "feature")
	runGit(t, pusher, "push", "-q", "origin", branch)
	runGit(t, pusher, "checkout", "-q", defaultBranch)
	return gw, bare, checkout, pusher, branch, defaultBranch
}

// TestSetup_SquashMergedOriginBranchStartsFromOriginHead: a squash-merged
// branch's tip is never an ancestor of the default branch, but merging it
// would change nothing — it is a leftover, not work to continue.
func TestSetup_SquashMergedOriginBranchStartsFromOriginHead(t *testing.T) {
	gw, _, _, pusher, branch, defaultBranch := originBranchFixture(t, "squashed")
	runGit(t, pusher, "merge", "-q", "--squash", branch)
	runGit(t, pusher, "commit", "-q", "-m", "squash")
	commitFile(t, pusher, "later.txt", "later on main")
	runGit(t, pusher, "push", "-q", "origin", defaultBranch)
	mainTip := branchTip(t, pusher, "HEAD")

	require.NoError(t, gw.Setup())
	assert.Equal(t, mainTip, branchTip(t, gw.GetWorktreePath(), "HEAD"),
		"a squash-merged origin/%s must not become the base", branch)
	assert.False(t, gw.ContinuedOriginBranch())
}

// TestSetup_OriginBranchDeletedOnOriginStartsFromOriginHead: fetch does not
// prune, so the daemon checkout's tracking ref outlives a branch deleted on
// origin. ls-remote must confirm it before the session continues it, and the
// user's stale ref is left alone.
func TestSetup_OriginBranchDeletedOnOriginStartsFromOriginHead(t *testing.T) {
	gw, _, checkout, pusher, branch, _ := originBranchFixture(t, "deleted")
	runGit(t, checkout, "fetch", "-q", "origin")
	runGit(t, pusher, "push", "-q", "origin", "--delete", branch)
	head := branchTip(t, checkout, "origin/HEAD")

	require.NoError(t, gw.Setup())
	assert.Equal(t, head, branchTip(t, gw.GetWorktreePath(), "HEAD"),
		"a branch deleted on origin must not be continued from its stale tracking ref")
	assert.False(t, gw.ContinuedOriginBranch())
	branchTip(t, checkout, "refs/remotes/origin/"+branch) // still there: never pruned
}

// TestSetup_NoOriginDefaultBranchDoesNotContinue: without a resolvable origin
// default branch (no origin/HEAD, main or master), af cannot tell work from a
// leftover, so the create keeps today's base (local HEAD).
func TestSetup_NoOriginDefaultBranchDoesNotContinue(t *testing.T) {
	sandboxHome(t)
	root := testguard.CanonicalTempDir(t)
	source := createGitRepo(t)
	runGit(t, source, "checkout", "-q", "-b", "trunk")
	runGit(t, source, "commit", "--allow-empty", "-m", "init")
	bare := filepath.Join(root, "origin.git")
	runGit(t, root, "clone", "-q", "--bare", source, bare)
	checkout := filepath.Join(root, "checkout")
	runGit(t, root, "clone", "-q", bare, checkout)
	runGit(t, checkout, "remote", "set-head", "origin", "-d")
	// git >= 2.48 recreates origin/HEAD on fetch unless told not to; older
	// versions ignore the key.
	runGit(t, checkout, "config", "remote.origin.followRemoteHEAD", "never")

	gw, _, err := NewGitWorktree(checkout, "headless", branchPrefixForTest(t))
	require.NoError(t, err)
	branch := gw.GetBranchName()
	pusher := filepath.Join(root, "pusher")
	runGit(t, root, "clone", "-q", bare, pusher)
	runGit(t, pusher, "checkout", "-q", "-b", branch)
	commitFile(t, pusher, "work.txt", "work")
	runGit(t, pusher, "push", "-q", "origin", branch)
	localHead := branchTip(t, checkout, "HEAD")

	require.NoError(t, gw.Setup())
	assert.Equal(t, localHead, branchTip(t, gw.GetWorktreePath(), "HEAD"))
	assert.False(t, gw.ContinuedOriginBranch())
}
