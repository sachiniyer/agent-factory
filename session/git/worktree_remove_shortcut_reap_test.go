package git

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRemoveWorktreeDir_RegistersNothingReapsWorktreeWriterBeforeRemoval is the
// #2025 regression for the "registers nothing" shortcut in RemoveWorktreeDir
// (session/git/worktree_remove.go): when the user has de-git'd, moved, unmounted
// or deleted the repo root while the session worktree directory remains, the
// shortcut deletes AF's orphaned worktree through os.RemoveAll. Before the fix
// it ran that delete with NO writer reap — the one destructive path in the
// package without one (the main removal path, GitWorktree.Cleanup, the
// relocation source reap and the repo-gone cleanup all reap first). A live
// writer whose cwd sat inside the worktree therefore raced the bare os.RemoveAll,
// beat it ("directory not empty"), and survived to keep repopulating the tree,
// while the shortcut's plain, unclassified error let `af reset` delete the
// session record and orphan the leftover directory with no record to plan a
// re-run from — the record-loss outcome the sibling classifications (#2531,
// #2117) exist to prevent.
//
// The fix reaps via reapWorktreeWriters (the same call the main removal path
// makes) after BoundedStat proves the path present and before os.RemoveAll,
// refusing on an UNRESOLVED reap root exactly as the main path does
// (worktreeStalledError so the session record is retained). The reap resolves
// only the worktree path, never the (missing) repo root, so the de-git'd repo
// root does not hinder it. This test pins the reap on the shortcut branch
// end-to-end through RemoveWorktreeDir: a detached survivor cwd'd in the
// worktree must be killed before the delete runs, so the removal succeeds
// cleanly — the same property TestCleanup_ReapsSurvivingWriterBeforeRemoval
// pins for the kill path.
func TestRemoveWorktreeDir_RegistersNothingReapsWorktreeWriterBeforeRemoval(t *testing.T) {
	// Runs on darwin as of #2050: proctree grew a working-directory backend
	// (proc_info(PROC_PIDVNODEPATHINFO)), so the cwd-based writer reap is live
	// on macOS rather than no-opping. If it fails here, suspect the syscall
	// path in proctree_darwin.go before suspecting the reap.
	sandboxHome(t)
	// Build the registers-nothing shape: the recorded root is a bare origin's
	// linked worktree, and the session worktree `wt` is registered under the
	// bare's shared worktrees/ registry. De-git'ing the recorded root (removing
	// its .git) makes repoRegistersNothing true — the shortcut this test pins.
	root, worktreePath, leaf := bareLinkedDeGittedRootRepo(t, func(t *testing.T, root string) {
		require.NoError(t, os.Remove(filepath.Join(root, ".git")))
	})
	// Drop the registration leaf so proveOccupantRegistrationGone admits the
	// delete and the flow reaches the shortcut's BoundedStat (and, post-fix, the
	// reap just below it): a live leaf would block at the proof above.
	require.NoError(t, os.RemoveAll(leaf))

	// A node_modules-style untracked tree gives the removal real work to do, so
	// a surviving writer has a window to race it — the shape the bug needs to be
	// deterministic. (With the reap in place the writer is gone before the
	// delete, so this only strengthens the race the fix removes.)
	seedLargeUntrackedTree(t, filepath.Join(worktreePath, "packages", "node_modules"))

	// A real, detached (own process group) survivor whose cwd is the worktree,
	// standing in for an installer/dev-server that outlived the session kill. It
	// keeps writing into the worktree AND beats a heartbeat to an absolute path
	// OUTSIDE it. The heartbeat is what makes the test sound: it means the
	// writer can only ever exit by being SIGNALLED, never by "its files
	// vanished" — so a closed exit channel unambiguously means the reap killed
	// it, not that the shortcut's os.RemoveAll deleted the tree out from under
	// a shell that then self-terminated.
	heartbeat := filepath.Join(t.TempDir(), "heartbeat")
	exited := startWorktreeWriter(t, worktreePath, heartbeat)

	// Prove the writer is actually alive and running before the removal starts,
	// so a pass can only mean the reap killed a LIVE writer — not that we raced
	// an idle one that had already exited.
	requireEventually(t, 5*time.Second, func() bool {
		_, err := os.Stat(heartbeat)
		return err == nil
	}, "the survivor never started running")

	removed, err := RemoveWorktreeDir(root, worktreePath)

	// THE fail-first assertion: the shortcut must have reaped the survivor
	// before os.RemoveAll, the same race the main path guards. Before the fix
	// the writer was never signalled (the shortcut had no reap), so it kept
	// looping and this wait timed out — the bug's smoking gun.
	select {
	case <-exited:
		// Reaped — the writer process exited during removal.
	case <-time.After(5 * time.Second):
		t.Fatal("the registers-nothing shortcut did not reap the surviving writer (#2025): " +
			"a process still cwd'd in the worktree outlived the shortcut's bare os.RemoveAll " +
			"and can race the delete")
	}

	// With the writer gone, the removal is no longer racing anything, so it must
	// have fully succeeded and left no orphan — the same outcome the main path
	// reaches with its reap.
	require.NoError(t, err, "with the writer reaped, the shortcut must remove the tree cleanly")
	assert.True(t, removed, "the shortcut must report it removed the directory")
	assert.NoDirExists(t, worktreePath,
		"the worktree must be fully removed once the surviving writer has been reaped (#2025)")
}

