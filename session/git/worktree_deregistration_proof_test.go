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

// These tests pin the deregistration proof on the kill path and the factory
// reset (#8003, the round-2 review of #7992). A `git worktree list` miss may
// authorize os.RemoveAll only when the worktree's deregistration is PROVEN:
//
//   - only a positively identified metadata root can yield absence — a failure
//     to locate or inspect the origin's metadata is unknown, whatever error it
//     wraps (P1);
//   - an entry's absence from `git worktree list` proves nothing unless every
//     admin leaf under the metadata root's worktrees/ is accounted for — git
//     silently omits a registration whose gitdir it cannot read (P1);
//   - `af reset`'s repoRegistersNothing shortcut needs git, or a positively
//     identified root, to say a repo registers nothing (P2);
//   - an unrelated registered worktree sharing the leaf name must not keep the
//     record forever: an occupant whose own .git names an admin leaf under a
//     positively identified root, with that leaf gone, proves deregistration
//     whatever else shares the name; and the reset's post-remove verification,
//     which authorizes no delete, may drop the same-basename rule because
//     `git branch -D` is refused while any worktree holds the branch (P2);
//   - the refusal names the evidence that caused it and the recovery,
//     including `git worktree repair <path>` where it applies (P3).
//
// bareOriginMovedBackWorktreeRepo builds the N6 fixture: a bare origin whose
// worktree was added at B, `git worktree move`d to C, and moved back to B out
// of band — so the registration names C while the live checkout sits at B with
// a .git pointer into leaf B whose backpointer names C.
func bareOriginMovedBackWorktreeRepo(t *testing.T) (bareRoot, worktreePath string) {
	t.Helper()
	base := t.TempDir()
	bareRoot = filepath.Join(base, "origin.git")
	// A bare origin carrying a real commit: `git init --bare` leaves HEAD
	// unborn, so a cloned bare clone is the fixture that also gives the
	// session branch a real ref to check afterwards.
	src := filepath.Join(base, "src")
	runGit(t, base, "init", "-q", "-b", "master", "src")
	runGit(t, src, "commit", "-q", "--allow-empty", "-m", "init")
	runGit(t, base, "clone", "-q", "--bare", "src", "origin.git")

	worktreePath = filepath.Join(base, "B")
	moved := filepath.Join(base, "C")
	runGit(t, bareRoot, "worktree", "add", "-q", "-b", "wt-bare", worktreePath)
	runGit(t, bareRoot, "worktree", "move", worktreePath, moved)
	require.NoError(t, os.Rename(moved, worktreePath))

	// Sanity: the listing names C (prunable), and the occupant at B carries a
	// .git pointer into admin leaf B whose backpointer still names C.
	listing := gitOut(t, realGitPath(t), bareRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, listing, moved,
		"sanity: the registration names the moved spelling C")
	require.NotContains(t, listing, "worktree "+worktreePath,
		"sanity: the recorded path B is a listing miss")
	pointer, err := os.ReadFile(filepath.Join(worktreePath, ".git"))
	require.NoError(t, err, "sanity: the occupant at B carries a .git pointer")
	require.Contains(t, string(pointer), filepath.Join("worktrees", "B"))
	return bareRoot, worktreePath
}

// TestCleanup_UnidentifiableMetadataRootDoesNotDelete is the property-1
// end-to-end regression (N6). With the bare origin's config removed, git still
// works — the deterministic stand-in for a transient EIO/ESTALE — but the
// metadata root can no longer be positively identified: <bare>/.git is absent
// and the bare layout does not verify. resolveRepoMetadataRoot's ENOENT used
// to land in distinguishListingMiss's IsAbsent branch and read as "genuinely
// deregistered", so Cleanup deleted the live checkout, pruned the registration,
// deleted the branch and reported Settled with a nil error.
func TestCleanup_UnidentifiableMetadataRootDoesNotDelete(t *testing.T) {
	sandboxHome(t)
	bareRoot, worktreePath := bareOriginMovedBackWorktreeRepo(t)

	canary := filepath.Join(worktreePath, "uncommitted-work.txt")
	require.NoError(t, os.WriteFile(canary, []byte("user work that must survive"), 0o644))

	// The origin's metadata can no longer be positively identified.
	require.NoError(t, os.Remove(filepath.Join(bareRoot, "config")))

	gw, err := NewGitWorktreeFromStorage(bareRoot, worktreePath, "sess", "wt-bare", "abc123", false, true)
	require.NoError(t, err)

	state, cleanupErr := gw.Cleanup()

	// THE assertions: an unidentifiable origin is unknown, never absence — the
	// live checkout, the registration and the branch must all survive.
	if _, statErr := os.Stat(worktreePath); statErr != nil {
		t.Fatalf("Cleanup() deleted a live checkout because the origin's metadata root could not "+
			"be positively identified: %v\nA failure to inspect the origin's metadata is unknown, "+
			"whatever error it wraps — it is never proof of deregistration.", statErr)
	}
	assert.NotEqual(t, CleanupSettled, state,
		"a run that could not identify the metadata root must latch unknown so the record is retained")
	require.Error(t, cleanupErr,
		"a cleanup that could not prove deregistration must surface an error")
	assert.False(t, gw.CleanupProvedClear(),
		"an unknown answer must leave CleanupProvedClear() false — the #7970 retry trusts it")
	assert.FileExists(t, canary, "the uncommitted user work must survive")
	leaf := filepath.Join(bareRoot, "worktrees", "B")
	assert.DirExists(t, leaf, "the registration leaf must survive")
	branches := gitOut(t, realGitPath(t), bareRoot, "branch", "--list", "wt-bare")
	assert.NotEmpty(t, strings.TrimSpace(branches),
		"the session's branch must survive so its unique commits stay reachable")
}

