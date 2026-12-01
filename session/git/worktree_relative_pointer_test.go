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
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// =============================================================================
// #8003 F2: a relative gitdir pointer is resolved the way git resolves it —
// through the kernel's spelling of the .git file's directory (realpath, then
// join), never lexically. A lexical join climbs a `..` over the spelled
// components instead of the resolved ones, so a worktree reached through a
// symlinked parent misresolves: the leaf reads absent while git resolves it
// live — and "absent" authorizes a delete of a live registration's checkout.
// git 2.48+ writes these pointers under worktree.useRelativePaths.
// =============================================================================

// symlinkedParentRelativePointerRepo builds the F2 fixture: the bare-linked
// repo of bareLinkedDeGittedRootRepo, but the session worktree `wt` is created
// at deep/dir/wt and reached by af as alias/wt, where `alias` is a symlink to
// deep/dir. Its .git carries the relative pointer git 2.48+ writes —
// `gitdir: ../../../origin.git/worktrees/wt` — relative to the KERNEL spelling
// of the .git file's directory (deep/dir/wt). degit then removes the recorded
// root's .git (or the whole root) so only the occupant's pointer answers.
func symlinkedParentRelativePointerRepo(t *testing.T, degit func(t *testing.T, root string)) (root, aliasWorktree, realWorktree, leaf string) {
	t.Helper()
	// Kernel-spelled from the start: production resolves to the physical
	// path, so every expectation below must be written in that spelling —
	// t.TempDir() spells through the TMPDIR symlink on darwin (#8059 G3).
	base := testguard.CanonicalTempDir(t)
	src := filepath.Join(base, "src")
	runGit(t, base, "init", "-q", "-b", "master", "src")
	runGit(t, src, "commit", "-q", "--allow-empty", "-m", "init")
	bareRoot := filepath.Join(base, "origin.git")
	runGit(t, base, "clone", "-q", "--bare", "src", "origin.git")

	root = filepath.Join(base, "main")
	runGit(t, bareRoot, "worktree", "add", "-q", root, "master")

	deep := filepath.Join(base, "deep", "dir")
	require.NoError(t, os.MkdirAll(deep, 0o755))
	realWorktree = filepath.Join(deep, "wt")
	runGit(t, root, "worktree", "add", "-q", "-b", "af-sess", realWorktree)

	// af reaches the worktree through a symlinked parent: `alias` stands in
	// for a mount or a symlinked home directory component.
	alias := filepath.Join(base, "alias")
	require.NoError(t, os.Symlink(deep, alias))
	aliasWorktree = filepath.Join(alias, "wt")

	leaf = filepath.Join(bareRoot, "worktrees", "wt")
	require.DirExists(t, leaf,
		"sanity: the session registration leaf is live under the bare's shared registry")

	// The relative pointer git 2.48+ writes under worktree.useRelativePaths:
	// relative to the kernel spelling of the .git file's own directory —
	// deep/dir/wt/../../../origin.git/worktrees/wt == origin.git/worktrees/wt.
	require.NoError(t, os.WriteFile(filepath.Join(realWorktree, ".git"),
		[]byte("gitdir: ../../../origin.git/worktrees/wt\n"), 0o644))

	// Sanity: git resolves the same bytes to the live leaf, from the
	// symlinked spelling too — the resolution this test pins af to match.
	out, err := exec.Command("git", "-C", aliasWorktree, "rev-parse", "--git-dir").CombinedOutput()
	require.NoError(t, err,
		"sanity: git resolves the relative pointer through the kernel: %s", out)
	assert.Equal(t, leaf, string(out[:len(out)-1]),
		"sanity: the relative pointer names the live leaf to git")

	require.NoError(t, os.WriteFile(filepath.Join(realWorktree, "uncommitted-work.txt"),
		[]byte("live checkout work"), 0o644))

	degit(t, root)
	return root, aliasWorktree, realWorktree, leaf
}

