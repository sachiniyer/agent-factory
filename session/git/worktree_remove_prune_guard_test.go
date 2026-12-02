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
