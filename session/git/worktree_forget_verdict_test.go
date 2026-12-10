package git

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// `af sessions kill --forget-record` (#8265) decides eligibility through the
// verdict helpers in worktree_forget_verdict.go. They must return the SAME
// answers the cleanup's own probes return — nil when the cleanup proceeds
// (killable, so the flag refuses), an errWorktreeIdentityMismatch-carrying
// error when the cleanup refuses on identity (eligible), and any other error
// when the probes cannot answer (unproven).

// TombstonedCleanupRefusal: a registered worktree is the cleanup's normal
// case — no refusal, the kill proceeds, so the verdict must be nil.
func TestTombstonedCleanupRefusal_RegisteredWorktreeReturnsNil(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGitInPlaceTest(t, repoRoot, "commit", "--allow-empty", "-m", "init")
	wtPath := filepath.Join(t.TempDir(), "wt-tomb")
	runGitInPlaceTest(t, repoRoot, "worktree", "add", "-b", "af/tomb", wtPath)

	require.NoError(t, TombstonedCleanupRefusal(repoRoot, wtPath))
}

// TombstonedCleanupRefusal: an occupant that still binds to a registration in
// ANOTHER repository is exactly the retarget/foreign case the kill refuses —
// it must come back as the identity class, not as a plain error and never as
// nil (which would mark an unkillable row "killable").
func TestTombstonedCleanupRefusal_ForeignOccupantIsIdentityMismatch(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGitInPlaceTest(t, repoRoot, "commit", "--allow-empty", "-m", "init")

	foreignRoot := createGitRepo(t)
	runGitInPlaceTest(t, foreignRoot, "commit", "--allow-empty", "-m", "init")
	foreignWt := filepath.Join(t.TempDir(), "foreign-wt")
	runGitInPlaceTest(t, foreignRoot, "worktree", "add", "-b", "other/branch", foreignWt)

	err := TombstonedCleanupRefusal(repoRoot, foreignWt)
	require.Error(t, err)
	assert.True(t, IsWorktreeIdentityMismatch(err),
		"a worktree of a different repo at the recorded path is the identity class, got: %v", err)
}

// TombstonedCleanupRefusal: nothing at the recorded path is a proven miss —
// the kill's fallback settles it, so the verdict is nil, not a refusal.
func TestTombstonedCleanupRefusal_AbsentPathReturnsNil(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGitInPlaceTest(t, repoRoot, "commit", "--allow-empty", "-m", "init")

	require.NoError(t, TombstonedCleanupRefusal(repoRoot, filepath.Join(t.TempDir(), "never-existed")))
}

// ArchivedCleanupRefusal: a registered worktree whose branch matches the
// record is a normal kill — nil means "refuse --forget-record, this row can
// be killed normally".
func TestArchivedCleanupRefusal_MatchingBranchReturnsNil(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGitInPlaceTest(t, repoRoot, "commit", "--allow-empty", "-m", "init")
	wtPath := filepath.Join(t.TempDir(), "wt-arch")
	runGitInPlaceTest(t, repoRoot, "worktree", "add", "-b", "af/arch", wtPath)

	require.NoError(t, ArchivedCleanupRefusal(repoRoot, wtPath, "af/arch", ""))
}

// ArchivedCleanupRefusal: git registering the path under a DIFFERENT branch
// than the record carries is the classic identity refusal --forget-record
// serves — the error must carry the sentinel and name the listed branch.
func TestArchivedCleanupRefusal_BranchMismatchIsIdentity(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGitInPlaceTest(t, repoRoot, "commit", "--allow-empty", "-m", "init")
	wtPath := filepath.Join(t.TempDir(), "wt-arch-mismatch")
	runGitInPlaceTest(t, repoRoot, "worktree", "add", "-b", "af/other", wtPath)

	err := ArchivedCleanupRefusal(repoRoot, wtPath, "af/arch", "")
	require.Error(t, err)
	assert.True(t, IsWorktreeIdentityMismatch(err), "branch mismatch is the identity class, got: %v", err)
	assert.Equal(t, "refs/heads/af/other", WorktreeIdentityOccupant(err))
}