// TestRemoveWorktreeDir_RelativePointerThroughSymlinkedParentRefuses pins F2:
// the occupant's .git relative pointer resolves through the kernel's spelling
// of the .git file's directory, so the leaf it names is found LIVE — not
// absent the way a lexical join computes it — and the registers-nothing
// shortcut refuses rather than deleting a live registration's checkout.
func TestRemoveWorktreeDir_RelativePointerThroughSymlinkedParentRefuses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	for _, tc := range []struct {
		name  string
		degit func(t *testing.T, root string)
	}{
		{"root de-git'd", func(t *testing.T, root string) {
			require.NoError(t, os.Remove(filepath.Join(root, ".git")))
		}},
		{"root removed entirely", func(t *testing.T, root string) {
			require.NoError(t, os.RemoveAll(root))
		}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			sandboxHome(t)
			root, aliasWorktree, realWorktree, leaf := symlinkedParentRelativePointerRepo(t, tc.degit)

			removed, err := RemoveWorktreeDir(root, aliasWorktree)

			assert.False(t, removed,
				"a relative pointer git resolves to a LIVE leaf cannot prove the registration gone")
			require.ErrorIs(t, err, ErrWorktreeStillRegistered,
				"the refusal must stay classifiable so reset PRESERVES the session record")
			assert.DirExists(t, realWorktree, "the live checkout must survive")
			assert.FileExists(t, filepath.Join(realWorktree, "uncommitted-work.txt"),
				"the checkout's contents must survive")
			assert.DirExists(t, leaf, "the registration leaf must survive")
		})
	}
}

// TestRemoveWorktreeDir_RelativePointerMidTargetDotDotRefuses pins the rule
// INSIDE the relative target (#8059 G1): a `..` climbs the kernel-resolved
// path before it, so `hop/..` resolves hop first — and a hop that is a symlink
// relocates the climb onto a different subtree. git's relative-path writer
// only ever emits a leading run of `..`, so a `..` after a named component is
// a shape git never writes: uninspectable, refused — never cleaned textually
// into a path af then proves gone. The leaf git resolves from the same bytes
// is LIVE here, and it must survive.
func TestRemoveWorktreeDir_RelativePointerMidTargetDotDotRefuses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	sandboxHome(t)
	base := testguard.CanonicalTempDir(t)
	src := filepath.Join(base, "src")
	runGit(t, base, "init", "-q", "-b", "master", "src")
	runGit(t, src, "commit", "-q", "--allow-empty", "-m", "init")
	// The bare lives one level ABOVE the worktree's parent: hop resolves the
	// climb onto deep/, while a textual hop/.. cancellation stays inside dir/.
	deep := filepath.Join(base, "deep")
	bareRoot := filepath.Join(deep, "origin.git")
	runGit(t, base, "clone", "-q", "--bare", "src", bareRoot)

	root := filepath.Join(base, "main")
	runGit(t, bareRoot, "worktree", "add", "-q", root, "master")

	dir := filepath.Join(deep, "dir")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	realWorktree := filepath.Join(dir, "wt")
	runGit(t, root, "worktree", "add", "-q", "-b", "af-sess", realWorktree)
	leaf := filepath.Join(bareRoot, "worktrees", "wt")
	require.DirExists(t, leaf, "sanity: the session registration leaf is live")

	// af reaches the worktree through a symlinked parent, and the pointer's
	// `..` follows the named hop: hop -> deep/dir, so the kernel climbs
	// dir/wt -> dir -> (hop resolves to dir) -> deep — landing the leaf under
	// deep/origin.git — while a lexical hop/.. cancellation lands under
	// alias/origin.git -> deep/dir/origin.git, which holds nothing.
	alias := filepath.Join(base, "alias")
	require.NoError(t, os.Symlink(dir, alias))
	require.NoError(t, os.Symlink(dir, filepath.Join(dir, "hop")))
	require.NoError(t, os.WriteFile(filepath.Join(realWorktree, ".git"),
		[]byte("gitdir: ../hop/../origin.git/worktrees/wt\n"), 0o644))
	aliasWorktree := filepath.Join(alias, "wt")

	// Sanity: git resolves the same bytes to the live leaf — hop is resolved
	// before the `..` climbs past it.
	out, err := exec.Command("git", "-C", aliasWorktree, "rev-parse", "--git-dir").CombinedOutput()
	require.NoError(t, err,
		"sanity: git resolves hop/.. through the kernel: %s", out)
	assert.Equal(t, leaf, strings.TrimSpace(string(out)),
		"sanity: the pointer names the live leaf to git")
	require.NoError(t, os.WriteFile(filepath.Join(realWorktree, "uncommitted-work.txt"),
		[]byte("live checkout work"), 0o644))

	require.NoError(t, os.Remove(filepath.Join(root, ".git")))

	removed, err := RemoveWorktreeDir(root, aliasWorktree)

	assert.False(t, removed,
		"a `..` after a named component is uninspectable — never lexically cleaned into a leaf af proves gone")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the refusal must stay sentinel-classified so reset PRESERVES the session record")
	assert.DirExists(t, realWorktree, "the live checkout must survive")
	assert.FileExists(t, filepath.Join(realWorktree, "uncommitted-work.txt"),
		"the checkout's contents must survive")
	assert.DirExists(t, leaf, "the registration leaf must survive")
}

