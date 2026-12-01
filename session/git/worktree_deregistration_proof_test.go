package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/pathutil"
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
//   - the reset's post-remove verification, which authorizes no delete, may
//     drop the same-basename rule because `git branch -D` is refused while any
//     worktree holds the branch (P2, option (a)); the delete-authorizing
//     probes keep the rule on BOTH proven-candidate arms — a gone leaf cannot
//     distinguish this worktree's deregistration from a same-repository
//     orphan's stale pointer (N1, found on the #8013 review);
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

// separateGitDirMovedBackWorktreeRepo builds the redirect-layout twin of
// bareOriginMovedBackWorktreeRepo: a `git init --separate-git-dir` origin whose
// worktree was added at B, `git worktree move`d to C, and moved back to B out of
// band — so git lists C (a listing miss for B) while the live checkout sits at B
// with a .git pointer into <meta>/worktrees/B whose backpointer still names C.
// The redirect arm of resolveRepoMetadataRoot is the only entry that can answer
// absence for this layout: <repo>/.git is a "gitdir: <meta>" pointer, and the
// registration leaf lives under <meta>/worktrees — both vanish together when the
// separate-git-dir metadata "volume" is unmounted, the exact race the
// arbitration exists to refuse.
func separateGitDirMovedBackWorktreeRepo(t *testing.T) (repoRoot, metaRoot, worktreePath string) {
	t.Helper()
	base := t.TempDir()
	repoRoot = filepath.Join(base, "repo")
	metaRoot = filepath.Join(base, "meta")
	runGit(t, base, "init", "-q", "-b", "master", "--separate-git-dir", metaRoot, "repo")
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "init")

	worktreePath = filepath.Join(base, "B")
	moved := filepath.Join(base, "C")
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "wt-sep", worktreePath)
	runGit(t, repoRoot, "worktree", "move", worktreePath, moved)
	require.NoError(t, os.Rename(moved, worktreePath))

	// Sanity: the listing names C (prunable), and the occupant at B carries a
	// .git pointer into <meta>/worktrees/B whose backpointer still names C.
	listing := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, listing, moved,
		"sanity: the registration names the moved spelling C")
	require.NotContains(t, listing, "worktree "+worktreePath,
		"sanity: the recorded path B is a listing miss")
	pointer, err := os.ReadFile(filepath.Join(worktreePath, ".git"))
	require.NoError(t, err, "sanity: the occupant at B carries a .git pointer")
	require.Contains(t, string(pointer), filepath.Join("worktrees", "B"))
	return repoRoot, metaRoot, worktreePath
}

// TestDistinguishListingMiss_VanishedSeparateGitDirTargetIsUnknown is the
// redirect-layout twin of TestDistinguishListingMiss_UnidentifiableMetadataRootIsUnknown:
// with the origin's separate-git-dir metadata "volume" vanished between the
// listing (which exited 0, naming C) and the arbitration's stat of the redirect
// target, resolveRepoMetadataRoot used to return the nonexistent target as a
// positively identified root — flipping the absence proof fail-open and
// authorizing os.RemoveAll of the live checkout at B. The redirect arm must
// positively inspect the target like the directory arm, so the miss is unknown,
// not a proven deregistration.
func TestDistinguishListingMiss_VanishedSeparateGitDirTargetIsUnknown(t *testing.T) {
	sandboxHome(t)
	repoRoot, metaRoot, worktreePath := separateGitDirMovedBackWorktreeRepo(t)

	// Capture the listing BEFORE the metadata volume vanishes: it exits 0 and
	// names C, producing the listing miss for B the arbitration must not read
	// as proven deregistration once the target is gone.
	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.NotContains(t, porcelain, "worktree "+worktreePath,
		"sanity: the listing missed the recorded spelling B before the vanish")

	// The separate-git-dir metadata "volume" vanishes — an unmount, a
	// relocation in flight — between the listing and the arbitration's stat.
	canary := filepath.Join(worktreePath, "uncommitted-work.txt")
	require.NoError(t, os.WriteFile(canary, []byte("live checkout work that must survive"), 0o644))
	require.NoError(t, os.Rename(metaRoot, metaRoot+".gone"))

	missErr := distinguishListingMiss(porcelain, worktreePath, repoRoot, true)

	require.Error(t, missErr,
		"a vanished separate-git-dir redirect target must be unknown — only a positively identified root can yield absence, so the miss may not authorize a delete")
	// The refusal must come from the redirect-arm stat the fix added — a
	// target that could not be inspected — not a vacuously-complete listing
	// read against the unverified root (the pre-fix nil verdict).
	assert.Contains(t, missErr.Error(), "could not be positively identified",
		"the failure must classify as an unidentified metadata root so the record is retained")
	assert.Contains(t, missErr.Error(), "redirect target",
		"the refusal must name the uninspected redirect target that failed the identification")
	// THE assertion: the live checkout at B survived — the miss did not
	// authorize os.RemoveAll over the unverified redirect target.
	assert.DirExists(t, worktreePath,
		"the live checkout at B must survive — a miss over a vanished redirect target proved nothing")
	assert.FileExists(t, canary,
		"the uncommitted work at B must survive the unproven miss")
}

