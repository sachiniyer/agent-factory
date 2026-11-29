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
// registration probe (session/git/worktree_ops.go:registered,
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

	registered, regErr := worktreeRegisteredIn(repoRoot, worktreePath)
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