// TestRemoveWorktreeDir_RelativePointerLeafGoneStillAdmits is the keep-admitted
// counterpart under the same fixture: the relative pointer resolves to a leaf
// that is provably GONE, so the delete stays admitted — kernel resolution must
// not turn a legitimate orphan into a refusal.
func TestRemoveWorktreeDir_RelativePointerLeafGoneStillAdmits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	sandboxHome(t)
	root, aliasWorktree, realWorktree, leaf := symlinkedParentRelativePointerRepo(t,
		func(t *testing.T, root string) {
			require.NoError(t, os.Remove(filepath.Join(root, ".git")))
		})
	require.NoError(t, os.RemoveAll(leaf))

	removed, err := RemoveWorktreeDir(root, aliasWorktree)

	require.NoError(t, err,
		"the kernel-resolved leaf is proven gone — the orphaned directory is removed")
	assert.True(t, removed)
	assert.NoDirExists(t, realWorktree)
}

// TestRemoveWorktreeDir_RelativePointerWithoutSymlinksAdmits pins the plain
// case: a relative pointer with no symlinked ancestor resolves the same under
// either rule, so a gone leaf still admits and a live leaf still refuses.
func TestRemoveWorktreeDir_RelativePointerWithoutSymlinksAdmits(t *testing.T) {
	sandboxHome(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	runGit(t, base, "init", "-q", "-b", "master", "src")
	runGit(t, src, "commit", "-q", "--allow-empty", "-m", "init")
	bareRoot := filepath.Join(base, "origin.git")
	runGit(t, base, "clone", "-q", "--bare", "src", "origin.git")

	root := filepath.Join(base, "main")
	runGit(t, bareRoot, "worktree", "add", "-q", root, "master")

	deep := filepath.Join(base, "deep", "dir")
	require.NoError(t, os.MkdirAll(deep, 0o755))
	worktreePath := filepath.Join(deep, "wt")
	runGit(t, root, "worktree", "add", "-q", "-b", "af-sess", worktreePath)
	leaf := filepath.Join(bareRoot, "worktrees", "wt")
	require.DirExists(t, leaf)
	require.NoError(t, os.WriteFile(filepath.Join(worktreePath, ".git"),
		[]byte("gitdir: ../../../origin.git/worktrees/wt\n"), 0o644))
	require.NoError(t, os.Remove(filepath.Join(root, ".git")))

	t.Run("live leaf refuses", func(t *testing.T) {
		removed, err := RemoveWorktreeDir(root, worktreePath)
		assert.False(t, removed)
		require.ErrorIs(t, err, ErrWorktreeStillRegistered)
		assert.DirExists(t, worktreePath)
		assert.DirExists(t, leaf)
	})

	t.Run("gone leaf admits", func(t *testing.T) {
		require.NoError(t, os.RemoveAll(leaf))
		removed, err := RemoveWorktreeDir(root, worktreePath)
		require.NoError(t, err)
		assert.True(t, removed)
		assert.NoDirExists(t, worktreePath)
	})
}

// TestVerifyArchivedWorktreePointer_LeafBehindDanglingAncestorRefuses pins the
// archived-pointer note (#8003): the daemon's repo-gone cleanup authority used
// to read a Lstat ENOENT on the admin leaf as gone WITHOUT proveAdminLeafGone,
// so the M2 dangling-ancestor guard never reached it. A leaf whose path reads
// absent through a dead ancestor link is not proven gone — the registry that
// link names may hold the live registration on a volume the stat cannot see.
func TestVerifyArchivedWorktreePointer_LeafBehindDanglingAncestorRefuses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	base := t.TempDir()
	dir := filepath.Join(base, "wt")
	require.NoError(t, os.MkdirAll(dir, 0o755))

	// The pointer names a leaf behind a dangling ancestor: origin.git as a
	// symlink to an unmounted volume. The real registry — moved aside — still
	// holds the live leaf naming this worktree.
	realOrigin := filepath.Join(base, "origin.git-real")
	realLeaf := filepath.Join(realOrigin, "worktrees", "wt")
	require.NoError(t, os.MkdirAll(realLeaf, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(realLeaf, "gitdir"),
		[]byte(filepath.Join(dir, ".git")+"\n"), 0o644))
	dangling := filepath.Join(base, "origin.git")
	require.NoError(t, os.Symlink(filepath.Join(base, "unmounted"), dangling))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git"),
		[]byte("gitdir: "+filepath.Join(dangling, "worktrees", "wt")+"\n"), 0o644))

	err := VerifyArchivedWorktreePointer(dir)

	require.Error(t, err,
		"a leaf that reads absent through a dangling ancestor is not proven gone")
	assert.Contains(t, err.Error(), "could not",
		"the refusal says the leaf's absence could not be proven, not that it is gone")
	assert.DirExists(t, realLeaf, "the live registration must survive")
}

