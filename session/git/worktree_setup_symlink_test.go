package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/pathutil"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// #8082: Setup's ownership gate let `git worktree remove -f` run through a leaf
// symlink at the selected path onto ANOTHER session's registered worktree. The
// listing parser filtered entries by the selected path's lexical leaf name
// before resolving anything, so a link named differently from its target missed
// the target's registration, the gate read the miss as "nothing registered
// here", and git — which resolves the removal through the link — force-removed
// the foreign checkout with its uncommitted work.

// symlinkVictim is a foreign session's registered worktree carrying the only
// copy of some uncommitted work, plus the selected path a create would use.
type symlinkVictim struct {
	repoRoot    string
	path        string
	branch      string
	onlyCopy    string
	uncommitted string
}

const symlinkVictimOnlyCopy = "the victim's only uncommitted copy\n"

func newSymlinkVictim(t *testing.T, root string) symlinkVictim {
	t.Helper()
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	v := symlinkVictim{
		repoRoot: repoRoot,
		path:     filepath.Join(root, "repo-victim"),
		branch:   "af/victim",
		onlyCopy: symlinkVictimOnlyCopy,
	}
	runGit(t, repoRoot, "worktree", "add", "-b", v.branch, v.path)
	v.uncommitted = filepath.Join(v.path, "only-copy.txt")
	require.NoError(t, os.WriteFile(v.uncommitted, []byte(v.onlyCopy), 0o644))
	return v
}

// requireIntact asserts the foreign worktree survived: its uncommitted
// file is readable and git still registers it on its own branch.
func (v symlinkVictim) requireIntact(t *testing.T) {
	t.Helper()
	got, err := os.ReadFile(v.uncommitted)
	require.NoError(t, err, "the foreign worktree's uncommitted file must survive a refused create")
	assert.Equal(t, v.onlyCopy, string(got))

	bindings, err := WorktreeBranchBindings(v.repoRoot)
	require.NoError(t, err)
	registered := false
	for _, binding := range bindings {
		if pathutil.ResolveForCompare(binding.Path) == pathutil.ResolveForCompare(v.path) {
			registered = binding.Branch == v.branch && !binding.Detached
		}
	}
	assert.True(t, registered, "the foreign worktree must remain registered on %s; bindings: %s",
		v.branch, formatBindings(bindings))
}

// requireSymlinkRefusal asserts Setup refused before any mutation, with the
// marker and the refused path, as a definitive verdict. why is the reason the
// refusal must give: the foreign branch when the parser found the registration
// the link resolves onto, or the link itself when nothing else refused first.
func requireSymlinkRefusal(t *testing.T, err error, selected, why string) {
	t.Helper()
	require.Error(t, err, "Setup must refuse a selected path that is a symlink")
	assert.ErrorIs(t, err, ErrSetupRemovalOwnershipUnproven,
		"the refusal must carry the marker, or the failed-create cleanup runs Kill and its "+
			"own `worktree remove -f` does the removal this gate refused")
	assert.False(t, errors.Is(err, context.DeadlineExceeded),
		"a symlink is a definitive verdict, not an environmental non-answer: %v", err)
	assert.Contains(t, err.Error(), selected, "the refusal must name the path it refused")
	assert.Contains(t, err.Error(), why, "the refusal must say why")
}

// TestSetupRefusesLeafSymlinkOntoForeignWorktree is the reported scenario: the
// selected path is a symlink, named differently from its target, onto a foreign
// session's registered and dirty worktree.
func TestSetupRefusesLeafSymlinkOntoForeignWorktree(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	v := newSymlinkVictim(t, root)
	selected := filepath.Join(root, "repo-attacker")
	require.NoError(t, os.Symlink(v.path, selected))

	gw, err := NewGitWorktreeFromStorage(v.repoRoot, selected, "attacker", "af/attacker", "", false, false)
	require.NoError(t, err)

	requireSymlinkRefusal(t, gw.Setup(), selected, v.branch)
	v.requireIntact(t)
}

