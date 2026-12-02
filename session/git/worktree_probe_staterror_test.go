package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// probeCleanupWorktreePath's fail-closed contract, mirroring the sibling
// bare-layout probe pinned in branch_prune_barelayerr_test.go: every non-ENOENT
// observation (ELOOP, EACCES, EIO, ESTALE, a deadline, …) must surface as a
// failed probe (error) that latches r.unknown, never as (false, nil) "absent".
//
// Before the fix, the answered-error arm collapsed EACCES/EIO/ESTALE into the
// same (false, nil) as a confirmed ENOENT, so cleanup() read the worktree as
// proven-absent and ran `git worktree prune` + `git branch -D` against a state
// the probe never established — orphaning a still-present checkout. The
// doctrine (worktree_presence.go) is explicit: "a stat error other than ENOENT
// … Unknown, never Absent".
func TestProbeCleanupWorktreePath_NonENOENTStatErrorIsFailedProbeNotAbsence(t *testing.T) {
	root := t.TempDir()
	wt := filepath.Join(root, "wt")
	require.NoError(t, os.Mkdir(wt, 0o755))
	gw, err := NewGitWorktreeFromStorage(root, wt, "sess", "branch", "abc123", false, true)
	require.NoError(t, err)

	realStat := cleanupWorktreeStat
	t.Cleanup(func() { cleanupWorktreeStat = realStat })

	// Every non-ENOENT observation must surface as a failed probe (error),
	// never (false, nil). The mechanism is errno-agnostic; ELOOP, EACCES, EIO
	// and ESTALE stand in for the prompt non-ENOENT failures on flaky NFS/FUSE
	// mounts this code's own threat model (bounded_fs.go) is built around, and
	// the deadline row pins the symmetry with the already-correct deadline arm.
	statErrCases := []struct {
		name string
		err  error
	}{
		{"ELOOP", syscall.ELOOP},
		{"EACCES", syscall.EACCES},
		{"EIO", syscall.EIO},
		{"ESTALE", syscall.ESTALE},
		{"deadline", context.DeadlineExceeded},
	}
	for _, tc := range statErrCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			cleanupWorktreeStat = func(path string) (os.FileInfo, error) {
				if path == wt {
					return nil, tc.err
				}
				return realStat(path)
			}
			r := &cleanupRun{g: gw}
			exists, probeErr := r.probeCleanupWorktreePath()
			require.Error(t, probeErr,
				"a non-ENOENT stat error (%v) must surface as a failed probe, never (false, nil)", tc.err)
			assert.False(t, exists)
			assert.True(t, r.unknown,
				"a non-ENOENT stat error (%v) must latch unknown so the destructive gates refuse", tc.err)
			assert.Contains(t, probeErr.Error(), "cannot establish whether worktree path",
				"the refusal must name the unprovable observation")
		})
	}

	// Control: a genuine ENOENT is confirmed absence — (false, nil), unknown NOT
	// latched. This is the only verdict that authorizes prune + branch -D.
	t.Run("ENOENT_is_confirmed_absence", func(t *testing.T) {
		cleanupWorktreeStat = func(string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		}
		r := &cleanupRun{g: gw}
		exists, probeErr := r.probeCleanupWorktreePath()
		require.NoError(t, probeErr, "a genuine ENOENT is confirmed absence, not a failed probe")
		assert.False(t, exists)
		assert.False(t, r.unknown, "ENOENT must not latch unknown — it is proven absence")
	})

	// Control: a healthy, non-symlink path is confirmed present — (true, nil),
	// unknown NOT latched. Inverting the default must not make every cleanup refuse.
	t.Run("present_regular_file_is_confirmed_present", func(t *testing.T) {
		cleanupWorktreeStat = realStat
		r := &cleanupRun{g: gw}
		exists, probeErr := r.probeCleanupWorktreePath()
		require.NoError(t, probeErr)
		assert.True(t, exists)
		assert.False(t, r.unknown)
	})
}

// TestCleanup_UnprovableStatError_LatchesUnknownAndRetainsWorkspace is the
// root-independent regression: an answered-but-unprovable lstat (EACCES here)
// against the worktree path must latch CleanupStateUnknown and refuse the
// destructive sequence (worktree remove, prune, branch -D), leaving the
// directory on disk.
//
// Before the fix the probe returned (false, nil) for the EACCES, so cleanup()
// read the worktree as proven-absent and fell straight through to `git worktree
// prune` + `git branch -D`. A logging fake `git` records every invocation, so
// the destructive commands the buggy path would have issued are observable as
// absence from the log.
func TestCleanup_UnprovableStatError_LatchesUnknownAndRetainsWorkspace(t *testing.T) {
	logDir := t.TempDir()
	issuedLog := filepath.Join(logDir, "issued")
	bin := t.TempDir()
	// A fake git that records every invocation and answers fast for all of
	// them, so the destructive commands the buggy path would have issued are
	// observable as absence from the log.
	script := "#!/bin/sh\necho \"$@\" >> " + issuedLog + "\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	gw, wt := worktreeForCleanup(t)

	realStat := cleanupWorktreeStat
	cleanupWorktreeStat = func(path string) (os.FileInfo, error) {
		if path == wt {
			return nil, syscall.EACCES
		}
		return realStat(path)
	}
	t.Cleanup(func() { cleanupWorktreeStat = realStat })

	state, cleanupErr := gw.Cleanup()

	if state != CleanupStateUnknown {
		t.Fatalf("an unprovable stat error must latch CleanupStateUnknown so the caller retains "+
			"the session record, got %v — a settled run lets the caller delete the record and orphan "+
			"the workspace", state)
	}
	if cleanupErr == nil {
		t.Fatal("the probe's refusal must be reported, not returned as cleanup success")
	}
	if errors.Is(cleanupErr, context.DeadlineExceeded) {
		t.Fatalf("an answered EACCES is not a deadline; the error must not wrap "+
			"DeadlineExceeded: %v", cleanupErr)
	}
	if _, statErr := os.Stat(wt); statErr != nil {
		t.Fatalf("the worktree directory was deleted from a state the probe never established: %v", statErr)
	}

	issued, readErr := os.ReadFile(issuedLog)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatalf("read issued git log: %v", readErr)
	}
	issuedStr := string(issued)
	if strings.Contains(issuedStr, "worktree prune") {
		t.Fatal("cleanup ran `git worktree prune` against unproven absence: git's errno-blind " +
			"prunability check would drop a still-present checkout's registration")
	}
	if strings.Contains(issuedStr, "branch -D") {
		t.Fatal("cleanup ran `git branch -D` against unproven absence, destroying the retained " +
			"workspace's sole ref — unique commits become unreachable")
	}
	if strings.Contains(issuedStr, "worktree remove") {
		t.Fatal("cleanup attempted a `worktree remove` after the probe latched unknown")
	}
}

