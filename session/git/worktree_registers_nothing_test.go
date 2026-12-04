package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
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
// #8003 N2 (round-2 review): the refusal's way out must never advise removing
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

		// M5: the set-aside destination is OUTSIDE the AF home — under
		// worktree_root=subdirectory a copy parked inside would be wiped by
		// the very re-run the message recommends.
		afHome, cfgErr := config.GetConfigDir()
		require.NoError(t, cfgErr)
		dest := filepath.Join(filepath.Dir(afHome), filepath.Base(root)+".aside")
		assert.NotContains(t, dest, afHome,
			"sanity: the named destination must not sit inside the AF home")
		assert.Contains(t, msg, config.ShellQuotePath(dest),
			"the way out names a destination outside the AF home")
		assert.NotContains(t, msg, config.ShellQuotePath(root+".aside"),
			"a copy parked beside the root is not offered — it sits inside the wiped area")

		// M4: a non-bare project directory is never offered the whole-
		// directory suggestion — only a root shown to be pure repository
		// metadata earns it.
		assert.NotContains(t, msg, "the whole directory",
			"a lone objects/ dir is not a bare layout — no whole-directory suggestion")
	})

	t.Run("bare layout earns the whole-directory suggestion", func(t *testing.T) {
		sandboxHome(t)
		root, worktreePath, _ := deGittedRootFixture(t, func(root string) {
			// HEAD + config + objects/ + refs/ in the right shapes — pure
			// repository metadata, a bare layout. The HEAD content is debris
			// so git still refuses to identify the root as a repository.
			require.NoError(t, os.WriteFile(filepath.Join(root, "HEAD"), []byte("project file\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(root, "config"), []byte("[core]\n"), 0o644))
			require.NoError(t, os.MkdirAll(filepath.Join(root, "objects"), 0o755))
			require.NoError(t, os.MkdirAll(filepath.Join(root, "refs"), 0o755))
		})
		requireRevParseRefuses(t, root)

		_, err := RemoveWorktreeDir(root, worktreePath)
		require.ErrorIs(t, err, ErrWorktreeStillRegistered)
		assert.Contains(t, err.Error(), "the whole directory",
			"a root shown to be pure repository metadata may offer the whole-directory way out")
	})

	t.Run("project file beside bare members drops the suggestion", func(t *testing.T) {
		sandboxHome(t)
		root, worktreePath, _ := deGittedRootFixture(t, func(root string) {
			// Codex's repro: the bare layout's four members in the right
			// shapes plus a project file — bare-SHAPED but not pure
			// metadata, so the whole-directory suggestion would destroy
			// what the file holds.
			require.NoError(t, os.WriteFile(filepath.Join(root, "HEAD"), []byte("project file\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(root, "config"), []byte("[core]\nbare = false\n"), 0o644))
			require.NoError(t, os.MkdirAll(filepath.Join(root, "objects"), 0o755))
			require.NoError(t, os.MkdirAll(filepath.Join(root, "refs"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o644))
		})
		requireRevParseRefuses(t, root)

		_, err := RemoveWorktreeDir(root, worktreePath)
		require.ErrorIs(t, err, ErrWorktreeStillRegistered)
		assert.NotContains(t, err.Error(), "the whole directory",
			"non-metadata content beside the bare members means the root is not shown to be pure")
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
		// M7: "fix access" comes BEFORE "move aside" while an entry is
		// uninspectable — the failed observation is the first thing to fix.
		fixIdx := strings.Index(msg, "access repaired, not removed")
		asideIdx := strings.Index(msg, "move the directory aside")
		require.NotEqual(t, -1, asideIdx, "the non-destructive way out is still offered")
		assert.Less(t, fixIdx, asideIdx,
			"fix access must precede move aside when an entry could not be inspected")
		assert.Contains(t, msg, "each leaf's `gitdir` names no live checkout",
			"the confirmation clause still precedes any removal suggestion")
		assert.NotContains(t, msg, "the whole directory",
			"removal of the whole directory is not suggested while an entry is uninspectable")
	})
}

// =============================================================================
// #8003 N1 (round-2 review): the recorded root's "not a git repository" verdict
// authorizes nothing about the OCCUPANT's own registration — its .git names the
// admin leaf the registration lives under, under ANY metadata root.
// =============================================================================

// bareLinkedDeGittedRootRepo builds the N1 shape from the round-2 review: a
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
		// named is the entry the refusal must name. With a surviving HEAD
		// the root-level blocker fires first (the debris-HEAD admit is
		// dropped under the round-3 stop rule — no input newly admits); with
		// no HEAD or no root the occupant gate's live leaf blocks instead.
		named func(root, leaf string) string
	}{
		{"debris HEAD", func(t *testing.T, root string) {
			deGitted(t, root)
			require.NoError(t, os.WriteFile(filepath.Join(root, "HEAD"),
				[]byte("project file\n"), 0o644))
		}, func(root, _ string) string { return filepath.Join(root, "HEAD") }},
		{"no HEAD at all", deGitted, func(_, leaf string) string { return leaf }},
		{"root removed entirely", func(t *testing.T, root string) {
			require.NoError(t, os.RemoveAll(root))
		}, func(_, leaf string) string { return leaf }},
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
			assert.Contains(t, err.Error(), tc.named(root, leaf),
				"the refusal must name the entry that blocked the delete")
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

// A deadline INSIDE registrationMetadataBlockers — here the BoundedLstat of
// <root>/objects — is the same stalled observation the probe sentinel rule
// covers: it is "could not ask", never a settled blocker. Before the cause
// was chained the refusal carried only ErrWorktreeStillRegistered and the
// flattened error text, so a reset caller classifying on
// ErrWorktreeRemovalTimedOut could not tell this deadline from a proven
// registration (#8183 S6). Every reset error caused by a deadline must
// carry the sentinel.
func TestRemoveWorktreeDir_MetadataInspectionDeadlineKeepsTheSentinel(t *testing.T) {
	sandboxHome(t)
	root, worktreePath, canary := deGittedRootFixture(t, func(root string) {})
	requireRevParseRefuses(t, root)

	objectsPath := filepath.Join(root, "objects")
	original := boundedLstatPath
	boundedLstatPath = func(p string) (os.FileInfo, error) {
		if p == objectsPath {
			return nil, context.DeadlineExceeded // a stalled mount answering nothing
		}
		return original(p)
	}
	t.Cleanup(func() { boundedLstatPath = original })

	removed, err := RemoveWorktreeDir(root, worktreePath)

	assert.False(t, removed, "a deadline on the metadata inspection proves nothing")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the refusal must stay classifiable so reset PRESERVES the session record")
	require.ErrorIs(t, err, ErrWorktreeRemovalTimedOut,
		"a deadline INSIDE the inspection is a stall — it must carry the sentinel, got %v", err)
	require.ErrorIs(t, err, context.DeadlineExceeded, "and the raw deadline too, got %v", err)
	assert.FileExists(t, canary, "the occupant's files must survive")
}

// TestRemoveWorktreeDir_NonRefShapedHeadRefuses pins the round-3 stop rule
// (#8003): the debris-HEAD admit is dropped — no input may newly admit at the
// root level, so a readable HEAD of ANY content (a "project file", an empty
// file, an empty symref, not-hex text) blocks exactly as it did on master.
// The refusal names the HEAD entry so the record is no longer pinned on an
// unnamed dead end, which is the part of item A that stays.
func TestRemoveWorktreeDir_NonRefShapedHeadRefuses(t *testing.T) {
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

			assert.False(t, removed,
				"a surviving HEAD blocks the shortcut on presence alone — no input newly admits")
			require.ErrorIs(t, err, ErrWorktreeStillRegistered,
				"the refusal must stay classifiable so reset PRESERVES the session record")
			assert.Contains(t, err.Error(), filepath.Join(root, "HEAD"),
				"the refusal names the HEAD entry that blocked it")
			assert.FileExists(t, canary, "the occupant's files must survive")
		})
	}
}

// =============================================================================
// #8003 round-3 (final round, stop rule): the debris-HEAD admit is dropped.
// The round-2 review measured three shapes that the admit deleted but master
// refused; each must now REFUSE on top of shape (i) — a de-git'd root that
// still carries a debris HEAD — so the root-level blocker, not any occupant
// observation, settles them. Their master-carried forms (no HEAD, or the root
// gone) stay tracked on #8003.
// =============================================================================

// TestRemoveWorktreeDir_DroppedAdmitRefusesRound2Shapes pins M1–M3 in their
// new-here forms: a debris HEAD on the recorded root plus the occupant-side
// hazard the review measured. Under the dropped admit each refuses through
// the surviving-HEAD blocker, named, and the live checkout survives.
func TestRemoveWorktreeDir_DroppedAdmitRefusesRound2Shapes(t *testing.T) {
	debrisHEAD := func(t *testing.T, root string) {
		require.NoError(t, os.Remove(filepath.Join(root, ".git")))
		require.NoError(t, os.WriteFile(filepath.Join(root, "HEAD"),
			[]byte("project file\n"), 0o644))
	}
	for _, tc := range []struct {
		name  string
		shape func(t *testing.T, root, worktreePath, leaf string)
	}{
		{"M1: CRLF .git pointer", func(t *testing.T, _, worktreePath, leaf string) {
			// git strips every trailing CR and LF from a gitdir line, so
			// `gitdir: <leaf>\r\n` names <leaf> to git but "<leaf>\r" to a
			// parser that strips only LF — a live leaf that reads absent.
			require.NoError(t, os.WriteFile(filepath.Join(worktreePath, ".git"),
				[]byte("gitdir: "+leaf+"\r\n"), 0o644))
		}},
		{"M2: origin symlink to unmounted volume", func(t *testing.T, _, _, leaf string) {
			// The leaf sits behind a dangling ancestor: rename origin.git
			// aside and park a symlink to an unmounted path in its place, so
			// the leaf path reads absent through it.
			origin := filepath.Dir(filepath.Dir(leaf))
			realOrigin := origin + "-real"
			require.NoError(t, os.Rename(origin, realOrigin))
			require.NoError(t, os.Symlink(filepath.Join(filepath.Dir(origin), "unmounted"), origin))
		}},
		{"M3: locked worktree with no .git", func(t *testing.T, _, worktreePath, leaf string) {
			// A locked registration git itself refuses to remove, carrying no
			// .git pointer — the occupant gate reads "no pointer" as gone.
			runGit(t, filepath.Dir(filepath.Dir(leaf)), "worktree", "lock", worktreePath)
			require.NoError(t, os.Remove(filepath.Join(worktreePath, ".git")))
		}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.Contains(tc.name, "symlink") {
				t.Skip("symlink creation needs privileges on Windows")
			}
			sandboxHome(t)
			root, worktreePath, leaf := bareLinkedDeGittedRootRepo(t, debrisHEAD)
			tc.shape(t, root, worktreePath, leaf)

			removed, err := RemoveWorktreeDir(root, worktreePath)

			assert.False(t, removed,
				"with the debris-HEAD admit dropped, every round-2 shape refuses as master did")
			require.ErrorIs(t, err, ErrWorktreeStillRegistered,
				"the refusal must stay classifiable so reset PRESERVES the session record")
			assert.Contains(t, err.Error(), filepath.Join(root, "HEAD"),
				"the surviving debris HEAD is the entry that blocks — named in the refusal")
			assert.DirExists(t, worktreePath, "the live checkout must survive")
			assert.FileExists(t, filepath.Join(worktreePath, "uncommitted-work.txt"),
				"the checkout's contents must survive")
		})
	}
}

// =============================================================================
// #8003 M6 (round-3): the occupant gate's fail-closed arms are pinned so each
// named mutation turns a test red — a pointer error is never "no pointer", a
// leaf Lstat error is never absent, proveAdminLeafGone is never skipped, and
// a live gitdir outside worktrees/ is never admitted.
// =============================================================================

// TestRemoveWorktreeDir_OccupantGateFailClosedArms exercises the gate on a
// de-git'd root with no HEAD, where the root admits and every answer comes
// from the occupant's own .git. Each subtest refuses for a different arm.
func TestRemoveWorktreeDir_OccupantGateFailClosedArms(t *testing.T) {
	deGitted := func(t *testing.T, root string) {
		require.NoError(t, os.Remove(filepath.Join(root, ".git")))
	}
	for _, tc := range []struct {
		name    string
		mutate  func(t *testing.T, root, worktreePath, leaf string)
		armPins string
	}{
		{"dangling symlink pointer is not no-pointer", func(t *testing.T, _, worktreePath, _ string) {
			// A .git that cannot be opened — a dangling symlink fails the
			// O_NOFOLLOW open with ELOOP, not absence. A mutation treating a
			// pointer error as "no pointer names a leaf" deletes the live
			// checkout while its registration stays live.
			dotGit := filepath.Join(worktreePath, ".git")
			require.NoError(t, os.Remove(dotGit))
			require.NoError(t, os.Symlink(filepath.Join(worktreePath, "unmounted"), dotGit))
		}, "pointer error treated as \"no pointer\""},
		{"leaf Lstat error is not absent", func(t *testing.T, _, worktreePath, leaf string) {
			// An overlong leaf name fails Lstat with ENAMETOOLONG — a
			// non-absent error, while the admin directory itself answers
			// empty. A mutation treating any Lstat error as absence reaches
			// the readable-empty admin dir and deletes.
			longLeaf := filepath.Join(filepath.Dir(leaf), strings.Repeat("l", 300))
			require.NoError(t, os.WriteFile(filepath.Join(worktreePath, ".git"),
				[]byte("gitdir: "+longLeaf+"\n"), 0o644))
		}, "a leaf Lstat error treated as absent"},
		{"proveAdminLeafGone must not be skipped", func(t *testing.T, _, worktreePath, leaf string) {
			// The leaf's admin parent is a FILE: the leaf reads absent-class
			// (ENOTDIR under IsAbsent), but the directory that must hold it
			// cannot answer — proveAdminLeafGone refuses. A mutation skipping
			// it admits on the leaf's own ENOENT and deletes.
			admin := filepath.Join(filepath.Dir(filepath.Dir(leaf)), "registry-file")
			require.NoError(t, os.WriteFile(admin, []byte("not a directory"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(worktreePath, ".git"),
				[]byte("gitdir: "+filepath.Join(admin, "wt")+"\n"), 0o644))
		}, "skipping proveAdminLeafGone"},
		{"live gitdir outside worktrees refuses", func(t *testing.T, _, worktreePath, leaf string) {
			// The .git names an existing gitdir that is not admin-leaf shaped
			// — a live binding whatever the recorded root says. A mutation
			// admitting live targets outside worktrees/ deletes.
			foreign := filepath.Join(filepath.Dir(filepath.Dir(leaf)), "foreign-gitdir")
			require.NoError(t, os.MkdirAll(foreign, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(worktreePath, ".git"),
				[]byte("gitdir: "+foreign+"\n"), 0o644))
		}, "admitting a live gitdir outside worktrees/"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.Contains(tc.name, "symlink") {
				t.Skip("symlink creation needs privileges on Windows")
			}
			sandboxHome(t)
			root, worktreePath, leaf := bareLinkedDeGittedRootRepo(t, deGitted)
			tc.mutate(t, root, worktreePath, leaf)

			removed, err := RemoveWorktreeDir(root, worktreePath)

			assert.False(t, removed,
				"fail-closed: "+tc.armPins+" must turn this test red")
			require.ErrorIs(t, err, ErrWorktreeStillRegistered,
				"the refusal must stay classifiable so reset PRESERVES the session record")
			assert.DirExists(t, worktreePath, "the live checkout must survive")
			assert.FileExists(t, filepath.Join(worktreePath, "uncommitted-work.txt"),
				"the checkout's contents must survive")
		})
	}
}

// =============================================================================
// #8003 carried deletes (M1, M2, M3, M9): shapes where the occupant gate
// deletes a worktree whose registration git can still see. Each needs the
// recorded root gone or de-git'd with no HEAD, so the root admits and only the
// occupant's own .git answers.
// =============================================================================

// TestRemoveWorktreeDir_CarriagePointerNamesLiveLeafRefuses pins M1: git's
// read_gitfile_gently strips EVERY trailing CR and LF from the gitfile buffer,
// so `gitdir: <leaf>\r\n` and `gitdir: <leaf>\n\n` name the live <leaf> to git.
// A parser that strips a single LF resolves "<leaf>\r" or "<leaf>\n" instead —
// a leaf that reads absent while the real one stays live.
func TestRemoveWorktreeDir_CarriagePointerNamesLiveLeafRefuses(t *testing.T) {
	for _, suffix := range []string{"\r\n", "\n\n"} {
		suffix := suffix
		t.Run(fmt.Sprintf("gitdir leaf+%q", suffix), func(t *testing.T) {
			sandboxHome(t)
			root, worktreePath, leaf := bareLinkedDeGittedRootRepo(t, func(t *testing.T, root string) {
				require.NoError(t, os.Remove(filepath.Join(root, ".git")))
			})
			require.NoError(t, os.WriteFile(filepath.Join(worktreePath, ".git"),
				[]byte("gitdir: "+leaf+suffix), 0o644))

			// Sanity: git itself resolves the same bytes to the live leaf.
			out, err := exec.Command("git", "-C", worktreePath, "rev-parse", "--git-dir").CombinedOutput()
			require.NoError(t, err,
				"sanity: git resolves the pointer to the live leaf: %s", out)
			assert.Contains(t, string(out), filepath.Join("worktrees", "wt"))

			removed, err := RemoveWorktreeDir(root, worktreePath)

			assert.False(t, removed,
				"a pointer git resolves to a LIVE leaf cannot prove the registration gone")
			require.ErrorIs(t, err, ErrWorktreeStillRegistered,
				"the refusal must stay classifiable so reset PRESERVES the session record")
			assert.DirExists(t, worktreePath, "the live checkout must survive")
			assert.FileExists(t, filepath.Join(worktreePath, "uncommitted-work.txt"),
				"the checkout's contents must survive")
			assert.DirExists(t, leaf, "the registration leaf must survive")
		})
	}
}

// TestRemoveWorktreeDir_LeafBehindDanglingAncestorRefuses pins M2: the leaf's
// own ENOENT also reports a dangling ancestor — origin.git as a symlink to an
// unmounted volume reads absent through the dead link while the registry on
// that volume may hold live leaves. Absence counts only when every component
// above the admin directory resolved.
func TestRemoveWorktreeDir_LeafBehindDanglingAncestorRefuses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	sandboxHome(t)
	root, worktreePath, leaf := bareLinkedDeGittedRootRepo(t, func(t *testing.T, root string) {
		require.NoError(t, os.Remove(filepath.Join(root, ".git")))
	})
	// Park a dangling symlink where origin.git was: every leaf path under it
	// now reads absent through the dead link while the real registry — moved
	// aside — still holds the leaf and still names this worktree.
	origin := filepath.Dir(filepath.Dir(leaf))
	realOrigin := origin + "-real"
	require.NoError(t, os.Rename(origin, realOrigin))
	require.NoError(t, os.Symlink(filepath.Join(filepath.Dir(origin), "unmounted"), origin))
	require.FileExists(t, filepath.Join(realOrigin, "worktrees", "wt", "gitdir"),
		"sanity: the live leaf is still on disk behind the dangling ancestor")

	removed, err := RemoveWorktreeDir(root, worktreePath)

	assert.False(t, removed,
		"an ENOENT reached through a dangling ancestor is not proven absence")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the refusal must stay classifiable so reset PRESERVES the session record")
	assert.DirExists(t, worktreePath, "the live checkout must survive")
	assert.FileExists(t, filepath.Join(worktreePath, "uncommitted-work.txt"),
		"the checkout's contents must survive")
}

// TestRemoveWorktreeDir_NoPointerNeverProvesRegistrationGone pins M3: an
// occupant carrying no .git pointer does not prove its registration gone — a
// locked (or still-registered) worktree whose .git was removed reads
// identically, and git still lists the worktree and refuses to remove it.
// Only a pointer that names a leaf proven gone proves deregistration.
func TestRemoveWorktreeDir_NoPointerNeverProvesRegistrationGone(t *testing.T) {
	for _, tc := range []struct {
		name string
		lock bool
	}{
		{"locked registration", true},
		{"unlocked registration", false},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			sandboxHome(t)
			root, worktreePath, leaf := bareLinkedDeGittedRootRepo(t, func(t *testing.T, root string) {
				require.NoError(t, os.Remove(filepath.Join(root, ".git")))
			})
			origin := filepath.Dir(filepath.Dir(leaf))
			if tc.lock {
				runGit(t, origin, "worktree", "lock", worktreePath)
			}
			require.NoError(t, os.Remove(filepath.Join(worktreePath, ".git")))

			// Sanity: git still lists the worktree — the registration is live
			// — and git's own worktree remove refuses it.
			listing := gitOut(t, realGitPath(t), origin, "worktree", "list", "--porcelain")
			assert.Contains(t, listing, worktreePath,
				"sanity: git still lists the worktree whose .git was removed")
			rm := exec.Command("git", "-C", origin, "worktree", "remove", worktreePath)
			rmOut, rmErr := rm.CombinedOutput()
			require.Error(t, rmErr,
				"sanity: git itself refuses to remove this worktree: %s", rmOut)

			removed, err := RemoveWorktreeDir(root, worktreePath)

			assert.False(t, removed,
				"no .git pointer never proves a registration gone — only a pointer to a leaf proven gone does")
			require.ErrorIs(t, err, ErrWorktreeStillRegistered,
				"the refusal must stay classifiable so reset PRESERVES the session record")
			assert.DirExists(t, worktreePath, "the live checkout must survive")
			assert.FileExists(t, filepath.Join(worktreePath, "uncommitted-work.txt"),
				"the checkout's contents must survive")
			assert.DirExists(t, leaf, "the registration leaf must survive")
		})
	}
}

