package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// `prune --apply --forget-record` and `af sessions kill --forget-record` both
// drop the session record through one shared tail, forgetSessionRecordDrop
// (#8286). The kill-retry/needs-operator bookkeeping the tail claims to drop is
// keyed by repo+title (daemonInstanceKey), so a retired schedule that outlives its
// tombstone is inherited by the next session to reuse that title — and a retired
// CleanupRetry's Due() is false forever, so finishUserKill's pacing gate returns
// silently on every poll thereafter. The RPC path cleared killRetries[key] in its
// own defer; the prune path ran the shared tail without that line, leaking the
// schedule.

// bookRetiredKillRetryForTest seeds a retired kill-retry entry through the real
// booking path, exactly as finishUserKill does when a tombstone's teardown
// refuses with a needs-operator-class error: noteKillRetryFailure books the
// failure, retires the schedule (ErrCleanupHandleUnusable cannot heal by
// retrying), and stamps the durable mark that makes the row forget-eligible.
func bookRetiredKillRetryForTest(t *testing.T, m *Manager, repoID, title, id string) *session.Instance {
	t.Helper()
	key := daemonInstanceKey(repoID, title)
	m.mu.Lock()
	inst := m.instances[key]
	m.mu.Unlock()
	require.NotNil(t, inst, "the tombstoned row must materialize before booking the retry")
	m.noteKillRetryFailure(repoID, key, inst, session.ErrCleanupHandleUnusable)
	m.mu.Lock()
	retry := m.killRetries[key]
	m.mu.Unlock()
	require.NotNil(t, retry, "the booking wrote a kill-retry entry")
	require.True(t, retry.Retired(), "a needs-operator refusal retires the schedule on the first attempt")
	require.NotNil(t, inst.KillNeedsOperator(), "the row is marked needs-operator — forget-eligible")
	require.NotNil(t, persistedInstanceByTitle(t, repoID, title).KillNeedsOperator,
		"the mark is durable — the verdict admits the row for forget")
	return inst
}

// TestPruneForgetRecord_DropsRetiredKillRetryWithRecord is the direct regression
// for the leak: a retired kill-retry entry booked through the real path survives
// the RPC forget (its defer clears it) but, before the fix, survived the prune
// forget because the shared drop tail omitted killRetries[key]. After the fix,
// the shared tail clears it on both paths, so a same-title successor is not
// stranded at finishUserKill's pacing gate.
func TestPruneForgetRecord_DropsRetiredKillRetryWithRecord(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	const title, id = "prune-retry", "prune-retry-id"
	seedUnbuildableHandleTombstone(t, repoID, id, title, repoPath)
	require.NoError(t, manager.refreshLocked(), "refresh materializes the tombstoned row")
	bookRetiredKillRetryForTest(t, manager, repoID, title, id)
	key := daemonInstanceKey(repoID, title)

	// The prune forget drops the record — the instance row, tombstone, and
	// bookkeeping, as both forget paths are documented to do.
	_, err := manager.pruneForgetRecord(PruneSkippedEntry{
		ID: id, Title: title, RepoID: repoID,
	})
	require.NoError(t, err)
	assert.True(t, diskRowGone(t, repoID, title), "the record is dropped")
	manager.mu.Lock()
	tracked := manager.instances[key]
	manager.mu.Unlock()
	assert.Nil(t, tracked, "the instance is dropped from the live map")

	// The schedule dies with the tombstone it describes: killRetries is keyed
	// by repo+title, so a retired entry left here would strand a later
	// same-title successor at finishUserKill's pacing gate. The prune twin ran
	// the shared drop tail without this line; the shared tail now clears it.
	manager.mu.Lock()
	leaked := manager.killRetries[key]
	manager.mu.Unlock()
	assert.Nil(t, leaked,
		"pruneForgetRecord must drop killRetries[key] with the record, not leak the retired schedule")
}

