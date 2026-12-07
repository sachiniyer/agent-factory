package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// createGitRepoAt creates a git repository at path with one empty commit so HEAD
// is valid for `git worktree add`. Unlike createGitRepo it takes an explicit
// path, so a single test can build two distinct repositories.
func createGitRepoAt(t *testing.T, path string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(path, 0o755))
	runGit(t, path, "init")
	runGit(t, path, "commit", "--allow-empty", "-m", "init")
	return path
}

// TestSubdirectoryLeafForBranch pins the single-component leaf a branch-derived
// subdirectory placement derives. A branch name keeps "/" (the default
// branch_prefix ends in "/"), and the leaf must collapse it to "-" so the
// worktree directory is one path component under the shared root and can never
// be an ancestor or descendant of another repo's worktree.
func TestSubdirectoryLeafForBranch(t *testing.T) {
	cases := []struct {
		name   string
		branch string
		want   string
	}{
		{"single component", "main", "main"},
		{"prefix slash collapsed", "test/my-feature", "test-my-feature"},
		{"default user prefix collapsed", "jdoe/release", "jdoe-release"},
		{"nested branch collapsed", "jdoe/release/v1", "jdoe-release-v1"},
		{"multiple slashes", "a/b/c/d", "a-b-c-d"},
		{"trailing slash collapsed", "session/", "session"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := subdirectoryLeafForBranch(tc.branch)
			assert.Equal(t, tc.want, got)
			assert.NotContains(t, got, "/", "leaf must be a single path component")
		})
	}
	// A leaf that compresses to empty falls back to AF's "session".
	assert.Equal(t, "session", subdirectoryLeafForBranch("/"))
	// The leaf is bounded under NAME_MAX with the collision-suffix reserve.
	long := strings.Repeat("a", nameMax*2)
	bounded := subdirectoryLeafForBranch(long)
	assert.LessOrEqual(t, len(bounded), nameMax-worktreeCollisionSuffixReserve)
}

// TestSubdirectoryLeafForBranch_DistinctBranchesCompressApart confirms two
// ancestor-compatible branch names derive DISTINCT leaves, so neither nests
// inside the other and no collision suffix is needed for the common case.
func TestSubdirectoryLeafForBranch_DistinctBranchesCompressApart(t *testing.T) {
	outer := subdirectoryLeafForBranch("jdoe/release")
	inner := subdirectoryLeafForBranch("jdoe/release/v1")
	assert.NotEqual(t, outer, inner,
		"the outer and inner branch names must compress to distinct leaves")
	assert.False(t, strings.HasPrefix(inner, outer+string(filepath.Separator)),
		"the inner leaf must not be a descendant path of the outer")
}

// TestNewGitWorktree_SubdirectoryLeafIsSingleComponent verifies the computed
// worktree path under subdirectory mode has exactly one path component beneath
// the shared worktrees root, so it cannot nest inside another repo's worktree.
func TestNewGitWorktree_SubdirectoryLeafIsSingleComponent(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepoAt(t, filepath.Join(testguard.CanonicalTempDir(t), "repo-a"))

	cfg := config.DefaultConfig()
	cfg.BranchPrefix = "jdoe/"
	cfg.WorktreeRoot = config.WorktreeRootSubdirectory
	require.NoError(t, config.SaveConfig(cfg))

	gw, _, err := NewGitWorktreeNamed(repoRoot, "release", "jdoe/release")
	require.NoError(t, err)

	configDir, err := config.GetConfigDir()
	require.NoError(t, err)
	worktreeRoot := filepath.Join(configDir, "worktrees")
	rel, err := filepath.Rel(worktreeRoot, gw.GetWorktreePath())
	require.NoError(t, err)
	// A single path component has no separator in its relative form.
	assert.False(t, strings.Contains(rel, string(filepath.Separator)),
		"worktree path %s should be a single component beneath %s, got rel %q",
		gw.GetWorktreePath(), worktreeRoot, rel)
	assert.Equal(t, "jdoe-release", rel)
}

