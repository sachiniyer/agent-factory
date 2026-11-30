package git

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// #8003 item A: a refused registers-nothing shortcut names the exact entry
// that blocked it and a concrete way out — the #2110 dead end was git's bare
// "fatal: not a git repository", which named neither.
// =============================================================================

// TestRemoveWorktreeDir_RefusalNamesTheBlockingEntry pins item A's property 1:
// every shape that still refuses — metadata git's own repository-layout check
// could use, or an entry that could not be inspected — is named in the error
// by its full path, alongside the remedy, so a remedied re-run can finish.
func TestRemoveWorktreeDir_RefusalNamesTheBlockingEntry(t *testing.T) {
	type blockedCase struct {
		name     string
		plant    func(t *testing.T, root string)
		blocking []string // entries the refusal must name, relative to root
	}
	cases := []blockedCase{
		{"ref-shaped HEAD", func(t *testing.T, root string) {
			require.NoError(t, os.WriteFile(filepath.Join(root, "HEAD"),
				[]byte("ref: refs/heads/master\n"), 0o644))
		}, []string{"HEAD"}},
		{"detached HEAD", func(t *testing.T, root string) {
			require.NoError(t, os.WriteFile(filepath.Join(root, "HEAD"),
				[]byte("0123456789abcdef0123456789abcdef01234567\n"), 0o644))
		}, []string{"HEAD"}},
		{"objects directory", func(t *testing.T, root string) {
			require.NoError(t, os.MkdirAll(filepath.Join(root, "objects"), 0o755))
		}, []string{"objects"}},
		{"refs directory", func(t *testing.T, root string) {
			require.NoError(t, os.MkdirAll(filepath.Join(root, "refs"), 0o755))
		}, []string{"refs"}},
		{"worktrees leaf", func(t *testing.T, root string) {
			require.NoError(t, os.MkdirAll(filepath.Join(root, "worktrees", "wt"), 0o755))
		}, []string{"worktrees"}},
		{"objects as a file", func(t *testing.T, root string) {
			require.NoError(t, os.WriteFile(filepath.Join(root, "objects"), []byte("x"), 0o644))
		}, []string{"objects"}},
		{"dangling .git link", func(t *testing.T, root string) {
			require.NoError(t, os.Symlink(filepath.Join(root, "unmounted"),
				filepath.Join(root, ".git")))
		}, []string{".git"}},
		{"dangling HEAD link", func(t *testing.T, root string) {
			require.NoError(t, os.Symlink(filepath.Join(root, "unmounted"),
				filepath.Join(root, "HEAD")))
		}, []string{"HEAD"}},
		{"HEAD as a directory", func(t *testing.T, root string) {
			require.NoError(t, os.MkdirAll(filepath.Join(root, "HEAD"), 0o755))
		}, []string{"HEAD"}},
		{"oversize HEAD with ref-shaped prefix", func(t *testing.T, root string) {
			// git's own layout check accepts the ref-shaped prefix (it reads
			// only a small window and sees a valid refname), but the file is
			// larger than the bounded pointer reader may inspect — it must
			// block as uninspectable, never read as debris (N3).
			require.NoError(t, os.WriteFile(filepath.Join(root, "HEAD"),
				[]byte("ref: refs/heads/master"+strings.Repeat("x", archivedWorktreePointerMaxSize)+"\n"),
				0o644))
		}, []string{"HEAD"}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.Contains(tc.name, "link") {
				t.Skip("symlink creation needs privileges on Windows")
			}
			sandboxHome(t)
			root, worktreePath, canary := deGittedRootFixture(t, func(root string) { tc.plant(t, root) })
			requireRevParseRefuses(t, root)

			removed, err := RemoveWorktreeDir(root, worktreePath)

			assert.False(t, removed, "surviving metadata means 'registers nothing' is unproven")
			require.ErrorIs(t, err, ErrWorktreeStillRegistered,
				"the refusal must stay classifiable so reset PRESERVES the session record")
			for _, member := range tc.blocking {
				assert.Contains(t, err.Error(), filepath.Join(root, member),
					"the refusal must name the exact entry that blocked the shortcut")
			}
			assert.Contains(t, err.Error(), "re-run",
				"the refusal must name a concrete way out, not just the blockage")
			assert.FileExists(t, canary, "the occupant's files must survive")
		})
	}

	t.Run("uninspectable HEAD is named too", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod-based unreadability is bypassed by root")
		}
		sandboxHome(t)
		root, worktreePath, canary := deGittedRootFixture(t, func(root string) {
			head := filepath.Join(root, "HEAD")
			require.NoError(t, os.WriteFile(head, []byte("ref: refs/heads/master\n"), 0o644))
			require.NoError(t, os.Chmod(head, 0o000))
			t.Cleanup(func() { _ = os.Chmod(head, 0o644) })
		})
		requireRevParseRefuses(t, root)

		removed, err := RemoveWorktreeDir(root, worktreePath)

		assert.False(t, removed)
		require.ErrorIs(t, err, ErrWorktreeStillRegistered)
		assert.Contains(t, err.Error(), filepath.Join(root, "HEAD"),
			"an entry that cannot be inspected still blocks — NAMED, never read as absent")
		assert.FileExists(t, canary)
	})
}