// TestDistinguishListingMiss_SeparateGitDirIntactMetadataRefusesViaIdentityMismatch
// is the control for the vanish pin above: with the redirect target intact the
// moved-back fixture's occupant at B is the live checkout of a registration that
// still names C, so the arbitration refuses through the existing identity-mismatch
// rule (not nil). It proves the new stat check does not over-refuse the healthy
// separate-git-dir layout or change the moved-back verdict the kill path relies on.
func TestDistinguishListingMiss_SeparateGitDirIntactMetadataRefusesViaIdentityMismatch(t *testing.T) {
	sandboxHome(t)
	repoRoot, _, worktreePath := separateGitDirMovedBackWorktreeRepo(t)

	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")

	missErr := distinguishListingMiss(porcelain, worktreePath, repoRoot, true)

	require.Error(t, missErr,
		"the moved-back occupant at B is the live checkout of a registration that names C — the miss is not a proven deregistration")
	// distinguishListingMiss wraps the occupant error in a %v message, so the
	// sentinel is read out of the message text rather than errors.Is.
	assert.Contains(t, missErr.Error(), "vouches for this worktree's linkage",
		"with metadata intact the redirect target positively identifies, so the refusal is the backpointer mismatch — the occupant vouches for the worktree")
	assert.NotContains(t, missErr.Error(), "could not be positively identified",
		"the redirect target is positively identified with metadata intact — the refusal is not an unidentified root")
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
	if os.Geteuid() == 0 {
		t.Skip("chmod-based EACCES is bypassed by root; this scenario needs a non-root uid")
	}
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
	if os.Geteuid() == 0 {
		t.Skip("chmod-based EACCES is bypassed by root; this scenario needs a non-root uid")
	}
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

// TestCleanup_SameBasenameSiblingStillRefusesLeafGoneCandidate pins the N1
// boundary on the kill path: an occupant whose .git names a gone admin leaf
// is only a deregistration CANDIDATE — a listed entry sharing the leaf name
// stays disqualifying on a probe that can authorize a delete, because a
// same-repository orphan's stale pointer produces identical evidence while
// the real registration survives in the listing. The kill must refuse and
// keep the directory, the sibling and the record.
func TestCleanup_SameBasenameSiblingStillRefusesLeafGoneCandidate(t *testing.T) {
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

	// The leaf-gone state: our admin leaf is gone, the directory — including
	// the .git pointer that names the gone leaf — survives.
	leaf := filepath.Join(repoRoot, ".git", "worktrees", "fix")
	require.NoError(t, os.RemoveAll(leaf))

	// Sanity: the listing names only the sibling (basename fix) now.
	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, porcelain, sibling)
	require.NotContains(t, porcelain, worktreePath)

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "sess", "af-one", "abc123", false, true)
	require.NoError(t, err)

	state, cleanupErr := gw.Cleanup()

	// THE assertion: a listed same-basename entry keeps the leaf-gone miss
	// unprovable — the run stays unknown and deletes nothing.
	assert.NotEqual(t, CleanupSettled, state,
		"a gone leaf cannot override a listed same-basename entry — "+
			"a same-repository orphan's stale pointer looks identical (N1)")
	require.Error(t, cleanupErr,
		"a cleanup that could not prove deregistration must surface an error")
	assert.False(t, gw.CleanupProvedClear(),
		"an unknown answer must leave CleanupProvedClear() false")
	assert.DirExists(t, worktreePath, "the directory must survive the unproven miss")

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

// TestRemoveWorktreeDir_SameBasenameSiblingStillRefusesLeafGoneCandidate pins
// the same N1 boundary on the reset's delete-authorizing probe: the leaf-gone
// state (admin leaf gone, directory with .git survives) must NOT remove while
// a same-basename sibling stays registered — the occupant's stale pointer
// cannot be distinguished from a same-repository orphan's.
func TestRemoveWorktreeDir_SameBasenameSiblingStillRefusesLeafGoneCandidate(t *testing.T) {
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

	assert.False(t, removed,
		"a listed same-basename entry keeps the leaf-gone miss unprovable — nothing may be deleted")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the failure must be classifiable so reset PRESERVES the session record")
	assert.DirExists(t, worktreePath, "the directory must survive the unproven miss")
	assert.DirExists(t, sibling, "the unrelated sibling must survive")
}

// sameRepoOrphanRetargetRepo builds the N1 fixture from the #8013 round-3
// review: the retargeted occupant is a same-repository ORPHAN with the same
// leaf name. Its own .git names an admin leaf that is gone — evidence
// indistinguishable from THIS worktree's deregistration on the leaf-gone arm,
// while the listing still carries the session's own frozen registration under
// that leaf name. A gone leaf may not override a listed same-basename entry
// on any probe that can authorize a delete.
//
// Steps (the reviewer's setup): ln -> a, `worktree add -b af-sess ln/wt`
// (git freezes <base>/a/wt under leaf "wt"); `worktree add -b old b/wt` (git
// dedupes the admin leaf to "wt1") with uncommitted work; the leaf wt1 is
// removed out of band (what the reviewer's move-away / `worktree prune` /
// move-back sequence produces); then ln -> b, so the stored spelling ln/wt
// resolves to the orphan b/wt.
func sameRepoOrphanRetargetRepo(t *testing.T) (repoRoot, worktreePath, canary string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	base := t.TempDir()
	repoRoot = filepath.Join(base, "repo")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	runGit(t, repoRoot, "init", "-q", "-b", "master", ".")
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "initial")

	require.NoError(t, os.MkdirAll(filepath.Join(base, "a"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "b"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(base, "a"), filepath.Join(base, "ln")))

	worktreePath = filepath.Join(base, "ln", "wt")
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-sess", worktreePath)

	orphan := filepath.Join(base, "b", "wt")
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "old", orphan)
	canary = filepath.Join(orphan, "uncommitted-work.txt")
	require.NoError(t, os.WriteFile(canary, []byte("the orphan's uncommitted work"), 0o644))
	orphanLeaf := filepath.Join(repoRoot, ".git", "worktrees", "wt1")
	require.DirExists(t, orphanLeaf, "sanity: git deduped the orphan's admin leaf to wt1")
	require.NoError(t, os.RemoveAll(orphanLeaf))

	require.NoError(t, os.Remove(filepath.Join(base, "ln")))
	require.NoError(t, os.Symlink(filepath.Join(base, "b"), filepath.Join(base, "ln")))

	// Sanity: the listing names only the session's own frozen a/wt
	// registration; the orphan is unlisted but still carries a .git pointer
	// into the gone leaf wt1.
	listing := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, listing, filepath.Join(base, "a", "wt"),
		"sanity: the session's own registration is still listed under its frozen spelling")
	require.NotContains(t, listing, filepath.Join(base, "b", "wt"),
		"sanity: the orphan is not listed — its admin leaf is gone")
	pointer, err := os.ReadFile(filepath.Join(orphan, ".git"))
	require.NoError(t, err, "sanity: the orphan still carries its .git pointer")
	require.Contains(t, string(pointer), filepath.Join("worktrees", "wt1"),
		"sanity: the orphan's .git names the gone admin leaf wt1")
	return repoRoot, worktreePath, canary
}