// TestRemoveWorktreeDir_AbsentLeafUnderOtherRootRefuses pins M9: proving the
// leaf the occupant's .git names is gone is not enough — the registry under
// the same metadata root must be positively identified and hold no leaf whose
// gitdir names this path. Every subtest points .git at a leaf that does NOT
// exist, so the delete on master fires and only the registry check refuses —
// pinning the scan's backpointer-match arm: removing it turns these red.
func TestRemoveWorktreeDir_AbsentLeafUnderOtherRootRefuses(t *testing.T) {
	// liveSibling writes a leaf under registry whose gitdir backpointer names
	// this worktree — the live registration the scan must find.
	liveSibling := func(t *testing.T, registry, worktreePath string) string {
		leaf := filepath.Join(registry, "worktrees", "wt")
		require.NoError(t, os.MkdirAll(leaf, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(leaf, "gitdir"),
			[]byte(filepath.Join(worktreePath, ".git")+"\n"), 0o644))
		return leaf
	}
	for _, tc := range []struct {
		name string
		// plant builds the occupant-pointed registry and its contents, then
		// returns the NON-existent leaf the occupant's .git will name.
		plant func(t *testing.T, base, worktreePath, originLeaf string) string
		// clauses the refusal must carry — the evidence and a working remedy.
		clauses func(base, worktreePath, originLeaf string) []string
	}{
		{
			"pointer's root is no repository",
			func(t *testing.T, base, _, _ string) string {
				require.NoError(t, os.MkdirAll(
					filepath.Join(base, "other.git", "worktrees"), 0o755))
				return filepath.Join(base, "other.git", "worktrees", "wt-gone")
			},
			func(base, _, _ string) []string {
				return []string{filepath.Join(base, "other.git"),
					"not a positively identified repository root"}
			},
		},
		{
			"a live sibling leaf under the pointer's root names this worktree",
			func(t *testing.T, base, worktreePath, _ string) string {
				runGit(t, base, "init", "--bare", "-q", "other.git")
				liveSibling(t, filepath.Join(base, "other.git"), worktreePath)
				return filepath.Join(base, "other.git", "worktrees", "wt-gone")
			},
			func(base, _, _ string) []string {
				return []string{filepath.Join(base, "other.git", "worktrees", "wt"),
					"names this worktree", "worktree prune"}
			},
		},
		{
			"the origin's own sibling leaf names this worktree",
			func(t *testing.T, _, _, originLeaf string) string {
				return filepath.Join(filepath.Dir(filepath.Dir(originLeaf)),
					"worktrees", "wt-gone")
			},
			func(_, _, originLeaf string) []string {
				return []string{originLeaf, "names this worktree", "worktree prune"}
			},
		},
		{
			"a leaf with no gitdir backpointer stays unaccountable",
			func(t *testing.T, base, _, _ string) string {
				runGit(t, base, "init", "--bare", "-q", "other.git")
				stale := filepath.Join(base, "other.git", "worktrees", "stale")
				require.NoError(t, os.MkdirAll(stale, 0o755))
				return filepath.Join(base, "other.git", "worktrees", "wt-gone")
			},
			func(base, _, _ string) []string {
				return []string{filepath.Join(base, "other.git", "worktrees", "stale"),
					"no gitdir backpointer", "worktree prune",
					"git -C " + config.ShellQuotePath(filepath.Join(base, "other.git"))}
			},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			sandboxHome(t)
			root, worktreePath, leaf := bareLinkedDeGittedRootRepo(t, func(t *testing.T, root string) {
				require.NoError(t, os.Remove(filepath.Join(root, ".git")))
			})
			base := filepath.Dir(root)
			pointed := tc.plant(t, base, worktreePath, leaf)
			require.NoError(t, os.WriteFile(filepath.Join(worktreePath, ".git"),
				[]byte("gitdir: "+pointed+"\n"), 0o644))

			removed, err := RemoveWorktreeDir(root, worktreePath)

			assert.False(t, removed,
				"the occupant's .git naming a gone leaf does not prove the registration gone")
			require.ErrorIs(t, err, ErrWorktreeStillRegistered,
				"the refusal must stay classifiable so reset PRESERVES the session record")
			for _, clause := range tc.clauses(base, worktreePath, leaf) {
				assert.Contains(t, err.Error(), clause,
					"the refusal must name the evidence and a working remedy")
			}
			assert.DirExists(t, worktreePath, "the live checkout must survive")
			assert.FileExists(t, filepath.Join(worktreePath, "uncommitted-work.txt"),
				"the checkout's contents must survive")
			assert.DirExists(t, leaf, "the origin's own registration leaf must survive")
		})
	}
}

