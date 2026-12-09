package git

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #8142 C1 — the repo-wide `git worktree prune` inside RemoveWorktreeDir must
// not run while any registration's state is unknown.
//
// prune decides a worktree is gone by statting the gitdir target its admin
// leaf names (<path>/.git); an answer that proves neither presence nor
// absence reads to git as GONE, so the prune drops a LIVE registration it
// cannot inspect. Within one `af reset`, one worktree's own refusal then
// meant nothing: a sibling's ordinary prune dropped the refused worktree's
// registration, and the branch pass freed its branch. The guarded prune only
// runs when every registration's gitdir target answered — present, or
// genuinely absent — and it protects registrations no session record names.

// THE SIBLING PRUNE, FOR REAL. chmod 000 on the refused worktree's parent
// makes its gitdir target genuinely EACCES — the review's measured shape —
// while the repo and the healthy sibling stay fully inspectable. The
// sibling's own removal is unremarkable; the assertion is on what does NOT
// happen to the unreadable one. Guarded on a non-root uid: root ignores the
// mode bits.
func TestRemoveWorktreeDirPruneKeepsUnprovableSiblingRegistered(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod-based EACCES is bypassed by root; this scenario needs a non-root uid")
	}
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	// The worktree whose state cannot be proven: its parent — and only it —
	// goes unreadable, so the repo itself stays inspectable and the
	// prune-damage mechanism is live.
	wtParent := t.TempDir()
	unreadable := filepath.Join(wtParent, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-unreadable", unreadable)
	require.NoError(t, os.Chmod(wtParent, 0o000))
	t.Cleanup(func() { _ = os.Chmod(wtParent, 0o755) })

	// The healthy sibling whose removal pass ran the repo-wide prune.
	sibling := filepath.Join(t.TempDir(), "sibling-wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-sibling", sibling)

	gitLog := recordingGitOnPath(t)

	removed, err := RemoveWorktreeDir(repoRoot, sibling)

	require.NoError(t, err, "the healthy sibling's removal must still complete")
	assert.True(t, removed)
	assert.NoDirExists(t, sibling)

	if out, readErr := os.ReadFile(gitLog); readErr == nil {
		assert.NotContains(t, string(out), "worktree prune",
			"no repo-wide prune may run while a registration in the repo cannot be inspected — "+
				"git reads the uninspectable gitdir target as gone and drops a live registration")
	}

	require.NoError(t, os.Chmod(wtParent, 0o755))
	assert.DirExists(t, unreadable,
		"the unreadable worktree's checkout must survive the sibling's removal pass")
	registered, probeErr := worktreeRegisteredIn(repoRoot, unreadable, false)
	require.NoError(t, probeErr)
	assert.True(t, registered,
		"the unreadable worktree's registration must survive — the old unconditional prune dropped it")
}

// THE SIBLING PRUNE, SEAM-STUBBED. The uid-independent variant: the refused
// worktree's gitdir target answers BoundedStat with EACCES rather than
// through real mode bits. It proves the argv never carried `worktree prune`
// — on master the unconditional prune ran and git dropped the live
// registration itself.
func TestRemoveWorktreeDirPruneRunsNoPruneWhenSiblingStatUnprovable(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	unreadable := filepath.Join(testguard.CanonicalTempDir(t), "unreadable-wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-unreadable", unreadable)
	sibling := filepath.Join(testguard.CanonicalTempDir(t), "sibling-wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-sibling", sibling)

	// The unreadable worktree's gitdir target — the exact probe the prune
	// guard stats — answers with something that proves neither presence nor
	// absence. The target itself stays fully readable so only the guarded
	// prune can see the verdict.
	statErrorAt(t, filepath.Join(unreadable, ".git"), &os.PathError{
		Op: "stat", Path: filepath.Join(unreadable, ".git"), Err: syscall.EACCES,
	})
	gitLog := recordingGitOnPath(t)

	removed, err := RemoveWorktreeDir(repoRoot, sibling)

	require.NoError(t, err, "the healthy sibling's removal must still complete")
	assert.True(t, removed)

	if out, readErr := os.ReadFile(gitLog); readErr == nil {
		assert.NotContains(t, string(out), "worktree prune",
			"no repo-wide prune may run while a registration's gitdir target cannot be inspected")
	}
	registered, probeErr := worktreeRegisteredIn(repoRoot, unreadable, false)
	require.NoError(t, probeErr)
	assert.True(t, registered,
		"the registration must survive the sibling's removal pass untouched")
}

