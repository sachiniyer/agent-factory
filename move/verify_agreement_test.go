package move

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// #8656 PR 2: the destination's VerifyCommand and the source's workingTree are
// two spellings of one question, so on the same tree they must give the same
// answer — or a faithful move would refuse, or an unfaithful one verify. Each
// case changes the tree in a way one side could see and the other miss.
func TestVerifyCommandAgreesWithWorkingTree(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, dir string){
		"untracked": func(t *testing.T, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "fresh.txt"), []byte("new\n"), 0o644))
		},
		"mode-only": func(t *testing.T, dir string) {
			require.NoError(t, os.Chmod(filepath.Join(dir, "a.txt"), 0o755))
		},
		"assume-unchanged": func(t *testing.T, dir string) {
			run(t, dir, "update-index", "--assume-unchanged", "a.txt")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hidden edit\n"), 0o644))
		},
		"skip-worktree": func(t *testing.T, dir string) {
			run(t, dir, "update-index", "--skip-worktree", "a.txt")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hidden edit\n"), 0o644))
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := repoWithWork(t)
			change(t, dir)
			want, err := workingTree(context.Background(), dir)
			require.NoError(t, err)
			cmd := exec.Command("sh", "-c", (&Snapshot{}).VerifyCommand())
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			require.Equal(t, want, strings.TrimSpace(string(out)), "VerifyCommand and workingTree disagree on the same tree")
			headTree := run(t, dir, "rev-parse", "HEAD^{tree}")
			require.NotEqual(t, headTree, want, "premise: the change is visible to both")
		})
	}
}

// The admission probe refuses what the snapshot refuses, and writes nothing.
func TestCheckMovableRefusesWithoutWriting(t *testing.T) {
	dir := repoWithWork(t)
	refs := run(t, dir, "for-each-ref")
	require.NoError(t, CheckMovable(context.Background(), dir, "feat"))
	require.Equal(t, refs, run(t, dir, "for-each-ref"), "the probe wrote a ref")
	require.ErrorContains(t, CheckMovable(context.Background(), dir, "nope"), `branch "nope" not found`)

	nested := filepath.Join(dir, "vendored")
	run(t, dir, "init", "-q", nested)
	require.NoError(t, os.WriteFile(filepath.Join(nested, "x"), []byte("x"), 0o644))
	run(t, nested, "add", "x")
	run(t, nested, "commit", "-q", "-m", "x")
	require.ErrorContains(t, CheckMovable(context.Background(), dir, "feat"), "vendored")
}

// #8656 (hook → local): on this machine the destination is overlaid and
// verified in Go — Overlay and WorkingTree — and lands on exactly the
// snapshot's tree, as the shell forms do in a sandbox.
func TestOverlayInGoArrivesAtTheSnapshotTree(t *testing.T) {
	dir := repoWithWork(t)
	snap, err := TakeSnapshot(context.Background(), dir, "feat", "s", t.TempDir())
	require.NoError(t, err)
	t.Cleanup(snap.Cleanup)
	dst, _ := destinationOf(t, snap)
	require.NoError(t, snap.Overlay(context.Background(), dst))
	got, err := WorkingTree(context.Background(), dst)
	require.NoError(t, err)
	require.NoError(t, snap.CheckTree(got))
	require.Empty(t, run(t, dst, "diff", "--cached", "--name-only"), "nothing arrives staged")
}