// TestSameRepoOrphanSameLeafRefusesDelete is the N1 regression (the #8013
// round-3 review's new P1): a gone admin leaf the occupant's .git names is
// not proof of THIS worktree's deregistration when a same-basename entry is
// still listed — a same-repository orphan's stale pointer produces exactly
// that evidence while the session's own registration survives at a/wt. The
// kill path and the reset must both refuse, keep the orphan's uncommitted
// work, and keep the session's registration, leaf and branch — what master
// did via the unconditional same-basename rule.
func TestSameRepoOrphanSameLeafRefusesDelete(t *testing.T) {
	t.Run("cleanup refuses", func(t *testing.T) {
		sandboxHome(t)
		repoRoot, worktreePath, canary := sameRepoOrphanRetargetRepo(t)

		gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "sess", "af-sess", "abc123", false, true)
		require.NoError(t, err)

		state, cleanupErr := gw.Cleanup()

		if _, statErr := os.Stat(filepath.Dir(canary)); statErr != nil {
			t.Fatalf("Cleanup() deleted the same-repository orphan at %s because a gone admin leaf was "+
				"read as THIS worktree's deregistration over a listed same-basename entry: %v\nA gone leaf "+
				"proves deregistration only when no listed registration shares the leaf name — the orphan's "+
				"stale .git pointer produces identical evidence.", filepath.Dir(canary), statErr)
		}
		assert.NotEqual(t, CleanupSettled, state,
			"a listed same-basename entry must keep the leaf-gone miss unprovable — the run stays unknown")
		require.Error(t, cleanupErr,
			"a cleanup that could not prove deregistration must surface an error")
		assert.False(t, gw.CleanupProvedClear(),
			"an unknown answer must leave CleanupProvedClear() false — the #7970 retry trusts it")
		assert.FileExists(t, canary, "the orphan's uncommitted work must survive")
		assert.DirExists(t, filepath.Join(repoRoot, ".git", "worktrees", "wt"),
			"the session's own registration leaf must survive")
		branches := gitOut(t, realGitPath(t), repoRoot, "branch", "--list", "af-sess")
		assert.NotEmpty(t, strings.TrimSpace(branches),
			"the session's branch must survive — the listing shows a/wt still holds it")
	})

	t.Run("reset refuses", func(t *testing.T) {
		sandboxHome(t)
		repoRoot, worktreePath, canary := sameRepoOrphanRetargetRepo(t)

		removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

		assert.False(t, removed,
			"the reset must not delete the same-repository orphan over a listed same-basename entry")
		require.ErrorIs(t, err, ErrWorktreeStillRegistered,
			"the failure must be classifiable so reset PRESERVES the session record")
		assert.FileExists(t, canary, "the orphan's uncommitted work must survive")
		assert.DirExists(t, filepath.Join(repoRoot, ".git", "worktrees", "wt"),
			"the session's own registration leaf must survive")
	})
}

// bareLinkedWorktreeRootRepo builds the N2 fixture from the #8013 review: the
// session's recorded root is a bare repository's LINKED WORKTREE — what
// config/repo.go's repo discovery stores as the root. Its `.git` is a gitfile
// into <bare>/worktrees/main, a per-worktree admin dir that is never a
// positively identified metadata root: the root must be the common dir,
// followed through commondir. Without the follow, the completeness check
// enumerated <bare>/worktrees/main/worktrees — which does not exist — and
// read the listing as trivially complete.
//
// Steps: clone --bare a committed src; `worktree add main` (the linked
// worktree that becomes the recorded root); ln -> a and `worktree add -b
// af-sess ln/wt` through main, so the session registration lands in the
// bare's SHARED admin dir as leaf "wt" (frozen spelling <base>/a/wt); plant
// a .git-less occupant at b/wt with a canary and retarget ln -> b; then
// `chmod 000 <bare>/worktrees/wt/gitdir` — the N7 silent-drop — so the
// listing from main carries no trace of the still-present leaf.
func bareLinkedWorktreeRootRepo(t *testing.T) (root, worktreePath, canary string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("chmod-based EACCES is bypassed by root; this scenario needs a non-root uid")
	}
	base := t.TempDir()
	src := filepath.Join(base, "src")
	runGit(t, base, "init", "-q", "-b", "master", "src")
	runGit(t, src, "commit", "-q", "--allow-empty", "-m", "init")
	bareRoot := filepath.Join(base, "origin.git")
	runGit(t, base, "clone", "-q", "--bare", "src", "origin.git")

	// The recorded root is the bare repository's own linked worktree — a
	// gitfile, not a common dir.
	root = filepath.Join(base, "main")
	runGit(t, bareRoot, "worktree", "add", "-q", root, "master")
	gitfile, err := os.ReadFile(filepath.Join(root, ".git"))
	require.NoError(t, err, "sanity: the linked-worktree root carries a gitfile")
	require.Contains(t, string(gitfile), filepath.Join("worktrees", "main"),
		"sanity: the gitfile names the per-worktree admin dir")

	require.NoError(t, os.MkdirAll(filepath.Join(base, "a"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "b"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(base, "a"), filepath.Join(base, "ln")))

	worktreePath = filepath.Join(base, "ln", "wt")
	runGit(t, root, "worktree", "add", "-q", "-b", "af-sess", worktreePath)

	occupant := filepath.Join(base, "b", "wt")
	require.NoError(t, os.MkdirAll(occupant, 0o755))
	canary = filepath.Join(occupant, "uncommitted-work.txt")
	require.NoError(t, os.WriteFile(canary, []byte("must survive — not a worktree"), 0o644))
	require.NoError(t, os.Remove(filepath.Join(base, "ln")))
	require.NoError(t, os.Symlink(filepath.Join(base, "b"), filepath.Join(base, "ln")))

	gitdir := filepath.Join(bareRoot, "worktrees", "wt", "gitdir")
	require.NoError(t, os.Chmod(gitdir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(gitdir, 0o644) })

	porcelain := gitOut(t, realGitPath(t), root, "worktree", "list", "--porcelain", "-z")
	require.NotContains(t, porcelain, filepath.Join(base, "a", "wt"),
		"sanity: git silently omitted the unreadable registration")
	require.DirExists(t, filepath.Join(bareRoot, "worktrees", "wt"),
		"sanity: the admin leaf is still present under the common dir")
	return root, worktreePath, canary
}