// =============================================================================
// #8142 C1 — the ADMIN-SIDE silent omission. git exits 0 from `worktree list`
// but OMITS any registration whose admin leaf's `gitdir` file it cannot read
// (measured, git 2.43: chmod 000, empty and missing gitdir all drop the entry
// while the leaf stays behind), and `git worktree prune` STILL deletes that
// omitted registration. The per-listed-binding stat above only covers what git
// PRINTED, so an omitted-but-live registration is invisible to it. The guard
// now re-proves the listing COMPLETE against the admin registry before pruning,
// the same enumeration requireAdminLeavesAccounted runs on the listing-miss
// path: any admin leaf whose gitdir is unreadable, or whose named path the
// listing omits, makes the listing incomplete and the prune skips the whole
// pass.
// =============================================================================

// THE SILENT-OMISSION PRUNE, RE-PROVED AGAINST THE ADMIN REGISTRY. The
// worktree-side variant above (TestRemoveWorktreeDirPruneKeepsUnprovableSiblingRegistered)
// is caught by the per-listed-binding stat because git still LISTS an entry
// whose checkout-side gitdir target is unstat-able. The admin-side variant is
// the one the stat loop never sees: git OMITS the entry, so the loop covers
// only the main tree, and the prune would run unchecked. This uid-independent
// variant (a MISSING gitdir, which root cannot bypass) isolates the guard:
// pruneWorktreeRegistrations lists (victim omitted), the per-binding stat
// covers the main tree only, and the completeness proof enumerates the admin
// leaf, fails to read its (missing) gitdir, and skips the prune — so the live
// registration's admin leaf survives.
func TestPruneWorktreeRegistrations_SkipsWhenAdminGitdirMissing(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	// The sibling registration git will silently OMIT: its admin-side gitdir
	// file goes missing, while its worktree checkout, its checkout-side .git
	// and the repo all stay fully inspectable. git exits 0 from `worktree list`
	// but drops this entry, and the guarded `worktree prune` below would delete
	// its (still-present) admin leaf.
	victim := filepath.Join(t.TempDir(), "victim-wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-victim", victim)
	adminGitdir := filepath.Join(repoRoot, ".git", "worktrees", "victim-wt", "gitdir")
	require.FileExists(t, adminGitdir)
	require.NoError(t, os.Remove(adminGitdir))
	// Sanity: git silently omits the victim from the listing (measured, git
	// 2.43: a missing admin gitdir drops the entry while the leaf stays).
	listing := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.NotContains(t, listing, "worktree "+victim,
		"sanity: git silently omitted the registration whose admin gitdir is missing")

	gitLog := recordingGitOnPath(t)

	pruneWorktreeRegistrations(repoRoot)

	if out, readErr := os.ReadFile(gitLog); readErr == nil {
		assert.NotContains(t, string(out), "worktree prune",
			"no repo-wide prune may run while a registration is silently omitted — "+
				"git reads the unaccountable admin leaf as gone and prune deletes the live registration")
	}
	// THE assertion: the silently-omitted registration's admin leaf survived —
	// the old unconditional prune deleted it, so the registration was treated
	// as deregistered while its checkout, .git and branch lived on invisibly.
	assert.DirExists(t, filepath.Join(repoRoot, ".git", "worktrees", "victim-wt"),
		"the silently-omitted registration's admin leaf must survive the prune guard")
}

