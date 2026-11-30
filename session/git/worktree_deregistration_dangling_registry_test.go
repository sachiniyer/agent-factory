package git

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/pathutil"
)

// Dangling/non-directory registry on the GIT-DRIVEN flow. Item 5's Lstat-first
// guard fixed the de-gitted `repoRegistersNothing` arm; these pins cover the
// two ReadDir+IsAbsent sites in worktree_deregistration_proof.go itself, reached
// when .git is present and positively identified but .git/worktrees is an
// unresolvable symlink or non-directory (#8003, the bug report's reproduction).

// gitDrivenUnresolvableRegistryRepo builds the git-driven-flow fixture for the
// completeness arm: a real, non-bare repo whose linked worktree checkout
// survives at its recorded path while its admin registry is replaced by plant
// — a dangling symlink (a relocated/unmounted registry volume) or a
// non-directory file. resolveRepoMetadataRoot positively identifies .git, but
// `git worktree list` follows the unresolvable registry and silently omits the
// registration (measured, git 2.47.3), so the listing misses the entry and the
// deregistration proof's two ReadDir sites are the only thing standing between
// the miss and an os.RemoveAll of the live checkout.
func gitDrivenUnresolvableRegistryRepo(t *testing.T, plant func(registry string)) (repoRoot, worktreePath, canary string) {
	t.Helper()
	base := t.TempDir()
	repoRoot = filepath.Join(base, "repo")
	runGit(t, base, "init", "-q", "-b", "master", "repo")
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "init")

	worktreePath = filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-sess", worktreePath)

	canary = filepath.Join(worktreePath, "uncommitted-work.txt")
	require.NoError(t, os.WriteFile(canary, []byte("live checkout work that must survive"), 0o644))

	// Sanity: the occupant's .git pointer names an admin leaf under .git/worktrees.
	pointer, err := os.ReadFile(filepath.Join(worktreePath, ".git"))
	require.NoError(t, err, "sanity: the occupant carries a .git pointer")
	require.Contains(t, string(pointer), filepath.Join("worktrees", filepath.Base(worktreePath)),
		"sanity: the occupant's .git names an admin leaf under .git/worktrees")

	// Replace the registry at .git/worktrees with the caller-supplied shape.
	registry := filepath.Join(repoRoot, ".git", "worktrees")
	require.NoError(t, os.RemoveAll(registry))
	plant(registry)

	// Sanity: resolveRepoMetadataRoot still positively identifies the root — .git
	// is a real directory — so the unguarded completeness arm is what runs (the
	// repoRegistersNothing shortcut does not apply on the git-driven flow).
	metadataRoot, err := resolveRepoMetadataRoot(repoRoot)
	require.NoError(t, err, "sanity: .git is a real directory and must positively identify")
	require.Equal(t, pathutil.ResolveForCompare(filepath.Join(repoRoot, ".git")),
		pathutil.ResolveForCompare(metadataRoot),
		"sanity: the metadata root is the .git directory the unresolvable registry lives in")

	// Sanity: git silently omits the registration behind the unresolvable
	// registry, producing the listing miss the completeness arm must not
	// vacuously settle (measured, git 2.43+).
	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.NotContains(t, porcelain, "worktree "+worktreePath,
		"sanity: git silently omitted the registration behind the unresolvable registry")
	require.DirExists(t, worktreePath,
		"sanity: the live checkout survives at its recorded path before the operation under test")
	return repoRoot, worktreePath, canary
}

func plantDanglingWorktreesSymlink(t *testing.T, registry string) {
	t.Helper()
	require.NoError(t, os.Symlink(filepath.Join(filepath.Dir(registry), "unmounted-volume"), registry))
}

func plantNonDirectoryWorktreesFile(t *testing.T, registry string) {
	t.Helper()
	require.NoError(t, os.WriteFile(registry, []byte("not a directory"), 0o644))
}