// TestCleanup_BareOriginRetargetStillRefused is the control for the property-1
// fix: with config present the same fixture is refused through the existing
// identity-mismatch arbitration (the leaf's backpointer names C, not B). It
// proves the new refusal above is not an unconditional block on bare origins.
func TestCleanup_BareOriginRetargetStillRefused(t *testing.T) {
	sandboxHome(t)
	bareRoot, worktreePath := bareOriginMovedBackWorktreeRepo(t)

	gw, err := NewGitWorktreeFromStorage(bareRoot, worktreePath, "sess", "wt-bare", "abc123", false, true)
	require.NoError(t, err)

	state, cleanupErr := gw.Cleanup()

	assert.NotEqual(t, CleanupSettled, state,
		"the retarget must keep refusing through the identity-mismatch arbitration")
	require.Error(t, cleanupErr)
	assert.DirExists(t, worktreePath, "the live checkout must survive")
	assert.DirExists(t, filepath.Join(bareRoot, "worktrees", "B"),
		"the registration leaf must survive")
}

// TestDistinguishListingMiss_UnidentifiableMetadataRootIsUnknown is the
// probe-level property-1 regression: with the metadata root unidentifiable,
// the miss arbitration must return an error (unknown), not nil (proven
// deregistration). Before the fix it returned nil via the IsAbsent branch.
func TestDistinguishListingMiss_UnidentifiableMetadataRootIsUnknown(t *testing.T) {
	sandboxHome(t)
	bareRoot, worktreePath := bareOriginMovedBackWorktreeRepo(t)
	require.NoError(t, os.Remove(filepath.Join(bareRoot, "config")))

	porcelain := gitOut(t, realGitPath(t), bareRoot, "worktree", "list", "--porcelain", "-z")

	missErr := distinguishListingMiss(porcelain, worktreePath, bareRoot, true)
	require.Error(t, missErr,
		"a metadata root that cannot be positively identified must be unknown, not a proven miss")
}

// TestCleanup_UnreadableAdminLeafDoesNotDelete is the property-2 end-to-end
// regression (N7): git silently omits a registration whose admin gitdir it
// cannot read. With the ancestor retargeted onto an unrelated .git-less
// directory and .git/worktrees/wt/gitdir made unreadable, the listing carries
// no trace of the registration — but the leaf is still there. The miss used to
// read as proven deregistration, deleting the unrelated occupant's files,
// pruning the registration, deleting the branch and orphaning the live
// checkout at the moved location.
func TestCleanup_UnreadableAdminLeafDoesNotDelete(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, canary := retargetedToUnregisteredOccupantRepo(t)

	// Make the registration's admin gitdir unreadable: git silently omits the
	// entry from `worktree list` (verified, git 2.43).
	gitdir := filepath.Join(repoRoot, ".git", "worktrees", "wt", "gitdir")
	require.NoError(t, os.Chmod(gitdir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(gitdir, 0o644) })
	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	// The frozen registration spelled a/wt — git silently omitted it.
	frozen := filepath.Join(filepath.Dir(filepath.Dir(worktreePath)), "a", "wt")
	require.NotContains(t, porcelain, frozen,
		"sanity: git silently omitted the unreadable registration")

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "sess", "af-unreg", "abc123", false, true)
	require.NoError(t, err)

	state, cleanupErr := gw.Cleanup()

	// THE assertions: a listing that cannot account for every admin leaf proves
	// nothing — the unrelated occupant, the leaf and the branch must survive.
	if _, statErr := os.Stat(filepath.Dir(canary)); statErr != nil {
		t.Fatalf("Cleanup() deleted the unrelated occupant because git's listing silently dropped "+
			"a registration whose admin gitdir could not be read: %v\nAn entry's absence from "+
			"`git worktree list` proves nothing unless every admin leaf is accounted for.", statErr)
	}
	assert.NotEqual(t, CleanupSettled, state,
		"an incomplete listing must latch unknown, not settle")
	require.Error(t, cleanupErr)
	assert.False(t, gw.CleanupProvedClear(),
		"an unknown answer must leave CleanupProvedClear() false")
	assert.FileExists(t, canary, "the unrelated occupant's files must survive")
	assert.DirExists(t, filepath.Join(repoRoot, ".git", "worktrees", "wt"),
		"the registration leaf must survive — prune may not drop what the listing omitted")
	branches := gitOut(t, realGitPath(t), repoRoot, "branch", "--list", "af-unreg")
	assert.NotEmpty(t, strings.TrimSpace(branches),
		"the branch must survive — git cannot see the registration holding it")
}