// TestRemoveWorktreeDir_RegistersNothingShortcutReapStallRefuses pins the
// failure-classification half of the #2025 shortcut reap fix: when the reap on
// the registers-nothing branch cannot resolve its root (a stalled mount), the
// refusal must wrap ErrWorktreeStillRegistered + ErrWorktreeRemovalTimedOut
// exactly as the main path's do (worktreeStalledError), so `af reset` RETAINS
// the session record rather than deleting it on an unclassified plain error
// and orphaning the leftover directory — the record-loss outcome the sibling
// classifications (#2531, #2117) exist to prevent. The bug's shortcut returned
// a plain error because it had no reap at all; the fix's reap refusal must
// classify. This mirrors TestRemoveWorktreeDirStalledReapResolveRefuses (the
// main path) on the shortcut branch end-to-end through RemoveWorktreeDir.
func TestRemoveWorktreeDir_RegistersNothingShortcutReapStallRefuses(t *testing.T) {
	sandboxHome(t)
	// The registers-nothing shape: the recorded root is de-git'd, so
	// repoRegistersNothing is true and the flow takes the shortcut.
	root, worktreePath, leaf := bareLinkedDeGittedRootRepo(t, func(t *testing.T, root string) {
		require.NoError(t, os.Remove(filepath.Join(root, ".git")))
	})
	// Drop the registration leaf so proveOccupantRegistrationGone admits the
	// delete and the flow reaches the shortcut's BoundedStat, then the reap.
	require.NoError(t, os.RemoveAll(leaf))

	// Stall the reap's bounded resolve of the worktree path, the way an
	// EvalSymlinks on a dead mount does. BoundedStat above (os.Stat under a
	// deadline) and the proof layer's pathutil.ResolveForCompare take the real
	// resolver, so ONLY the reap's resolve blocks — pinning the stall to the
	// shortcut's new reap step, not an earlier one.
	stallResolveAt(t, worktreePath)
	useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)

	done := make(chan error, 1)
	start := time.Now()
	go func() { _, err := RemoveWorktreeDir(root, worktreePath); done <- err }()

	select {
	case err := <-done:
		require.Error(t, err,
			"an unresolved reap root on the shortcut must refuse the removal, never remove around it")
		assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
			"the shortcut's reap refusal must classify as still-registered so reset keeps the record, got %v", err)
		assert.True(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
			"the shortcut's reap refusal must carry the timed-out classification so reset distinguishes a stall from a lock, got %v", err)
		assert.Contains(t, err.Error(), worktreePath,
			"the operator must be told WHICH worktree could not be removed")
		assert.Less(t, time.Since(start), 30*time.Second,
			"the stalled resolve must be abandoned at its deadline, not waited on")
		assert.DirExists(t, worktreePath,
			"a refused removal must not delete the directory the reap could not clear")
	case <-time.After(60 * time.Second):
		t.Fatal("RemoveWorktreeDir HUNG on the registers-nothing shortcut's stalled reap resolve: " +
			"the unbounded EvalSymlinks walk wedges `af reset` before os.RemoveAll")
	}
}
