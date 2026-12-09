package daemon

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// seedDiskInstanceData writes a single custom InstanceData row to the repo's
// instances.json, so the fence's persistInstanceData has a record to update.
func seedDiskInstanceData(t *testing.T, repoID string, data session.InstanceData) {
	t.Helper()
	seeded, err := json.Marshal([]session.InstanceData{data})
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, seeded))
}

// stubTargetTaskLifecycle stubs loadTasksForRepoID to return a single task
// with the given target_session and on_complete, so the rollback fence and
// the lifecycle decision both exercise the stubbed policy without standing up
// a task store. Mirrors stubTaskLifecycle but also sets TargetSession.
func stubTargetTaskLifecycle(t *testing.T, taskID, target, onComplete string) {
	t.Helper()
	prev := loadTasksForRepoID
	loadTasksForRepoID = func(string) ([]task.Task, []task.Task, error) {
		return []task.Task{{ID: taskID, TargetSession: target, OnComplete: onComplete, Enabled: true}}, nil, nil
	}
	t.Cleanup(func() { loadTasksForRepoID = prev })
}

// stubTargetTaskLifecycleError stubs loadTasksForRepoID to return an error,
// modelling an unreadable task store during the rollback fence.
func stubTargetTaskLifecycleError(t *testing.T) {
	t.Helper()
	prev := loadTasksForRepoID
	loadTasksForRepoID = func(string) ([]task.Task, []task.Task, error) {
		return nil, nil, errors.New("task store unreachable")
	}
	t.Cleanup(func() { loadTasksForRepoID = prev })
}

// registerErasedTargetSession creates a session whose TaskTargetSession flag
// is false, modelling the additive field erased by a binary rolled back to a
// release that does not know it (#7880). The session is task-bound (TaskID
// set) so it is visible to the lifecycle fence, but the sticky fact is gone —
// the exact state a rolled-back daemon leaves on disk. A disk row is seeded
// so persistInstanceData has a record to update, and the instance is
// registered in m.instances so lifecycle helpers find it.
func registerErasedTargetSession(t *testing.T, m *Manager, repoID, repoPath, title, taskID string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{
		Title: title, Path: repoPath, Program: "claude",
		TaskID: taskID,
		// TaskTargetSession intentionally omitted: the additive field is
		// erased, modelling a row the rolled-back binary rewrote.
	})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)

	seedDiskInstance(t, repoID, title, repoPath)
	m.mu.Lock()
	m.instances[daemonInstanceKey(repoID, title)] = inst
	m.mu.Unlock()

	require.False(t, inst.TaskTargetSession, "precondition: the flag is erased (false)")
	return inst
}

// TestRepro_TaskTargetSessionFenceRestoresErasedFlag is the core regression
// for the #7880 rollback door. A task's reusable target_session row whose
// task_target_session flag was erased by a one-release daemon rollback must
// have the sticky fact re-derived from task-side evidence before any
// completion drain runs — the same load-time re-derivation the other rollback
// fences perform. Without it, the flag stays false and a later policy edit
// (drop target, set on_complete=kill) reaps the durable, reusable target.
// Must fail on the code before the restoreTaskTargetSessionFence was added.
func TestRepro_TaskTargetSessionFenceRestoresErasedFlag(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	stubTargetTaskLifecycle(t, "reproFence0001", "captain", "")

	inst := registerErasedTargetSession(t, manager, repoID, repoPath, "captain", "reproFence0001")
	instances := map[string]*session.Instance{
		daemonInstanceKey(repoID, "captain"): inst,
	}

	restored := manager.restoreTaskTargetSessionFence(instances)
	require.Equal(t, 1, restored, "the fence must restore the one erased target session")
	assert.True(t, inst.TaskTargetSession, "the sticky fact is re-derived from the task's target_session")

	// The restored flag is persisted so it survives the restart that follows.
	disk := persistedInstanceByTitle(t, repoID, "captain")
	assert.True(t, disk.TaskTargetSession, "the restored flag must be durable on disk")
	assert.Equal(t, "reproFence0001", disk.TaskID, "the task binding survives the persist")
}

// TestTaskTargetSessionFence_NoOpWhenFlagAlreadyTrue confirms the fence
// leaves rows that already carry the sticky fact untouched — a normal
// restart (no rollback) must not re-persist every target row.
func TestTaskTargetSessionFence_NoOpWhenFlagAlreadyTrue(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	stubTargetTaskLifecycle(t, "alreadyTrue01", "captain", "")

	inst := registerTaskTargetSession(t, manager, repoID, repoPath, "captain", "alreadyTrue01")
	require.True(t, inst.TaskTargetSession, "precondition: the flag is already true")
	instances := map[string]*session.Instance{
		daemonInstanceKey(repoID, "captain"): inst,
	}

	restored := manager.restoreTaskTargetSessionFence(instances)
	assert.Equal(t, 0, restored, "an already-true flag needs no re-derivation")
	assert.True(t, inst.TaskTargetSession, "the flag is untouched")
}

