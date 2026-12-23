package move

import (
	"context"
	"os"
	"path/filepath"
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
