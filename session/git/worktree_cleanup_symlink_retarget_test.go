package git

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/pathutil"
)

// These tests pin the symlinked-ancestor retarget fix for the kill path's
// registration probe (session/git/worktree_cleanup_modes.go:registered,
// session/git/worktree_remove.go:worktreeListed) and the factory reset's twin
// (worktreeRegisteredIn). The probe used to compare git's frozen (canonicalized
// at `worktree add` time) registration spelling against the session record's
// stored spelling resolved through symlinks at cleanup time. When a symlinked
// ancestor was re-pointed between add and cleanup, the two spellings resolved
// differently, the linear scan miss was returned as a settled (false, nil)
// "not registered", and mayDeleteWorktreeDir read that fabricated negative as
// permission to os.RemoveAll a worktree `git worktree list` still listed —
// destroying a live checkout including uncommitted user work, after which the
// follow-up `git worktree prune` and `branch -D` swept away the registration
// and the branch's unique commits so nothing survived to recover.
//
// The fix: a miss is not a settled negative. The occupant's linked-worktree
// backpointer is frozen alongside the registration, so a binding or a
// binding-to-this-origin mismatch (errWorktreeIdentityMismatch) proves the
// worktree is still git-owned and the listing miss was a comparison artifact;
// an absent admin leaf or .git pointer (pathutil.IsAbsent) proves genuine
// deregistration (#802). The same repair applies to the factory reset's
// worktreeRegisteredIn call site.

// retargetedSymlinkWorktreeRepo builds the deterministic reproduction from the
// bug report: a real git repo plus a linked worktree created through a
// symlinked ancestor that git canonicalizes at add time, then re-pointed and
// moved so the stored spelling resolves differently at cleanup time while
// `git worktree list` still names the frozen registration (now prunable).
//
// It returns (repoRoot, worktreePath) where worktreePath is the LEXICAL spelling
// AF store (through the symlink); the live checkout sits at the same lexical
// spelling but resolves through the re-pointed symlink to a different physical
// location than the frozen registration.
func retargetedSymlinkWorktreeRepo(t *testing.T) (string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}

	base := t.TempDir()
	repoRoot := filepath.Join(base, "repo")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	runGit(t, repoRoot, "init", "-q", "-b", "master", ".")
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "initial")

	// Two physical ancestors, one symlink that AF's stored spelling goes
	// through. At `worktree add` time ln -> a, so git canonicalizes the
	// registration to <base>/a/wt while AF stores the lexical <base>/ln/wt.
	require.NoError(t, os.MkdirAll(filepath.Join(base, "a"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "b"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(base, "a"), filepath.Join(base, "ln")))

	worktreePath := filepath.Join(base, "ln", "wt")
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-retarget", worktreePath)

	// Sanity: git froze the registration through the symlink at add time.
	listing := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, listing, filepath.Join(base, "a", "wt"),
		"sanity: git froze the registration through the symlink at add time")

	// Re-point the symlink and move the live tree under it, exactly what an
	// operator re-point of a symlinked mount/home does.
	require.NoError(t, os.Rename(filepath.Join(base, "a", "wt"), filepath.Join(base, "b", "wt")))
	require.NoError(t, os.Remove(filepath.Join(base, "ln")))
	require.NoError(t, os.Symlink(filepath.Join(base, "b"), filepath.Join(base, "ln")))

	// Sanity: the stored spelling still resolves (now to <base>/b/wt), and
	// git's registration is untouched (still names <base>/a/wt, now prunable).
	_, err := os.Stat(filepath.Join(worktreePath, ".git"))
	require.NoError(t, err, "sanity: the live checkout survived the retarget at the stored spelling")
	listing = gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, listing, filepath.Join(base, "a", "wt"),
		"sanity: git still lists the worktree at its frozen spelling (prunable)")

	return repoRoot, worktreePath
}