// =============================================================================
// #8003 N2 (round-3 review): the refusal's way out must never advise removing
// objects/, refs/, a worktrees/ leaf or the root without first saying how to
// confirm nothing uses them; an uninspectable entry gets "fix access", not
// "remove"; the headline cannot assert "not a git repository" while an
// observation failed; and the non-destructive option comes first.
// =============================================================================

// TestRemoveWorktreeDir_RefusalWayOutPinsTheRemedy locks the refusal's remedy
// shape for both blocker kinds.
func TestRemoveWorktreeDir_RefusalWayOutPinsTheRemedy(t *testing.T) {
	t.Run("inspectable metadata offers move-aside then confirmed removal", func(t *testing.T) {
		sandboxHome(t)
		root, worktreePath, _ := deGittedRootFixture(t, func(root string) {
			require.NoError(t, os.MkdirAll(filepath.Join(root, "objects"), 0o755))
		})
		requireRevParseRefuses(t, root)

		_, err := RemoveWorktreeDir(root, worktreePath)
		require.ErrorIs(t, err, ErrWorktreeStillRegistered)
		msg := err.Error()

		assert.Contains(t, msg, "is not a git repository",
			"with every entry inspectable, the headline may state git's verdict")
		assert.Contains(t, msg, "each leaf's `gitdir` names no live checkout",
			"removal is never suggested without first saying how to confirm nothing uses the entry")
		assert.Contains(t, msg, "move the directory aside")
		assert.Contains(t, msg, "confirm nothing still uses")
		assert.Less(t, strings.Index(msg, "move the directory aside"),
			strings.Index(msg, "confirm nothing still uses"),
			"the non-destructive way out comes before any removal suggestion")
		assert.Contains(t, msg, "restore", "the way out covers putting the directory back")
		assert.Contains(t, msg, "re-run `af reset`")
	})

	t.Run("uninspectable entry gets fix-access and no not-a-repository claim", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod-based unreadability is bypassed by root")
		}
		sandboxHome(t)
		root, worktreePath, _ := deGittedRootFixture(t, func(root string) {
			head := filepath.Join(root, "HEAD")
			require.NoError(t, os.WriteFile(head, []byte("ref: refs/heads/master\n"), 0o644))
			require.NoError(t, os.Chmod(head, 0o000))
			t.Cleanup(func() { _ = os.Chmod(head, 0o644) })
		})
		requireRevParseRefuses(t, root)

		_, err := RemoveWorktreeDir(root, worktreePath)
		require.ErrorIs(t, err, ErrWorktreeStillRegistered)
		msg := err.Error()

		assert.NotContains(t, msg, "not a git repository",
			"the headline must not assert git's verdict while an entry could not be inspected")
		assert.Contains(t, msg, "fix access",
			"an uninspectable entry is offered access repair, not removal")
		assert.Contains(t, msg, "access repaired, not removed",
			"the way out must not advise removing what it cannot confirm unused")
		assert.Contains(t, msg, "each leaf's `gitdir` names no live checkout",
			"the confirmation clause still precedes any removal suggestion")
		assert.Contains(t, msg, "move the directory aside",
			"the non-destructive way out is still offered")
		assert.NotContains(t, msg, "the whole directory",
			"removal of the whole directory is not suggested while an entry is uninspectable")
	})
}