// TestTaskTargetSessionFence_LeavesPerFireSpawnFalse confirms the fence
// does not over-protect: a task-bound session whose title no task targets
// (a per-fire create-per-run spawn) must keep its flag false so the
// on_complete lifecycle can legitimately reap it.
func TestTaskTargetSessionFence_LeavesPerFireSpawnFalse(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	// The task has no target_session, so its sessions are per-fire spawns.
	stubTargetTaskLifecycle(t, "perfire0001", "", task.OnCompleteKill)

	inst := registerErasedTargetSession(t, manager, repoID, repoPath, "nightly-spawn", "perfire0001")
	instances := map[string]*session.Instance{
		daemonInstanceKey(repoID, "nightly-spawn"): inst,
	}

	restored := manager.restoreTaskTargetSessionFence(instances)
	assert.Equal(t, 0, restored, "a per-fire spawn (no task targets its title) is not re-derived")
	assert.False(t, inst.TaskTargetSession, "the flag stays false for a reapable spawn")
}

// TestTaskTargetSessionFence_SkipsSessionWithoutTaskID confirms the fence
// does not touch user-created sessions: TaskID == "" means the session was
// not spawned by a task, so the old release's null-skip already protects it.
func TestTaskTargetSessionFence_SkipsSessionWithoutTaskID(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	stubTargetTaskLifecycle(t, "notaskid0001", "user-sess", "")

	inst, err := session.NewInstance(session.InstanceOptions{
		Title: "user-sess", Path: repoPath, Program: "claude",
	})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	seedDiskInstance(t, repoID, "user-sess", repoPath)
	instances := map[string]*session.Instance{
		daemonInstanceKey(repoID, "user-sess"): inst,
	}

	restored := manager.restoreTaskTargetSessionFence(instances)
	assert.Equal(t, 0, restored, "a session without TaskID is never a task target candidate")
	assert.False(t, inst.TaskTargetSession)
}

// TestTaskTargetSessionFence_TaskStoreErrorKnownGap_UnchangedFromMaster pins
// master's behaviour for a known gap: when the task store is unreadable, the
// fence yields no evidence and leaves the flag false — exactly as master
// leaves it. A reusable target whose flag a rollback erased stays unprotected
// for this daemon generation, and a later task edit (drop target_session, set
// on_complete=kill/archive) can still reap it. #8200 tracks the fix; this
// test must be flipped to assert the protected outcome when #8200 lands.
func TestTaskTargetSessionFence_TaskStoreErrorKnownGap_UnchangedFromMaster(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	stubTargetTaskLifecycleError(t)

	inst := registerErasedTargetSession(t, manager, repoID, repoPath, "captain", "tstoreErr01")
	instances := map[string]*session.Instance{
		daemonInstanceKey(repoID, "captain"): inst,
	}

	restored := manager.restoreTaskTargetSessionFence(instances)
	assert.Equal(t, 0, restored, "unchanged from master; known gap, see #8200")
	assert.False(t, inst.TaskTargetSession, "unchanged from master; known gap, see #8200")
}

// TestTaskTargetSessionFence_RolledBackReaderView models the exact wire
// shape the bug fires on. The previous release ignores the additive
// task_target_session key — it drops it to model its view of the same file,
// exactly as storage_archive_rollback_fence_test.go does for the other
// rollback fences. A new binary's startup reconcile must re-derive the flag
// from task-side evidence and persist it.
func TestTaskTargetSessionFence_RolledBackReaderView(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)

	// Write a row carrying the sticky fact — the shape the current binary
	// leaves on disk.
	original := session.InstanceData{
		Title: "captain", Path: repoPath, Program: "claude",
		TaskID: "rollback0001", TaskTargetSession: true,
		Status: session.Running,
	}
	seeded, err := json.Marshal([]session.InstanceData{original})
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, seeded))

	// Model the rolled-back reader: it does not know task_target_session and
	// drops the key on its next durable write.
	var wire []map[string]any
	require.NoError(t, json.Unmarshal(seeded, &wire))
	delete(wire[0], "task_target_session")
	erased, err := json.Marshal(wire)
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, erased))

	// Confirm the erased row loads as TaskTargetSession=false.
	var loaded []session.InstanceData
	require.NoError(t, json.Unmarshal(erased, &loaded))
	require.False(t, loaded[0].TaskTargetSession, "the rolled-back reader erased the flag")

	// Build the in-memory instance the daemon's startup would materialize —
	// here simplified to the fields the fence inspects.
	inst, err := session.NewInstance(session.InstanceOptions{
		Title: "captain", Path: repoPath, Program: "claude",
		TaskID: "rollback0001",
	})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	require.False(t, inst.TaskTargetSession, "the loaded instance carries the erased flag")

	instances := map[string]*session.Instance{
		daemonInstanceKey(repoID, "captain"): inst,
	}

	stubTargetTaskLifecycle(t, "rollback0001", "captain", "")
	restored := manager.restoreTaskTargetSessionFence(instances)
	require.Equal(t, 1, restored)
	assert.True(t, inst.TaskTargetSession, "the flag is re-derived from the task's target_session")

	// The persisted row once again carries the sticky fact.
	disk := persistedInstanceByTitle(t, repoID, "captain")
	assert.True(t, disk.TaskTargetSession, "the re-derived flag is durable after the fence persists")
}