// TestBareLinkedWorktreeRootRefusesUnreadableLeaf is the N2 regression (the
// #8013 review's carried P1): when the recorded root is a bare repository's
// linked worktree, the completeness check must run against the COMMON dir —
// the metadata root followed through commondir — not the per-worktree admin
// dir, whose absent worktrees/ read as trivially complete and let the kill
// and the reset delete over a silently dropped live registration.
func TestBareLinkedWorktreeRootRefusesUnreadableLeaf(t *testing.T) {
	t.Run("cleanup refuses", func(t *testing.T) {
		sandboxHome(t)
		root, worktreePath, canary := bareLinkedWorktreeRootRepo(t)

		gw, err := NewGitWorktreeFromStorage(root, worktreePath, "sess", "af-sess", "abc123", false, true)
		require.NoError(t, err)

		state, cleanupErr := gw.Cleanup()

		if _, statErr := os.Stat(filepath.Dir(canary)); statErr != nil {
			t.Fatalf("Cleanup() deleted the unrelated occupant at %s because the metadata root was read "+
				"as the linked worktree's own admin dir, whose worktrees/ does not exist: %v\nA per-worktree "+
				"admin dir is never a positively identified root — the root is the common dir, followed "+
				"through commondir.", filepath.Dir(canary), statErr)
		}
		assert.NotEqual(t, CleanupSettled, state,
			"an unaccountable admin leaf under the common dir must keep the miss unprovable")
		require.Error(t, cleanupErr)
		assert.False(t, gw.CleanupProvedClear(),
			"an unknown answer must leave CleanupProvedClear() false")
		assert.FileExists(t, canary, "the unrelated occupant's files must survive")
		assert.DirExists(t, filepath.Join(root, "..", "origin.git", "worktrees", "wt"),
			"the registration leaf under the common dir must survive")
	})

	t.Run("reset refuses", func(t *testing.T) {
		sandboxHome(t)
		root, worktreePath, canary := bareLinkedWorktreeRootRepo(t)

		removed, err := RemoveWorktreeDir(root, worktreePath)

		assert.False(t, removed,
			"the reset must not delete over a silently dropped registration")
		require.Error(t, err,
			"an unprovable miss must surface, not a settled removal")
		assert.FileExists(t, canary, "the unrelated occupant's files must survive")
		assert.DirExists(t, filepath.Join(root, "..", "origin.git", "worktrees", "wt"),
			"the registration leaf under the common dir must survive")
	})
}

// TestDistinguishListingMiss_LinkedWorktreeRootFollowsCommondir is the
// probe-level N2 pin: the metadata root for a bare repository's linked
// worktree must be its common dir, so the silently dropped leaf under it is
// unaccountable — the miss is unknown, not proven.
func TestDistinguishListingMiss_LinkedWorktreeRootFollowsCommondir(t *testing.T) {
	sandboxHome(t)
	root, worktreePath, _ := bareLinkedWorktreeRootRepo(t)

	porcelain := gitOut(t, realGitPath(t), root, "worktree", "list", "--porcelain", "-z")

	missErr := distinguishListingMiss(porcelain, worktreePath, root, true)
	require.Error(t, missErr,
		"a linked worktree's admin dir is not a metadata root — the common dir's "+
			"silently dropped leaf makes the listing incomplete")
}

// TestRemoveWorktreeDir_BareOriginUnreadableHeadRefuses is the N3 reset
// regression, split so each arm is tested alone: `chmod 000 HEAD` on a bare
// origin (the reviewer's EIO stand-in) makes even the pinned `rev-parse`
// answer "not a git repository" — but the HEAD file is still THERE. With
// objects/, refs/ and worktrees/ stripped, only the HEAD member check can
// refuse. (The live-leaf half is TestRemoveWorktreeDir_BareOriginLiveLeafAloneRefuses.)
func TestRemoveWorktreeDir_BareOriginUnreadableHeadRefuses(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod-based EACCES is bypassed by root; this scenario needs a non-root uid")
	}
	sandboxHome(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	runGit(t, base, "init", "-q", "-b", "master", "src")
	runGit(t, src, "commit", "-q", "--allow-empty", "-m", "init")
	bareRoot := filepath.Join(base, "origin.git")
	runGit(t, base, "clone", "-q", "--bare", "src", "origin.git")

	worktreePath := filepath.Join(base, "wt")
	require.NoError(t, os.MkdirAll(worktreePath, 0o755))
	canary := filepath.Join(worktreePath, "uncommitted-work.txt")
	require.NoError(t, os.WriteFile(canary, []byte("live checkout work"), 0o644))

	// Strip every other metadata member: only the HEAD check can refuse now.
	for _, member := range []string{"objects", "refs", "worktrees"} {
		require.NoError(t, os.RemoveAll(filepath.Join(bareRoot, member)))
	}
	head := filepath.Join(bareRoot, "HEAD")
	require.NoError(t, os.Chmod(head, 0o000))
	t.Cleanup(func() { _ = os.Chmod(head, 0o644) })

	removed, err := RemoveWorktreeDir(bareRoot, worktreePath)

	assert.False(t, removed,
		"git's 'not a git repository' means 'registers nothing' only when no "+
			"registration metadata remains — HEAD is unreadable, not absent")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the failure must be classifiable so reset PRESERVES the session record")
	assert.FileExists(t, canary, "the live checkout must survive")
	assert.FileExists(t, head, "the surviving HEAD must itself survive")
}