// TestCleanup_RetargetedSymlinkedAncestorDoesNotDeleteLiveWorktree is the
// end-to-end regression for the kill path. In the retarget state, `git
// worktree remove -f` answers "is not a working tree" (the stored spelling
// no longer matches any registration), so cleanup enters the #802 decision
// tree. The probe must NOT fabricate a settled "not registered" from a
// listing that still contains the worktree: the directory, the prunable
// registration, the branch and the session record must all survive.
func TestCleanup_RetargetedSymlinkedAncestorDoesNotDeleteLiveWorktree(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath := retargetedSymlinkWorktreeRepo(t)

	// Seed uncommitted user work in the live checkout.
	canary := filepath.Join(worktreePath, "uncommitted-work.txt")
	require.NoError(t, os.WriteFile(canary, []byte("user work that must survive"), 0o644))

	// AF stored the lexical spelling through the symlink (no EvalSymlinks
	// before `worktree add`; the record round-trips unmodified).
	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "sess", "af-retarget", "abc123", false, true)
	require.NoError(t, err)

	state, cleanupErr := gw.Cleanup()

	// THE assertion: the live checkout git still owns must survive.
	if _, statErr := os.Stat(worktreePath); statErr != nil {
		t.Fatalf("Cleanup() deleted a live git worktree whose stored spelling and registration "+
			"spelling resolved differently after a symlinked-ancestor retarget: %v\n"+
			"The kill path's registration probe fabricated a settled 'not registered' from a listing "+
			"that still contains the worktree, and authorized unbounded os.RemoveAll of git's own data.", statErr)
	}
	assert.NotEqual(t, CleanupSettled, state,
		"a fabricated probe negative must latch r.unknown so the caller retains the record")
	require.Error(t, cleanupErr,
		"a cleanup that could not prove the worktree was deregistered must surface an error")

	// The prunable registration and the branch must both survive: prune and
	// branch -D go through r.destructive, which refuses while r.unknown.
	listing := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	assert.Contains(t, listing, filepath.Join(filepath.Dir(worktreePath), "..", "a", "wt"),
		"the prunable registration must survive — a retarget is not permission to prune git's own record")
	branchOut := gitOut(t, realGitPath(t), repoRoot, "branch", "--list", "af-retarget")
	assert.NotEmpty(t, strings.TrimSpace(branchOut),
		"the session's branch must survive so its unique commits stay reachable")
	assert.FileExists(t, canary, "the uncommitted user work must survive")
}

// TestCleanup_RegisteredProbe_ReportRetargetMissAsUnknown isolates the probe
// from the rest of cleanup, so a regression is reported as "the probe lied"
// rather than only as a deleted directory. In the retarget state the probe
// must return ok=false with r.unknown latched (a miss is not a settled
// negative), not (false, true) which authorizes the removal fallback.
func TestCleanup_RegisteredProbe_ReportRetargetMissAsUnknown(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath := retargetedSymlinkWorktreeRepo(t)

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "sess", "af-retarget", "abc123", false, true)
	require.NoError(t, err)

	r := &cleanupRun{g: gw}
	yes, ok := r.registered()

	assert.False(t, yes, "the listing miss must not be reported as registered")
	assert.False(t, ok,
		"the retarget miss must report ok=false (unknown), not a settled negative that authorizes deletion")
	assert.True(t, r.unknown,
		"the retarget miss must latch r.unknown so prune, branch -D and removeDir all refuse")
}

