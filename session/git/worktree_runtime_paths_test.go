package git

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A seeded workspace whose worktree contains af's runtime dirs — the seed
// is the sandbox user's $HOME — must never publish them: af writes
// af-callback.env's token there AFTER adoption, so the at-adoption baseline
// cannot know about it, and archive's `add -Af` would otherwise sweep it
// onto origin (#8332).
func TestSnapshotAndPushBranchSeededNeverStagesRuntimeDirs(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/home")
	t.Setenv("HOME", repo)

	sessDir := filepath.Join(repo, RuntimeSessionRootName, "task.123456")
	require.NoError(t, os.MkdirAll(sessDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sessDir, "af-callback.env"),
		[]byte("AF_DAEMON_TOKEN=secret-token-value\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, RuntimeBinDirName), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, RuntimeBinDirName, "af"), []byte("bin"), 0o755))
	// An agent's own `git add -f` already staged one runtime file — the
	// archive must unstage it, not just skip it in its own sweep.
	prestaged := filepath.Join(repo, RuntimeSessionRootName, "old.777", "af-runtime-identity")
	require.NoError(t, os.MkdirAll(filepath.Dir(prestaged), 0o700))
	require.NoError(t, os.WriteFile(prestaged, []byte("id"), 0o600))
	runGit(t, repo, "add", "-f", filepath.Join(RuntimeSessionRootName, "old.777", "af-runtime-identity"))
	// Session work — including a name that only SHARES the runtime dir's
	// prefix — is snapshotted as always.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "session.go"), []byte("package main\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, RuntimeSessionRootName+"-notes"), []byte("mine\n"), 0o644))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/"+got))
	tree := runGitOut(t, bare, "ls-tree", "-r", "--name-only", pushed)
	assert.Contains(t, tree, "session.go")
	assert.Contains(t, tree, RuntimeSessionRootName+"-notes", "a prefix-sharing name is not a runtime dir")
	assert.NotContains(t, tree, "af-callback.env", "af's callback token is never published")
	assert.NotContains(t, tree, "af-runtime-identity", "a pre-staged runtime file is unstaged too")
	assert.NotContains(t, tree, RuntimeBinDirName+"/", "the binary cache is never published")
	assert.FileExists(t, filepath.Join(sessDir, "af-callback.env"), "excluded, never removed")
}

// When af's runtime files are the only dirt, nothing is left to commit: the
// archive pushes HEAD as-is rather than failing on an empty snapshot.
func TestSnapshotAndPushBranchSeededRuntimeOnlyDirt(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/runtimeonly")
	t.Setenv("HOME", repo)
	sessDir := filepath.Join(repo, RuntimeSessionRootName, "task.1")
	require.NoError(t, os.MkdirAll(sessDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sessDir, "af-callback.env"), []byte("t\n"), 0o600))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	head := strings.TrimSpace(runGitOut(t, repo, "rev-parse", "HEAD"))
	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	assert.Equal(t, head, strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/"+got)))
}

func TestSeedRuntimeExcludes(t *testing.T) {
	wt := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(t.TempDir(), "home")
	require.NoError(t, os.Symlink(wt, link))

	got := seedRuntimeExcludes(wt, []string{
		filepath.Join(wt, ".af-sessions"),      // inside: excluded
		filepath.Join(link, ".af-bin"),         // inside via a symlink: excluded
		filepath.Join(wt, ".af-sessions"),      // duplicate collapses
		filepath.Join(wt, "deep", "root"),      // nested: slash-separated
		wt,                                     // the worktree itself: never "."
		filepath.Dir(wt),                       // an ancestor: never ".."
		filepath.Join(outside, ".af-sessions"), // outside: ignored
		"relative/.af-sessions",                // relative: ignored
		"",                                     // empty: ignored
	})
	assert.Equal(t, []string{".af-sessions", ".af-bin", "deep/root"}, got)

	assert.Equal(t, []string{"add", "-Af"}, seedRuntimeAddArgs(nil))
	assert.Equal(t, []string{"add", "-Af", "--", ":(top)", ":(exclude,top,literal).af-sessions"},
		seedRuntimeAddArgs([]string{".af-sessions"}))
}