// ArchivedCleanupRefusal: a directory git does not register as a worktree is
// not provably the session's archive — identity class naming the occupant
// kind, so the output can say "unregistered".
func TestArchivedCleanupRefusal_UnregisteredDirectoryIsIdentity(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGitInPlaceTest(t, repoRoot, "commit", "--allow-empty", "-m", "init")

	stranger := filepath.Join(t.TempDir(), "stranger")
	require.NoError(t, os.MkdirAll(stranger, 0755))

	err := ArchivedCleanupRefusal(repoRoot, stranger, "af/arch", "")
	require.Error(t, err)
	assert.True(t, IsWorktreeIdentityMismatch(err), "unregistered occupant is the identity class, got: %v", err)
	assert.Equal(t, "unregistered directory", WorktreeIdentityOccupant(err))
}

// ArchivedCleanupRefusal: a conclusive ENOENT at the recorded path means the
// archive is already dealt with — the kill settles the record, so nil.
func TestArchivedCleanupRefusal_AbsentPathReturnsNil(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGitInPlaceTest(t, repoRoot, "commit", "--allow-empty", "-m", "init")

	require.NoError(t, ArchivedCleanupRefusal(repoRoot, filepath.Join(t.TempDir(), "gone"), "af/arch", ""))
}

// ArchivedCleanupRefusal: a symlink at the recorded path is the identity
// class — the archive never wrote an alias, so the occupant is not provably
// the session's.
func TestArchivedCleanupRefusal_SymlinkIsIdentity(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGitInPlaceTest(t, repoRoot, "commit", "--allow-empty", "-m", "init")

	target := filepath.Join(t.TempDir(), "real-dir")
	require.NoError(t, os.MkdirAll(target, 0755))
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(target, link))

	err := ArchivedCleanupRefusal(repoRoot, link, "af/arch", "")
	require.Error(t, err)
	assert.True(t, IsWorktreeIdentityMismatch(err), "a symlink occupant is the identity class, got: %v", err)
	assert.Equal(t, "a symlink", WorktreeIdentityOccupant(err))
}

// ArchivedCleanupRefusal: when the origin repo itself cannot be proven
// present, the verdict is neither killable nor identity — a plain
// (non-sentinel) error so --forget-record refuses as unproven.
func TestArchivedCleanupRefusal_GoneOriginIsUnproven(t *testing.T) {
	sandboxHome(t)
	wtPath := filepath.Join(t.TempDir(), "wt")
	require.NoError(t, os.MkdirAll(wtPath, 0755))

	err := ArchivedCleanupRefusal(filepath.Join(t.TempDir(), "no-such-repo"), wtPath, "af/arch", "")
	require.Error(t, err)
	assert.False(t, IsWorktreeIdentityMismatch(err),
		"an unproven origin is not the identity class, got: %v", err)
}

// OccupantBranchAt reports the checked-out branch of a real worktree — the
// "occupant" the --forget-record output names.
func TestOccupantBranchAt_ReportsWorktreeBranch(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGitInPlaceTest(t, repoRoot, "commit", "--allow-empty", "-m", "init")
	wtPath := filepath.Join(t.TempDir(), "wt-branch")
	runGitInPlaceTest(t, repoRoot, "worktree", "add", "-b", "af/occupant", wtPath)

	branch, ok := OccupantBranchAt(wtPath)
	require.True(t, ok)
	assert.Equal(t, "af/occupant", branch)
}

// OccupantBranchAt declines to name a branch for a detached HEAD, a non-git
// directory, a missing path, and an empty path — all print "unregistered".
func TestOccupantBranchAt_NoBranchForNonWorktreeAnswers(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGitInPlaceTest(t, repoRoot, "commit", "--allow-empty", "-m", "init")
	wtPath := filepath.Join(t.TempDir(), "wt-detached")
	runGitInPlaceTest(t, repoRoot, "worktree", "add", "--detach", wtPath)

	if branch, ok := OccupantBranchAt(wtPath); ok || branch != "" {
		t.Errorf("detached HEAD must not name a branch, got %q", branch)
	}
	plainDir := filepath.Join(t.TempDir(), "plain")
	require.NoError(t, os.MkdirAll(plainDir, 0755))
	if branch, ok := OccupantBranchAt(plainDir); ok || branch != "" {
		t.Errorf("a non-git directory must not name a branch, got %q", branch)
	}
	if branch, ok := OccupantBranchAt(filepath.Join(t.TempDir(), "missing")); ok || branch != "" {
		t.Errorf("a missing path must not name a branch, got %q", branch)
	}
	if branch, ok := OccupantBranchAt(""); ok || branch != "" {
		t.Errorf("an empty path must not name a branch, got %q", branch)
	}
}