// TestVerifyArchivedWorktreePointer_LeafGoneUnderGenuineAbsenceAdmits is the
// keep-admitted twin: when the admin directory itself is genuinely absent —
// every component above it resolved — the leaf is proven gone and the
// pointer's authorization stands.
func TestVerifyArchivedWorktreePointer_LeafGoneUnderGenuineAbsenceAdmits(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "wt")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	gone := filepath.Join(base, "gone-repo", ".git", "worktrees", "wt")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git"),
		[]byte("gitdir: "+gone+"\n"), 0o644))

	require.NoError(t, VerifyArchivedWorktreePointer(dir),
		"a leaf whose registry is genuinely absent is proven gone — authorization stands")
}

// TestParseGitdirPointerLine_UnresolvableBaseRefuses pins the refusal arm of
// the property: a relative target whose own directory cannot be resolved to
// the kernel's spelling is uninspectable — never lexically joined into a leaf
// af then proves gone.
func TestParseGitdirPointerLine_UnresolvableBaseRefuses(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "vanished")
	got, err := parseGitdirPointerLine("test pointer", filepath.Join(missing, ".git"),
		missing, "gitdir: ../../../origin.git/worktrees/wt\n")

	assert.Empty(t, got)
	require.Error(t, err,
		"a base directory the kernel cannot spell is uninspectable, not a lexical join")
}

// TestParseGitdirPointerLine_RelativeResolvesThroughKernel pins the rule at
// the shared parser: the relative target is joined to the directory's kernel
// spelling, so a `..` climbs the resolved ancestry, not the spelled one.
func TestParseGitdirPointerLine_RelativeResolvesThroughKernel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	base := testguard.CanonicalTempDir(t)
	deep := filepath.Join(base, "deep", "dir", "wt")
	require.NoError(t, os.MkdirAll(deep, 0o755))
	alias := filepath.Join(base, "alias")
	require.NoError(t, os.Symlink(filepath.Join(base, "deep", "dir"), alias))
	spelled := filepath.Join(alias, "wt")

	got, err := parseGitdirPointerLine("test pointer", filepath.Join(spelled, ".git"),
		spelled, "gitdir: ../../../origin.git/worktrees/wt\n")

	require.NoError(t, err)
	assert.Equal(t, filepath.Join(base, "origin.git", "worktrees", "wt"), got,
		"the relative target resolves against the kernel spelling of the .git file's directory")
}

// TestReadWorktreeBackpointer_RelativeResolvesThroughKernel pins the same
// rule on the leaf side: git 2.48+ writes the leaf's `gitdir` backpointer
// relative under worktree.useRelativePaths, and it resolves against the
// kernel spelling of the leaf directory — a leaf reached through a symlinked
// ancestor resolves the same `..` the kernel would.
func TestReadWorktreeBackpointer_RelativeResolvesThroughKernel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	base := testguard.CanonicalTempDir(t)
	realLeaf := filepath.Join(base, "deep", "repo.git", "worktrees", "wt")
	require.NoError(t, os.MkdirAll(realLeaf, 0o755))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(filepath.Join(base, "deep"), link))
	spelledLeaf := filepath.Join(link, "repo.git", "worktrees", "wt")

	// The backpointer git writes relative: from the leaf's kernel spelling
	// deep/repo.git/worktrees/wt to the worktree's .git at deep/wt/.git.
	target := filepath.Join(base, "deep", "wt")
	require.NoError(t, os.MkdirAll(target, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(realLeaf, "gitdir"),
		[]byte("../../../wt/.git\n"), 0o644))

	got, err := readWorktreeBackpointer(spelledLeaf)

	require.NoError(t, err)
	assert.Equal(t, filepath.Join(target, ".git"), got,
		"a relative backpointer resolves against the kernel spelling of the leaf directory")
}