// TestRemoveWorktreeDir_DanglingDotGitSymlinkRefuses is the second N3 reset
// regression: a non-bare root whose `.git` is a symlink to a missing target
// (an unmounted volume) reads as an absent `.git` under Stat — but the
// dangling link still occupies the name and its target may hold live
// registration metadata. "Registers nothing" must not be claimed.
func TestRemoveWorktreeDir_DanglingDotGitSymlinkRefuses(t *testing.T) {
	sandboxHome(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	base := t.TempDir()
	repoRoot := filepath.Join(base, "root")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	require.NoError(t, os.Symlink(filepath.Join(base, "unmounted"), filepath.Join(repoRoot, ".git")))

	worktreePath := filepath.Join(base, "wt")
	require.NoError(t, os.MkdirAll(worktreePath, 0o755))
	canary := filepath.Join(worktreePath, "uncommitted-work.txt")
	require.NoError(t, os.WriteFile(canary, []byte("live checkout work"), 0o644))

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.False(t, removed,
		"a dangling .git link is registration metadata that cannot be inspected — "+
			"the unconditional shortcut must not run")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the failure must be classifiable so reset PRESERVES the session record")
	assert.FileExists(t, canary, "the recorded path must survive")
}

// TestDistinguishListingMiss_VanishedDotGitUnderParentRepoIsUnknown is the N4
// pin for the M1b arm: a determinate "not bare" answer is not a metadata
// root. The session's repo root lost its .git and sits inside a parent
// repository — the layout the #8003 body describes, where an unpinned git
// call answers about the parent. The occupant carries no pointer, so the
// completeness arm is the only proof left — and a root that cannot be
// positively identified is unknown, whatever bareMetadataLayout's determinate
// "not bare" says.
func TestDistinguishListingMiss_VanishedDotGitUnderParentRepoIsUnknown(t *testing.T) {
	sandboxHome(t)
	base := t.TempDir()
	parent := filepath.Join(base, "parent")
	require.NoError(t, os.MkdirAll(parent, 0o755))
	runGit(t, parent, "init", "-q", "-b", "master", ".")
	runGit(t, parent, "commit", "-q", "--allow-empty", "-m", "initial")

	// The session's repo root: .git vanished, inside the parent repo.
	repoRoot := filepath.Join(parent, "sessionrepo")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	// The occupant carries no .git pointer.
	worktreePath := filepath.Join(parent, "occupant")
	require.NoError(t, os.MkdirAll(worktreePath, 0o755))

	// The listing the unpinned flow would have produced: the parent's own.
	porcelain := gitOut(t, realGitPath(t), parent, "worktree", "list", "--porcelain", "-z")

	missErr := distinguishListingMiss(porcelain, worktreePath, repoRoot, true)
	require.Error(t, missErr,
		"a root that cannot be positively identified is unknown — a determinate "+
			"not-bare answer does not make the plain directory a metadata root")
}

// TestDistinguishListingMiss_UnreadableWorktreesDirIsUnknown is the N4 pin
// for the M2e arm: an unreadable worktrees/ under the identified root is not
// an empty one. A retargeted occupant with no pointer and no same-basename
// listing entry can only be refused by the completeness arm — and an
// admin directory that cannot be read cannot be proven complete.
func TestDistinguishListingMiss_UnreadableWorktreesDirIsUnknown(t *testing.T) {
	sandboxHome(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("chmod-based EACCES is bypassed by root; this scenario needs a non-root uid")
	}
	base := t.TempDir()
	repoRoot := filepath.Join(base, "repo")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	runGit(t, repoRoot, "init", "-q", "-b", "master", ".")
	runGit(t, repoRoot, "commit", "-q", "--allow-empty", "-m", "initial")

	require.NoError(t, os.MkdirAll(filepath.Join(base, "a"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "b"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(base, "a"), filepath.Join(base, "ln")))

	// Frozen registration a/wt (leaf wt); the retargeted occupant sits under a
	// DIFFERENT leaf name so the completeness arm is what must refuse.
	runGit(t, repoRoot, "worktree", "add", "-q", "-b", "af-unreg", filepath.Join(base, "ln", "wt"))
	worktreePath := filepath.Join(base, "ln", "other")
	require.NoError(t, os.MkdirAll(filepath.Join(base, "b", "other"), 0o755))
	require.NoError(t, os.Remove(filepath.Join(base, "ln")))
	require.NoError(t, os.Symlink(filepath.Join(base, "b"), filepath.Join(base, "ln")))

	worktreesDir := filepath.Join(repoRoot, ".git", "worktrees")
	require.NoError(t, os.Chmod(worktreesDir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(worktreesDir, 0o755) })

	porcelain := gitOut(t, realGitPath(t), repoRoot, "worktree", "list", "--porcelain", "-z")

	missErr := distinguishListingMiss(porcelain, worktreePath, repoRoot, true)
	require.Error(t, missErr,
		"an admin directory that cannot be read is not an empty one — "+
			"the listing cannot be proven complete (M2e)")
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

// =============================================================================
// #8003 post-#8015 items: commondir redirect validation (item 1), the
// registers-nothing fail-closed arm pins (item 3), and the dangling
// worktrees link (item 5).
// =============================================================================

// plantCommondirRedirect writes target into the commondir of the linked
// worktree main's per-worktree admin dir (<base>/origin.git/worktrees/main)
// — the redirect followRepoCommonDir otherwise trusts. A real commondir
// names the common dir that owns the gitdir (<common>/worktrees/<name>);
// anything that rewrites git's admin files can point it elsewhere.
func plantCommondirRedirect(t *testing.T, linkedRoot, target string) {
	t.Helper()
	adminDir := filepath.Join(filepath.Dir(linkedRoot), "origin.git", "worktrees", "main")
	require.NoError(t, os.WriteFile(filepath.Join(adminDir, "commondir"), []byte(target+"\n"), 0o644))
}

// linkedAdminDir returns main's per-worktree admin dir for the
// bareLinkedWorktreeRootRepo fixture.
func linkedAdminDir(t *testing.T, linkedRoot string) string {
	t.Helper()
	return filepath.Join(filepath.Dir(linkedRoot), "origin.git", "worktrees", "main")
}

// TestPlantedCommondirRedirectRefusesDelete is the item-1 P1: a commondir
// that does not point back at the common dir owning the redirecting gitdir
// must not redirect the metadata root. A planted <other>.git makes the
// completeness check enumerate the WRONG registry — other.git/worktrees is
// absent, so it reads vacuously complete — while origin.git/worktrees/wt is
// still live with the session's registration. Kill and reset must both
// refuse.
func TestPlantedCommondirRedirectRefusesDelete(t *testing.T) {
	t.Run("cleanup refuses", func(t *testing.T) {
		sandboxHome(t)
		root, worktreePath, canary := bareLinkedWorktreeRootRepo(t)
		other := filepath.Join(filepath.Dir(root), "other.git")
		runGit(t, filepath.Dir(root), "init", "-q", "--bare", "other.git")
		plantCommondirRedirect(t, root, other)

		gw, err := NewGitWorktreeFromStorage(root, worktreePath, "sess", "af-sess", "abc123", false, true)
		require.NoError(t, err)

		state, cleanupErr := gw.Cleanup()

		if _, statErr := os.Stat(filepath.Dir(canary)); statErr != nil {
			t.Fatalf("Cleanup() deleted the unrelated occupant at %s because a planted commondir "+
				"redirected the metadata root into %s, whose worktrees/ reads vacuously complete: %v\n"+
				"A commondir identifies the root only when the redirecting gitdir is "+
				"<target>/worktrees/<name> and the target carries no commondir of its own.",
				filepath.Dir(canary), other, statErr)
		}
		assert.NotEqual(t, CleanupSettled, state,
			"a commondir that does not own its gitdir must keep the root unidentified")
		require.Error(t, cleanupErr)
		assert.False(t, gw.CleanupProvedClear(),
			"an unknown answer must leave CleanupProvedClear() false")
		assert.FileExists(t, canary, "the unrelated occupant's files must survive")
		assert.DirExists(t, filepath.Join(filepath.Dir(root), "origin.git", "worktrees", "wt"),
			"the registration leaf under the real common dir must survive")
	})

	t.Run("reset refuses", func(t *testing.T) {
		sandboxHome(t)
		root, worktreePath, canary := bareLinkedWorktreeRootRepo(t)
		other := filepath.Join(filepath.Dir(root), "other.git")
		runGit(t, filepath.Dir(root), "init", "-q", "--bare", "other.git")
		plantCommondirRedirect(t, root, other)

		removed, err := RemoveWorktreeDir(root, worktreePath)

		assert.False(t, removed,
			"the reset must not delete over a planted commondir redirect")
		require.Error(t, err,
			"an unprovable miss must surface, not a settled removal")
		assert.FileExists(t, canary, "the unrelated occupant's files must survive")
		assert.DirExists(t, filepath.Join(filepath.Dir(root), "origin.git", "worktrees", "wt"),
			"the registration leaf under the real common dir must survive")
	})
}

// TestChainedCommondirRedirectRefusesDelete is the chained form of item 1:
// main's commondir names x.git, and x.git carries a commondir of its own
// pointing back at origin.git — git agrees that is a common dir, but a
// chained redirect cannot be validated the same way (the target's own
// commondir means it is itself an admin dir, not a common dir). Kill and
// reset must both refuse.
func TestChainedCommondirRedirectRefusesDelete(t *testing.T) {
	t.Run("cleanup refuses", func(t *testing.T) {
		sandboxHome(t)
		root, worktreePath, canary := bareLinkedWorktreeRootRepo(t)
		base := filepath.Dir(root)
		bare := filepath.Join(base, "origin.git")
		xGit := filepath.Join(base, "x.git")
		runGit(t, base, "init", "-q", "--bare", "x.git")
		plantCommondirRedirect(t, root, xGit)
		require.NoError(t, os.WriteFile(filepath.Join(xGit, "commondir"),
			[]byte(bare+"\n"), 0o644))

		gw, err := NewGitWorktreeFromStorage(root, worktreePath, "sess", "af-sess", "abc123", false, true)
		require.NoError(t, err)

		state, cleanupErr := gw.Cleanup()

		if _, statErr := os.Stat(filepath.Dir(canary)); statErr != nil {
			t.Fatalf("Cleanup() deleted the unrelated occupant at %s because a chained commondir "+
				"redirected the metadata root into %s: %v", filepath.Dir(canary), xGit, statErr)
		}
		assert.NotEqual(t, CleanupSettled, state,
			"a chained commondir must keep the root unidentified")
		require.Error(t, cleanupErr)
		assert.False(t, gw.CleanupProvedClear(),
			"an unknown answer must leave CleanupProvedClear() false")
		assert.FileExists(t, canary, "the unrelated occupant's files must survive")
	})

	t.Run("reset refuses", func(t *testing.T) {
		sandboxHome(t)
		root, worktreePath, canary := bareLinkedWorktreeRootRepo(t)
		base := filepath.Dir(root)
		bare := filepath.Join(base, "origin.git")
		xGit := filepath.Join(base, "x.git")
		runGit(t, base, "init", "-q", "--bare", "x.git")
		plantCommondirRedirect(t, root, xGit)
		require.NoError(t, os.WriteFile(filepath.Join(xGit, "commondir"),
			[]byte(bare+"\n"), 0o644))

		removed, err := RemoveWorktreeDir(root, worktreePath)

		assert.False(t, removed,
			"the reset must not delete over a chained commondir redirect")
		require.Error(t, err,
			"an unprovable miss must surface, not a settled removal")
		assert.FileExists(t, canary, "the unrelated occupant's files must survive")
	})
}

// TestDistinguishListingMiss_SymlinkedCommondirIsUnknown pins the
// load-bearing arm of the commondir read (the review's M5): a commondir
// that is itself a LINK must fail the identification — the bounded reader
// opens O_NOFOLLOW — not read as "no commondir". git still works with a
// symlinked commondir; reading the failure as absence makes the per-worktree
// admin dir the root, and its absent worktrees/ reads vacuously complete.
func TestDistinguishListingMiss_SymlinkedCommondirIsUnknown(t *testing.T) {
	sandboxHome(t)
	root, worktreePath, _ := bareLinkedWorktreeRootRepo(t)
	adminDir := linkedAdminDir(t, root)
	require.NoError(t, os.WriteFile(filepath.Join(adminDir, "commondir-target"),
		[]byte("../..\n"), 0o644))
	// git wrote a real commondir on `worktree add`; swap it for the link (git
	// itself follows a symlinked commondir — only our O_NOFOLLOW read refuses).
	require.NoError(t, os.Remove(filepath.Join(adminDir, "commondir")))
	require.NoError(t, os.Symlink("commondir-target", filepath.Join(adminDir, "commondir")))

	porcelain := gitOut(t, realGitPath(t), root, "worktree", "list", "--porcelain", "-z")

	missErr := distinguishListingMiss(porcelain, worktreePath, root, true)
	require.Error(t, missErr,
		"a symlinked commondir must fail the identification, not read as 'no commondir'")
	assert.Contains(t, missErr.Error(), "commondir",
		"the refusal must name the evidence that failed the identification")
}

// (The unreadable-commondir half of M5 lives at the unit level —
// TestFollowRepoCommonDir_ValidatesRedirect/unreadable commondir refuses —
// because git's own `worktree list` fails on it before a listing can reach
// distinguishListingMiss.)

// TestFollowRepoCommonDir_ValidatesRedirect pins the item-1 property at the
// unit level, one arm per subtest: a commondir identifies the root only when
// the redirecting gitdir is <target>/worktrees/<name> (compared resolved)
// and the target carries no commondir of its own.
func TestFollowRepoCommonDir_ValidatesRedirect(t *testing.T) {
	t.Run("legit linked redirect follows", func(t *testing.T) {
		sandboxHome(t)
		base := t.TempDir()
		src := filepath.Join(base, "src")
		runGit(t, base, "init", "-q", "-b", "master", "src")
		runGit(t, src, "commit", "-q", "--allow-empty", "-m", "init")
		bareRoot := filepath.Join(base, "origin.git")
		runGit(t, base, "clone", "-q", "--bare", "src", "origin.git")
		runGit(t, bareRoot, "worktree", "add", "-q", filepath.Join(base, "main"), "master")

		got, err := followRepoCommonDir(filepath.Join(bareRoot, "worktrees", "main"))
		require.NoError(t, err, "a real commondir (../..) must still identify the common dir")
		assert.Equal(t, pathutil.ResolveForCompare(bareRoot), pathutil.ResolveForCompare(got))
	})

	t.Run("planted redirect refuses", func(t *testing.T) {
		sandboxHome(t)
		base := t.TempDir()
		src := filepath.Join(base, "src")
		runGit(t, base, "init", "-q", "-b", "master", "src")
		runGit(t, src, "commit", "-q", "--allow-empty", "-m", "init")
		bareRoot := filepath.Join(base, "origin.git")
		runGit(t, base, "clone", "-q", "--bare", "src", "origin.git")
		gitdir := filepath.Join(bareRoot, "worktrees", "main")
		runGit(t, bareRoot, "worktree", "add", "-q", filepath.Join(base, "main"), "master")
		// Rewrite the commondir at another bare repository — the gitdir is not
		// <other>/worktrees/<name>, so the redirect cannot be valid.
		runGit(t, base, "init", "-q", "--bare", "other.git")
		require.NoError(t, os.WriteFile(filepath.Join(gitdir, "commondir"),
			[]byte(filepath.Join(base, "other.git")+"\n"), 0o644))

		_, err := followRepoCommonDir(gitdir)
		require.ErrorIs(t, err, errMetadataRootUnidentified,
			"a redirect into a gitdir it does not live under is not a common dir")
	})

	t.Run("chained target refuses", func(t *testing.T) {
		sandboxHome(t)
		base := t.TempDir()
		// A gitdir that DOES sit under <target>/worktrees/<name> — but the
		// target carries a commondir of its own, so it is itself an admin dir,
		// not a common dir. This shape isolates the no-chains arm.
		target := filepath.Join(base, "x.git")
		gitdir := filepath.Join(target, "worktrees", "m")
		require.NoError(t, os.MkdirAll(gitdir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(gitdir, "commondir"), []byte("../..\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(target, "commondir"),
			[]byte(filepath.Join(base, "real.git")+"\n"), 0o644))

		_, err := followRepoCommonDir(gitdir)
		require.ErrorIs(t, err, errMetadataRootUnidentified,
			"a redirect target that carries its own commondir is a chain, not a common dir")
	})

	t.Run("redirect outside worktrees shape refuses", func(t *testing.T) {
		sandboxHome(t)
		// A commondir inside a MAIN gitdir — git never writes one, and the
		// gitdir is not <target>/worktrees/<name>.
		gitdir := filepath.Join(t.TempDir(), "repo", ".git")
		require.NoError(t, os.MkdirAll(gitdir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(gitdir, "commondir"), []byte("..\n"), 0o644))

		_, err := followRepoCommonDir(gitdir)
		require.ErrorIs(t, err, errMetadataRootUnidentified,
			"a commondir outside the <target>/worktrees/<name> shape is not a common dir")
	})

	t.Run("symlinked commondir refuses", func(t *testing.T) {
		sandboxHome(t)
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation needs privileges on Windows")
		}
		gitdir := filepath.Join(t.TempDir(), "gitdir")
		require.NoError(t, os.MkdirAll(gitdir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(gitdir, "commondir-target"), []byte("../..\n"), 0o644))
		require.NoError(t, os.Symlink("commondir-target", filepath.Join(gitdir, "commondir")))

		_, err := followRepoCommonDir(gitdir)
		require.ErrorIs(t, err, errMetadataRootUnidentified,
			"a symlinked commondir must fail the read, not read as absent (M5)")
	})

	t.Run("unreadable commondir refuses", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod-based EACCES is bypassed by root; this scenario needs a non-root uid")
		}
		sandboxHome(t)
		gitdir := filepath.Join(t.TempDir(), "gitdir")
		require.NoError(t, os.MkdirAll(gitdir, 0o755))
		commondir := filepath.Join(gitdir, "commondir")
		require.NoError(t, os.WriteFile(commondir, []byte("../..\n"), 0o644))
		require.NoError(t, os.Chmod(commondir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(commondir, 0o644) })

		_, err := followRepoCommonDir(gitdir)
		require.ErrorIs(t, err, errMetadataRootUnidentified,
			"an unreadable commondir must fail the read, not read as absent (M5)")
	})
}

// =============================================================================
// Item 3: each check of the registers-nothing proof, pinned alone.
// =============================================================================

// deGittedRootFixture builds a would-be repository root holding ONLY the
// members fn creates, plus a sibling "worktree" directory with a canary —
// the reset's target.
func deGittedRootFixture(t *testing.T, fn func(root string)) (root, worktreePath, canary string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "root")
	require.NoError(t, os.MkdirAll(root, 0o755))
	worktreePath = filepath.Join(base, "wt")
	require.NoError(t, os.MkdirAll(worktreePath, 0o755))
	canary = filepath.Join(worktreePath, "uncommitted-work.txt")
	require.NoError(t, os.WriteFile(canary, []byte("live checkout work"), 0o644))
	fn(root)
	return root, worktreePath, canary
}

