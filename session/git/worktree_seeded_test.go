package git

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seededCheckoutForTest builds a repo whose own checkout sits on branch — the
// shape a provisioner's seed has when the agent-server binds it. The lease and
// untracked baseline the daemon-side adopt writes live in the git dir, which
// `git rev-parse --absolute-git-dir` names.
func seededCheckoutForTest(t *testing.T, branch string) (repo string, gw *GitWorktree) {
	t.Helper()
	sandboxHome(t)
	repo = createGitRepo(t)
	runGit(t, repo, "config", "user.email", "af@agent-factory.local")
	runGit(t, repo, "config", "user.name", "Agent Factory")
	runGit(t, repo, "commit", "--allow-empty", "-m", "init")
	runGit(t, repo, "checkout", "-b", branch)
	var err error
	gw, err = NewGitWorktreeSeeded(repo, "sess", branch)
	require.NoError(t, err)
	return repo, gw
}

func seedGitDir(t *testing.T, repo string) string {
	t.Helper()
	return strings.TrimSpace(runGitOut(t, repo, "rev-parse", "--absolute-git-dir"))
}

// NewGitWorktreeSeeded binds by contract: the daemon checked the session's
// branch out before launch. A seed whose HEAD moved — a second adoption, or
// anything host-side — must refuse at bind time, the same proof the restart
// re-bind demands (adopt_worktree.go); otherwise setup hooks and the agent
// run on the wrong branch and archive --push publishes it under this
// branch's name (#5571 W11 review P2-3).
func TestNewGitWorktreeSeededRequiresSessionBranch(t *testing.T) {
	sandboxHome(t)
	repo := createGitRepo(t)
	runGit(t, repo, "config", "user.email", "af@agent-factory.local")
	runGit(t, repo, "config", "user.name", "Agent Factory")
	runGit(t, repo, "commit", "--allow-empty", "-m", "init")
	runGit(t, repo, "checkout", "-b", "other/branch")

	gw, err := NewGitWorktreeSeeded(repo, "sess", "sess/branch")
	require.Error(t, err)
	assert.Nil(t, gw)
	assert.Contains(t, err.Error(), "on branch \"other/branch\", not this session's \"sess/branch\"")

	// The matching branch binds fine — the positive arm is exercised by every
	// other test in this file via seededCheckoutForTest.
	gw, err = NewGitWorktreeSeeded(repo, "sess", "other/branch")
	require.NoError(t, err)
	require.NotNil(t, gw)
}

// The seeded cleanup is a LEAVE: checkout, branch and files belong to the
// provisioner's snapshot, so cleanup must remove nothing — but it DOES
// release this session's adoption lease so the snapshot can serve a later
// session (#5571 W11 review P2-1/P3-10).
func TestSeededWorkspaceCleanupLeavesEverythingAndReleasesLease(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/seeded")
	gd := seedGitDir(t, repo)
	lease := filepath.Join(gd, SeedLeaseFileName)
	require.NoError(t, os.WriteFile(lease, []byte("sess/seeded\n"), 0o644))
	// An untracked output and a tracked file both survive cleanup.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "built.o"), []byte("obj"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "src.txt"), []byte("src"), 0o644))
	runGit(t, repo, "add", "src.txt")
	runGit(t, repo, "commit", "-m", "tracked")

	state, err := gw.Cleanup()
	require.NoError(t, err)
	assert.Equal(t, CleanupSettled, state)
	assert.DirExists(t, repo, "the seed's checkout is the provisioner's — never removed")
	assert.FileExists(t, filepath.Join(repo, "built.o"), "untracked outputs stay")
	assert.FileExists(t, filepath.Join(repo, "src.txt"))
	assert.Equal(t, "sess/seeded", strings.TrimSpace(runGitOut(t, repo, "branch", "--show-current")),
		"the session's branch stays checked out for the snapshot's owner")
	assert.NoFileExists(t, lease, "cleanup released this session's lease")

	// A lease naming a DIFFERENT branch is never released under it — the
	// owner could still be live.
	require.NoError(t, os.WriteFile(lease, []byte("other/session\n"), 0o644))
	state, err = gw.Cleanup()
	require.NoError(t, err)
	assert.Equal(t, CleanupSettled, state)
	assert.FileExists(t, lease, "another session's lease is left alone")
}