// THE PRUNE STILL RUNS WHEN THE LISTING IS COMPLETE — the over-refusal guard.
// The completeness proof must not skip a healthy repo's prune: with every admin
// leaf's gitdir readable and accounted for in the listing, a stale-but-prunable
// registration (a worktree whose checkout dir was removed out of band) is still
// listed and still inspected, the completeness check passes, and the prune runs
// and reaps it as before. Proves the fix narrows the skip to the
// silent-omission case and does not regress the prune's stale-leaf job.
func TestPruneWorktreeRegistrations_RunsWhenListingComplete(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	// A stale-but-prunable registration: the checkout directory is removed out
	// of band while the admin leaf (gitdir readable, naming the gone checkout)
	// survives. git lists it as prunable; the prune exists to reap it.
	// Canonical temp dir: the sanity check below compares this path against
	// git's own listing, which reports the resolved spelling (/private/var/…
	// on macOS, where t.TempDir() returns the /var/… symlink).
	stale := filepath.Join(testguard.CanonicalTempDir(t), "stale-wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-stale", stale)
	require.NoError(t, os.RemoveAll(stale))
	staleLeaf := filepath.Join(repoRoot, ".git", "worktrees", "stale-wt")
	require.DirExists(t, staleLeaf, "sanity: the stale admin leaf is present")
	// Sanity: git still lists the prunable entry (its admin gitdir is readable).
	listing := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, listing, "worktree "+stale,
		"sanity: git lists the stale registration as prunable because its admin gitdir is readable")

	gitLog := recordingGitOnPath(t)

	pruneWorktreeRegistrations(repoRoot)

	if out, readErr := os.ReadFile(gitLog); readErr == nil {
		assert.Contains(t, string(out), "worktree prune",
			"a complete listing (every admin leaf readable and accounted for) must still authorize the prune — "+
				"the completeness proof must not over-refuse a healthy repo's stale-leaf reap")
	}
	assert.NoDirExists(t, staleLeaf,
		"the stale prunable registration's admin leaf must be reaped by the prune that ran")
}

// THE SILENT-OMISSION PRUNE THROUGH THE RESET PATH. The repo-wide prune runs
// inside RemoveWorktreeDir's sibling removal. With the victim's admin gitdir
// missing, `git worktree list` omits the victim, the old guard authorized the
// prune over the omission, and the victim's registration was destroyed in the
// sibling's removal pass. The completeness proof now skips the prune, so the
// victim's admin leaf survives the sibling's removal.
//
// Because the listing is incomplete (the victim is silently omitted), the
// sibling's OWN post-remove verification cannot prove its deregistration and
// fail-closes — RemoveWorktreeDir reports ErrWorktreeStillRegistered so the
// reset RETAINS the sibling's record rather than declaring a false success
// built on the victim's destroyed registration. That is the same fail-closed
// distinguishListingMiss already applies to the victim's own removal on the
// listing-miss path.
func TestRemoveWorktreeDirPruneKeepsSiblingOmittedByMissingAdminGitdir(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	// The registration git will silently OMIT: its admin gitdir file is removed.
	// Its checkout and the repo stay fully inspectable.
	victim := filepath.Join(t.TempDir(), "victim-wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-victim", victim)
	require.NoError(t, os.Remove(filepath.Join(repoRoot, ".git", "worktrees", "victim-wt", "gitdir")))
	listing := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.NotContains(t, listing, "worktree "+victim,
		"sanity: git silently omitted the registration whose admin gitdir is missing")

	// The healthy sibling whose removal pass ran the repo-wide prune.
	sibling := filepath.Join(t.TempDir(), "sibling-wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-sibling", sibling)

	gitLog := recordingGitOnPath(t)

	removed, err := RemoveWorktreeDir(repoRoot, sibling)

	// THE assertion: the victim's registration survived the sibling's removal
	// pass — the old unconditional prune deleted it, leaving the live checkout
	// orphaned invisibly (#8142 C1).
	assert.DirExists(t, filepath.Join(repoRoot, ".git", "worktrees", "victim-wt"),
		"the silently-omitted registration's admin leaf must survive the sibling's removal pass")
	if out, readErr := os.ReadFile(gitLog); readErr == nil {
		assert.NotContains(t, string(out), "worktree prune",
			"no repo-wide prune may run while a registration is silently omitted")
	}
	// The sibling's checkout WAS removed (git worktree remove succeeded), but
	// the listing is incomplete so the post-remove verification cannot prove the
	// sibling deregistered — it fail-closes and the reset retains the sibling's
	// record rather than reporting a false success built on the victim's
	// destroyed registration.
	assert.True(t, removed, "the healthy sibling's checkout was removed")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the sibling's post-remove verification must fail closed while the listing is incomplete — "+
			"a false 'settled' would be built on the victim's destroyed registration")
}