// TestSetupRefusesLeafSymlinkOntoOwnBranchWorktree: the branch token proves
// which branch a registration carries, not where it lives. A link at the
// selected path onto a worktree that IS on this create's branch — a user's own
// checkout of the branch an existing-branch create reuses — would still have
// `git worktree remove -f` delete a checkout somewhere else, so the link itself
// refuses.
func TestSetupRefusesLeafSymlinkOntoOwnBranchWorktree(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	v := newSymlinkVictim(t, root)
	selected := filepath.Join(root, "repo-attacker")
	require.NoError(t, os.Symlink(v.path, selected))

	gw, err := NewGitWorktreeFromStorage(v.repoRoot, selected, "victim", v.branch, "", false, false)
	require.NoError(t, err)

	requireSymlinkRefusal(t, gw.Setup(), selected, "symbolic link")
	v.requireIntact(t)
}

// TestSetupRefusesLeafSymlinkThroughSymlinkedAncestor is the same scenario on a
// darwin-shaped layout: the selected path is spelled through a symlinked
// ancestor (macOS /var -> /private/var, /tmp -> /private/tmp) and the leaf link
// is relative. Resolution must behave identically.
func TestSetupRefusesLeafSymlinkThroughSymlinkedAncestor(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	v := newSymlinkVictim(t, root)
	alias := filepath.Join(testguard.CanonicalTempDir(t), "alias")
	require.NoError(t, os.Symlink(root, alias))
	selected := filepath.Join(alias, "repo-attacker")
	require.NoError(t, os.Symlink("repo-victim", selected))

	gw, err := NewGitWorktreeFromStorage(v.repoRoot, selected, "attacker", "af/attacker", "", false, false)
	require.NoError(t, err)

	requireSymlinkRefusal(t, gw.Setup(), selected, v.branch)
	v.requireIntact(t)
}

// TestSetupRefusesDanglingLeafSymlink: a link that does not resolve at all
// cannot be matched against the listing by its resolved spelling, so the
// listing miss proves nothing — git resolves the removal through the link's
// text, not its name. The gate must refuse it rather than read the miss as
// "nothing registered".
func TestSetupRefusesDanglingLeafSymlink(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	root := testguard.CanonicalTempDir(t)
	selected := filepath.Join(root, "repo-attacker")
	require.NoError(t, os.Symlink(filepath.Join(root, "repo-gone"), selected))

	gw, err := NewGitWorktreeFromStorage(repoRoot, selected, "attacker", "af/attacker", "", false, false)
	require.NoError(t, err)

	requireSymlinkRefusal(t, gw.Setup(), selected, "symbolic link")
	info, lerr := os.Lstat(selected)
	require.NoError(t, lerr, "the refused link must be left in place")
	assert.NotZero(t, info.Mode()&os.ModeSymlink)
}

// TestSetupOwnershipAllowsOwnRegistrationThroughSymlinkedAncestor is the
// positive half of the darwin property: this create's own stale registration,
// spelled through a symlinked ancestor while git lists the canonical spelling,
// is still found and still authorizes the reclaim.
func TestSetupOwnershipAllowsOwnRegistrationThroughSymlinkedAncestor(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	root := testguard.CanonicalTempDir(t)
	own := filepath.Join(root, "repo-own")
	runGit(t, repoRoot, "worktree", "add", "-b", "af/own", own)
	alias := filepath.Join(testguard.CanonicalTempDir(t), "alias")
	require.NoError(t, os.Symlink(root, alias))

	gw, err := NewGitWorktreeFromStorage(repoRoot, filepath.Join(alias, "repo-own"), "own", "af/own", "", false, false)
	require.NoError(t, err)
	_, err = gw.requireSetupRemovalOwnership()
	assert.NoError(t, err,
		"a registration on this create's branch must authorize the reclaim through a symlinked ancestor")

	foreign, err := NewGitWorktreeFromStorage(repoRoot, filepath.Join(alias, "repo-own"), "other", "af/other", "", false, false)
	require.NoError(t, err)
	_, err = foreign.requireSetupRemovalOwnership()
	assert.ErrorIs(t, err, ErrSetupRemovalOwnershipUnproven,
		"a registration on another branch must refuse through a symlinked ancestor")
}

// realWorktreeListing returns `git worktree list --porcelain -z` verbatim, read
// with the real git (gitOut would trim it, and a shadowed PATH must not answer).
func realWorktreeListing(t *testing.T, repoRoot string) string {
	t.Helper()
	cmd := exec.Command(realGitPath(t), "worktree", "list", "--porcelain", "-z")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), gitEnv...)
	listing, err := cmd.Output()
	require.NoError(t, err)
	return string(listing)
}

