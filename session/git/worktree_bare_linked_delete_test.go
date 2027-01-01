package git

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// #8003 item B: the bare-linked deletes #8015 newly authorizes, pinned
// POSITIVELY. When the session's recorded root is a bare repository's linked
// worktree, resolveRepoMetadataRoot reaches the common dir only through the
// gitdir's commondir — every verdict below used to refuse or misidentify that
// shape before the follow. Each test asserts the delete (or verdict) DOES
// happen in the healthy shape, so a mutation that makes the proof refuse it
// turns a test red.
// =============================================================================

// bareLinkedSessionRepo builds the healthy bare-linked shape the post-#8015
// deletes are pinned on: the session's recorded repo root is a bare origin's
// own LINKED worktree — the layout config/repo.go's repo discovery can store —
// so every metadata-root resolution must follow the gitfile's commondir to the
// common dir before a verdict can answer at all. It returns (linkedRoot,
// bareRoot, worktreePath) where worktreePath is a second registered worktree
// of the same origin checked out on af-sess — the session's own worktree in
// every caller's terms.
func bareLinkedSessionRepo(t *testing.T) (linkedRoot, bareRoot, worktreePath string) {
	t.Helper()
	base := t.TempDir()
	src := filepath.Join(base, "src")
	runGit(t, base, "init", "-q", "-b", "master", "src")
	runGit(t, src, "commit", "-q", "--allow-empty", "-m", "init")
	bareRoot = filepath.Join(base, "origin.git")
	runGit(t, base, "clone", "-q", "--bare", "src", "origin.git")

	// The recorded root is the bare repository's own linked worktree: a
	// gitfile into <bare>/worktrees/main, a per-worktree admin dir that is
	// never itself a metadata root.
	linkedRoot = filepath.Join(base, "main")
	runGit(t, bareRoot, "worktree", "add", "-q", linkedRoot, "master")

	worktreePath = filepath.Join(base, "wt")
	runGit(t, linkedRoot, "worktree", "add", "-q", "-b", "af-sess", worktreePath)

	require.DirExists(t, filepath.Join(bareRoot, "worktrees", "wt"),
		"sanity: the session's registration leaf lives under the common dir")
	require.Contains(t,
		gitOut(t, realGitPath(t), linkedRoot, "worktree", "list", "--porcelain", "-z"),
		worktreePath, "sanity: git lists the session worktree from the linked root")
	return linkedRoot, bareRoot, worktreePath
}

// TestCleanup_BareLinkedRootDeletesLeafGoneWorktree pins the kill side of the
// #802 leaf-gone delete under the bare-linked shape: the admin leaf is gone
// while the populated directory survives, so the listing miss must arbitrate
// through the common dir to a PROVEN deregistration — and remove the tree.
func TestCleanup_BareLinkedRootDeletesLeafGoneWorktree(t *testing.T) {
	sandboxHome(t)
	root, bare, worktreePath := bareLinkedSessionRepo(t)
	require.NoError(t, os.RemoveAll(filepath.Join(bare, "worktrees", "wt")))

	gw, err := NewGitWorktreeFromStorage(root, worktreePath, "sess", "af-sess", "abc123", false, true)
	require.NoError(t, err)

	state, cleanupErr := gw.Cleanup()

	require.NoError(t, cleanupErr)
	assert.Equal(t, CleanupSettled, state,
		"the leaf-gone worktree is a proven deregistration — the kill must settle")
	assert.NoDirExists(t, worktreePath, "the leaf-gone worktree must be deleted")
	assert.True(t, gw.CleanupProvedClear(),
		"the settled kill must record that it proved the tree clear")
}

// TestRemoveWorktreeDir_BareLinkedRootDeletesLeafGoneWorktree pins the reset
// side of the same #802 delete: `git worktree remove` fails "not a working
// tree", the registration probe misses, and the miss arbitrates to a proven
// deregistration through the common dir — so the fallback delete runs and the
// verification after it agrees.
func TestRemoveWorktreeDir_BareLinkedRootDeletesLeafGoneWorktree(t *testing.T) {
	sandboxHome(t)
	root, bare, worktreePath := bareLinkedSessionRepo(t)
	require.NoError(t, os.RemoveAll(filepath.Join(bare, "worktrees", "wt")))

	removed, err := RemoveWorktreeDir(root, worktreePath)

	require.NoError(t, err)
	assert.True(t, removed, "the reset's fallback must remove the leaf-gone directory")
	assert.NoDirExists(t, worktreePath)
}