// SnapshotAndPushBranch's `add -A` would publish the image's baked outputs —
// anything untracked at adoption that .gitignore never covered — onto the
// session branch on origin. The adopt records that untracked set; archive
// unstages it before committing (#5571 W11 review P3-6).
func TestSnapshotAndPushBranchSeededExcludesBaseline(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/archived")
	gd := seedGitDir(t, repo)

	// The image's baked outputs — untracked at adoption — plus one session-made
	// file that SHOULD be snapshotted.
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "node_modules", "dep"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "node_modules", "dep", "index.js"), []byte("// built\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "baked.js"), []byte("// image\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName),
		[]byte("baked.js\x00node_modules/dep/index.js\x00"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "session.go"), []byte("package main\n"), 0o644))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	assert.Equal(t, "sess/archived", got)

	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/sess/archived"))
	tree := runGitOut(t, bare, "ls-tree", "-r", "--name-only", pushed)
	assert.Contains(t, tree, "session.go", "session-made work is snapshotted")
	assert.NotContains(t, tree, "baked.js", "the image's outputs are never published")
	assert.NotContains(t, tree, "index.js", "the image's outputs are never published")
	assert.Equal(t, archiveSnapshotMessage,
		strings.TrimSpace(runGitOut(t, repo, "log", "-1", "--format=%s")),
		"the snapshot commit still carries its label")
	// The baseline files stay in place — excluded, not removed.
	assert.FileExists(t, filepath.Join(repo, "baked.js"))
	assert.FileExists(t, filepath.Join(repo, "node_modules", "dep", "index.js"))
}

// An EMPTY baseline file is not "unstage nothing": feeding it to
// `reset --pathspec-from-file` behaves like a bare `git reset` and unstages
// EVERYTHING add -A staged — the archive would silently push bare HEAD with
// no snapshot. An empty baseline must skip the reset entirely.
func TestSnapshotAndPushBranchSeededEmptyBaseline(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/emptybase")
	gd := seedGitDir(t, repo)
	// The adopt writes an empty file when nothing was untracked at adoption.
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "session.go"), []byte("package main\n"), 0o644))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/"+got))
	tree := runGitOut(t, bare, "ls-tree", "-r", "--name-only", pushed)
	assert.Contains(t, tree, "session.go",
		"an empty baseline must NOT unstage the session's work — the snapshot commit carries it")
}

// Baseline entries are FILENAMES, not pathspecs: `baked[1].txt` recorded at
// adoption must not glob-match a session-created `baked1.txt` — otherwise the
// reset unstages work that was never the image's and the snapshot commit
// silently drops it. The exclusion runs under GIT_LITERAL_PATHSPECS.
func TestSnapshotAndPushBranchSeededBaselineIsLiteralNotGlob(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/literal")
	gd := seedGitDir(t, repo)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "baked[1].txt"), []byte("// image\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName),
		[]byte("baked[1].txt\x00"), 0o600))
	// The session's own file — a glob reading of the baseline entry would
	// match it too.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "baked1.txt"), []byte("session work\n"), 0o644))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/"+got))
	tree := runGitOut(t, bare, "ls-tree", "-r", "--name-only", pushed)
	assert.Contains(t, tree, "baked1.txt",
		"a session file whose name the baseline entry merely glob-matches must be snapshotted")
	assert.NotContains(t, tree, "baked[1].txt", "the baked file itself is still excluded")
	assert.Equal(t, archiveSnapshotMessage,
		strings.TrimSpace(runGitOut(t, repo, "log", "-1", "--format=%s")))
}

// When every dirty path was already untracked at adoption, nothing remains
// staged after the baseline exclusion — the push must still carry the
// committed HEAD rather than fail on a nothing-to-commit snapshot.
func TestSnapshotAndPushBranchSeededBaselineOnlyDirt(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/clean")
	gd := seedGitDir(t, repo)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "baked.js"), []byte("// image\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName), []byte("baked.js\x00"), 0o600))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	head := strings.TrimSpace(runGitOut(t, repo, "rev-parse", "HEAD"))
	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	assert.Equal(t, "sess/clean", got)
	assert.Equal(t, head, strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/sess/clean")),
		"no snapshot commit was needed — the pushed tip is the session's HEAD")
}
