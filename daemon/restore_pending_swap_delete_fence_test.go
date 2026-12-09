package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// TestRestorePendingSwap_DeleteFenceRaisedDuringTheOpLockWaitRefusesTheRestore is
// the pending-swap arm of TestRestore_DeleteFenceRaisedDuringTheOpLockWaitRefusesTheRestore.
//
// restorePendingSwapLostSession (#8022) used to be the one restore arm that
// skipped DeleteProject's per-repo delete fence: it waited for the session
// op-lock but never sampled the delete generation, never called
// claimRestoreOperation, and delegated to resumeFromLimitLockedOutcome without
// holding killsInFlight. While it was merely QUEUED on the op-lock the row sat
// at {LiveLost, OpNone} with restoresInFlight empty — exactly the state
// DeleteProject's fail-closed gate cannot see (repoSessionTitlesLocked skips an
// OpNone row and counts no restoresInFlight) — so a delete was free to install
// its fence, and the restore then proceeded under that fence to re-provision the
// sandbox, deliver the swap notice and retire the pending swap, reporting
// ok:true seconds before the delete archived the freshly respawned row and
// deregistered the project. The sibling arms refused in that same state.
//
// The arm now matches its siblings: it samples the delete generation before the
// op-lock wait and calls claimRestoreOperation once it holds the lock, so the
// restore refuses before any state/worktree mutation and names the wait it
// reported at the end of.
func TestRestorePendingSwap_DeleteFenceRaisedDuringTheOpLockWaitRefusesTheRestore(t *testing.T) {
	withOpLockTimeout(t, 500*time.Millisecond)
	manager, repoID, inst, backend := deadCommittedSwapFixture(t)
	key := daemonInstanceKey(repoID, inst.Title)
	before := inst.LifecycleView()
	// Snapshot counts are cumulative across the fixture's own resume, so capture a
	// baseline here and assert the refused restore added NOTHING to it.
	_, respawnBefore, promptsBefore := backend.snapshot()

	// Park the restore behind a peer's op-lock. This is the state the
	// fail-closed gate cannot see — the row is {LiveLost, OpNone} and
	// restoresInFlight is empty — so a delete is free to install its fence, the
	// exact ordering the missing claim left unguarded.
	releasePeer := holdOpLock(t, manager, key)
	parked, resume := parkRestoreAtItsOpLock(t)
	waiting := watchRestoreOpLockWait(t, manager, key)
	restoreDone := make(chan error, 1)
	go func() {
		_, _, err := manager.RestoreSession(RestoreSessionRequest{
			Title: inst.Title, RepoID: repoID, ID: inst.ID,
		})
		restoreDone <- err
	}()
	awaitParkedRestore(t, parked)
	resume()
	awaitRestoreQueuedOnOpLock(t, waiting)

	// Only now is the restore genuinely blocked on the peer's lock. Install
	// DeleteProject's per-repo fence exactly as deleteproject.go does — under
	// m.mu, with the matching generation stamp — so the claim's projectDeletes
	// read and projectDeleteMovedLocked check both land against a real fence.
	manager.mu.Lock()
	if manager.projectDeletes == nil {
		manager.projectDeletes = make(map[string]struct{})
	}
	manager.projectDeletes[repoID] = struct{}{}
	manager.stampProjectDeleteLocked(repoID)
	manager.mu.Unlock()
	require.False(t, killGuardHeld(manager, key),
		"setup: the restore has not claimed yet — it is still queued behind the peer's op-lock")

	// The fence is up and the restore has not been admitted. Let it through.
	releasePeer()
	var restoreErr error
	select {
	case restoreErr = <-restoreDone:
	case <-time.After(30 * time.Second):
		t.Fatal("the restore never returned after the peer released its operation lock")
	}

	require.Error(t, restoreErr, "a restore must not cross an active project-deletion fence")
	assert.Contains(t, restoreErr.Error(), "delet",
		"the refusal must name the deletion that caused it")
	assert.Contains(t, restoreErr.Error(), "after waiting",
		"a refusal reported at the end of an op-lock wait has to say it waited, or the delay reads as a hang")

	// The refused restore mutated nothing: no respawn, no notice, the committed
	// swap still pending, the row still Lost and at OpNone — exactly the sibling
	// arms' post-condition. Snapshot counts are cumulative, so compare to the
	// pre-restore baseline rather than asserting absolute zeros.
	_, respawns, prompts := backend.snapshot()
	require.Equal(t, respawnBefore, respawns, "a refused restore must not re-provision the sandbox")
	require.Equal(t, promptsBefore, prompts, "a refused restore must not deliver the swap notice")
	if _, _, pending := inst.PendingAccountSwap(); !pending {
		t.Fatal("a refused restore retired the committed account swap")
	}
	assert.Equal(t, session.LiveLost, inst.GetLiveness(),
		"the refused restore changed the recorded liveness")
	assert.Equal(t, session.OpNone, inst.GetInFlightOp(),
		"the refused restore left the row busy")
	assert.Equal(t, before, inst.LifecycleView(), "the refused restore mutated the session")
	require.False(t, killGuardHeld(manager, key),
		"a refused restore left an exclusive-operation claim (killsInFlight) behind on the row")
}