// TestResolveWorktreePlacement_SubdirectoryRefusesNestedAncestorWorktree pins
// the ancestor occupancy guard: a candidate path nested beneath an existing
// registered worktree (a directory carrying a `.git` pointer file) is refused,
// even if the leaf itself is free. This is the symmetric protection the bug
// report recommends — with the leaf-compression fix this path is unreachable
// through the normal branch-derived placement, so this exercises the guard
// directly to keep it honest as defense-in-depth against any future regression.
func TestResolveWorktreePlacement_SubdirectoryRefusesNestedAncestorWorktree(t *testing.T) {
	sandboxHome(t)
	worktreeDir := t.TempDir()

	// Plant a `.git` pointer file at an ancestor directory, mimicking a live
	// linked worktree checked out there by another repository.
	outer := filepath.Join(worktreeDir, "outer")
	require.NoError(t, os.MkdirAll(outer, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outer, ".git"),
		[]byte("gitdir: /somewhere/.git/worktrees/outer"), 0o644))

	// A candidate nested beneath the worktree-bearing ancestor must be refused.
	nested := filepath.Join(worktreeDir, "outer", "inner")
	err := rejectNestedWorktreePlacement(nested, worktreeDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ancestor")
	assert.Contains(t, err.Error(), "registered worktree")

	// A deeper descendant is also refused.
	deeper := filepath.Join(worktreeDir, "outer", "a", "b")
	err = rejectNestedWorktreePlacement(deeper, worktreeDir)
	require.Error(t, err)

	// A free sibling of the worktree-bearing ancestor is accepted.
	free := filepath.Join(worktreeDir, "free")
	assert.NoError(t, rejectNestedWorktreePlacement(free, worktreeDir))

	// A direct child of an ancestor with NO `.git` is accepted (an empty
	// intermediate directory is not a worktree).
	plain := filepath.Join(worktreeDir, "plain", "inner")
	require.NoError(t, os.MkdirAll(filepath.Join(worktreeDir, "plain"), 0o755))
	assert.NoError(t, rejectNestedWorktreePlacement(plain, worktreeDir))
}

// TestNewGitWorktree_SubdirectoryTwoReposAncestorBranchesAreSiblings is the core
// regression for the nesting bug. Two distinct repositories with
// ancestor-compatible branch names (jdoe/release and jdoe/release/v1) must derive
// SIBLING worktree paths under the shared subdirectory root, never nested. Before
// the fix the inner worktree landed inside the outer's directory.
func TestNewGitWorktree_SubdirectoryTwoReposAncestorBranchesAreSiblings(t *testing.T) {
	sandboxHome(t)
	cfg := config.DefaultConfig()
	cfg.WorktreeRoot = config.WorktreeRootSubdirectory
	require.NoError(t, config.SaveConfig(cfg))

	repo1 := createGitRepoAt(t, filepath.Join(testguard.CanonicalTempDir(t), "repo1"))
	repo2 := createGitRepoAt(t, filepath.Join(testguard.CanonicalTempDir(t), "repo2"))

	gw1, _, err := NewGitWorktreeNamed(repo1, "release", "jdoe/release")
	require.NoError(t, err)
	gw2, _, err := NewGitWorktreeNamed(repo2, "release/v1", "jdoe/release/v1")
	require.NoError(t, err)

	// Neither path may be an ancestor of the other.
	p1 := gw1.GetWorktreePath()
	p2 := gw2.GetWorktreePath()
	rel, err := filepath.Rel(p1, p2)
	require.NoError(t, err)
	assert.False(t, rel == "." || !strings.HasPrefix(rel, ".."),
		"worktree %s must not contain worktree %s (rel=%q)", p1, p2, rel)
	rel2, err := filepath.Rel(p2, p1)
	require.NoError(t, err)
	assert.False(t, rel2 == "." || !strings.HasPrefix(rel2, ".."),
		"worktree %s must not contain worktree %s (rel=%q)", p2, p1, rel2)

	// Both are direct children of the shared root.
	configDir, err := config.GetConfigDir()
	require.NoError(t, err)
	worktreeRoot := filepath.Join(configDir, "worktrees")
	assert.Equal(t, filepath.Join(worktreeRoot, "jdoe-release"), p1)
	assert.Equal(t, filepath.Join(worktreeRoot, "jdoe-release-v1"), p2)
}