// requireRevParseRefuses pins the fixture shape the arm tests depend on:
// the pinned rev-parse must fail "not a git repository" — the metadata check
// under test is the only thing keeping that verdict from meaning "registers
// nothing".
func requireRevParseRefuses(t *testing.T, root string) {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", "--git-dir")
	cmd.Env = append(repositoryPathEnvironment(os.Environ()),
		"GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_DIR="+root)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "sanity: the fixture's root must make git refuse")
	assert.Contains(t, string(out), "not a git repository")
}

// requireResetShortcutRefused asserts the registers-nothing shortcut did NOT
// run: the reset refuses, and the occupant's files survive.
func requireResetShortcutRefused(t *testing.T, root, worktreePath, canary string) {
	t.Helper()
	removed, err := RemoveWorktreeDir(root, worktreePath)
	assert.False(t, removed,
		"surviving metadata means 'registers nothing' is unproven")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the failure must be classifiable so reset PRESERVES the session record")
	assert.FileExists(t, canary, "the occupant's files must survive")
}

// TestRemoveWorktreeDir_StaleLayoutMemberAloneRefuses pins each member check
// of the registers-nothing proof alone (the review's M2b–M2d mutants): a
// de-git'd root carrying ONLY a HEAD file, an objects/ directory, or a
// refs/ directory still has registration metadata to protect, so git's "not
// a git repository" verdict cannot authorize the shortcut on its own.
func TestRemoveWorktreeDir_StaleLayoutMemberAloneRefuses(t *testing.T) {
	for _, member := range []string{"HEAD", "objects", "refs"} {
		member := member
		t.Run(member+" alone", func(t *testing.T) {
			sandboxHome(t)
			root, worktreePath, canary := deGittedRootFixture(t, func(root string) {
				if member == "HEAD" {
					require.NoError(t, os.WriteFile(filepath.Join(root, "HEAD"),
						[]byte("ref: refs/heads/master\n"), 0o644))
					return
				}
				require.NoError(t, os.MkdirAll(filepath.Join(root, member), 0o755))
			})
			requireRevParseRefuses(t, root)
			requireResetShortcutRefused(t, root, worktreePath, canary)
		})
	}
}

