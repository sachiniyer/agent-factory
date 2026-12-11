package git

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// #8265 Q1 — an agent that ran `git checkout <other>` inside its own worktree
// before the archive leaves the registration's branch spelling different from
// the record's. The kill-side branch check alone cannot tell that occupant from
// a foreign worktree parked at the path, but the leaf's af-archive-nonce can:
// it is the identity a `git worktree add` cannot reproduce. The registered-only
// cleanup must accept the nonce as the stronger proof, and must keep refusing —
// as a needs-operator identity refusal — when no nonce was recorded.
// =============================================================================

// The genuine archive is admitted by its nonce even though the registration
// reports the branch the agent moved to, not the record's. Before the nonce
// path this run refused on the branch mismatch every retry — the stuck kill.
func TestCleanupRegisteredOnly_AgentSwitchedBranchAdmittedByNonce(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	wt := filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/orig", wt)
	nonce, err := StampArchiveNonce(wt)
	require.NoError(t, err)

	// The agent switched branches inside its own worktree: the registration
	// leaf still carries the archive nonce, but `worktree list` now reports
	// refs/heads/agent/other for the recorded branch siyer/orig.
	gitIn(t, wt, "checkout", "-b", "agent/other")

	gw := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      wt,
		branchName:        "siyer/orig",
		branchCreatedByUs: true,
	}
	gw.SetArchiveNonce(nonce)

	state, err := gw.CleanupRegisteredOnly()

	require.NoError(t, err, "the archive nonce proves the occupant despite the moved branch")
	assert.Equal(t, CleanupSettled, state)
	assert.NoDirExists(t, wt)
}

// The same switched-branch worktree WITHOUT a recorded nonce has no proof the
// occupant is the archived original — a re-created worktree could carry the
// same shape — so it must still refuse, and the refusal must carry the
// identity sentinel the kill retry classifies as needs-operator.
func TestCleanupRegisteredOnly_BranchMismatchWithoutNonceStaysAnIdentityRefusal(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	wt := filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/orig", wt)
	gitIn(t, wt, "checkout", "-b", "agent/other")

	gw := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      wt,
		branchName:        "siyer/orig",
		branchCreatedByUs: true,
	}

	state, err := gw.CleanupRegisteredOnly()

	assert.Equal(t, CleanupStateUnknown, state, "the unprovable occupant is retained")
	require.Error(t, err)
	assert.True(t, IsWorktreeIdentityMismatch(err),
		"the refusal must be classified needs-operator, not retried forever")
	assert.DirExists(t, wt, "nothing unprovable is deleted")
}

// A recorded nonce that does NOT match the leaf's — a worktree genuinely
// re-created at the archived path — refuses as an identity mismatch, not a
// retryable failure.
func TestCleanupRegisteredOnly_WrongNonceRefusesAsIdentity(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	wt := filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/orig", wt)
	gitIn(t, wt, "checkout", "-b", "agent/other")

	gw := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      wt,
		branchName:        "siyer/orig",
		branchCreatedByUs: true,
	}
	gw.SetArchiveNonce("not-the-leaf-nonce")

	state, err := gw.CleanupRegisteredOnly()

	assert.Equal(t, CleanupStateUnknown, state)
	require.Error(t, err)
	assert.True(t, IsWorktreeIdentityMismatch(err))
	assert.DirExists(t, wt)
}

// A nonce READ that fails without answering ENOENT — EIO, ESTALE, a directory
// in the file's place — is unknown, not mismatch: the filesystem may heal, so
// the failure must stay retryable rather than retiring needs-operator (#8265
// Codex P2).
func TestVerifyArchiveOccupant_UnreadableNonceIsRetryableNotIdentity(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	wt := filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/orig", wt)
	nonce, err := StampArchiveNonce(wt)
	require.NoError(t, err)

	leaf, err := registrationLeaf(wt)
	require.NoError(t, err)
	noncePath := filepath.Join(leaf, archiveNonceFile)
	require.NoError(t, os.Remove(noncePath))
	require.NoError(t, os.Mkdir(noncePath, 0o755))

	err = VerifyArchiveOccupant(wt, nonce, time.Now())
	require.Error(t, err)
	assert.False(t, IsWorktreeIdentityMismatch(err),
		"an unreadable nonce is a retryable failure, not identity proof")
}