// TestCleanupRegisteredOnly_BareLinkedRootDeletesOwnArchive pins the
// registered-only mode on the session's own archive: a genuine archive is
// always registered, and here the registration lives under the common dir
// the linked root resolves to. The branch match, the occupant binding, and
// `git worktree remove` must all answer so the archive is deleted.
func TestCleanupRegisteredOnly_BareLinkedRootDeletesOwnArchive(t *testing.T) {
	sandboxHome(t)
	root, bare, worktreePath := bareLinkedSessionRepo(t)

	gw, err := NewGitWorktreeFromStorage(root, worktreePath, "sess", "af-sess", "abc123", false, true)
	require.NoError(t, err)

	state, cleanupErr := gw.CleanupRegisteredOnly()

	require.NoError(t, cleanupErr)
	assert.Equal(t, CleanupSettled, state,
		"the session's own registered archive must clean up registered-only")
	assert.NoDirExists(t, worktreePath, "the archive's directory must be removed")
	assert.NoDirExists(t, filepath.Join(bare, "worktrees", "wt"),
		"git's own remove must drop the registration leaf")
}

// TestRemoveArchivedRegistrationLeaf_BareLinkedRootRemovesLeaf pins the
// archived-leaf removal: the recorded leaf under the common dir must be found
// through the linked root's commondir follow and removed once its nonce
// matches.
func TestRemoveArchivedRegistrationLeaf_BareLinkedRootRemovesLeaf(t *testing.T) {
	sandboxHome(t)
	root, bare, worktreePath := bareLinkedSessionRepo(t)

	leafName, nonce, err := StampPruneNonce(worktreePath)
	require.NoError(t, err)
	require.Equal(t, "wt", leafName,
		"sanity: the leaf name is the registration's directory under the common dir")

	require.NoError(t, RemoveArchivedRegistrationLeaf(root, leafName, nonce),
		"the recorded leaf must be found through the commondir follow and removed")
	assert.NoDirExists(t, filepath.Join(bare, "worktrees", "wt"),
		"the registration leaf must be gone")
}

// TestBindAFRelocationResidue_BareLinkedRootBindsOurs pins the residue caller:
// a quarantined worktree whose .git resolves into the common dir — reached
// only through the linked root's commondir — and whose registration
// backpointer still names the recorded source must bind as this session's own
// stranded tree.
func TestBindAFRelocationResidue_BareLinkedRootBindsOurs(t *testing.T) {
	sandboxHome(t)
	root, _, worktreePath := bareLinkedSessionRepo(t)
	quarantine := filepath.Join(filepath.Dir(worktreePath), ".af-source-"+strings.Repeat("a", 32))
	require.NoError(t, os.Rename(worktreePath, quarantine))

	binding, err := BindAFRelocationResidue(quarantine, worktreePath, root)

	require.NoError(t, err)
	assert.Equal(t, ResidueOurs, binding,
		"the quarantined worktree backpoints at this session's recorded source through the common dir")
}

// TestAdoptLandedWorktreeMove_BareLinkedRoot pins the adopt caller: a move
// that landed but was never recorded leaves the record naming the vacated
// path while git registers the tree at the destination — under the common
// dir — and adoption must prove and re-aim at it.
func TestAdoptLandedWorktreeMove_BareLinkedRoot(t *testing.T) {
	sandboxHome(t)
	root, _, worktreePath := bareLinkedSessionRepo(t)
	gw, err := NewGitWorktreeFromStorage(root, worktreePath, "sess", "af-sess", "abc123", false, true)
	require.NoError(t, err)

	dest := filepath.Join(filepath.Dir(worktreePath), "landed")
	runGit(t, root, "worktree", "move", worktreePath, dest)

	require.NoError(t, gw.AdoptLandedWorktreeMove(dest),
		"the landed destination binds into the common dir and must be adopted")
	assert.Equal(t, dest, gw.GetWorktreePath())
}

// TestVerifyRegisteredWorktreeOccupantBranch_BareLinkedRoot pins the prune
// guard's caller: the occupant-and-branch binding must answer through the
// common dir for the session's own registered worktree.
func TestVerifyRegisteredWorktreeOccupantBranch_BareLinkedRoot(t *testing.T) {
	sandboxHome(t)
	root, _, worktreePath := bareLinkedSessionRepo(t)

	require.NoError(t, VerifyRegisteredWorktreeOccupantBranch(nil, worktreePath, root, "af-sess"),
		"the session's own registered worktree must verify through the common dir")
}

// TestVerifyHookResumeWorktree_BareLinkedRoot pins both hook callers at once:
// recordHookWorktreeIdentity (which installs the marker through
// hookWorktreeIdentityDirectory's verified owner check) and
// verifyHookResumeWorktree, which re-reads it and re-verifies the occupant
// binding before resuming saved hooks.
func TestVerifyHookResumeWorktree_BareLinkedRoot(t *testing.T) {
	sandboxHome(t)
	root, bare, worktreePath := bareLinkedSessionRepo(t)

	identity, err := recordHookWorktreeIdentity(root, worktreePath)
	require.NoError(t, err, "the identity marker must install into the common-dir leaf")
	require.FileExists(t, filepath.Join(bare, "worktrees", "wt", hookWorktreeIdentityMarker),
		"sanity: the marker lands in the leaf under the common dir")

	require.NoError(t,
		verifyHookResumeWorktree(context.Background(), root, worktreePath, "af-sess", identity),
		"the recorded identity must verify for the resume through the common dir")
}
