package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// sandboxRepoFixture lays a repository out as a sandbox does: origin, its
// clone (the default branch checked out in the clone's own directory), and
// the session's checkout as a linked worktree on af/s, holding a commit and an
// untracked file of its own, which the move carries.
func sandboxRepoFixture(t *testing.T) (clone, checkout string) {
	t.Helper()
	d := t.TempDir()
	origin := filepath.Join(d, "origin.git")
	gitIn(t, d, "init", "-q", "--bare", "-b", "main", origin)
	seed := filepath.Join(d, "seed")
	gitIn(t, d, "init", "-q", "-b", "main", seed)
	require.NoError(t, os.WriteFile(filepath.Join(seed, ".gitignore"), []byte("*.log\n"), 0o644))
	gitIn(t, seed, "add", "-A")
	gitIn(t, seed, "commit", "-q", "-m", "init")
	gitIn(t, seed, "push", "-q", origin, "main")
	clone = filepath.Join(d, "workspace")
	gitIn(t, d, "clone", "-q", origin, clone)
	checkout = filepath.Join(d, "wt")
	gitIn(t, clone, "worktree", "add", "-q", "-b", "af/s", checkout)
	require.NoError(t, os.WriteFile(filepath.Join(checkout, "work.txt"), []byte("w"), 0o644))
	gitIn(t, checkout, "add", "work.txt")
	gitIn(t, checkout, "commit", "-q", "-m", "session work")
	require.NoError(t, os.WriteFile(filepath.Join(checkout, "untracked.txt"), []byte("u"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(checkout, "run.log"), []byte("l"), 0o644))
	return clone, checkout
}

func moveBackFacts(t *testing.T, clone, checkout string) WorkspaceFacts {
	t.Helper()
	return MeasureWorkspaceFor(checkout, clone, WorkspaceFactsRequest{IncludeIgnored: true})
}

// #8656, the independent review's P1: a move back refuses, and the check
// lists, everything in the sandbox the move does not bring here: another
// worktree's commits and files, the clone's own directory included, and
// commits on any other branch. --discard-ignored never covers them.
func TestMoveBackRefusesWhatLiesOutsideTheCheckout(t *testing.T) {
	t.Run("baseline: the session's own work moves", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		f := moveBackFacts(t, clone, checkout)
		require.NotNil(t, f.Beyond, "measured, and marked as measured")
		require.Equal(t, MoveBackBeyond{}, *f.Beyond)
		require.NoError(t, MoveBackRefusal(f, true, nil))
	})

	t.Run("a second worktree with a commit and an untracked file", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		extra := filepath.Join(filepath.Dir(clone), "extra")
		gitIn(t, clone, "worktree", "add", "-q", "-b", "experiment", extra)
		require.NoError(t, os.WriteFile(filepath.Join(extra, "e.txt"), []byte("e"), 0o644))
		gitIn(t, extra, "add", "e.txt")
		gitIn(t, extra, "commit", "-q", "-m", "experiment")
		require.NoError(t, os.WriteFile(filepath.Join(extra, "loose.txt"), []byte("x"), 0o644))

		f := moveBackFacts(t, clone, checkout)
		require.Equal(t, []string{"experiment"}, f.Beyond.Branches)
		require.Equal(t, 1, f.Beyond.Commits)
		require.Len(t, f.Beyond.Worktrees, 1)
		require.Equal(t, BeyondWorktree{Path: extra, Branch: "experiment", Commits: 1, Changed: []string{"loose.txt"}}, f.Beyond.Worktrees[0])
		for _, discard := range []bool{false, true} {
			err := MoveBackRefusal(f, discard, nil)
			require.ErrorContains(t, err, "worktree "+extra+" (on experiment) holds 1 commit(s)")
			require.ErrorContains(t, err, "changed or untracked files: loose.txt")
			require.ErrorContains(t, err, "on the branch(es) experiment")
		}
	})

	t.Run("plus a commit, an untracked and an ignored file in the clone's own directory", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		extra := filepath.Join(filepath.Dir(clone), "extra")
		gitIn(t, clone, "worktree", "add", "-q", "-b", "experiment", extra)
		require.NoError(t, os.WriteFile(filepath.Join(extra, "e.txt"), []byte("e"), 0o644))
		gitIn(t, extra, "add", "e.txt")
		gitIn(t, extra, "commit", "-q", "-m", "experiment")
		require.NoError(t, os.WriteFile(filepath.Join(clone, "m.txt"), []byte("m"), 0o644))
		gitIn(t, clone, "add", "m.txt")
		gitIn(t, clone, "commit", "-q", "-m", "unpushed on main")
		require.NoError(t, os.WriteFile(filepath.Join(clone, "notes.md"), []byte("n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(clone, "debug.log"), []byte("d"), 0o644))

		f := moveBackFacts(t, clone, checkout)
		require.Equal(t, 2, f.Beyond.Commits)
		require.ElementsMatch(t, []string{"experiment", "main"}, f.Beyond.Branches)
		require.Equal(t, []string{"run.log"}, f.Ignored, "the checkout's own ignored list is unchanged")
		var inClone *BeyondWorktree
		for i := range f.Beyond.Worktrees {
			if f.Beyond.Worktrees[i].Path == clone {
				inClone = &f.Beyond.Worktrees[i]
			}
		}
		require.NotNil(t, inClone)
		require.Equal(t, BeyondWorktree{Path: clone, Branch: "main", Commits: 1, Changed: []string{"notes.md"}, Ignored: []string{"debug.log"}}, *inClone)
		err := MoveBackRefusal(f, true, &WorkspaceFacts{Ignored: f.Ignored})
		require.ErrorContains(t, err, "ignored files: debug.log", "--discard-ignored covers only the checkout's")
		require.ErrorContains(t, err, "changed or untracked files: notes.md")
	})

	t.Run("a detached worktree with a commit", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		det := filepath.Join(filepath.Dir(clone), "det")
		gitIn(t, clone, "worktree", "add", "-q", "--detach", det)
		gitIn(t, det, "commit", "-q", "--allow-empty", "-m", "detached")
		f := moveBackFacts(t, clone, checkout)
		require.Equal(t, 1, f.Beyond.Commits)
		require.Empty(t, f.Beyond.Branches)
		require.ErrorContains(t, MoveBackRefusal(f, true, nil), "worktree "+det+" holds 1 commit(s)")
	})

	t.Run("a submodule with commits of its own", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		subOrigin := filepath.Join(filepath.Dir(clone), "sub.git")
		subSeed := filepath.Join(filepath.Dir(clone), "subseed")
		gitIn(t, filepath.Dir(clone), "init", "-q", "--bare", "-b", "main", subOrigin)
		gitIn(t, filepath.Dir(clone), "init", "-q", "-b", "main", subSeed)
		gitIn(t, subSeed, "commit", "-q", "--allow-empty", "-m", "sub")
		gitIn(t, subSeed, "push", "-q", subOrigin, "main")
		gitIn(t, checkout, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subOrigin, "sub")
		gitIn(t, checkout, "commit", "-q", "-m", "add sub")
		require.NoError(t, MoveBackRefusal(moveBackFacts(t, clone, checkout), true, nil), "a pushed submodule moves")
		gitIn(t, filepath.Join(checkout, "sub"), "commit", "-q", "--allow-empty", "-m", "unpushed in sub")
		f := moveBackFacts(t, clone, checkout)
		require.Equal(t, []string{checkout + ": sub"}, f.Beyond.Submodules)
		require.ErrorContains(t, MoveBackRefusal(f, true, nil), "submodule(s) "+checkout+": sub hold commits no remote has")
	})

	t.Run("a pushed branch elsewhere loses nothing", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		gitIn(t, clone, "branch", "old", "main")
		require.NoError(t, MoveBackRefusal(moveBackFacts(t, clone, checkout), true, nil))
	})

	t.Run("a worktree that cannot be read refuses", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		locked := filepath.Join(filepath.Dir(clone), "locked")
		gitIn(t, clone, "worktree", "add", "-q", "--detach", locked)
		gitIn(t, clone, "worktree", "lock", locked)
		gone := filepath.Join(filepath.Dir(clone), "gone")
		gitIn(t, clone, "worktree", "add", "-q", "--detach", gone)
		require.NoError(t, os.RemoveAll(gone))
		err := MoveBackRefusal(moveBackFacts(t, clone, checkout), true, nil)
		require.ErrorContains(t, err, "the worktree "+locked+", which is locked")
		require.ErrorContains(t, err, "the worktree "+gone+", registered but its directory is gone")
	})

	t.Run("a checkout nested in the clone's directory is its own", func(t *testing.T) {
		d := t.TempDir()
		origin := filepath.Join(d, "origin.git")
		gitIn(t, d, "init", "-q", "--bare", "-b", "main", origin)
		clone := filepath.Join(d, "workspace")
		gitIn(t, d, "clone", "-q", origin, clone)
		gitIn(t, clone, "commit", "-q", "--allow-empty", "-m", "init")
		gitIn(t, clone, "push", "-q", "origin", "main")
		checkout := filepath.Join(clone, "wt")
		gitIn(t, clone, "worktree", "add", "-q", "-b", "af/s", checkout)
		f := moveBackFacts(t, clone, checkout)
		require.Equal(t, MoveBackBeyond{}, *f.Beyond)
	})
}

// An agent-server that predates the measurement answers without it: that is
// never "nothing there", at admission or after the stop.
func TestMoveBackRefusesAnUnmeasuredSandbox(t *testing.T) {
	var f WorkspaceFacts
	require.NoError(t, json.Unmarshal([]byte(`{"exists":true,"dirty_files":3,"unpushed_commits":2,"ignored":[".env"]}`), &f))
	require.Nil(t, f.Beyond)
	for _, discard := range []bool{false, true} {
		require.ErrorContains(t, MoveBackRefusal(f, discard, &WorkspaceFacts{Ignored: []string{".env"}}),
			"cannot say what it holds outside the session's checkout, which the move would delete; upgrade the sandbox's af")
	}
	measured := MeasureWorkspaceFor(t.TempDir(), "", WorkspaceFactsRequest{})
	require.Nil(t, measured.Beyond, "only a move back's request measures it")
}
