package daemon

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// Writers to one instances.json row, and how each is ordered against the others
// (#6210): the admission writers (persistUnderAdmission,
// persistSettlementUnderAdmission, rebuildTeardownNotify) cannot take the repo
// start lock (#6197), so only the row-write lock (rowWriteLockForRepo) serializes
// an already-admitted poll/probe snapshot against their targeted write.
// publishShellExitEdge is the shell-exit probe's whole-row writer; these tests pin
// the two halves of the row-write protocol it joined — the lock span and the op
// fence cede — against the admission writer it must not regress.

// TestShellExitEdgeSnapshotCannotRegressAnAdmissionWrite interleaves a shell-exit
// edge that has passed its tracked check, a restore's targeted clear of the row,
// and the edge's persist. The restore's write must land AFTER the edge's, so the
// row ends up holding what the restore cleared.
//
// Nothing in the harness orders the two writes. Only the edge's write is gated,
// and it is identified by its payload (its snapshot still carries the recovery
// record the restore clears), so the restore's write passes through the same hook
// freely. The restore therefore ends up behind the edge only if production code
// puts it there (rowWriteLockForRepo): with the lock absent its write is observed
// while the edge is still parked, and the edge then lands the older snapshot over
// it. Both outcomes are reached through signals, never a delay.
func TestShellExitEdgeSnapshotCannotRegressAnAdmissionWrite(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	title := "shell-exit-vs-restore"
	inst := registerStarted(t, manager, repoID, repoPath, title,
		session.NewFakeBackend(), true, session.Running)

	require.True(t, inst.SetLostRestoreFailure(3, errors.New("agent exited at startup")))
	manager.persistInstance(repoID, inst)
	require.NotNil(t, recordFor(t, repoID, title).LostRestoreFailure)

	var (
		edgeClaimed  atomic.Bool
		edgeAtHook   = make(chan struct{})
		releaseEdge  = make(chan struct{})
		restoreWrote = make(chan struct{})
		restoreOnce  sync.Once
	)
	prev := testHookPersistInstanceData
	t.Cleanup(func() { testHookPersistInstanceData = prev })
	testHookPersistInstanceData = func(id string, data session.InstanceData) error {
		if id != repoID || data.Title != title {
			return nil
		}
		if data.LostRestoreFailure != nil && edgeClaimed.CompareAndSwap(false, true) {
			// The SHELL-EXIT EDGE's write: its snapshot is taken. Hold it here
			// until the test lets it go.
			close(edgeAtHook)
			<-releaseEdge
			return nil
		}
		// The restore's write (its payload has the record cleared): never held.
		restoreOnce.Do(func() { close(restoreWrote) })
		return nil
	}

	key := daemonInstanceKey(repoID, title)
	edgeDone := make(chan struct{})
	go func() {
		defer close(edgeDone)
		manager.publishShellExitEdge(key, inst)
	}()
	waitSignal(t, edgeAtHook, "the shell-exit edge never reached its write")

	// The restore clears the record in memory and persists it from under admission.
	inst.ClearLostRestoreFailure()
	restoreDone := make(chan struct{})
	go func() {
		defer close(restoreDone)
		if err := manager.persistUnderAdmission(repoID, inst); err != nil {
			t.Errorf("persistUnderAdmission: %v", err)
		}
	}()

	// Wait for whichever the code under test produces: the restore's write
	// (nothing held it behind the edge) or the restore parked on a mutex.
	waitUntilTrue(t, "the restore neither wrote nor blocked on a lock", func() bool {
		select {
		case <-restoreWrote:
			return true
		default:
		}
		return goroutineBlockedOnMutex("persistUnderAdmission")
	})
	select {
	case <-restoreWrote:
		t.Errorf("the restore's admission write landed while an already-admitted shell-exit edge snapshot was still to be written; " +
			"the shell-exit edge will now overwrite it (#6210)")
	default:
	}

	close(releaseEdge)
	waitSignal(t, edgeDone, "the shell-exit edge never finished")
	waitSignal(t, restoreDone, "the restore's admission write never completed")
	require.Nil(t, recordFor(t, repoID, title).LostRestoreFailure,
		"the shell-exit edge's older whole-row snapshot overwrote the restore's cleared relocation record (#6210)")
}

// TestShellExitEdgeCedesToInFlightOp raises an op fence and then invokes the
// shell-exit edge with in-memory state that differs from disk. A whole-row
// persist here would store a pre-/mid-op snapshot over the op's checkpoints:
// the poll writer re-checks the fence under the row-write lock and cedes, and
// the callback must do the same. With the fence up the edge persists nothing,
// so the durable row stays exactly what the op's executor left it.
func TestShellExitEdgeCedesToInFlightOp(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	title := "shell-exit-fence"
	inst := registerStarted(t, manager, repoID, repoPath, title,
		session.NewFakeBackend(), true, session.Running)

	// A clean baseline: no lost-restore record on disk.
	manager.persistInstance(repoID, inst)
	require.Nil(t, recordFor(t, repoID, title).LostRestoreFailure)

	// Raise an in-flight op fence the way a kill/restore/handoff does, and hold
	// it for the whole callback.
	require.NoError(t, inst.Transition(session.BeginKill()))
	defer inst.Transition(session.RevertKill()) //nolint:errcheck
	require.NotEqual(t, session.OpNone, inst.GetInFlightOp(),
		"fixture: the op fence must be up for the whole callback")

	// Mutate memory so the edge's snapshot WOULD persist a record the op should own:
	// simulating a probe pass that stamped the row before the op's executor settled.
	require.True(t, inst.SetLostRestoreFailure(3, errors.New("mid-op edge")))

	// The hook is a tripwire: if the edge persisted, it fired for this session.
	var persisted atomic.Bool
	prev := testHookPersistInstanceData
	t.Cleanup(func() { testHookPersistInstanceData = prev })
	testHookPersistInstanceData = func(id string, data session.InstanceData) error {
		if id == repoID && data.Title == title {
			persisted.Store(true)
		}
		return nil
	}

	key := daemonInstanceKey(repoID, title)
	manager.publishShellExitEdge(key, inst)

	require.False(t, persisted.Load(),
		"the shell-exit edge persisted a snapshot while an in-flight op owned the durable row")
	require.Nil(t, recordFor(t, repoID, title).LostRestoreFailure,
		"the shell-exit edge's pre-/mid-op snapshot reached disk and would regress the op's checkpoints")
}