// TestCleanup_RealEaccesOnWorktreePath_LatchesUnknownAndRetainsRegistrationAndBranch
// is the full end-to-end regression: a real, git-registered worktree on its own
// branch, with the worktree's parent directory made unreadable (EACCES) so both
// af's bounded lstat and git's own existence check see the same errno.
//
// Before the fix the probe collapsed the EACCES to confirmed absence, skipped
// the `worktree remove` block, ran `git worktree prune` — which is errno-blind
// the same way, so it dropped the registration of the still-present checkout —
// and then `git branch -D` succeeded (nothing was "checked out" anymore),
// deleting the sole ref: the directory survived on disk with no registration and
// no branch, and the caller deleted the session record. The workspace is
// permanently orphaned instead of being kept for retry.
//
// Requires a non-root uid (chmod 0 cannot blind root's lstat); skips as root.
func TestCleanup_RealEaccesOnWorktreePath_LatchesUnknownAndRetainsRegistrationAndBranch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod-based EACCES is bypassed by root; this scenario needs a non-root uid")
	}
	sandboxHome(t)
	git := realGitPath(t)
	repoRoot := createGitRepo(t)
	commitInitial(t, repoRoot)

	// A real, registered worktree on its own branch — the destructive steps
	// cleanup() runs against proven absence all target real git state.
	// CanonicalTempDir, not t.TempDir: on the macOS test lane t.TempDir() is
	// under /var/folders, while git resolves the symlink and reports the added
	// worktree under /private/var/folders, so the raw "worktree <path>"
	// assertions below would compare /var/… against /private/var/… and fail
	// before the regression scenario runs. createGitRepo above uses the same
	// canonicalization for identical reason (#1918).
	wtParent := filepath.Join(testguard.CanonicalTempDir(t), "wtparent")
	require.NoError(t, os.MkdirAll(wtParent, 0o755))
	worktreePath := filepath.Join(wtParent, "wt")
	branch := "af-eacces-branch"
	gitOut(t, git, repoRoot, "worktree", "add", "-b", branch, worktreePath)

	// Sanity: the worktree is registered and the branch exists BEFORE the fault.
	require.True(t, refExists(t, repoRoot, branch),
		"sanity: the branch must exist before the fault")
	listedBefore := gitOut(t, git, repoRoot, "worktree", "list", "--porcelain", "-z")
	require.Contains(t, listedBefore, "worktree "+worktreePath,
		"sanity: the worktree must be registered before the fault")

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "sess", branch, "abc123", false, true)
	require.NoError(t, err)

	// Make the worktree path UNREADABLE: lstat of the worktree path sees EACCES,
	// the exact answered-but-unprovable observation the bug collapses to absence.
	require.NoError(t, os.Chmod(wtParent, 0o000))
	t.Cleanup(func() { _ = os.Chmod(wtParent, 0o755) })

	state, cleanupErr := gw.Cleanup()

	// Restore access so the post-conditions can inspect git's real state.
	require.NoError(t, os.Chmod(wtParent, 0o755))

	if state != CleanupStateUnknown {
		t.Fatalf("an EACCES on the worktree path must latch CleanupStateUnknown so the caller "+
			"retains the session record, got %v", state)
	}
	if cleanupErr == nil {
		t.Fatal("the probe's refusal must be reported")
	}
	if errors.Is(cleanupErr, context.DeadlineExceeded) {
		t.Fatalf("an answered EACCES is not a deadline: %v", cleanupErr)
	}

	// THE end-to-end guarantee: the directory, the registration and the branch
	// all survive — nothing destructive ran against unproven absence.
	if _, statErr := os.Stat(worktreePath); statErr != nil {
		t.Fatalf("the worktree directory was deleted from a state the probe never established: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(repoRoot, ".git", "worktrees", "wt")); statErr != nil {
		t.Fatalf("`git worktree prune` dropped the registration leaf of a still-present checkout "+
			"after the probe latched unknown: %v", statErr)
	}
	listedAfter := gitOut(t, git, repoRoot, "worktree", "list", "--porcelain", "-z")
	if !strings.Contains(listedAfter, "worktree "+worktreePath) {
		t.Fatal("the worktree's registration must survive — prune may not drop what the " +
			"unprovable probe never proved gone")
	}
	if !refExists(t, repoRoot, branch) {
		t.Fatal("`git branch -D` deleted the sole ref of a still-present worktree after the probe " +
			"latched unknown — unique commits are now unreachable")
	}
}