// =============================================================================
// #8003 N1 (round-3 review): the recorded root's "not a git repository" verdict
// authorizes nothing about the OCCUPANT's own registration — its .git names the
// admin leaf the registration lives under, under ANY metadata root.
// =============================================================================

// bareLinkedDeGittedRootRepo builds the N1 shape from the round-3 review: a
// bare origin, its linked worktree `main` recorded as the session root, and
// the session worktree `wt` registered under the origin's SHARED worktrees/
// registry. degit then removes (or removes the whole of) the recorded root,
// leaving `wt` a live registered checkout whose leaf answers to a metadata
// root the recorded root's verdict cannot see.
func bareLinkedDeGittedRootRepo(t *testing.T, degit func(t *testing.T, root string)) (root, worktreePath, leaf string) {
	t.Helper()
	base := t.TempDir()
	src := filepath.Join(base, "src")
	runGit(t, base, "init", "-q", "-b", "master", "src")
	runGit(t, src, "commit", "-q", "--allow-empty", "-m", "init")
	bareRoot := filepath.Join(base, "origin.git")
	runGit(t, base, "clone", "-q", "--bare", "src", "origin.git")

	root = filepath.Join(base, "main")
	runGit(t, bareRoot, "worktree", "add", "-q", root, "master")

	worktreePath = filepath.Join(base, "wt")
	runGit(t, root, "worktree", "add", "-q", "-b", "af-sess", worktreePath)

	leaf = filepath.Join(bareRoot, "worktrees", "wt")
	require.DirExists(t, leaf,
		"sanity: the session registration leaf is live under the bare's shared registry")
	canary := filepath.Join(worktreePath, "uncommitted-work.txt")
	require.NoError(t, os.WriteFile(canary, []byte("live checkout work"), 0o644))

	degit(t, root)
	return root, worktreePath, leaf
}

// TestRemoveWorktreeDir_LiveOccupantLeafBlocksShortcut pins the N1 property:
// the registers-nothing shortcut may delete only when the worktree's
// registration cannot exist anywhere git could find it. When the occupant's
// own .git names an admin leaf that is still live under ANOTHER metadata
// root, the recorded root's verdict authorizes nothing — the checkout must
// survive, with the refusal classifiable so reset retains the record.
func TestRemoveWorktreeDir_LiveOccupantLeafBlocksShortcut(t *testing.T) {
	deGitted := func(t *testing.T, root string) {
		require.NoError(t, os.Remove(filepath.Join(root, ".git")))
	}
	for _, tc := range []struct {
		name  string
		degit func(t *testing.T, root string)
	}{
		{"debris HEAD", func(t *testing.T, root string) {
			deGitted(t, root)
			require.NoError(t, os.WriteFile(filepath.Join(root, "HEAD"),
				[]byte("project file\n"), 0o644))
		}},
		{"no HEAD at all", deGitted},
		{"root removed entirely", func(t *testing.T, root string) {
			require.NoError(t, os.RemoveAll(root))
		}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			sandboxHome(t)
			root, worktreePath, leaf := bareLinkedDeGittedRootRepo(t, tc.degit)

			removed, err := RemoveWorktreeDir(root, worktreePath)

			assert.False(t, removed,
				"a live admin leaf the occupant's .git names is a live registration — the recorded "+
					"root's verdict authorizes nothing for it")
			require.ErrorIs(t, err, ErrWorktreeStillRegistered,
				"the refusal must stay classifiable so reset PRESERVES the session record")
			assert.Contains(t, err.Error(), leaf,
				"the refusal must name the live leaf that blocked the delete")
			assert.DirExists(t, worktreePath,
				"the live checkout must survive")
			assert.FileExists(t, filepath.Join(worktreePath, "uncommitted-work.txt"),
				"the checkout's contents must survive")
			assert.DirExists(t, leaf, "the registration leaf must survive")
		})
	}

	t.Run("uninspectable leaf blocks too", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod-based EACCES is bypassed by root; this scenario needs a non-root uid")
		}
		sandboxHome(t)
		root, worktreePath, leaf := bareLinkedDeGittedRootRepo(t, func(t *testing.T, root string) {
			require.NoError(t, os.Remove(filepath.Join(root, ".git")))
		})
		worktreesDir := filepath.Dir(leaf)
		require.NoError(t, os.Chmod(worktreesDir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(worktreesDir, 0o755) })

		removed, err := RemoveWorktreeDir(root, worktreePath)

		assert.False(t, removed,
			"an admin leaf that cannot be inspected is never read as absent")
		require.ErrorIs(t, err, ErrWorktreeStillRegistered)
		assert.DirExists(t, worktreePath, "the live checkout must survive")
	})
}

