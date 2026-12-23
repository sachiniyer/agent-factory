package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// TestArchiveCleanup_ClaimFencesRestoreButAdmitsPrune is the #6316 Codex P1:
// while the command runs, the path it was handed must stay that session's
// archive. Restore refuses at once with a message naming the cleanup; prune of
// the same session — what the documented command runs — is admitted under the
// claim, and still refuses an archive holding uncommitted work; and restore
// works once the command ends.
func TestArchiveCleanup_ClaimFencesRestoreButAdmitsPrune(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst, id := seedArchivedSession(t, manager, repoID, repoPath, "fenced", "fenced")
	time.Sleep(5 * time.Millisecond)

	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	setArchiveCleanupConfig(manager,
		"touch "+started+"; while [ ! -f "+release+" ]; do sleep 0.05; done", "1ms")

	passDone := make(chan struct{})
	go func() {
		manager.runArchiveCleanupPass(context.Background())
		close(passDone)
	}()
	require.Eventually(t, func() bool { _, err := os.Stat(started); return err == nil },
		10*time.Second, 10*time.Millisecond, "the cleanup command never started")

	begin := time.Now()
	_, _, err := manager.RestoreArchived(RestoreArchivedRequest{Title: "fenced", RepoID: repoID})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "archive cleanup is running for this session (started ")
	assert.Contains(t, err.Error(), "try again when it ends")
	assert.Less(t, time.Since(begin), 5*time.Second, "restore must refuse at once, not wait")

	// The claim admits prune, but prune keeps its own judgment: the archive
	// still holds seedArchivedSession's uncommitted dirty.txt, and the
	// documented cleanup command depends on that refusal.
	resp, err := manager.PruneSessions(PruneSessionsRequest{ID: id, OlderThan: "1ms"})
	require.NoError(t, err)
	require.Empty(t, resp.Candidates)
	require.Len(t, resp.Skipped, 1)
	assert.Equal(t, id, resp.Skipped[0].ID)
	assert.Contains(t, resp.Skipped[0].Reason, "worktree holds content the kept branch does not contain")

	// With that work committed, prune of this session gets through: its verdict
	// does not read the claim as busy, and its admission joins the claim
	// instead of refusing.
	commitFixtureDirty(t, inst.GetWorktreePath())
	resp, err = manager.PruneSessions(PruneSessionsRequest{ID: id, OlderThan: "1ms"})
	require.NoError(t, err)
	require.Len(t, resp.Candidates, 1, "skipped: %+v", resp.Skipped)
	key := daemonInstanceKey(repoID, "fenced")
	require.NoError(t, manager.claimPruneOperation(repoID, key, "fenced", 0, 0))
	manager.releasePruneOperation(key)
	_, _, err = manager.RestoreArchived(RestoreArchivedRequest{Title: "fenced", RepoID: repoID})
	require.ErrorContains(t, err, "archive cleanup is running", "a prune ending must not drop the command's claim")

	require.NoError(t, os.WriteFile(release, nil, 0o600))
	select {
	case <-passDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the pass did not finish after the command ended")
	}
	manager.mu.Lock()
	_, held := manager.killsInFlight[key]
	assert.Empty(t, manager.archiveCleanupClaims)
	manager.mu.Unlock()
	assert.False(t, held, "the claim is released when the command ends")

	_, _, err = manager.RestoreArchived(RestoreArchivedRequest{Title: "fenced", RepoID: repoID})
	require.NoError(t, err)
}

// TestArchiveCleanup_ClaimOutlivesTheCommandWhilePruneRuns: a command that
// times out or is stopped while its prune is still running in the daemon must
// not open the row to restore until that prune ends.
func TestArchiveCleanup_ClaimOutlivesTheCommandWhilePruneRuns(t *testing.T) {
	manager, repoID, _ := newStatusTestManager(t)
	ids := seedArchivedRows(t, manager, repoID, 1)
	key, _, ok := manager.claimArchiveCleanup(ids[0], time.Millisecond)
	require.True(t, ok)
	require.NoError(t, manager.claimPruneOperation(repoID, key, ids[0], 0, 0))
	manager.releaseArchiveCleanup(key)

	manager.mu.Lock()
	err := manager.archiveCleanupBusyLocked(key, ids[0])
	manager.mu.Unlock()
	require.Error(t, err, "the prune under the claim is still running")

	manager.releasePruneOperation(key)
	manager.mu.Lock()
	_, held := manager.killsInFlight[key]
	manager.mu.Unlock()
	assert.False(t, held)
}

// TestArchiveCleanup_ClaimRefusesABusySession: a session another operation
// already holds is not handed to the command.
func TestArchiveCleanup_ClaimRefusesABusySession(t *testing.T) {
	manager, repoID, _ := newStatusTestManager(t)
	ids := seedArchivedRows(t, manager, repoID, 1)
	key := daemonInstanceKey(repoID, ids[0])
	manager.mu.Lock()
	manager.killsInFlight[key] = struct{}{}
	manager.mu.Unlock()
	_, _, ok := manager.claimArchiveCleanup(ids[0], time.Millisecond)
	assert.False(t, ok)
}

// TestArchiveCleanup_CommandGetsTheRowReadUnderTheClaim is the second #6316
// Codex P1: a due session renamed for reuse after the pass took its snapshot
// moves to a new archive path, and the command must be handed that path — the
// old one may by then hold another session's work.
func TestArchiveCleanup_CommandGetsTheRowReadUnderTheClaim(t *testing.T) {
	manager, repoID, _ := archiveCleanupTestManager(t, "true")
	ids := seedArchivedRows(t, manager, repoID, 1)
	id := ids[0]

	prev := archiveCleanupBeforeClaim
	t.Cleanup(func() { archiveCleanupBeforeClaim = prev })
	archiveCleanupBeforeClaim = func(claimID string) {
		// What renameArchivedForReuseLocked does to the row: same id and archive
		// age, new title, branch and archive path, re-keyed under the new title.
		manager.mu.Lock()
		defer manager.mu.Unlock()
		oldKey := daemonInstanceKey(repoID, claimID)
		data := manager.instances[oldKey].ToInstanceData()
		data.Title = claimID + " (archived)"
		data.Branch = "af/renamed"
		data.Worktree.WorktreePath = "/archives/renamed"
		data.Worktree.SessionName = data.Title
		renamed, err := session.FromInstanceData(data)
		require.NoError(t, err)
		delete(manager.instances, oldKey)
		manager.instances[daemonInstanceKey(repoID, data.Title)] = renamed
	}

	var got []session.InstanceData
	stubArchiveCleanupRun(t, func(_ context.Context, _ string, d session.InstanceData, _ []string) error {
		got = append(got, d)
		return nil
	})
	manager.runArchiveCleanupPass(context.Background())

	require.Len(t, got, 1)
	assert.Equal(t, id, got[0].ID)
	assert.Equal(t, "/archives/renamed", got[0].Worktree.WorktreePath)
	assert.Equal(t, "af/renamed", got[0].Branch)
	assert.Equal(t, id+" (archived)", got[0].Title)
}