// TestWorktreeListed_NoResolutionErrorSwallowedForResolvedAncestor pins the
// #7286/#7295 variant: a component that EXISTS but does not RESOLVE (a dangling
// symlink) used to make ResolveForCompare swallow the
// ErrUnresolvedComponent and return a guessed lexical spelling, so the
// comparison fabricated a settled (false, nil) "not registered" from a
// resolution that never answered. The error-aware ResolveForCompareWith must
// surface that error so the probe latches unknown instead of authorizing
// deletion.
func TestWorktreeListed_NoResolutionErrorSwallowedForResolvedAncestor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	base := t.TempDir()
	// A dangling symlink ancestor: the component exists but does not resolve
	// (#7295). filepath.EvalSymlinks fails with ENOENT (target absent), but
	// os.Lstat still sees the symlink, so the walk past it is a guess
	// (ErrUnresolvedComponent), not proven absence.
	require.NoError(t, os.Symlink(filepath.Join(base, "nowhere"), filepath.Join(base, "dangling")))

	target := filepath.Join(base, "dangling", "wt")
	// A complete, well-formed listing that simply does not contain the target.
	porcelain := "worktree " + filepath.Join(base, "elsewhere") + "\x00\x00"

	// Confirm the resolution really is a non-absence error before asserting
	// the probe surfaces it: this guards against platform/Go-version drift in
	// EvalSymlinks's dangling-symlink behavior silently weakening the test.
	_, resolveErr := pathutil.ResolveForCompareWith(target, filepath.EvalSymlinks, os.Lstat)
	require.Error(t, resolveErr,
		"sanity: a dangling symlink ancestor must produce a resolution error, or the test is not exercising the fix")
	require.False(t, pathutil.IsAbsent(resolveErr),
		"sanity: the dangling-symlink error must NOT be classified as absence (or the probe would be entitled to a settled negative)")

	listed, err := worktreeListed(porcelain, target)
	require.Error(t, err,
		"a resolution error the old ResolveForCompare swallowed must surface as a probe error, "+
			"not a settled (false, nil) that authorizes deletion (#7286/#7295)")
	assert.False(t, listed, "no listing was matched, so nothing may be claimed as found")
}

// TestRemoveWorktreeDir_RetargetedSymlinkedAncestorRetainsWorktree is the
// factory reset end-to-end regression. The factory reset's RemoveWorktreeDir
// inherits the same probe (worktreeRegisteredIn → worktreeListed), so the
// retarget fabricated negative used to authorize os.RemoveAll of a
// still-registered worktree here too. After the fix, the retarget miss
// surfaces as an error and the factory reset retains the record with
// ErrWorktreeStillRegistered.
func TestRemoveWorktreeDir_RetargetedSymlinkedAncestorRetainsWorktree(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath := retargetedSymlinkWorktreeRepo(t)

	canary := filepath.Join(worktreePath, "uncommitted-work.txt")
	require.NoError(t, os.WriteFile(canary, []byte("user work that must survive"), 0o644))

	_, err := RemoveWorktreeDir(repoRoot, worktreePath)

	// THE assertion: the live checkout git still owns must survive.
	if _, statErr := os.Stat(worktreePath); statErr != nil {
		t.Fatalf("RemoveWorktreeDir deleted a live git worktree whose stored spelling and "+
			"registration spelling resolved differently after a symlinked-ancestor retarget: %v",
			statErr)
	}
	require.Error(t, err,
		"a retarget worktree could not be proven deregistered, so RemoveWorktreeDir must report it")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the failure must be classifiable so reset PRESERVES the session record for a re-run")

	// The registration and the branch must survive.
	listing := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	assert.Contains(t, listing, filepath.Join(filepath.Dir(worktreePath), "..", "a", "wt"),
		"the prunable registration must survive — a retarget is not permission to prune git's own record")
	branchOut := gitOut(t, realGitPath(t), repoRoot, "branch", "--list", "af-retarget")
	assert.NotEmpty(t, strings.TrimSpace(branchOut),
		"the session's branch must survive so its unique commits stay reachable")
	assert.FileExists(t, canary, "the uncommitted user work must survive")
}