// TestProveAdminLeafGone_UnresolvableAncestorFails pins the Lstat-first guard on
// proveAdminLeafGone at the unit level: the leaf's own ENOENT can be caused by a
// dangling or non-directory admin directory, so a non-directory at the admin path
// is a FAILED proof (the registry a dangling link names may hold live leaves),
// never "absent itself" — and the genuine-absence and readable-directory cases
// the proof must still settle stay settled.
func TestProveAdminLeafGone_UnresolvableAncestorFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	t.Run("dangling symlink admin dir fails", func(t *testing.T) {
		base := t.TempDir()
		adminDir := filepath.Join(base, "worktrees")
		require.NoError(t, os.Symlink(filepath.Join(base, "nowhere"), adminDir))
		leaf := filepath.Join(adminDir, "wt")

		err := proveAdminLeafGone(leaf)

		require.Error(t, err,
			"a dangling symlink at the admin directory is a failed proof, not 'absent itself'")
		assert.Contains(t, err.Error(), "is not a directory")
	})

	t.Run("non-directory file admin dir fails", func(t *testing.T) {
		base := t.TempDir()
		adminDir := filepath.Join(base, "worktrees")
		require.NoError(t, os.WriteFile(adminDir, []byte("not a directory"), 0o644))
		leaf := filepath.Join(adminDir, "wt")

		err := proveAdminLeafGone(leaf)

		require.Error(t, err,
			"a non-directory file at the admin path is a failed proof, not 'absent itself'")
		assert.Contains(t, err.Error(), "is not a directory")
	})

	t.Run("genuinely absent admin dir settles", func(t *testing.T) {
		// A name proven genuinely absent (its name unoccupied, reached through a
		// resolvable component) still counts as "no admin directory exists" — the
		// original behavior preserved by the Lstat-first guard.
		leaf := filepath.Join(t.TempDir(), "worktrees", "wt")

		err := proveAdminLeafGone(leaf)

		require.NoError(t, err,
			"a genuinely absent admin directory means no registration can exist — settled")
	})

	t.Run("readable directory admin dir settles", func(t *testing.T) {
		base := t.TempDir()
		adminDir := filepath.Join(base, "worktrees")
		require.NoError(t, os.MkdirAll(adminDir, 0o755))
		leaf := filepath.Join(adminDir, "wt")

		err := proveAdminLeafGone(leaf)

		require.NoError(t, err,
			"a readable admin directory confirms the leaf is genuinely gone")
	})
}

// TestRequireAdminLeavesAccounted_UnresolvableRegistryIsUnknown pins the
// Lstat-first guard on requireAdminLeavesAccounted at the unit level: a
// `worktrees` registry that is itself a dangling link or non-directory makes
// the listing's completeness UNKNOWN (the registry a dangling link names may
// hold live leaves), never trivially complete — while a genuinely absent
// registry and an empty readable directory still settle (the original behavior
// the guard preserves).
func TestRequireAdminLeavesAccounted_UnresolvableRegistryIsUnknown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	t.Run("dangling symlink registry fails", func(t *testing.T) {
		base := t.TempDir()
		metadataRoot := filepath.Join(base, "meta")
		require.NoError(t, os.MkdirAll(metadataRoot, 0o755))
		require.NoError(t, os.Symlink(filepath.Join(base, "nowhere"),
			filepath.Join(metadataRoot, "worktrees")))

		err := requireAdminLeavesAccounted("worktree "+filepath.Join(base, "wt")+"\x00\x00",
			metadataRoot, filepath.Join(base, "wt"))

		require.Error(t, err,
			"a dangling symlink at the worktrees registry cannot be proven complete")
		assert.Contains(t, err.Error(), "is not a directory")
	})

	t.Run("non-directory file registry fails", func(t *testing.T) {
		base := t.TempDir()
		metadataRoot := filepath.Join(base, "meta")
		require.NoError(t, os.MkdirAll(metadataRoot, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(metadataRoot, "worktrees"),
			[]byte("not a directory"), 0o644))

		err := requireAdminLeavesAccounted("worktree "+filepath.Join(base, "wt")+"\x00\x00",
			metadataRoot, filepath.Join(base, "wt"))

		require.Error(t, err,
			"a non-directory file at the worktrees registry cannot be proven complete")
		assert.Contains(t, err.Error(), "is not a directory")
	})

	t.Run("genuinely absent registry settles trivially complete", func(t *testing.T) {
		// A registry path whose name is genuinely unoccupied (no symlink, no file,
		// no dir) is the original "no admin leaves exist — trivially complete".
		metadataRoot := filepath.Join(t.TempDir(), "meta")
		require.NoError(t, os.MkdirAll(metadataRoot, 0o755))

		err := requireAdminLeavesAccounted("worktree "+filepath.Join(t.TempDir(), "wt")+"\x00\x00",
			metadataRoot, filepath.Join(t.TempDir(), "wt"))

		require.NoError(t, err,
			"a genuinely absent registry means no admin leaves — trivially complete")
	})

	t.Run("empty readable directory settles trivially complete", func(t *testing.T) {
		base := t.TempDir()
		metadataRoot := filepath.Join(base, "meta")
		require.NoError(t, os.MkdirAll(filepath.Join(metadataRoot, "worktrees"), 0o755))

		err := requireAdminLeavesAccounted("worktree "+filepath.Join(base, "wt")+"\x00\x00",
			metadataRoot, filepath.Join(base, "wt"))

		require.NoError(t, err,
			"an empty readable registry enumerates nothing — trivially complete")
	})
}