// TestRemoveWorktreeDir_AbsentOccupantIsCleanNoOp pins the no-pointer arm's
// carve-out: a worktree path that does not exist at all is a clean no-op, not
// a refusal — a refusal would name a remedy with nothing to move aside or
// drop, stranding the reset forever.
func TestRemoveWorktreeDir_AbsentOccupantIsCleanNoOp(t *testing.T) {
	sandboxHome(t)
	root, worktreePath, _ := bareLinkedDeGittedRootRepo(t, func(t *testing.T, root string) {
		require.NoError(t, os.Remove(filepath.Join(root, ".git")))
	})
	require.NoError(t, os.RemoveAll(worktreePath))

	removed, err := RemoveWorktreeDir(root, worktreePath)

	assert.False(t, removed, "nothing was there to remove")
	assert.NoError(t, err,
		"an absent occupant is a clean no-op — a refusal has nothing to move aside or drop")
}

// TestRemoveWorktreeDir_FileAncestorInWorktreePathIsCleanNoOp pins the ENOTDIR
// arm of the registers-nothing shortcut's idempotence contract — the divergence
// the ENOENT-only sibling above never reaches.
//
// When an ancestor component of the recorded worktree path is a plain FILE,
// os.Stat(worktreePath) fails with ENOTDIR, which os.IsNotExist does NOT
// recognize. The proof layer directly above the gate (proveOccupantRegistrationGone)
// folds ENOTDIR into absence via pathutil.IsAbsent and answers "clean no-op",
// so the removal gate must agree — otherwise the gate falls through to
// os.RemoveAll (which fails with the same ENOTDIR) and returns a plain,
// unclassified error that contradicts the contract ("a missing directory is not
// an error") and that commands/reset.go cannot classify. The package's other
// keep/delete decisions already pair os.IsNotExist and ENOTDIR (branch_prune.go,
// hooks_resume_identity.go); the gate here was the outlier (#2117).
func TestRemoveWorktreeDir_FileAncestorInWorktreePathIsCleanNoOp(t *testing.T) {
	sandboxHome(t)
	// An empty directory is the registers-nothing root af reset iterates over
	// (deleted or de-git'd repo): git refuses under the pinned GIT_DIR and no
	// registration metadata remains, so the shortcut runs.
	base := t.TempDir()
	root := filepath.Join(base, "root")
	require.NoError(t, os.MkdirAll(root, 0o755))
	requireRevParseRefuses(t, root) // sanity: git says "not a git repository"

	// Plant a plain FILE as an ancestor of the recorded worktree path so
	// os.Stat(worktreePath) fails with ENOTDIR — an ancestor component is not a
	// directory — the shape os.IsNotExist does not recognize but pathutil.IsAbsent
	// folds into absence.
	fileAncestor := filepath.Join(base, "wtroot")
	require.NoError(t, os.WriteFile(fileAncestor, []byte("not a directory\n"), 0o644))
	worktreePath := filepath.Join(fileAncestor, "wt")

	// Sanity: the primitives the bug pivots on. os.IsNotExist and ENOTDIR
	// disagree on this observation, which is the whole divergence.
	_, statErr := os.Stat(worktreePath)
	require.Error(t, statErr, "sanity: os.Stat must fail beneath a file ancestor")
	require.True(t, errors.Is(statErr, syscall.ENOTDIR),
		"sanity: a file ancestor yields ENOTDIR, the shape this bug is about: %v", statErr)
	require.False(t, os.IsNotExist(statErr),
		"sanity: os.IsNotExist does NOT recognize ENOTDIR — the proof layer and the gate used to disagree")
	// Control: the proof layer ABOVE the gate already treats the identical
	// observation as a clean no-op. The gate must not contradict it.
	require.NoError(t, proveOccupantRegistrationGone(worktreePath),
		"sanity: the proof layer folds ENOTDIR into absence and answers clean no-op")

	removed, err := RemoveWorktreeDir(root, worktreePath)

	assert.False(t, removed, "nothing was there to remove")
	require.NoError(t, err,
		"a worktree path whose ancestor is a plain file (ENOTDIR) is absent to the proof layer; "+
			"the removal gate must agree it is a clean no-op, matching the idempotence contract")
	// The file ancestor is not AF's to delete. The gate must NOT have routed into
	// os.RemoveAll (which would leave the plain ENOTDIR error behind).
	assert.FileExists(t, fileAncestor, "the file ancestor must survive — it is not AF's to delete")
}

