package git

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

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