// TestSetupRemovalMatchesResolvedLeaf pins the matcher half of the gate: a leaf
// symlink named differently from its target is matched to the registration git
// lists under the target's name, with and without a symlinked ancestor — git's
// realpath rule selects it. It also pins that the first-match view the archive
// kill, prune guard, landed-move proof and hook resume use KEEPS the lexical
// leaf: for them a miss is the refusal, and the issue's one-line fix applied
// there would turn it into a pass through the link.
func TestSetupRemovalMatchesResolvedLeaf(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	v := newSymlinkVictim(t, root)
	alias := filepath.Join(testguard.CanonicalTempDir(t), "alias")
	require.NoError(t, os.Symlink(root, alias))
	direct := filepath.Join(root, "repo-attacker")
	require.NoError(t, os.Symlink(v.path, direct))

	out := realWorktreeListing(t, v.repoRoot)
	for _, selected := range []string{direct, filepath.Join(alias, "repo-attacker")} {
		matches, unresolved, err := setupRemovalMatches(out, selected, false)
		require.NoError(t, err)
		require.NoError(t, unresolved)
		assert.Equal(t, []string{v.branch}, bindingBranches(matches),
			"%s resolves onto a registered worktree; a lexical-leaf filter misses it", selected)

		_, listed, err := worktreeListedBranchBounded(out, selected)
		require.NoError(t, err)
		assert.False(t, listed,
			"the first-match view must keep failing closed on a differently named leaf link at %s", selected)
	}
}

// bindingBranches lists the branch of each registration, in listing order.
func bindingBranches(bindings []WorktreeBranchBinding) []string {
	branches := make([]string, 0, len(bindings))
	for _, binding := range bindings {
		branches = append(branches, binding.Branch)
	}
	return branches
}

// TestSetupOwnershipChecksEveryRegistrationOnThePath: two registrations can
// resolve onto one path — here b/x was registered while b was a real directory,
// then b was re-pointed at a — and the gate must hold for both, not just for
// whichever the listing names first.
func TestSetupOwnershipChecksEveryRegistrationOnThePath(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	root := testguard.CanonicalTempDir(t)
	a := filepath.Join(root, "a")
	b := filepath.Join(root, "b")
	require.NoError(t, os.Mkdir(a, 0o755))
	require.NoError(t, os.Mkdir(b, 0o755))
	runGit(t, repoRoot, "worktree", "add", "-b", "af/own", filepath.Join(a, "x"))
	runGit(t, repoRoot, "worktree", "add", "-b", "af/other", filepath.Join(b, "x"))
	require.NoError(t, os.Rename(b, filepath.Join(root, "b-moved")))
	require.NoError(t, os.Symlink(a, b))

	selected := filepath.Join(a, "x")
	matches, unresolved, err := setupRemovalMatches(realWorktreeListing(t, repoRoot), selected, false)
	require.NoError(t, err)
	require.NoError(t, unresolved)
	require.ElementsMatch(t, []string{"af/own", "af/other"}, bindingBranches(matches),
		"fixture: both registrations must resolve onto %s", selected)

	gw, err := NewGitWorktreeFromStorage(repoRoot, selected, "own", "af/own", "", false, false)
	require.NoError(t, err)
	_, err = gw.requireSetupRemovalOwnership()
	require.ErrorIs(t, err, ErrSetupRemovalOwnershipUnproven,
		"a second registration on another branch resolves onto the path; the reclaim is not provably this create's")
	assert.Contains(t, err.Error(), "af/other")
}

// TestFirstFreeWorktreePathSkipsSymlinks: the selector must treat any existing
// entry as occupied. os.Stat follows a final link, so a dangling link read as
// free and was handed to Setup as this create's path.
func TestFirstFreeWorktreePathSkipsSymlinks(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	target := filepath.Join(root, "target")
	require.NoError(t, os.Mkdir(target, 0o755))

	dangling := filepath.Join(root, "dangling")
	require.NoError(t, os.Symlink(filepath.Join(root, "gone"), dangling))
	got, err := firstFreeWorktreePath(dangling)
	require.NoError(t, err)
	assert.Equal(t, dangling+"-2", got, "a dangling symlink is an existing entry, not a free path")

	resolving := filepath.Join(root, "resolving")
	require.NoError(t, os.Symlink(target, resolving))
	got, err = firstFreeWorktreePath(resolving)
	require.NoError(t, err)
	assert.Equal(t, resolving+"-2", got, "a resolving symlink is an existing entry, not a free path")
}