// TestRemoveWorktreeDir_StillRemovesDirWhenGenuinelyDeregistered is the #802
// sanity guard for the factory reset. A genuine deregistration (admin entry
// removed, directory survived) must still be cleaned up by RemoveWorktreeDir,
// not stranded by the occupant check.
func TestRemoveWorktreeDir_StillRemovesDirWhenGenuinelyDeregistered(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "initial")

	worktreePath := filepath.Join(t.TempDir(), "wt-deregistered")
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-rst-dereg", worktreePath)

	// Drop the admin entry: genuine deregistration. The directory survives.
	adminDir := filepath.Join(repoRoot, ".git", "worktrees", filepath.Base(worktreePath))
	require.NoError(t, os.RemoveAll(adminDir))

	registered, regErr := worktreeRegisteredIn(repoRoot, worktreePath, true)
	require.NoError(t, regErr, "sanity: a genuine deregistration must report (false, nil), not an unknown")
	require.False(t, registered)

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)
	require.NoError(t, err,
		"a genuinely-deregistered worktree must still be cleaned up (#802)")
	assert.True(t, removed)

	_, statErr := os.Stat(worktreePath)
	assert.True(t, os.IsNotExist(statErr),
		"the orphaned worktree directory must be removed")
}

// retargetedToUnregisteredOccupantRepo builds the P1 finding's variant of the
// retarget reproduction: the symlinked ancestor is re-pointed at a DIFFERENT
// existing directory that carries no `.git` pointer (unrelated files), while
// `git worktree list` still names the frozen registration at its old spelling.
// The occupant check returns an ENOENT-class (pathutil.IsAbsent) error here —
// the new occupant has no .git pointer — so the old distinguishListingMiss would
// have classified this as a genuine #802 deregistration and authorized
// os.RemoveAll of the unrelated occupant's files. The fix refuses unless the
// listing also carries no same-basename entry.
func retargetedToUnregisteredOccupantRepo(t *testing.T) (string, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}

	base := t.TempDir()
	repoRoot := filepath.Join(base, "repo")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	runGit(t, repoRoot, "init", "-q", "-b", "master", ".")
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "initial")

	// Two physical ancestors; the symlink AF's stored spelling goes through.
	// At `worktree add` time ln -> a, so git freezes the registration to
	// <base>/a/wt while AF stores the lexical <base>/ln/wt.
	require.NoError(t, os.MkdirAll(filepath.Join(base, "a"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "b"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(base, "a"), filepath.Join(base, "ln")))

	worktreePath := filepath.Join(base, "ln", "wt")
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-unreg", worktreePath)

	// Sanity: git froze the registration through the symlink at add time.
	listing := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, listing, filepath.Join(base, "a", "wt"),
		"sanity: git froze the registration through the symlink at add time")

	// Plant an unrelated occupant under the second ancestor — a real directory
	// with a canary file but NO .git pointer — and re-point the symlink at it,
	// exactly what an operator re-point of a symlinked mount/home onto a
	// different mount does.
	unrelatedDir := filepath.Join(base, "b", "wt")
	require.NoError(t, os.MkdirAll(unrelatedDir, 0o755))
	canary := filepath.Join(unrelatedDir, "unrelated-file.txt")
	require.NoError(t, os.WriteFile(canary, []byte("must survive — not a worktree"), 0o644))
	require.NoError(t, os.Remove(filepath.Join(base, "ln")))
	require.NoError(t, os.Symlink(filepath.Join(base, "b"), filepath.Join(base, "ln")))

	// Sanity: the stored spelling now resolves to the unrelated occupant (no
	// .git pointer), while git's registration is untouched (still names
	// <base>/a/wt, now prunable).
	_, statErr := os.Stat(filepath.Join(worktreePath, ".git"))
	require.True(t, os.IsNotExist(statErr),
		"sanity: the retargeted occupant carries no .git pointer")
	listing = gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, listing, filepath.Join(base, "a", "wt"),
		"sanity: git still lists the worktree at its frozen spelling (prunable)")

	return repoRoot, worktreePath, canary
}

// TestDistinguishListingMiss_RetargetToUnregisteredOccupantRefuses is the
// probe-level regression for the P1 finding. When the symlinked ancestor is
// retargeted to a different existing directory that lacks a .git pointer, the
// occupant check returns an IsAbsent error even though git still lists the
// frozen registration at its old spelling. distinguishListingMiss must NOT
// classify this as a genuine deregistration (nil) — it must return an error so
// the caller treats the miss as unknown and refuses to delete the unrelated
// occupant's files.
func TestDistinguishListingMiss_RetargetToUnregisteredOccupantRefuses(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := retargetedToUnregisteredOccupantRepo(t)

	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")

	missErr := distinguishListingMiss(porcelain, worktreePath, repoRoot, true)
	require.Error(t, missErr,
		"a retarget to an unregistered occupant must not authorize removal — the listing still names the worktree under a different spelling")
}