// TestSubdirectory_CleanupOuterPreservesInner is the end-to-end data-loss
// regression. Under subdirectory mode, two distinct repos with
// ancestor-compatible branch names each set up a worktree; the inner carries an
// uncommitted file. Cleanup of the outer session must NOT delete or relocate the
// inner's checkout — the silent, unrecoverable data loss the bug produced.
func TestSubdirectory_CleanupOuterPreservesInner(t *testing.T) {
	sandboxHome(t)
	cfg := config.DefaultConfig()
	cfg.WorktreeRoot = config.WorktreeRootSubdirectory
	require.NoError(t, config.SaveConfig(cfg))

	repo1 := createGitRepoAt(t, filepath.Join(testguard.CanonicalTempDir(t), "repo-outer"))
	repo2 := createGitRepoAt(t, filepath.Join(testguard.CanonicalTempDir(t), "repo-inner"))

	gw1, _, err := NewGitWorktreeNamed(repo1, "release", "jdoe/release")
	require.NoError(t, err)
	gw2, _, err := NewGitWorktreeNamed(repo2, "release/v1", "jdoe/release/v1")
	require.NoError(t, err)

	// The two paths must be siblings, never nested.
	require.False(t, strings.HasPrefix(gw2.GetWorktreePath(), gw1.GetWorktreePath()+string(filepath.Separator)),
		"inner worktree %s must not nest inside outer %s", gw2.GetWorktreePath(), gw1.GetWorktreePath())

	require.NoError(t, gw1.Setup())
	t.Cleanup(func() { _, _ = gw1.Cleanup() })
	require.NoError(t, gw2.Setup())
	t.Cleanup(func() { _, _ = gw2.Cleanup() })

	// Record uncommitted work in the inner session's checkout.
	const onlyCopy = "inner session's only uncommitted copy\n"
	innerFile := filepath.Join(gw2.GetWorktreePath(), "uncommitted.txt")
	require.NoError(t, os.WriteFile(innerFile, []byte(onlyCopy), 0o644))

	// Cleanup the outer session — the action that, before the fix, silently
	// destroyed the inner checkout.
	state, err := gw1.Cleanup()
	require.NoError(t, err)
	assert.Equal(t, CleanupSettled, state, "outer cleanup should settle")

	// The inner session's uncommitted file must survive intact.
	got, readErr := os.ReadFile(innerFile)
	require.NoError(t, readErr,
		"inner worktree's uncommitted file was destroyed by the outer session's cleanup")
	assert.Equal(t, onlyCopy, string(got))

	// The inner worktree directory must still exist and be a valid registered
	// worktree of repo2 (not prunable).
	assert.True(t, pathExists(gw2.GetWorktreePath()),
		"inner worktree directory %s vanished after outer cleanup", gw2.GetWorktreePath())
	out, err := exec.Command("git", "-C", gw2.GetRepoPath(), "worktree", "list", "--porcelain").CombinedOutput()
	require.NoError(t, err, string(out))
	assert.NotContains(t, string(out), "prunable",
		"inner worktree became prunable after the outer session's cleanup: %s", string(out))
}

