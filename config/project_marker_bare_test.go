package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bareBackedWorktreeFixture builds a bare-backed project the way a user does:
// a seed repo, a bare clone of it, and a linked worktree registered as the
// project. Its checkout marker is written by resolveProjectBindingContext into
// the bare common directory (the bare dir IS the common dir), at
// <bare>/agent-factory/<marker name>. It returns the bare dir, the registered
// worktree, and the project record.
//
// It mirrors the bare-backed fixtures already used by
// TestResolveProjectSelectorByLinkedWorktreeIdentity and
// TestProjectForRepoBoundsUnrelatedRegistryIdentityProbe, kept here so this
// file's failure shape is self-contained.
func bareBackedWorktreeFixture(t *testing.T) (bare, worktree string, rec Project) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
	seed := initProjectRegistryRepo(t, filepath.Join(base, "seed"))
	runProjectRegistryGit(t, seed, "config", "user.email", "test@example.com")
	runProjectRegistryGit(t, seed, "config", "user.name", "Test")
	runProjectRegistryGit(t, seed, "commit", "--quiet", "--allow-empty", "-m", "initial")

	bare = filepath.Join(base, "origin.git")
	runProjectRegistryGit(t, base, "clone", "--quiet", "--bare", seed, bare)
	worktree = filepath.Join(base, "wt")
	runProjectRegistryGit(t, bare, "worktree", "add", "--quiet", "--detach", worktree)

	var err error
	rec, err = RegisterProject(worktree)
	require.NoError(t, err)
	require.NotEmpty(t, rec.CheckoutID, "a bare-backed worktree registration records a checkout marker")
	require.Equal(t, RepoIDFromRoot(bare), rec.RepoID,
		"a bare-backed worktree's repo id is its bare common dir's identity")
	return bare, worktree, rec
}

// bareMarkerPath is the location resolveProjectBindingContext wrote the
// registered checkout marker: <bare>/agent-factory/<this home's marker name>.
func bareMarkerPath(t *testing.T, bare string) string {
	t.Helper()
	markerName, err := checkoutMarkerName()
	require.NoError(t, err)
	return filepath.Join(bare, checkoutMarkerDirName, markerName)
}

// TestProjectCheckoutMatchesBareRootReadsIntactMarker is the regression for the
// collapsed-picker-row bug. When a bare-backed project's registered linked
// worktree no longer resolves, the project switcher collapses the row's Root
// onto the bare common dir while still carrying the record's CheckoutID, and
// the switch path verifies it with ProjectCheckoutMatches(bare, id). The bare
// dir has no .git entry and resolveProjectBinding refuses a bare repository, so
// the old .git-Lstat shortcut read an intact marker as "no checkout" and
// produced a false "a different clone now occupies that path" refusal. The
// marker physically survives under <bare>/agent-factory/, and the probe must
// read it directly there rather than requiring a worktree-shaped root.
func TestProjectCheckoutMatchesBareRootReadsIntactMarker(t *testing.T) {
	bare, worktree, rec := bareBackedWorktreeFixture(t)

	// Before the worktree is gone the marker is readable through it, as always.
	matches, err := ProjectCheckoutMatches(worktree, rec.CheckoutID)
	require.NoError(t, err)
	require.True(t, matches, "the marker is readable through the linked worktree's common dir")

	// The marker physically lives under the bare common dir and still matches.
	require.FileExists(t, bareMarkerPath(t, bare), "marker file must live under the bare dir")

	// Delete the linked worktree, collapsing the picker row onto the bare dir.
	require.NoError(t, os.RemoveAll(worktree))

	// THE BUG: the bare dir is the marker's home, so an intact marker must match
	// even with the worktree gone — the collapse exists precisely to keep this
	// project reachable, and Enter must not refuse it.
	matches, err = ProjectCheckoutMatches(bare, rec.CheckoutID)
	require.NoError(t, err)
	assert.True(t, matches,
		"a bare root with an intact marker must match; the bare dir is the marker's home")
}