// TestRemoveWorktreeDir_RetargetToUnregisteredOccupantRetainsUnrelatedFiles is
// the end-to-end regression for the P1 finding. In the retarget-to-unregistered
// state, `git worktree remove -f` cannot remove the stored spelling (it
// resolves to the unrelated occupant, not a registration), so RemoveWorktreeDir
// must refuse with ErrWorktreeStillRegistered and leave the unrelated
// occupant's files intact rather than os.RemoveAll-ing them.
func TestRemoveWorktreeDir_RetargetToUnregisteredOccupantRetainsUnrelatedFiles(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, canary := retargetedToUnregisteredOccupantRepo(t)

	_, err := RemoveWorktreeDir(repoRoot, worktreePath)

	require.Error(t, err, "RemoveWorktreeDir must not succeed against a retargeted, unregistered occupant")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the failure must be classifiable so reset PRESERVES the session record for a re-run")
	assert.FileExists(t, canary,
		"the unrelated occupant's files must survive — a missing .git pointer is not permission to os.RemoveAll them")
}

// TestWorktreeListed_DanglingLeafSymlinkSettlesAfterGitRemove is the probe-level
// regression for the P2 finding. When the recorded worktree path is itself a
// symlink, `git worktree remove -f` follows it, deletes the checkout and
// registration, and leaves the symlink dangling. The post-remove verification
// must settle as (false, nil) — the registration is gone — instead of returning
// ErrUnresolvedComponent, which would permanently retain the session record.
func TestWorktreeListed_DanglingLeafSymlinkSettlesAfterGitRemove(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	sandboxHome(t)
	base := t.TempDir()
	repoRoot := filepath.Join(base, "repo")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	runGit(t, repoRoot, "init", "-q", "-b", "master", ".")
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "initial")

	// git froze the registration at the real path; AF stores the symlink.
	realWt := filepath.Join(base, "realWt")
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-dangle", realWt)
	worktreePath := filepath.Join(base, "ln")
	require.NoError(t, os.Symlink(realWt, worktreePath))

	// git follows the symlink, deletes the checkout and registration, and
	// leaves the symlink dangling.
	runGit(t, repoRoot, "worktree", "remove", "-f", worktreePath)

	// Sanity: the symlink is dangling, the real checkout is gone, and the
	// listing no longer names the registration.
	_, lerr := os.Lstat(worktreePath)
	require.NoError(t, lerr, "sanity: the symlink itself survives the remove")
	_, rerr := os.Stat(realWt)
	require.True(t, os.IsNotExist(rerr), "sanity: the real checkout was removed")
	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.NotContains(t, porcelain, realWt,
		"sanity: git no longer lists the removed worktree")

	listed, err := worktreeListed(porcelain, worktreePath)
	require.NoError(t, err,
		"after git removed the worktree the symlink pointed at, the dangling leaf must settle as not-registered, "+
			"not report ErrWorktreeStillRegistered on every retry")
	assert.False(t, listed, "the removed worktree must not be reported as registered")
}

// TestRemoveWorktreeDir_DanglingLeafSymlinkSettlesAfterRemove is the end-to-end
// regression for the P2 finding. With the worktree path a symlink to the real
// checkout, RemoveWorktreeDir must complete (git remove follows the symlink and
// deletes the checkout and registration; the verification settles) instead of
// returning ErrWorktreeStillRegistered and permanently retaining the record
// behind a dangling symlink no retry could clear.
func TestRemoveWorktreeDir_DanglingLeafSymlinkSettlesAfterRemove(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	sandboxHome(t)
	base := t.TempDir()
	repoRoot := filepath.Join(base, "repo")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	runGit(t, repoRoot, "init", "-q", "-b", "master", ".")
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "initial")

	realWt := filepath.Join(base, "realWt")
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-dangle", realWt)
	worktreePath := filepath.Join(base, "ln")
	require.NoError(t, os.Symlink(realWt, worktreePath))

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)
	require.NoError(t, err,
		"RemoveWorktreeDir must complete when git removes the symlinked worktree, not retain the record behind a dangling symlink")
	assert.True(t, removed)

	// Sanity: the real checkout is gone, and the registration is gone.
	_, statErr := os.Stat(realWt)
	assert.True(t, os.IsNotExist(statErr), "the real checkout must be removed")
	listing := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	assert.NotContains(t, listing, realWt, "the registration must be gone")
}

