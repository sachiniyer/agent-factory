package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/pathutil"
)

// bareBackedWorktreeForSelection builds a bare-backed project for the local
// switch path: a seed repo, a bare clone of it, and a linked worktree registered
// as the project. It returns the bare common dir and the registered record.
// The marker is written into the bare dir (the bare dir IS the git common dir),
// at <bare>/agent-factory/<marker name>.
//
// Every path is built on the temp dir's resolved spelling. RegisterProject
// records the repo id of git's resolved common dir, and on macOS t.TempDir()
// is under /var/folders, a symlink to /private/var/folders, so hashing the
// unresolved bare spelling would expect an id no registration produces.
func bareBackedWorktreeForSelection(t *testing.T) (bare, worktree string, rec config.Project) {
	t.Helper()
	base := pathutil.ResolveForCompare(t.TempDir())
	t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
	seed := filepath.Join(base, "seed")
	require.NoError(t, os.MkdirAll(seed, 0o755))
	runGit(t, seed, "init")
	runGit(t, seed, "config", "user.email", "test@example.com")
	runGit(t, seed, "config", "user.name", "test")
	runGit(t, seed, "commit", "--allow-empty", "-m", "initial")

	bare = filepath.Join(base, "origin.git")
	runGit(t, base, "clone", "--quiet", "--bare", seed, bare)
	worktree = filepath.Join(base, "wt")
	runGit(t, bare, "worktree", "add", "--quiet", "--detach", worktree)

	var err error
	rec, err = config.RegisterProject(worktree)
	require.NoError(t, err)
	require.NotEmpty(t, rec.CheckoutID)
	require.Equal(t, config.RepoIDFromRoot(bare), rec.RepoID,
		"a bare-backed worktree records the bare dir's repo id")
	return bare, worktree, rec
}

// TestLocalRepoContextForSelectionSwitchesBareRootWithIntactMarker is the
// end-to-end reproduction of the bug report. After a bare-backed project's
// registered linked worktree is deleted, every selection entry point hands the
// collapsed row — Root=bare dir, RegistryCheckoutID=intact — to
// localRepoContextForSelection. The bare dir has no .git entry and the binding
// resolver refuses a bare repository, so the checkout-marker gate used to read
// an intact marker as "a different clone now occupies that path" and refuse the
// one row built to keep the project reachable. With the marker read directly
// under the bare dir, the switch must succeed.
func TestLocalRepoContextForSelectionSwitchesBareRootWithIntactMarker(t *testing.T) {
	bare, worktree, rec := bareBackedWorktreeForSelection(t)

	// Sanity: while the worktree still resolves, the switch path passes (the
	// marker is readable through the worktree's common dir).
	repo, err := localRepoContextForSelection(worktree, rec.RepoID, rec.CheckoutID)
	require.NoError(t, err)
	assert.Equal(t, rec.RepoID, repo.ID)

	// Delete the linked worktree the way an external rm or a stalled mount does.
	require.NoError(t, os.RemoveAll(worktree))

	// THE BUG: Enter on the collapsed bare-identity row must switch, not refuse.
	repo, err = localRepoContextForSelection(bare, rec.RepoID, rec.CheckoutID)
	require.NoError(t, err)
	assert.Equal(t, rec.RepoID, repo.ID,
		"a bare root with an intact marker switches, the marker read directly under the bare dir")
	assert.Equal(t, bare, repo.Root, "the direct-bare shape keeps the bare dir as the operational root")
}

// TestLocalRepoContextForSelectionRefusesBareRootWithStrangersMarker is the
// complement on the bare root: a different clone that reuses a bare dir's path,
// carrying its own marker, must still be refused at the checkout gate. The
// repo-id gate alone cannot tell them apart (both hash to the bare dir's path),
// so the checkout-marker check is the only evidence that the bare dir is no
// longer the registered checkout — and it must still fire for a bare root.
func TestLocalRepoContextForSelectionRefusesBareRootWithStrangersMarker(t *testing.T) {
	bare, worktree, rec := bareBackedWorktreeForSelection(t)
	require.NoError(t, os.RemoveAll(worktree))

	// A present but different marker id stands in for a different clone.
	_, err := localRepoContextForSelection(bare, rec.RepoID, "chk_ffffffffffffffffffffffffffffffff")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "af projects rebind",
		"a bare root with a stranger's marker is refused and names the repair")
	assert.NotContains(t, err.Error(), rec.RepoID)
}