// TestDistinguishListingMiss_DanglingWorktreesRegistryIsUnknown is the probe-level
// pin for the bug report's reproduction: with .git positively identified and
// .git/worktrees a dangling symlink, `git worktree list` silently omits the
// registration, but the miss must NOT vacuously settle — an unresolvable
// registry cannot be proven complete, so the directory, the registration and
// the record are left in place.
func TestDistinguishListingMiss_DanglingWorktreesRegistryIsUnknown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	sandboxHome(t)
	repoRoot, worktreePath, _ := gitDrivenUnresolvableRegistryRepo(t,
		func(registry string) { plantDanglingWorktreesSymlink(t, registry) })

	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")

	missErr := distinguishListingMiss(porcelain, worktreePath, repoRoot, true)
	require.Error(t, missErr,
		"a dangling-symlink registry cannot be proven complete — the miss is unknown")
}

// TestDistinguishListingMiss_NonDirectoryWorktreesRegistryIsUnknown is the
// non-directory variant of the above: a plain file at .git/worktrees produces
// ENOTDIR, which pathutil.IsAbsent folded into "absent", reading the listing as
// trivially complete. The Lstat-first guard makes it a failed completeness proof.
func TestDistinguishListingMiss_NonDirectoryWorktreesRegistryIsUnknown(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := gitDrivenUnresolvableRegistryRepo(t,
		func(registry string) { plantNonDirectoryWorktreesFile(t, registry) })

	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")

	missErr := distinguishListingMiss(porcelain, worktreePath, repoRoot, true)
	require.Error(t, missErr,
		"a non-directory file at the worktrees registry cannot be proven complete — the miss is unknown")
}

// requireWorktreeRegisteredInUnknown pins worktreeRegisteredIn directly: with
// missAuthorizesDelete=true the dangling/non-directory registry must surface as
// an unknown error, never the settled (false, nil) that authorized os.RemoveAll.
func requireWorktreeRegisteredInUnknown(t *testing.T, repoRoot, worktreePath string) {
	t.Helper()
	registered, probeErr := worktreeRegisteredIn(repoRoot, worktreePath, true)
	require.Error(t, probeErr,
		"worktreeRegisteredIn must surface the unprovable miss as an error, not (false, nil)")
	assert.False(t, registered,
		"the worktree must not be reported as deregistered (false, nil) over an unresolvable registry")
}

// requireDanglingRegistryCheckoutSurvives asserts the reset (RemoveWorktreeDir)
// refuses over an unresolvable registry and the live checkout survives.
func requireDanglingRegistryCheckoutSurvives(t *testing.T, repoRoot, worktreePath, canary string) {
	t.Helper()
	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)
	assert.False(t, removed,
		"a git-driven flow over an unresolvable registry must not os.RemoveAll the live checkout")
	require.Error(t, err,
		"an unprovable miss must surface, not a settled removal")
	assert.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the failure must be classifiable so reset PRESERVES the session record")
	assert.FileExists(t, canary, "the live checkout (including uncommitted work) must survive")
}

// TestRemoveWorktreeDir_DanglingWorktreesRegistryRefuses is the end-to-end pin
// for the bug report's reproduction on the factory-reset path: with .git
// positively identified and .git/worktrees a dangling symlink, the reset must
// refuse and the live checkout must survive — instead of the pre-fix behavior of
// os.RemoveAll-ing the checkout with err=nil, then an unblocked branch -D.
func TestRemoveWorktreeDir_DanglingWorktreesRegistryRefuses(t *testing.T) {
	t.Run("dangling symlink refuses", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation needs privileges on Windows")
		}
		sandboxHome(t)
		repoRoot, worktreePath, canary := gitDrivenUnresolvableRegistryRepo(t,
			func(registry string) { plantDanglingWorktreesSymlink(t, registry) })

		requireWorktreeRegisteredInUnknown(t, repoRoot, worktreePath)
		requireDanglingRegistryCheckoutSurvives(t, repoRoot, worktreePath, canary)
	})

	t.Run("non-directory file refuses", func(t *testing.T) {
		sandboxHome(t)
		repoRoot, worktreePath, canary := gitDrivenUnresolvableRegistryRepo(t,
			func(registry string) { plantNonDirectoryWorktreesFile(t, registry) })

		requireWorktreeRegisteredInUnknown(t, repoRoot, worktreePath)
		requireDanglingRegistryCheckoutSurvives(t, repoRoot, worktreePath, canary)
	})
}