// TestWorktreeListed_DanglingLeafSymlinkStillRegisteredViaFrozenListing is the
// safety counterpart to the P2 fix: when the worktree path is a dangling
// symlink but the registration SURVIVED (the directory was deleted out from
// under a still-listed worktree), the fallback must settle as (true, nil) — the
// listing still names the frozen registration — so the record is retained
// rather than the dangling leaf being read as proven deregistration.
func TestWorktreeListed_DanglingLeafSymlinkStillRegisteredViaFrozenListing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	sandboxHome(t)
	base := t.TempDir()
	repoRoot := filepath.Join(base, "repo")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	runGit(t, repoRoot, "init", "-q", "-b", "master", ".")
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "initial")

	realWt := filepath.Join(base, "realWt")
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-survive", realWt)
	worktreePath := filepath.Join(base, "ln")
	require.NoError(t, os.Symlink(realWt, worktreePath))

	// Delete the checkout out from under the registration (admin entry
	// survives, so the listing still names realWt as prunable). The symlink
	// is left dangling.
	require.NoError(t, os.RemoveAll(realWt))

	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, porcelain, realWt,
		"sanity: the registration survives the directory deletion (prunable)")

	listed, err := worktreeListed(porcelain, worktreePath)
	require.NoError(t, err, "the dangling-leaf fallback must not surface an error when the listing answers")
	assert.True(t, listed, "the surviving registration must be reported as registered, not settled away")
}

// retargetedLeafSymlinkToUnregisteredOccupantRepo builds the variant of the
// retarget reproduction where the recorded worktree path is itself a LEAF
// symlink (not a symlinked ancestor) whose name differs from its target, and
// that symlink is then re-pointed at a different existing directory that shares
// the original registration's leaf basename but carries no `.git` pointer.
//
// git froze the registration at the real path the symlink resolved to at
// `worktree add` time; AF stores the symlink. After the retarget, the stored
// spelling resolves to the unrelated occupant (no .git pointer) while
// `git worktree list` still names the frozen registration under its own
// (different) basename. The basename filter in worktreeListed and the
// same-basename arbitration in distinguishListingMiss must use the resolved
// leaf basename so the frozen registration is still counted: a lexical filter
// on the recorded symlink's name skips it, the miss reads as genuine
// deregistration, and RemoveWorktreeDir authorizes os.RemoveAll of the symlink
// and reports success while the registration survives — losing the session
// record and risking the branch's unique commits.
//
// It returns (repoRoot, worktreePath, frozenRegistration, canary) where
// worktreePath is the leaf symlink AF stores, frozenRegistration is the real
// path git still lists, and canary is a file planted in the unrelated occupant.
func retargetedLeafSymlinkToUnregisteredOccupantRepo(t *testing.T) (string, string, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}

	base := t.TempDir()
	repoRoot := filepath.Join(base, "repo")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	runGit(t, repoRoot, "init", "-q", "-b", "master", ".")
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "initial")

	// git froze the registration at the real path; AF stores the leaf symlink
	// whose name differs from the real checkout's basename.
	frozenRegistration := filepath.Join(base, "orig", "realWt")
	require.NoError(t, os.MkdirAll(filepath.Dir(frozenRegistration), 0o755))
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-leaf", frozenRegistration)
	worktreePath := filepath.Join(base, "ln")
	require.NoError(t, os.Symlink(frozenRegistration, worktreePath))

	// Sanity: git lists the real path (basename realWt), not the symlink.
	listing := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, listing, frozenRegistration,
		"sanity: git froze the registration at the real path the leaf symlink resolved to")

	// Re-point the leaf symlink at a different existing directory that shares
	// the registration's leaf basename (realWt) but carries no `.git` pointer —
	// an operator re-point onto a different mount with the same leaf name.
	unrelatedDir := filepath.Join(base, "other", "realWt")
	require.NoError(t, os.MkdirAll(unrelatedDir, 0o755))
	canary := filepath.Join(unrelatedDir, "unrelated-file.txt")
	require.NoError(t, os.WriteFile(canary, []byte("must survive — not a worktree"), 0o644))
	require.NoError(t, os.Remove(worktreePath))
	require.NoError(t, os.Symlink(unrelatedDir, worktreePath))

	// Sanity: the stored spelling now resolves to the unrelated occupant (no
	// .git pointer), while git's registration is untouched (still names the
	// frozen real path).
	_, statErr := os.Stat(filepath.Join(worktreePath, ".git"))
	require.True(t, os.IsNotExist(statErr),
		"sanity: the retargeted occupant carries no .git pointer")
	listing = gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, listing, frozenRegistration,
		"sanity: git still lists the worktree at its frozen spelling")

	return repoRoot, worktreePath, frozenRegistration, canary
}

