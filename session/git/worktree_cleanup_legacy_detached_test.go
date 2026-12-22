package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// Legacy archived rows (branchName == "" and archiveNonce == "") predate both
// identity fields. The occupant/backpointer binding alone admits them in
// requireRegisteredBranchMatch, so the unreachable-detached-HEAD rescue guard
// MUST run for that admission path too — not only for the nonce-admitted arm —
// or a detached HEAD at a commit no ref contains is silently destroyed by
// `git worktree remove -f` deleting the registration leaf (the commit's only
// reflog root). These tests pin the hoisted guard for the legacy branchless
// path on both the kill (CleanupRegisteredOnly) and the verdict twin
// (ArchivedCleanupRefusal).
// =============================================================================

// A legacy branchless row whose occupant is detached at a commit no ref
// contains must be refused — the same identity refusal the nonce-admitted arm
// produces for the identical filesystem state. Before the fix the guard ran
// only inside the nonce arm, so this row was admitted (CleanupSettled) and the
// worktree, leaf, and eventually the commit were destroyed.
func TestCleanupRegisteredOnly_LegacyRowDetachedUnreachableCommitRefused(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	wt := filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/orig", wt)

	// The agent detached HEAD inside its own worktree and committed there:
	// no ref contains the new commit — the leaf's HEAD reflog is the only
	// path to it.
	gitIn(t, wt, "checkout", "--detach", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(wt, "rescue.txt"), []byte("keep me"), 0o644))
	gitIn(t, wt, "add", "rescue.txt")
	gitIn(t, wt, "commit", "-qm", "detached work")
	sha := gitIn(t, wt, "rev-parse", "HEAD")

	// Legacy row: no nonce, no branch name — the shape of an archive
	// persisted before either identity field was recorded.
	gw := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      wt,
		branchName:        "",
		branchCreatedByUs: true,
	}

	state, err := gw.CleanupRegisteredOnly()

	assert.Equal(t, CleanupStateUnknown, state, "the unrescued commit is retained")
	require.Error(t, err)
	assert.True(t, IsWorktreeIdentityMismatch(err),
		"the refusal must be the needs-operator class")
	assert.Contains(t, err.Error(), sha,
		"the refusal names the commit the operator has to rescue")
	assert.DirExists(t, wt, "the worktree directory is retained")

	// The registration leaf is the commit's only reflog root — it must
	// survive so the commit stays reachable and the operator can rescue it.
	leaf, leafErr := registrationLeaf(wt)
	require.NoError(t, leafErr)
	assert.DirExists(t, leaf, "the registration leaf is retained")

	// With the leaf retained, its reflog keeps the commit reachable, so a
	// prune must not collect it. Before the fix the leaf was deleted and the
	// commit was destroyed here.
	require.Empty(t, gitRefsContaining(t, repoRoot, sha),
		"no ref should contain the detached commit — that is why the leaf is its only root")
	runGit(t, repoRoot, "prune", "--expire=now")
	assert.Equal(t, "commit", gitObjectType(t, repoRoot, sha),
		"the detached commit must survive pruning while the leaf is retained")
}

// A legacy branchless row whose detached HEAD sits at a commit some ref still
// contains (the branch tip) survives the leaf's removal, so admission stands —
// the guard does not over-protect reachable commits.
func TestCleanupRegisteredOnly_LegacyRowDetachedReachableCommitStillAdmitted(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	wt := filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/orig", wt)

	// Detached at the branch tip: refs/heads/siyer/orig still contains it.
	gitIn(t, wt, "checkout", "--detach", "HEAD")

	// Legacy row: no nonce, no branch name.
	gw := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      wt,
		branchName:        "",
		branchCreatedByUs: true,
	}

	state, err := gw.CleanupRegisteredOnly()

	require.NoError(t, err, "a reachable detached commit needs no rescue")
	assert.Equal(t, CleanupSettled, state)
	assert.NoDirExists(t, wt)
}

// A legacy branchless row whose HEAD is attached (the normal case for a row
// that never detached) is admitted — the guard is a no-op for attached HEADs.
// This is the regression guard for the existing legacy-row killability pinned
// by TestKillSession_ArchivedLegacyNoBranchStaysKillable.
func TestCleanupRegisteredOnly_LegacyRowAttachedHeadAdmitted(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	wt := filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/orig", wt)

	// HEAD is attached to siyer/orig — the normal state.
	gw := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      wt,
		branchName:        "",
		branchCreatedByUs: true,
	}

	state, err := gw.CleanupRegisteredOnly()

	require.NoError(t, err, "an attached HEAD on a legacy row is killable")
	assert.Equal(t, CleanupSettled, state)
	assert.NoDirExists(t, wt)
}

// Verdict twin: a legacy branchless row whose occupant is detached at a commit
// no ref contains must produce the same identity refusal the kill produces, so
// `af sessions kill --forget-record` refuses to drop the record.
func TestArchivedCleanupRefusal_LegacyRowDetachedUnreachableCommitRefused(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	wt := filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/orig", wt)

	gitIn(t, wt, "checkout", "--detach", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(wt, "rescue.txt"), []byte("keep me"), 0o644))
	gitIn(t, wt, "add", "rescue.txt")
	gitIn(t, wt, "commit", "-qm", "detached work")
	sha := gitIn(t, wt, "rev-parse", "HEAD")

	// Legacy row: no nonce, no branch name.
	err := ArchivedCleanupRefusal(repoRoot, wt, "", "")

	require.Error(t, err)
	assert.True(t, IsWorktreeIdentityMismatch(err),
		"the verdict must match the kill's identity refusal")
	assert.Contains(t, err.Error(), sha,
		"the verdict names the commit the operator has to rescue")
	assert.DirExists(t, wt, "the verdict deletes nothing")
}

// Verdict twin: a legacy branchless row whose detached HEAD is at a commit a
// ref still contains is admitted — the verdict returns nil so --forget-record
// refuses to drop the record (the row is normally killable).
func TestArchivedCleanupRefusal_LegacyRowDetachedReachableCommitStillAdmitted(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	wt := filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/orig", wt)

	// Detached at the branch tip: refs/heads/siyer/orig still contains it.
	gitIn(t, wt, "checkout", "--detach", "HEAD")

	// Legacy row: no nonce, no branch name.
	err := ArchivedCleanupRefusal(repoRoot, wt, "", "")

	require.NoError(t, err, "a reachable detached commit needs no rescue — verdict is nil")
}

// gitObjectType runs `git cat-file -t <sha>` and returns the trimmed type.
func gitObjectType(t *testing.T, repoRoot, sha string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", repoRoot, "cat-file", "-t", sha)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git cat-file -t %s: %s", sha, string(out))
	return strings.TrimSpace(string(out))
}

// gitRefsContaining runs `git for-each-ref --contains <sha>` and returns the
// trimmed output — empty when no ref contains the commit.
func gitRefsContaining(t *testing.T, repoRoot, sha string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", repoRoot, "for-each-ref", "--contains", sha)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git for-each-ref --contains %s: %s", sha, string(out))
	return strings.TrimSpace(string(out))
}