// TestSubdirectory_ArchiveOuterPreservesInner is the archive-side data-loss
// regression. Archiving the outer session must not carry the inner session's
// checkout away into the outer's archive, leaving the inner's registration
// pointing at a vacated path.
func TestSubdirectory_ArchiveOuterPreservesInner(t *testing.T) {
	sandboxHome(t)
	cfg := config.DefaultConfig()
	cfg.WorktreeRoot = config.WorktreeRootSubdirectory
	require.NoError(t, config.SaveConfig(cfg))

	repo1 := createGitRepoAt(t, filepath.Join(testguard.CanonicalTempDir(t), "arch-outer"))
	repo2 := createGitRepoAt(t, filepath.Join(testguard.CanonicalTempDir(t), "arch-inner"))

	gw1, _, err := NewGitWorktreeNamed(repo1, "release", "jdoe/release")
	require.NoError(t, err)
	gw2, _, err := NewGitWorktreeNamed(repo2, "release/v1", "jdoe/release/v1")
	require.NoError(t, err)

	require.False(t, strings.HasPrefix(gw2.GetWorktreePath(), gw1.GetWorktreePath()+string(filepath.Separator)),
		"inner worktree %s must not nest inside outer %s", gw2.GetWorktreePath(), gw1.GetWorktreePath())

	require.NoError(t, gw1.Setup())
	t.Cleanup(func() { _, _ = gw1.Cleanup() })
	require.NoError(t, gw2.Setup())
	t.Cleanup(func() { _, _ = gw2.Cleanup() })

	const onlyCopy = "inner session's only uncommitted copy\n"
	innerFile := filepath.Join(gw2.GetWorktreePath(), "uncommitted.txt")
	require.NoError(t, os.WriteFile(innerFile, []byte(onlyCopy), 0o644))

	archiveDest := filepath.Join(testguard.CanonicalTempDir(t), "archive", "release")
	require.NoError(t, os.MkdirAll(filepath.Dir(archiveDest), 0o755))

	// Archive the outer session — the action that, before the fix, relocated the
	// inner checkout into the outer's archive.
	require.NoError(t, gw1.ArchiveWorktree(archiveDest))

	// The inner session's uncommitted file must survive at ITS path, not in the
	// outer session's archive.
	got, readErr := os.ReadFile(innerFile)
	require.NoError(t, readErr,
		"inner worktree's uncommitted file vanished after the outer session was archived")
	assert.Equal(t, onlyCopy, string(got))

	// The inner worktree must still be registered (not prunable) in repo2.
	out, err := exec.Command("git", "-C", gw2.GetRepoPath(), "worktree", "list", "--porcelain").CombinedOutput()
	require.NoError(t, err, string(out))
	assert.NotContains(t, string(out), "prunable",
		"inner worktree became prunable after the outer session was archived: %s", string(out))

	// The outer's archive must not contain the inner's uncommitted file.
	_, statErr := os.Stat(filepath.Join(archiveDest, "uncommitted.txt"))
	assert.True(t, os.IsNotExist(statErr),
		"inner worktree's uncommitted file was carried into the outer session's archive")
}

// TestSubdirectory_DistinctBranchesCollideOnSuffix confirms that two distinct
// branches which compress to the SAME leaf (e.g. "a/b" and "a-b") are
// disambiguated by the collision suffix, not nested.
func TestSubdirectory_DistinctBranchesCollideOnSuffix(t *testing.T) {
	sandboxHome(t)
	cfg := config.DefaultConfig()
	cfg.WorktreeRoot = config.WorktreeRootSubdirectory
	require.NoError(t, config.SaveConfig(cfg))

	repo1 := createGitRepoAt(t, filepath.Join(testguard.CanonicalTempDir(t), "collide-1"))
	repo2 := createGitRepoAt(t, filepath.Join(testguard.CanonicalTempDir(t), "collide-2"))

	gw1, _, err := NewGitWorktreeNamed(repo1, "slash", "a/b")
	require.NoError(t, err)
	// Occupy the first placement so the second gets the -2 suffix.
	require.NoError(t, os.MkdirAll(gw1.GetWorktreePath(), 0o755))

	gw2, _, err := NewGitWorktreeNamed(repo2, "dash", "a-b")
	require.NoError(t, err)

	p1 := gw1.GetWorktreePath()
	p2 := gw2.GetWorktreePath()
	// Both compress to "a-b"; the second gets "-2".
	assert.Equal(t, p1+"-2", p2,
		"distinct branches compressing to the same leaf must disambiguate via the -N suffix, not nest")
	// Still siblings under the shared root.
	assert.Equal(t, filepath.Dir(p1), filepath.Dir(p2))
}