// TestDistinguishListingMiss_UnaccountedAdminLeafIsUnknown is the probe-level
// property-2 regression: a listing that omits a still-present admin leaf must
// not yield a proven miss.
func TestDistinguishListingMiss_UnaccountedAdminLeafIsUnknown(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := retargetedToUnregisteredOccupantRepo(t)

	gitdir := filepath.Join(repoRoot, ".git", "worktrees", "wt", "gitdir")
	require.NoError(t, os.Chmod(gitdir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(gitdir, 0o644) })

	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")

	missErr := distinguishListingMiss(porcelain, worktreePath, repoRoot, true)
	require.Error(t, missErr,
		"a listing that omits an admin leaf it cannot account for is incomplete — the miss is unknown, not proven")
}

// TestRemoveWorktreeDir_BareOriginUsesGitPath is the property-3 regression:
// `af reset` never probed a bare origin — repoRegistersNothing read the absent
// <bare>/.git as "registers nothing" and removed the path unconditionally,
// leaving the registration leaf (and the listing entry, and the branch) behind.
// A bare origin must go through the ordinary git-driven removal instead.
func TestRemoveWorktreeDir_BareOriginUsesGitPath(t *testing.T) {
	sandboxHome(t)
	base := t.TempDir()
	bareRoot := filepath.Join(base, "origin.git")
	runGit(t, base, "init", "--bare", "-q", "origin.git")

	worktreePath := filepath.Join(base, "wt")
	runGit(t, bareRoot, "worktree", "add", "-q", "-b", "wt-bare", worktreePath)

	removed, err := RemoveWorktreeDir(bareRoot, worktreePath)

	require.NoError(t, err)
	assert.True(t, removed)
	assert.NoDirExists(t, worktreePath)
	// THE pin: the removal went through git, so the registration is gone too —
	// the unconditional shortcut used to delete the directory and leave the
	// leaf behind, where `git worktree list` kept naming it.
	assert.NoDirExists(t, filepath.Join(bareRoot, "worktrees", filepath.Base(worktreePath)),
		"the admin leaf must be pruned — the unconditional delete skipped it entirely")
	listing := gitOut(t, realGitPath(t), bareRoot, "worktree", "list", "--porcelain", "-z")
	assert.NotContains(t, listing, worktreePath,
		"the registration must be gone, or the branch delete that follows is blocked")
}

// TestRemoveWorktreeDir_BareOriginRetainsLiveOccupant is the property-3 danger
// pin: the round-2 reviewer measured an unrelated retarget occupant being
// deleted by the unconditional shortcut. On a bare origin the occupant at B is
// the LIVE checkout of the registration that names C — repoRegistersNothing
// used to remove it unconditionally. Now the ordinary arbitration binds the
// occupant to the leaf and refuses on the backpointer mismatch.
func TestRemoveWorktreeDir_BareOriginRetainsLiveOccupant(t *testing.T) {
	sandboxHome(t)
	bareRoot, worktreePath := bareOriginMovedBackWorktreeRepo(t)

	canary := filepath.Join(worktreePath, "uncommitted-work.txt")
	require.NoError(t, os.WriteFile(canary, []byte("user work that must survive"), 0o644))

	_, err := RemoveWorktreeDir(bareRoot, worktreePath)

	require.Error(t, err,
		"the occupant is the live checkout of a registration naming a different path — removal must be refused")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the failure must be classifiable so reset PRESERVES the session record")
	assert.FileExists(t, canary,
		"the live checkout must survive — 'registers nothing' needs git to say so")
	assert.DirExists(t, filepath.Join(bareRoot, "worktrees", "B"),
		"the registration leaf must survive")
}