// TestRemoveWorktreeDir_PostRemoveVerificationOverDanglingRegistryRefuses pins
// the post-remove verification arm (missAuthorizesDelete=false): the reset runs
// `git worktree remove -f` before the verification probe, and for this fixture
// git's remove refuses ("is not a working tree", exit 128). The verification
// probe then runs the SAME completeness arm, and an unresolvable registry must
// not confirm the fabricated negative there either — so the record is retained.
func TestRemoveWorktreeDir_PostRemoveVerificationOverDanglingRegistryRefuses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	sandboxHome(t)
	repoRoot, worktreePath, canary := gitDrivenUnresolvableRegistryRepo(t,
		func(registry string) { plantDanglingWorktreesSymlink(t, registry) })

	// The post-remove verification uses missAuthorizesDelete=false, the arm the
	// bug report identifies as having "no compensating guard downstream".
	registered, probeErr := worktreeRegisteredIn(repoRoot, worktreePath, false)
	require.Error(t, probeErr,
		"the post-remove verification must not confirm a fabricated negative over an unresolvable registry")
	assert.False(t, registered,
		"the verification must not answer 'not registered' over an unresolvable registry")
	_ = canary
}

// TestCleanup_DanglingWorktreesRegistryRefuses is the end-to-end pin for the
// bug report's reproduction on the kill path (GitWorktree.Cleanup): with .git
// positively identified and .git/worktrees a dangling symlink, the cleanup must
// latch unknown, refuse to remove the directory, and leave CleanupProvedClear()
// false — instead of the pre-fix behavior of os.RemoveAll-ing the live
// checkout (including the canary) with a nil error.
func TestCleanup_DanglingWorktreesRegistryRefuses(t *testing.T) {
	t.Run("dangling symlink refuses", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation needs privileges on Windows")
		}
		sandboxHome(t)
		repoRoot, worktreePath, canary := gitDrivenUnresolvableRegistryRepo(t,
			func(registry string) { plantDanglingWorktreesSymlink(t, registry) })

		gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "sess", "af-sess", "abc123", false, true)
		require.NoError(t, err)

		state, cleanupErr := gw.Cleanup()

		if _, statErr := os.Stat(worktreePath); statErr != nil {
			t.Fatalf("Cleanup() deleted a live checkout at %s because the worktrees registry was a "+
				"dangling symlink the completeness arm read as trivially complete: %v\nA non-directory "+
				"at the registry path (a link, resolvable or not, or a plain file) makes the listing's "+
				"completeness UNKNOWN, never vacuously proven — mirroring noRegistrationMetadataRemains's "+
				"Lstat-first guard (item 5).", worktreePath, statErr)
		}
		assert.NotEqual(t, CleanupSettled, state,
			"an unresolvable registry must keep the miss unknown")
		require.Error(t, cleanupErr,
			"the unprovable miss must surface, not a settled cleanup")
		assert.False(t, gw.CleanupProvedClear(),
			"an unknown answer must leave CleanupProvedClear() false")
		assert.FileExists(t, canary,
			"the live checkout (including uncommitted work) must survive")
	})

	t.Run("non-directory file refuses", func(t *testing.T) {
		sandboxHome(t)
		repoRoot, worktreePath, canary := gitDrivenUnresolvableRegistryRepo(t,
			func(registry string) { plantNonDirectoryWorktreesFile(t, registry) })

		gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "sess", "af-sess", "abc123", false, true)
		require.NoError(t, err)

		state, cleanupErr := gw.Cleanup()

		assert.NotEqual(t, CleanupSettled, state,
			"a non-directory registry must keep the miss unknown")
		require.Error(t, cleanupErr,
			"the unprovable miss must surface, not a settled cleanup")
		assert.False(t, gw.CleanupProvedClear(),
			"an unknown answer must leave CleanupProvedClear() false")
		assert.FileExists(t, canary,
			"the live checkout (including uncommitted work) must survive")
	})
}