// A replacement directory that copied the genuine archive's `.git` pointer
// resolves to the stamped leaf, so the nonce matches — but the leaf's
// backpointer still names the original, not this occupant. The nonce proof
// must not skip the binding check (#8265 Codex P2).
func TestCleanupRegisteredOnly_CopiedPointerDoesNotBindToNonce(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	orig := filepath.Join(base, "orig")
	wt := filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/orig", orig)
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/other", wt)
	nonce, err := StampArchiveNonce(orig)
	require.NoError(t, err)

	// The occupant at the archived path borrows the original's pointer: wt's
	// .git now names orig's leaf, whose backpointer still names orig — the
	// listing keeps wt registered through its own leaf all the same.
	pointer, err := os.ReadFile(filepath.Join(orig, ".git"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(wt, ".git"), pointer, 0o644))

	gw := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      wt,
		branchName:        "siyer/orig",
		branchCreatedByUs: true,
	}
	gw.SetArchiveNonce(nonce)

	state, err := gw.CleanupRegisteredOnly()

	assert.Equal(t, CleanupStateUnknown, state)
	require.Error(t, err)
	assert.True(t, IsWorktreeIdentityMismatch(err),
		"a nonce that verifies without binding the path is not proof of this occupant")
	assert.DirExists(t, wt)
}

// A directory provably AT the path that carries no .git pointer is a
// conclusive "not a linked worktree" — an identity refusal that retires the
// kill as needs-operator, not a retryable unknown (#8265).
func TestVerifyRegisteredWorktreeOccupant_MissingPointerIsIdentity(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	dir := filepath.Join(base, "plain-dir")
	require.NoError(t, os.MkdirAll(dir, 0o755))

	err := VerifyRegisteredWorktreeOccupant(dir, repoRoot)
	require.Error(t, err)
	assert.True(t, IsWorktreeIdentityMismatch(err),
		"a provably-present occupant with no .git pointer is conclusively not a worktree")
}

// A regular file occupying the recorded worktree path cannot host a `.git`
// pointer — opening <path>/.git fails with ENOTDIR, not ENOENT. Before the
// fix pointerGoneIsIdentityMismatch matched only os.ErrNotExist, so the raw
// ENOTDIR escaped classification and the kill retry treated it as a retryable
// "cannot verify" forever (#8266 follow-up). A file-shaped occupant is
// conclusive "not a linked worktree": the refusal must carry the identity
// sentinel so the kill retires the retry and stamps needs-operator.
func TestVerifyRegisteredWorktreeOccupant_FileOccupantIsIdentity(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	file := filepath.Join(base, "plain-file")
	require.NoError(t, os.WriteFile(file, []byte("not a worktree"), 0o644))

	err := VerifyRegisteredWorktreeOccupant(file, repoRoot)
	require.Error(t, err)
	assert.True(t, IsWorktreeIdentityMismatch(err),
		"a file at the worktree path is conclusively not a linked worktree")
}

// Control for the file-occupant fix: a file in an ANCESTOR of the recorded path
// (not the leaf) makes the `.git` open fail with the same ENOTDIR, but the
// worktree path itself does not resolve — the error was reported while the
// ancestor was dead, a failed observation rather than a conclusive occupant
// verdict. It must stay retryable so the kill does not retire on a transient
// dangling-ancestor state (#8003 F2, #8265).
func TestVerifyRegisteredWorktreeOccupant_DanglingAncestorStaysRetryable(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	// A regular file ABOVE the leaf: the leaf path sits below a non-directory
	// component, so os.Stat of the leaf returns ENOTDIR too (it cannot resolve).
	ancestor := filepath.Join(base, "ancestor-file")
	require.NoError(t, os.WriteFile(ancestor, []byte("blocks the path"), 0o644))
	dangling := filepath.Join(ancestor, "wt")

	err := VerifyRegisteredWorktreeOccupant(dangling, repoRoot)
	require.Error(t, err)
	assert.False(t, IsWorktreeIdentityMismatch(err),
		"a dangling ancestor is a failed observation, not conclusive — stays retryable")
}