// TestRemoveWorktreeDir_SpacelessGitdirPointerRefuses pins the M1 adjoint: a
// `gitdir:<path>` line with no space after the colon is not a pointer git
// accepts — read_gitfile_gently rejects it as "invalid gitfile format" — so
// it is uninspectable and refuses, and the refusal must say WHAT is wrong
// with the bytes rather than claim the file has no gitdir line.
func TestRemoveWorktreeDir_SpacelessGitdirPointerRefuses(t *testing.T) {
	sandboxHome(t)
	root, worktreePath, leaf := bareLinkedDeGittedRootRepo(t, func(t *testing.T, root string) {
		require.NoError(t, os.Remove(filepath.Join(root, ".git")))
	})
	require.NoError(t, os.WriteFile(filepath.Join(worktreePath, ".git"),
		[]byte("gitdir:"+leaf+"\n"), 0o644))

	// Sanity: git rejects the same bytes outright.
	out, err := exec.Command("git", "-C", worktreePath, "rev-parse", "--git-dir").CombinedOutput()
	require.Error(t, err,
		"sanity: git rejects a 'gitdir:' line with no space after the colon: %s", out)

	removed, err := RemoveWorktreeDir(root, worktreePath)

	assert.False(t, removed,
		"a pointer git rejects cannot resolve a leaf to prove gone")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the refusal must stay classifiable so reset PRESERVES the session record")
	assert.Contains(t, err.Error(), "no space after the colon",
		"the refusal must say what is wrong with the pointer's bytes")
	assert.DirExists(t, worktreePath, "the live checkout must survive")
	assert.DirExists(t, leaf, "the registration leaf must survive")
}