// TestRepro_RestoredFlagPreventsLifecycleReap is the end-to-end behavioral
// test: a target session whose flag was erased by a rollback, then restored
// by the fence, must survive the on_complete lifecycle even when the task is
// edited mid-run to drop the target and set on_complete=kill. This is the
// exact scenario the field was created to prevent, reached through the
// rollback door — the flag must be back in place before the drain runs.
func TestRepro_RestoredFlagPreventsLifecycleReap(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)

	// The task holds target_session="captain" — the evidence the fence
	// re-derives from.
	stubTargetTaskLifecycle(t, "reproReap001", "captain", "")

	inst := registerErasedTargetSession(t, manager, repoID, repoPath, "captain", "reproReap001")

	// Run the fence before any lifecycle drain, exactly as restoreInstances
	// does (before armOwedTaskLifecyclesLocked).
	instances := map[string]*session.Instance{
		daemonInstanceKey(repoID, "captain"): inst,
	}
	restored := manager.restoreTaskTargetSessionFence(instances)
	require.Equal(t, 1, restored)
	require.True(t, inst.TaskTargetSession, "the fence restored the flag before the drain")

	// The task is edited mid-run to drop the target and set on_complete=kill.
	// onCompleteApplies would now answer true, so without the restored flag
	// this verb reaps a reusable target.
	stubTargetTaskLifecycle(t, "reproReap001", "", task.OnCompleteKill)

	// The kill seam must NOT be reached for a target session.
	killReached := false
	prevKill := killSessionForLifecycle
	killSessionForLifecycle = func(_ *Manager, _ KillSessionRequest, _ sessionTeardownGuard) error {
		killReached = true
		return errors.New("kill must not be called on a task target session")
	}
	t.Cleanup(func() { killSessionForLifecycle = prevKill })

	was := endRunOnIdleEdge(t, inst)
	manager.applyTaskSessionLifecycleOnRunEnd(repoID, inst, was)
	manager.deferTaskSessionLifecycleWhilePaused(repoID, inst, was)
	manager.applyDeferredTaskSessionLifecycle(repoID, inst)

	require.False(t, killReached, "on_complete=kill must not reap a session whose flag was restored by the fence")
	assert.Equal(t, session.LiveReady, inst.GetLiveness(), "the reusable target stays live")
	assert.Nil(t, inst.OwedOnComplete(), "no on_complete obligation may be filed for a restored target")
}

// TestTaskTargetSessionFence_RestoresMultipleSessionsPerRepo confirms the
// fence handles multiple erased target sessions in one repo in a single pass,
// loading the task store exactly once.
func TestTaskTargetSessionFence_RestoresMultipleSessionsPerRepo(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)

	// Two tasks in the same repo targeting different sessions.
	prev := loadTasksForRepoID
	loadTasksForRepoID = func(string) ([]task.Task, []task.Task, error) {
		return []task.Task{
			{ID: "multi-a", TargetSession: "target-a", Enabled: true},
			{ID: "multi-b", TargetSession: "target-b", Enabled: true},
		}, nil, nil
	}
	t.Cleanup(func() { loadTasksForRepoID = prev })

	// Seed both disk rows at once — SaveInstances replaces the whole file.
	seedDiskInstanceData(t, repoID, session.InstanceData{
		Title: "target-a", Path: repoPath, Status: session.Running, TaskID: "multi-a",
	})
	require.NoError(t, appendInstanceData(repoID, session.InstanceData{
		Title: "target-b", Path: repoPath, Status: session.Running, TaskID: "multi-b",
	}))

	instA, err := session.NewInstance(session.InstanceOptions{
		Title: "target-a", Path: repoPath, Program: "claude", TaskID: "multi-a",
	})
	require.NoError(t, err)
	instA.SetBackend(session.NewFakeBackend())
	instA.SetStartedForTest(true)
	instA.SetStatusForTest(session.Running)

	instB, err := session.NewInstance(session.InstanceOptions{
		Title: "target-b", Path: repoPath, Program: "claude", TaskID: "multi-b",
	})
	require.NoError(t, err)
	instB.SetBackend(session.NewFakeBackend())
	instB.SetStartedForTest(true)
	instB.SetStatusForTest(session.Running)

	instances := map[string]*session.Instance{
		daemonInstanceKey(repoID, "target-a"): instA,
		daemonInstanceKey(repoID, "target-b"): instB,
	}

	restored := manager.restoreTaskTargetSessionFence(instances)
	assert.Equal(t, 2, restored)
	assert.True(t, instA.TaskTargetSession)
	assert.True(t, instB.TaskTargetSession)

	diskA := persistedInstanceByTitle(t, repoID, "target-a")
	assert.True(t, diskA.TaskTargetSession, "target-a persisted")
	diskB := persistedInstanceByTitle(t, repoID, "target-b")
	assert.True(t, diskB.TaskTargetSession, "target-b persisted")
}
