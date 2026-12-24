package move

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// #8656 (hook → local): the ignored files a move would lose, listed so the move
// can refuse with them. A whole ignored directory is one line — node_modules
// must not bury a .env — and the list is taken from the tree as it is now, so a
// second call after the agent stopped sees what it wrote since.
func TestIgnoredPathsCollapseWholeDirectories(t *testing.T) {
	dir := repoWithWork(t) // ignores ignored.txt, which it writes
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored.txt\n.env\nnode_modules/\ndist/*.js\n"), 0o644))
	run(t, dir, "add", ".gitignore")
	run(t, dir, "commit", "-q", "-m", "ignores")
	for _, f := range []string{"node_modules/a/b.js", "node_modules/c.js", ".env", "dist/app.js", "dist/keep.css"} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644))
	}
	got, err := IgnoredPaths(context.Background(), dir)
	require.NoError(t, err)
	require.Equal(t, []string{".env", "dist/app.js", "ignored.txt", "node_modules/"}, got,
		"a wholly ignored directory is one entry; a partly ignored one lists its ignored files")

	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env.local"), []byte("x"), 0o644))
	run(t, dir, "config", "core.excludesFile", "/dev/null")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "info", "exclude"), []byte(".env.local\n"), 0o644))
	again, err := IgnoredPaths(context.Background(), dir)
	require.NoError(t, err)
	require.Contains(t, again, ".env.local", "a second call sees what was written since")
}

// #8785 P3-4: git lists a directory holding only ignored files and the file
// in it both (node_modules/ and node_modules/x.log under *.log); the list
// names each once, by the directory.
func TestIgnoredPathsNameEachFileOnce(t *testing.T) {
	dir := repoWithWork(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored.txt\n*.log\n"), 0o644))
	run(t, dir, "add", ".gitignore")
	run(t, dir, "commit", "-q", "-m", "ignores")
	for _, f := range []string{"node_modules/x.log", "node_modules/deep/y.log", "node_modules-x.log", "a.log"} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644))
	}
	got, err := IgnoredPaths(context.Background(), dir)
	require.NoError(t, err)
	for i, p := range got {
		for j, q := range got {
			if i != j && strings.HasSuffix(q, "/") {
				require.False(t, strings.HasPrefix(p, q), "%s is listed beside %s, which covers it: %q", p, q, got)
			}
		}
	}
	require.Contains(t, got, "node_modules-x.log", "a sibling that sorts before the directory stays")
	require.Contains(t, got, "a.log")
}

// #8656 (independent review of PR 4): a worktree checked out on another branch —
// or detached — would be snapshotted as the session's branch with the other
// branch's working tree as "uncommitted work", and that branch's commits left
// out of the bundle. The snapshot and the admission probe refuse it, naming
// what is checked out.
func TestSnapshotRefusesAWorktreeOffTheSessionBranch(t *testing.T) {
	for name, leave := range map[string]func(t *testing.T, dir string){
		"another branch": func(t *testing.T, dir string) {
			run(t, dir, "checkout", "-q", "-b", "other")
			run(t, dir, "commit", "-q", "-am", "work only on other")
		},
		"detached": func(t *testing.T, dir string) {
			run(t, dir, "checkout", "-q", "--detach")
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := repoWithWork(t)
			leave(t, dir)
			_, err := TakeSnapshot(context.Background(), dir, "feat", "s", t.TempDir())
			require.ErrorContains(t, err, "not on the session's branch feat")
			require.ErrorContains(t, err, "into feat (or push it), then check out feat", "committed work elsewhere does not move either")
			require.ErrorContains(t, CheckMovable(context.Background(), dir, "feat"), "not on the session's branch feat")
		})
	}
}

// #8656 PR 5's recheck: the snapshot described without a bundle — the same
// checks, head and tree as TakeSnapshot, and no bundle file or ref written.
func TestDescribeSnapshotWritesNothing(t *testing.T) {
	dir := repoWithWork(t)
	refs := run(t, dir, "for-each-ref")
	desc, err := DescribeSnapshot(context.Background(), dir, "feat", "s")
	require.NoError(t, err)
	require.Empty(t, desc.BundlePath)
	require.Equal(t, refs, run(t, dir, "for-each-ref"), "no ref is left behind")

	full, err := TakeSnapshot(context.Background(), dir, "feat", "s", t.TempDir())
	require.NoError(t, err)
	t.Cleanup(full.Cleanup)
	require.Equal(t, full.Branch, desc.Branch)
	require.Equal(t, full.Head, desc.Head)
	require.Equal(t, full.Tree, desc.Tree)
	require.Equal(t, full.Ref, desc.Ref)
	require.True(t, desc.Dirty)

	run(t, dir, "checkout", "-q", "--detach")
	_, err = DescribeSnapshot(context.Background(), dir, "feat", "s")
	require.ErrorContains(t, err, "not on the session's branch", "the same refusals as the snapshot")
}