// TestForgetSessionRecord_RPCDropClearsKillRetry is the control: the RPC path
// already cleared killRetries[key] in its own defer, so it must still be nil
// after the shared tail runs too (the shared-tail delete is a no-op against the
// defer's). This is the behavior the prune twin was missing and the fix gives it.
func TestForgetSessionRecord_RPCDropClearsKillRetry(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	const title, id = "rpc-retry", "rpc-retry-id"
	seedUnbuildableHandleTombstone(t, repoID, id, title, repoPath)
	require.NoError(t, manager.refreshLocked())
	bookRetiredKillRetryForTest(t, manager, repoID, title, id)
	key := daemonInstanceKey(repoID, title)

	_, info, err := manager.ForgetSessionRecord(ForgetSessionRecordRequest{
		ID: id, Title: title, RepoID: repoID,
	})
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.True(t, diskRowGone(t, repoID, title), "the RPC forget drops the record")
	manager.mu.Lock()
	leaked := manager.killRetries[key]
	manager.mu.Unlock()
	assert.Nil(t, leaked,
		"ForgetSessionRecord must clear killRetries[key] (its defer's contract, unchanged by the shared-tail fix)")
}

// TestPruneForgetRecord_SuccessorFinishUserKillConverges is the end-to-end
// impact: after a prune forget frees a title, a successor tombstoned under that
// same title must converge through the poll's finishUserKill. Before the fix,
// the leaked retired entry made finishUserKill's pacing gate return forever —
// the successor's tombstone was stranded permanently (no retry attempt, no
// needs-operator report, no log), and the failed create's leftover workspace it
// exists to reap was never reaped. With the shared tail clearing the entry, the
// gate passes and the successor converges.
func TestPruneForgetRecord_SuccessorFinishUserKillConverges(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	const title = "reuse-title"
	const predecessorID = "predecessor-id"
	seedUnbuildableHandleTombstone(t, repoID, predecessorID, title, repoPath)
	require.NoError(t, manager.refreshLocked(), "refresh materializes the predecessor tombstone")
	bookRetiredKillRetryForTest(t, manager, repoID, title, predecessorID)
	key := daemonInstanceKey(repoID, title)

	// The prune forget drops the predecessor's record and (with the fix) the
	// retired kill-retry schedule keyed by repo+title.
	_, err := manager.pruneForgetRecord(PruneSkippedEntry{
		ID: predecessorID, Title: title, RepoID: repoID,
	})
	require.NoError(t, err)
	assert.True(t, diskRowGone(t, repoID, title), "the predecessor's record is dropped")
	manager.mu.Lock()
	leaked := manager.killRetries[key]
	manager.mu.Unlock()
	require.Nil(t, leaked, "the retired kill-retry schedule must be cleared by the prune forget")

	// A successor reuses the title: a failed create's tombstone (the path the
	// poll routes to finishUserKill on every poll), seeded here as an inert
	// sandbox tombstone the KilledWithoutLiveRuntime marker admits as a no-op
	// teardown — so convergence depends ONLY on the pacing gate, not on any
	// teardown behavior.
	const successorID = "successor-id"
	seedInertSandboxTombstone(t, repoID, successorID, title, repoPath, true)
	require.NoError(t, manager.refreshLocked(), "refresh materializes the successor")
	manager.mu.Lock()
	successor := manager.instances[key]
	manager.mu.Unlock()
	require.NotNil(t, successor, "the successor tombstone materializes at the same title")
	require.Equal(t, successorID, successor.ID, "the successor is a new record, not the predecessor")
	require.NoError(t, successor.Kill(),
		"the inert successor's teardown is a no-op — the marker admits nothing owed")

	// The poll routes the tombstoned successor to finishUserKill. With the fix,
	// killRetries[key] is nil, so the pacing gate passes and the
	// teardown/delete converges. Without the fix, the leaked retired entry
	// makes Due() false forever and finishUserKill returns at the gate on
	// every poll — the tombstone is stranded.
	manager.RefreshStatuses()
	assert.True(t, diskRowGone(t, repoID, title),
		"the successor's tombstone must converge (record deleted) — a stranded kill-retry entry would strand it forever")
	manager.mu.Lock()
	_, tracked := manager.instances[key]
	manager.mu.Unlock()
	assert.False(t, tracked, "the finished successor must be dropped from the live map")
}