// TestRemoveWorktreeDir_GoneOccupantLeafStillAdmits is the keep-admitted
// counterpart: when the leaf the occupant's .git names is provably GONE, the
// registration cannot exist anywhere git could find it, so the shortcut's
// delete stays admitted.
func TestRemoveWorktreeDir_GoneOccupantLeafStillAdmits(t *testing.T) {
	sandboxHome(t)
	root, worktreePath, leaf := bareLinkedDeGittedRootRepo(t, func(t *testing.T, root string) {
		require.NoError(t, os.Remove(filepath.Join(root, ".git")))
	})
	require.NoError(t, os.RemoveAll(leaf))

	removed, err := RemoveWorktreeDir(root, worktreePath)

	require.NoError(t, err, "a leaf proven gone is a registration that cannot exist")
	assert.True(t, removed, "the orphaned directory is removed")
	assert.NoDirExists(t, worktreePath)
}

// TestProveOccupantRegistrationGone_StalledCheckKeepsTheSentinel pins the
// Codex finding on 1067567b9: when the bounded filesystem op itself cannot
// answer — a stalled mount, a spent budget — its error escapes the inner
// wrappers. The registration is still unknown, so the refusal must stay
// classified ErrWorktreeStillRegistered or reset would drop the session
// record on an answer nobody got (worktreeStalledError's rule for a stalled
// `git worktree remove`, #2531).
func TestProveOccupantRegistrationGone_StalledCheckKeepsTheSentinel(t *testing.T) {
	clear := SetOperationBudget(time.Now().Add(-time.Second)) // already spent
	defer clear()

	err := proveOccupantRegistrationGone(filepath.Join(t.TempDir(), "wt"))

	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"a check that could not run leaves the registration unknown — the sentinel keeps the record")
	require.ErrorIs(t, err, context.DeadlineExceeded,
		"the deadline cause must survive the wrap")
}

// TestRemoveWorktreeDir_NonRefShapedHeadAdmits is item A's one newly admitted
// input: a top-level HEAD that is a regular file whose content git's own
// validate_headref provably could not use — no "ref: <target>" symref, no
// object id. git cannot register a worktree through it, so with every other
// member absent the root registers nothing and the orphaned directory may be
// removed. On master this shape refused on presence alone, pinning the
// session record on an unnamed dead end.
func TestRemoveWorktreeDir_NonRefShapedHeadAdmits(t *testing.T) {
	for _, content := range []string{
		"",
		"this file is not a git HEAD\n",
		"ref:\n",            // an empty symref target names no ref git could use
		"0123xyz-not-hex\n", // not hex at any object-id width
	} {
		content := content
		t.Run(strings.TrimSpace(content), func(t *testing.T) {
			sandboxHome(t)
			root, worktreePath, canary := deGittedRootFixture(t, func(root string) {
				require.NoError(t, os.WriteFile(filepath.Join(root, "HEAD"), []byte(content), 0o644))
			})
			requireRevParseRefuses(t, root)

			removed, err := RemoveWorktreeDir(root, worktreePath)

			require.NoError(t, err, "a HEAD git provably cannot use is debris, not metadata")
			assert.True(t, removed, "the orphaned directory is removed")
			assert.NoFileExists(t, canary)
		})
	}
}