// TestRemoveWorktreeDir_BareOriginLiveLeafAloneRefuses is the other half of
// the HEAD-test split: a bare origin whose ONLY surviving metadata is the
// registration leaf under worktrees/ — HEAD, objects and refs are all gone —
// still has a live registration to protect. Only the worktrees/ arm can
// refuse.
func TestRemoveWorktreeDir_BareOriginLiveLeafAloneRefuses(t *testing.T) {
	sandboxHome(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	runGit(t, base, "init", "-q", "-b", "master", "src")
	runGit(t, src, "commit", "-q", "--allow-empty", "-m", "init")
	bareRoot := filepath.Join(base, "origin.git")
	runGit(t, base, "clone", "-q", "--bare", "src", "origin.git")

	worktreePath := filepath.Join(base, "wt")
	runGit(t, bareRoot, "worktree", "add", "-q", "-b", "wt-bare", worktreePath)
	canary := filepath.Join(worktreePath, "uncommitted-work.txt")
	require.NoError(t, os.WriteFile(canary, []byte("live checkout work"), 0o644))

	// Strip every other metadata member: only the worktrees/ leaf remains.
	for _, member := range []string{"HEAD", "objects", "refs"} {
		require.NoError(t, os.RemoveAll(filepath.Join(bareRoot, member)))
	}

	requireRevParseRefuses(t, bareRoot)
	requireResetShortcutRefused(t, bareRoot, worktreePath, canary)
	assert.DirExists(t, filepath.Join(bareRoot, "worktrees", "wt"),
		"the surviving registration leaf must itself survive")
}

// TestRemoveWorktreeDir_UnreadableWorktreesAloneRefuses pins the unreadable
// worktrees/ arm alone: a worktrees/ that cannot be read is not an absent or
// empty one — it cannot prove no leaf survives.
func TestRemoveWorktreeDir_UnreadableWorktreesAloneRefuses(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod-based EACCES is bypassed by root; this scenario needs a non-root uid")
	}
	sandboxHome(t)
	root, worktreePath, canary := deGittedRootFixture(t, func(root string) {
		wt := filepath.Join(root, "worktrees")
		require.NoError(t, os.MkdirAll(wt, 0o755))
		require.NoError(t, os.Chmod(wt, 0o000))
		t.Cleanup(func() { _ = os.Chmod(wt, 0o755) })
	})
	requireRevParseRefuses(t, root)
	requireResetShortcutRefused(t, root, worktreePath, canary)
}