// End-to-end through the real kill flow (#8266 follow-up): a registered
// worktree whose directory was replaced by a regular file at exactly the
// recorded path. git still lists the registration (prunable — "gitdir file
// points to a non-existent location"), so the occupant-binding check is reached
// with listed=true, and the file makes <path>/.git open fail with ENOTDIR.
// Before the fix the raw ENOTDIR escaped classification, so CleanupRegisteredOnly
// returned a retryable refusal forever — invisible to af doctor, never retired.
// The refusal must carry the identity sentinel so the kill retry retires and
// marks the row needs-operator, and the file occupant must be left untouched.
func TestCleanupRegisteredOnly_FileOccupantIsIdentity(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	wt := filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/orig", wt)

	// Replace the worktree directory with a regular file at the same path.
	require.NoError(t, os.RemoveAll(wt))
	require.NoError(t, os.WriteFile(wt, []byte("not a worktree"), 0o644))

	gw := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      wt,
		branchName:        "siyer/orig",
		branchCreatedByUs: true,
	}

	state, err := gw.CleanupRegisteredOnly()

	assert.Equal(t, CleanupStateUnknown, state, "the file-shaped occupant is retained")
	require.Error(t, err)
	assert.True(t, IsWorktreeIdentityMismatch(err),
		"a file at the worktree path must retire the kill as needs-operator, not retry forever")
	fi, ferr := os.Stat(wt)
	require.NoError(t, ferr, "the file occupant is left in place")
	assert.False(t, fi.IsDir(), "nothing unprovable is deleted")
}

// A nonce-admitted archive whose agent detached HEAD and committed inside its
// own worktree holds a commit reachable only through the registration leaf's
// reflog — which `git worktree remove` destroys with the leaf. The nonce
// proves the directory is this session's but cannot rescue that commit, so
// cleanup must refuse as needs-operator, naming the sha the operator has to
// rescue (#8265 review).
func TestCleanupRegisteredOnly_DetachedUnreachableCommitRefused(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	wt := filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/orig", wt)
	nonce, err := StampArchiveNonce(wt)
	require.NoError(t, err)

	// The agent detached HEAD inside its own worktree and committed there:
	// no ref contains the new commit — the leaf's HEAD reflog is the only
	// path to it.
	gitIn(t, wt, "checkout", "--detach", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(wt, "rescue.txt"), []byte("keep me"), 0o644))
	gitIn(t, wt, "add", "rescue.txt")
	gitIn(t, wt, "commit", "-qm", "detached work")
	sha := gitIn(t, wt, "rev-parse", "HEAD")

	gw := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      wt,
		branchName:        "siyer/orig",
		branchCreatedByUs: true,
	}
	gw.SetArchiveNonce(nonce)

	state, err := gw.CleanupRegisteredOnly()

	assert.Equal(t, CleanupStateUnknown, state, "the unrescued commit is retained")
	require.Error(t, err)
	assert.True(t, IsWorktreeIdentityMismatch(err),
		"the refusal must be the needs-operator class")
	assert.Contains(t, err.Error(), sha,
		"the refusal names the commit the operator has to rescue")
	assert.DirExists(t, wt, "nothing that strands the commit is deleted")
}

// A detached HEAD at a commit some ref still contains — mid-rebase back at the
// branch tip, say — survives the leaf's removal, so the nonce admission stands.
func TestCleanupRegisteredOnly_DetachedReachableCommitStillAdmitted(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	base := testguard.CanonicalTempDir(t)
	wt := filepath.Join(base, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "siyer/orig", wt)
	nonce, err := StampArchiveNonce(wt)
	require.NoError(t, err)

	// Detached at the branch tip: refs/heads/siyer/orig still contains it.
	gitIn(t, wt, "checkout", "--detach", "HEAD")

	gw := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      wt,
		branchName:        "siyer/orig",
		branchCreatedByUs: true,
	}
	gw.SetArchiveNonce(nonce)

	state, err := gw.CleanupRegisteredOnly()

	require.NoError(t, err, "a reachable detached commit needs no rescue")
	assert.Equal(t, CleanupSettled, state)
	assert.NoDirExists(t, wt)
}