// TestProjectCheckoutMatchesBareRootDifferentMarkerIsARealAnswer pins the
// proven-NEGATIVE half on a bare root, the complement the #7116 review cares
// about: a different clone that reuses a bare dir's path with its own marker is
// genuinely not the registered checkout, and the verdict there must still be
// "does not match" — never "we could not tell". The marker is present and
// DIFFERENT, which is the one negative the gate is entitled to settle on, and
// it must not be weakened now that the bare root is inspected directly.
func TestProjectCheckoutMatchesBareRootDifferentMarkerIsARealAnswer(t *testing.T) {
	bare, worktree, rec := bareBackedWorktreeFixture(t)
	require.NoError(t, os.RemoveAll(worktree))

	// A present, valid, different id — the canonical "someone else's clone"
	// shape TestProjectCheckoutMatchesContextStillAnswers uses.
	matches, err := ProjectCheckoutMatches(bare, "chk_ffffffffffffffffffffffffffffffff")
	require.NoError(t, err)
	assert.False(t, matches,
		"a bare root whose marker carries a different id is a real mismatch, not an unknown")

	// And the registered id still matches: the fixture's marker is untouched.
	matches, err = ProjectCheckoutMatches(bare, rec.CheckoutID)
	require.NoError(t, err)
	assert.True(t, matches)
}

// TestProjectCheckoutMatchesBareRootNoMarkerIsAbsent covers a bare root whose
// marker is gone. This home's marker file may be missing whether or not a
// sibling home's marker lives beside it: readCheckoutID reports absent and the
// verdict is a clean "does not match" — the same answer the resolved-binding
// path gives when the marker file is not there.
func TestProjectCheckoutMatchesBareRootNoMarkerIsAbsent(t *testing.T) {
	bare, worktree, rec := bareBackedWorktreeFixture(t)
	require.NoError(t, os.RemoveAll(worktree))

	// Remove only this home's marker file: the marker directory survives but
	// carries none for this home, so readCheckoutID reports absent.
	require.NoError(t, os.Remove(bareMarkerPath(t, bare)))
	matches, err := ProjectCheckoutMatches(bare, rec.CheckoutID)
	require.NoError(t, err)
	assert.False(t, matches,
		"a bare root without this home's marker file carries no checkout identity")

	// Remove the whole marker directory: the registered checkout's home is
	// gone entirely, which a fresh bare clone that was never registered through
	// also answers.
	require.NoError(t, os.RemoveAll(filepath.Join(bare, checkoutMarkerDirName)))
	matches, err = ProjectCheckoutMatches(bare, rec.CheckoutID)
	require.NoError(t, err)
	assert.False(t, matches, "a bare root with no marker directory is genuinely not the checkout")
}

// TestProjectCheckoutMatchesBareRootMalformedMarkerErrors pins that a malformed
// marker on a bare root surfaces as an error rather than collapsing to a
// verdict — the same rule readCheckoutID applies on the resolved-binding path,
// so a bare root never hides a corrupt marker behind a clean "does not match".
func TestProjectCheckoutMatchesBareRootMalformedMarkerErrors(t *testing.T) {
	bare, worktree, rec := bareBackedWorktreeFixture(t)
	require.NoError(t, os.RemoveAll(worktree))
	// Overwrite the marker with bytes that do not parse as a checkout id.
	require.NoError(t, os.WriteFile(bareMarkerPath(t, bare), []byte("not-a-checkout-id\n"), 0o644))

	matches, err := ProjectCheckoutMatches(bare, rec.CheckoutID)
	require.Error(t, err, "a malformed marker must not be read as a clean verdict")
	assert.False(t, matches)
}

// TestProjectCheckoutMatchesPlainDirectoryStillAbsent guards the .git-Lstat
// shortcut the bare branch sits in front of: a plain non-repo directory
// reusing a moved checkout's old path still answers a clean negative without
// the bare branch reading a marker, because no git-dir there answers "bare".
// This is the shape projectRootHasCheckoutIDContext's Lstat shortcut was written
// for (#2949 review) and the bare-branch fix must not regress it.
func TestProjectCheckoutMatchesPlainDirectoryStillAbsent(t *testing.T) {
	bare, worktree, rec := bareBackedWorktreeFixture(t)
	_ = bare // the bare dir stays registered and intact; the old worktree path is reused
	_ = worktree

	// A plain, non-repo directory carries no marker and never answered "bare".
	plain := t.TempDir()
	matches, err := ProjectCheckoutMatches(plain, rec.CheckoutID)
	require.NoError(t, err)
	assert.False(t, matches,
		"a plain non-repo directory is genuinely absent — the .git-Lstat shortcut, untouched by the bare branch")

	// And the registered bare root still matches, confirming the bare branch is
	// what served the bare root rather than the Lstat shortcut.
	require.NoError(t, os.RemoveAll(worktree))
	matches, err = ProjectCheckoutMatches(bare, rec.CheckoutID)
	require.NoError(t, err)
	assert.True(t, matches, "the bare root with its intact marker still matches")
}