// TestResolveRelativeTarget_DarwinTempDirStaysAdmissible pins the darwin
// hazard the task calls out: /var and /tmp are symlinks into /private, so a
// relative pointer under an honest temp path must still resolve — realpath
// of an existing directory answers everywhere, and the join stays admissible.
func TestResolveRelativeTarget_DarwinTempDirStaysAdmissible(t *testing.T) {
	base := t.TempDir()
	deep := filepath.Join(base, "deep", "dir", "wt")
	require.NoError(t, os.MkdirAll(deep, 0o755))

	got, err := pathutil.ResolveRelativeTarget(deep, "../../../leaf",
		func(p string) (string, error) { return filepath.EvalSymlinks(p) })

	require.NoError(t, err,
		"realpath of an existing temp directory must answer — a symlinked temp root is not a refusal")
	expected := filepath.Join(pathutil.ResolveForCompare(base), "leaf")
	assert.Equal(t, expected, got,
		"the join lands on the kernel spelling — identical file, canonical form")
}

// TestParseGitdirPointerLine_MidTargetDotDotRefuses pins the inside-the-target
// arm at the shared parser (#8059 G1): `hop/..` can only be resolved by
// resolving hop first, so the shape is uninspectable — never textually
// cancelled into a path af then inspects.
func TestParseGitdirPointerLine_MidTargetDotDotRefuses(t *testing.T) {
	base := testguard.CanonicalTempDir(t)
	dir := filepath.Join(base, "wt")
	require.NoError(t, os.MkdirAll(dir, 0o755))

	got, err := parseGitdirPointerLine("test pointer", filepath.Join(dir, ".git"),
		dir, "gitdir: ../hop/../origin.git/worktrees/wt\n")

	assert.Empty(t, got)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "named component",
		"the refusal says the shape is one git never writes, not that any path is absent")
}

// TestReadWorktreeBackpointer_MidTargetDotDotRefuses pins the same arm on the
// leaf side: the leaf's `gitdir` backpointer with a `..` after a named
// component is uninspectable, never textually cleaned.
func TestReadWorktreeBackpointer_MidTargetDotDotRefuses(t *testing.T) {
	base := testguard.CanonicalTempDir(t)
	leaf := filepath.Join(base, "repo.git", "worktrees", "wt")
	require.NoError(t, os.MkdirAll(leaf, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(leaf, "gitdir"),
		[]byte("../../../sub/../wt/.git\n"), 0o644))

	got, err := readWorktreeBackpointer(leaf)

	assert.Empty(t, got)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "named component")
}

// TestReadWorktreeBackpointer_LeadingDotDotStillResolves is the keep-admitted
// twin: the relative backpointer git actually writes — a leading run of `..`
// then only named components — still resolves to the worktree's .git.
func TestReadWorktreeBackpointer_LeadingDotDotStillResolves(t *testing.T) {
	base := testguard.CanonicalTempDir(t)
	leaf := filepath.Join(base, "repo.git", "worktrees", "wt")
	require.NoError(t, os.MkdirAll(leaf, 0o755))
	target := filepath.Join(base, "wt")
	require.NoError(t, os.MkdirAll(target, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(leaf, "gitdir"),
		[]byte("../../../wt/.git\n"), 0o644))

	got, err := readWorktreeBackpointer(leaf)

	require.NoError(t, err)
	assert.Equal(t, filepath.Join(target, ".git"), got)
}

// TestGitfileTarget_RelativeResolvesThroughKernel pins the prune-apply scan's
// own parser (#8059 G5): a relative gitdir resolves against the kernel
// spelling of the gitfile's directory, so a `..` that climbs past a symlinked
// ancestor lands on the dir git names — not the lexical sibling a spelled
// join computes, whose misresolved target then escapes the scan's ownership
// check or pins the wrong path.
func TestGitfileTarget_RelativeResolvesThroughKernel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	base := testguard.CanonicalTempDir(t)
	dir := filepath.Join(base, "deep", "dir")
	root := filepath.Join(dir, "root")
	require.NoError(t, os.MkdirAll(root, 0o755))
	meta := filepath.Join(base, "deep", "meta")
	require.NoError(t, os.MkdirAll(meta, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git"),
		[]byte("gitdir: ../../meta\n"), 0o644))
	alias := filepath.Join(base, "alias")
	require.NoError(t, os.Symlink(dir, alias))

	got, err := gitfileTarget(filepath.Join(alias, "root", ".git"))

	require.NoError(t, err)
	assert.Equal(t, meta, got,
		"the target is the kernel-resolved path — deep/meta, not the spelled alias/meta's lexical climb")
}