// TestDistinguishListingMiss_LeafSymlinkRetargetToSameBasenameRefuses is the
// probe-level regression for the resolved-leaf-basename finding. When the
// recorded worktree path is a leaf symlink whose name differs from its target
// and the symlink is retargeted to a different existing directory (no .git
// pointer) that shares the registration's leaf basename, distinguishListingMiss
// must NOT classify the miss as a genuine deregistration: the listing still
// names the frozen registration under the target's basename, which the
// resolved-leaf-basename arbitration must count.
func TestDistinguishListingMiss_LeafSymlinkRetargetToSameBasenameRefuses(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _, _ := retargetedLeafSymlinkToUnregisteredOccupantRepo(t)

	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")

	missErr := distinguishListingMiss(porcelain, worktreePath, repoRoot, true)
	require.Error(t, missErr,
		"a leaf-symlink retarget to an unregistered same-basename occupant must not authorize removal — the listing still names the frozen registration")
}

// TestRemoveWorktreeDir_LeafSymlinkRetargetToSameBasenameRetainsRegistration is
// the end-to-end regression for the resolved-leaf-basename finding. In the
// leaf-symlink retarget state, `git worktree remove -f` cannot remove the
// stored spelling (it resolves to the unrelated occupant, not a registration),
// so RemoveWorktreeDir must refuse with ErrWorktreeStillRegistered and leave
// the frozen registration and its branch intact rather than os.RemoveAll-ing
// the symlink and reporting success while git still owns the worktree.
func TestRemoveWorktreeDir_LeafSymlinkRetargetToSameBasenameRetainsRegistration(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, frozenRegistration, canary := retargetedLeafSymlinkToUnregisteredOccupantRepo(t)

	_, err := RemoveWorktreeDir(repoRoot, worktreePath)

	require.Error(t, err, "RemoveWorktreeDir must not succeed against a retargeted leaf symlink with a surviving registration")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the failure must be classifiable so reset PRESERVES the session record for a re-run")
	// The frozen registration and its branch must survive.
	listing := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, listing, frozenRegistration,
		"the surviving registration must not be swept away while the record is dropped")
	branches := gitOut(t, realGitPath(t), repoRoot, "branch", "--list", "af-leaf")
	require.Contains(t, branches, "af-leaf",
		"the branch's unique commits must not be left unreachable by a dropped record")
	// The unrelated occupant's files survive regardless (RemoveAll on the symlink
	// would only remove the link, but the registration surviving is the data-loss
	// signal this test pins).
	assert.FileExists(t, canary,
		"the unrelated occupant's files must survive")
}