// TestRemoveWorktreeDir_DanglingHeadLinkRefuses pins Lstat over Stat for the
// layout members: a HEAD that is a link to a missing target reads ENOENT
// under Stat while the link itself is metadata claiming a repository.
func TestRemoveWorktreeDir_DanglingHeadLinkRefuses(t *testing.T) {
	sandboxHome(t)
	root, worktreePath, canary := deGittedRootFixture(t, func(root string) {
		require.NoError(t, os.Symlink(filepath.Join(root, "missing-target"),
			filepath.Join(root, "HEAD")))
	})
	requireRevParseRefuses(t, root)
	requireResetShortcutRefused(t, root, worktreePath, canary)
}

// TestRemoveWorktreeDir_DanglingWorktreesLinkRefuses is item 5: a worktrees
// that is itself a link ReadDir cannot follow counts as metadata present,
// not absent — the registry it names may hold live leaves on a volume the
// stat could not see.
func TestRemoveWorktreeDir_DanglingWorktreesLinkRefuses(t *testing.T) {
	sandboxHome(t)
	root, worktreePath, canary := deGittedRootFixture(t, func(root string) {
		require.NoError(t, os.Symlink(filepath.Join(root, "missing-target"),
			filepath.Join(root, "worktrees")))
	})
	requireRevParseRefuses(t, root)
	requireResetShortcutRefused(t, root, worktreePath, canary)
}

// The git-driven-flow twin of item 5 (a .git/worktrees that is a dangling
// symlink or non-directory while .git is present and positively identified)
// is pinned in worktree_deregistration_dangling_registry_test.go — the two
// ReadDir+IsAbsent sites in worktree_deregistration_proof.go itself.