// TestCleanup_SameBasenameSiblingDoesNotBlockProvenDeregistration is the
// property-4 kill-path regression: an unrelated registered worktree with the
// same leaf name in another directory must not keep the record forever. The
// occupant's own .git names its admin leaf under the positively identified
// metadata root; with that leaf gone (the #802 partial-remove state),
// deregistration is proven whatever else shares the name — so the kill settles
// instead of reporting Unknown on every retry.
func TestCleanup_SameBasenameSiblingDoesNotBlockProvenDeregistration(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "initial")

	base := t.TempDir()
	// Our target and an UNRELATED registered worktree share the leaf name "fix"
	// in different parents. git dedupes the admin leaves as fix and fix1.
	worktreePath := filepath.Join(base, "one", "fix")
	sibling := filepath.Join(base, "two", "fix")
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-one", worktreePath)
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-two", sibling)

	// The #802 partial-remove state: our admin leaf is gone, the directory —
	// including the .git pointer that names the gone leaf — survives.
	leaf := filepath.Join(repoRoot, ".git", "worktrees", "fix")
	require.NoError(t, os.RemoveAll(leaf))

	// Sanity: the listing names only the sibling (basename fix) now.
	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, porcelain, sibling)
	require.NotContains(t, porcelain, worktreePath)

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "sess", "af-one", "abc123", false, true)
	require.NoError(t, err)

	state, cleanupErr := gw.Cleanup()

	// THE assertion: deregistration is proven by the gone leaf, so the kill
	// settles — the unrelated same-basename entry may not hold the record.
	require.NoError(t, cleanupErr,
		"an occupant whose .git names a gone admin leaf is proven deregistered; "+
			"an unrelated same-basename worktree must not keep the record forever")
	assert.Equal(t, CleanupSettled, state)
	assert.NoDirExists(t, worktreePath, "the deregistered directory must be removed")

	// The sibling is untouched: still registered, on disk, on its own branch.
	assert.DirExists(t, sibling, "the unrelated sibling must survive")
	porcelain = gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	assert.Contains(t, porcelain, sibling, "the sibling's registration must survive")
	branches := gitOut(t, realGitPath(t), repoRoot, "branch", "--list", "af-two")
	assert.NotEmpty(t, strings.TrimSpace(branches), "the sibling's branch must survive")
}

// TestRemoveWorktreeDir_SameBasenameSiblingDoesNotBlockVerify is the
// property-4 reset-path regression: the post-remove verification authorizes no
// delete, so it may drop the same-basename rule — `git branch -D` is refused
// while any worktree holds the branch, which backstops a wrongly settled
// record. After git removes our worktree, the listing's unrelated same-basename
// entry used to make every retry report ErrWorktreeStillRegistered forever.
func TestRemoveWorktreeDir_SameBasenameSiblingDoesNotBlockVerify(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "initial")

	base := t.TempDir()
	worktreePath := filepath.Join(base, "one", "fix")
	sibling := filepath.Join(base, "two", "fix")
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-one", worktreePath)
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-two", sibling)

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	// THE assertion: git removed our worktree and deregistered it; the
	// unrelated same-basename entry must not fabricate "still registered".
	require.NoError(t, err,
		"the post-remove verification authorizes no delete, so an unrelated same-basename "+
			"entry must not keep the record — git refused branch -D while any worktree holds it")
	assert.True(t, removed)
	assert.NoDirExists(t, worktreePath)
	assert.DirExists(t, sibling, "the unrelated sibling must survive")
	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	assert.Contains(t, porcelain, sibling, "the sibling's registration must survive")
}

// TestRemoveWorktreeDir_SameBasenameSiblingDoesNotBlockDeregisteredDir pins
// the same proof on the reset's delete-authorizing probe: the #802 partial
// state (leaf gone, directory with .git survives) must remove through the
// occupant's own pointer even while a same-basename sibling stays registered.
func TestRemoveWorktreeDir_SameBasenameSiblingDoesNotBlockDeregisteredDir(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "initial")

	base := t.TempDir()
	worktreePath := filepath.Join(base, "one", "fix")
	sibling := filepath.Join(base, "two", "fix")
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-one", worktreePath)
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-two", sibling)

	require.NoError(t, os.RemoveAll(filepath.Join(repoRoot, ".git", "worktrees", "fix")))

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	require.NoError(t, err,
		"the occupant's .git names the gone admin leaf — deregistration is proven "+
			"whatever else shares the leaf name")
	assert.True(t, removed)
	assert.NoDirExists(t, worktreePath)
	assert.DirExists(t, sibling, "the unrelated sibling must survive")
}

// TestWorktreeListed_UnresolvableUnrelatedEntrySkipped pins the #7992
// unrelated-entry guard: an entry whose basename differs from the target's
// cannot denote the target, so it is skipped WITHOUT resolving — a locked,
// prunable entry under a dangling symlink must not surface its resolution
// error before the target is proven absent (M4 stayed green on #7992).
func TestWorktreeListed_UnresolvableUnrelatedEntrySkipped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	base := t.TempDir()
	// A dangling-symlink ancestor: resolving any path under it fails with
	// ErrUnresolvedComponent (#7295).
	require.NoError(t, os.Symlink(filepath.Join(base, "nowhere"), filepath.Join(base, "dangling")))

	target := filepath.Join(base, "real", "wt")
	require.NoError(t, os.MkdirAll(target, 0o755))
	// A complete listing carrying an unrelated entry under the dangling
	// ancestor — a different leaf name, so it cannot denote the target.
	porcelain := "worktree " + filepath.Join(base, "dangling", "unrelated") + "\x00" +
		"HEAD 0000000000000000000000000000000000000000\x00\x00"

	listed, err := worktreeListed(porcelain, target)
	require.NoError(t, err,
		"an unrelated entry that cannot resolve must be skipped on its leaf name, "+
			"not resolved into a probe error that retains the record forever")
	assert.False(t, listed)
}

// TestWorktreeListed_DanglingLeafSkipsUnresolvableEntry pins the
// listTargetViaDanglingLeaf guard: while comparing a dangling leaf symlink's
// target against the listing, an entry that fails to resolve is skipped so the
// scan can still match a surviving registration (M6 stayed green on #7992).
func TestWorktreeListed_DanglingLeafSkipsUnresolvableEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	base := t.TempDir()
	// The recorded worktree path is a dangling leaf symlink: `git worktree
	// remove -f` followed it and left it pointing at the gone checkout.
	realWt := filepath.Join(base, "realWt")
	require.NoError(t, os.MkdirAll(realWt, 0o755))
	worktreePath := filepath.Join(base, "ln")
	require.NoError(t, os.Symlink(realWt, worktreePath))
	require.NoError(t, os.Remove(realWt))
	// A dangling ancestor for the unrelated entry.
	require.NoError(t, os.Symlink(filepath.Join(base, "nowhere"), filepath.Join(base, "dangling")))

	// The listing carries an unresolvable unrelated entry FIRST and the
	// surviving frozen registration second: the scan must skip the former and
	// still reach the latter.
	porcelain := "worktree " + filepath.Join(base, "dangling", "unrelated") + "\x00" +
		"HEAD 0000000000000000000000000000000000000000\x00\x00" +
		"worktree " + realWt + "\x00" +
		"HEAD 0000000000000000000000000000000000000000\x00" +
		"branch refs/heads/af-x\x00" +
		"prunable gitdir file points to non-existent location\x00\x00"

	listed, err := worktreeListed(porcelain, worktreePath)
	require.NoError(t, err,
		"an unresolvable entry must be skipped, not surfaced — the surviving registration still answers")
	assert.True(t, listed,
		"the scan must continue past the unresolvable entry and match the frozen registration")
}

// TestDistinguishListingMiss_RefusalNamesEvidenceAndRecovery pins the P3
// message requirement: each refusal names the evidence that caused it and the
// recovery, including `git worktree repair <path>` where it applies. The
// retarget-to-unregistered-occupant refusal must name the colliding listing
// entry (the frozen registration that still shares the leaf name), not just
// "the occupant carries no .git pointer".
func TestDistinguishListingMiss_RefusalNamesEvidenceAndRecovery(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := retargetedToUnregisteredOccupantRepo(t)

	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")

	missErr := distinguishListingMiss(porcelain, worktreePath, repoRoot, true)
	require.Error(t, missErr)
	// The frozen registration still lists under its old spelling — that is the
	// colliding entry the refusal must name.
	frozen := filepath.Join(filepath.Dir(filepath.Dir(worktreePath)), "a", "wt")
	assert.Contains(t, missErr.Error(), filepath.Base(frozen),
		"the refusal must name the colliding listing entry, not just the missing pointer")
	assert.Contains(t, missErr.Error(), "worktree repair",
		"the refusal must name the recovery: git worktree repair re-links a moved registration")
}
