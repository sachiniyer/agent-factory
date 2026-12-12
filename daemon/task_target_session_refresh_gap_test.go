package daemon

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// stubErasedTargetSessionLoader swaps fromInstanceDataForRefresh for a stub
// that materializes a task-bound Instance with TaskTargetSession=false (the
// additive field erased by a rolled-back binary, as in
// TestTaskTargetSessionFence_RolledBackReaderView) and the durable
// PendingOnComplete marker restored. The instance starts mid-run (Running,
// TaskRunActive) so the refresh path can drive the idle edge and drain the
// parked lifecycle exactly as the poll loop does. Without an erased flag to
// re-derive, the fence is a no-op — so this stub also lets the control test
// (readable at startup) confirm the startup fence restores the same row.
func stubErasedTargetSessionLoader(t *testing.T, repoPath string) {
	t.Helper()
	prev := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(d session.InstanceData, rc *session.RestoreContext) (*session.Instance, error) {
		inst, err := session.NewInstance(session.InstanceOptions{
			ID:                d.ID,
			Title:             d.Title,
			Path:              repoPath,
			Program:           "claude",
			TaskID:            d.TaskID,
			TaskTargetSession: false,
		})
		if err != nil {
			return nil, err
		}
		inst.SetBackend(session.NewFakeBackend())
		inst.SetStartedForTest(true)
		inst.SetStatusForTest(session.Running)
		if d.PendingOnComplete != nil {
			inst.SetOwedOnComplete(d.PendingOnComplete)
		}
		return inst, nil
	}
	t.Cleanup(func() { fromInstanceDataForRefresh = prev })
}

// stubTargetTaskWithKill stubs loadTasksForRepoID to return a single task
// whose canonical target_session names the given title and whose on_complete
// is kill. This coexistence (a canonical target with on_complete=kill) is not
// producible by validated writes — ValidateTrigger refuses the combination —
// so it must be stubbed, modelling the store-error marker path or a
// hand-edited task store. Through validated writes the drain fires only after
// an edit has dropped the target; the fence's protection must hold while the
// target is still named so that later edit reaches the drain after the row is
// already protected.
func stubTargetTaskWithKill(t *testing.T, taskID, target string) {
	t.Helper()
	prev := loadTasksForRepoID
	loadTasksForRepoID = func(string) ([]task.Task, []task.Task, error) {
		return []task.Task{{ID: taskID, TargetSession: target, OnComplete: task.OnCompleteKill, Enabled: true}}, nil, nil
	}
	t.Cleanup(func() { loadTasksForRepoID = prev })
}

// seedErasedTargetSessionRow writes a single task-bound row whose
// task_target_session key has been erased (the rolled-back reader's view) and
// whose pending_on_complete marker is durable — the exact on-disk shape the
// #7880 fence was created to protect, reached through the rollback door.
// The stable ID is set explicitly so the stub loader's instance and the
// on-disk row share it, letting persistInstanceData match the row for the
// fence's durable flag write and the drain's discharge.
func seedErasedTargetSessionRow(t *testing.T, repoID, repoPath, title, taskID, instanceID string) {
	t.Helper()
	original := session.InstanceData{
		ID:                instanceID,
		Title:             title,
		Path:              repoPath,
		Program:           "claude",
		TaskID:            taskID,
		TaskTargetSession: true,
		Status:            session.Running,
		PendingOnComplete: &session.PendingOnCompleteData{TaskID: taskID, FiledAt: nowFunc()},
	}
	seeded, err := json.Marshal([]session.InstanceData{original})
	require.NoError(t, err)
	// Model the rolled-back reader: it drops the additive key on its next
	// durable write, exactly as TestTaskTargetSessionFence_RolledBackReaderView
	// and storage_archive_rollback_fence_test.go stage for the other fences.
	var wire []map[string]any
	require.NoError(t, json.Unmarshal(seeded, &wire))
	delete(wire[0], "task_target_session")
	erased, err := json.Marshal(wire)
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, erased))
}

// TestTaskTargetSessionRefresh_RepairedRepoRestoresBeforeDrain is the core
// regression for the poll-path gap. A target session row whose flag a
// pre-#7880 rollback erased on disk sits in a repo whose instances.json was
// corrupted at startup, so the row never reached the startup fence. After the
// file is repaired, one refreshLocked poll re-materializes the row through
// the production fromInstanceDataForRefresh path and re-arms its owed
// on_complete teardown. The fence must run on this poll path — before
// armOwedTaskLifecyclesLocked parks the intent and before the drain may
// execute — exactly as restoreInstances does at startup. Without the fix the
// flag stays false and the drain kills the durable, reusable target.
func TestTaskTargetSessionRefresh_RepairedRepoRestoresBeforeDrain(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	_ = captureWarnings(t)
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)

	const title = "captain"
	const taskID = "refreshGap01"
	const instanceID = "target-session-refresh-gap"

	// Stage the task store evidence the fence re-derives from: the task's
	// canonical target_session names the row's title, and on_complete is kill.
	// The store-error / hand-edited store arms the drain while the target is
	// still named — through validated writes the edit drops the target first
	// and the protection must already be in place.
	stubTargetTaskWithKill(t, taskID, title)

	// Write the erased row to disk, then corrupt the file so startup skips
	// the repo entirely — the row never reaches the fence.
	seedErasedTargetSessionRow(t, repo.ID, repoPath, title, taskID, instanceID)
	seedCorruptedRepo(t, repo.ID)

	// Install the stub loader ONLY for the repair poll. Startup loads a
	// corrupted file, so the stub is never called there; the repair poll
	// re-reads the repaired file and materializes through the stub.
	stubErasedTargetSessionLoader(t, repoPath)

	m, err := NewManager(config.DefaultConfig())
	require.NoError(t, err, "startup must not fail on a corrupted repo (#603)")
	// Startup skipped the repo, so the row never materialized and the
	// startup fence never ran on it.
	m.mu.Lock()
	require.Empty(t, m.instances, "startup must skip the corrupted repo")
	require.Equal(t, []string{repo.ID}, skippedRepoIDs(m.skippedRepos),
		"the corrupted repo is in the startup skip set")
	m.mu.Unlock()

	// Repair the file by re-writing the erased row (the stub loader will
	// materialize it on the poll).
	seedErasedTargetSessionRow(t, repo.ID, repoPath, title, taskID, instanceID)

	// One poll materializes the row through fromInstanceDataForRefresh,
	// runs the #7880 fence, publishes the instance, and re-arms the owed
	// on_complete teardown.
	m.mu.Lock()
	require.NoError(t, m.refreshLocked(), "refresh of a repaired repo must not error")
	require.Empty(t, m.skippedRepos, "the repaired repo drops out of the skip set")
	inst := m.instances[daemonInstanceKey(repo.ID, title)]
	m.mu.Unlock()
	require.NotNil(t, inst, "the repaired row must re-materialize on the poll")

	// ── The fix ──
	// The fence ran inside refreshLocked, so the flag is restored even
	// though the row never materialized at startup. Without the fix this is
	// false and the drain below kills the reusable target.
	assert.True(t, inst.TaskTargetSession,
		"the #7880 fence must re-derive the flag on the refresh path, the same as at restore")

	// The restored flag is durable on disk, so a subsequent whole-row write
	// does not re-persist the erased value.
	disk := persistedInstanceByTitle(t, repo.ID, title)
	assert.True(t, disk.TaskTargetSession, "the re-derived flag is durable after the fence persists")

	// ── The drain does not kill the target ──
	// The re-armed on_complete is parked by armOwedTaskLifecyclesLocked.
	// Drive the idle edge (the run finishing) and drain the parked intent
	// the way the unpaused poll tick does.
	killReached := false
	prevKill := killSessionForLifecycle
	killSessionForLifecycle = func(_ *Manager, _ KillSessionRequest, _ sessionTeardownGuard) error {
		killReached = true
		return errors.New("kill must not be called on a task target session")
	}
	t.Cleanup(func() { killSessionForLifecycle = prevKill })

	require.True(t, endRunOnIdleEdge(t, inst), "precondition: the task run was active before the idle edge")
	m.applyDeferredTaskSessionLifecycle(repo.ID, inst)

	assert.False(t, killReached, "on_complete=kill must not reap a session whose flag the refresh-path fence restored")
	assert.Equal(t, session.LiveReady, inst.GetLiveness(), "the reusable target stays live")
	assert.Nil(t, inst.OwedOnComplete(), "no on_complete obligation may remain for a restored target")
}

// TestTaskTargetSessionRefresh_ControlStartupFenceSameOutcome is the control:
// the identical durable row, readable at startup, has the flag restored by the
// startup fence (restoreInstances → restoreTaskTargetSessionFence), and the
// drained marker is discharged without kill. The refresh-path test above must
// reach the SAME verdict — proving the poll path honors the fence's
// "re-derivation before any drain" invariant the same way startup does.
func TestTaskTargetSessionRefresh_ControlStartupFenceSameOutcome(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	_ = captureWarnings(t)
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)
	const title = "captain"
	const taskID = "refreshCtrl01"
	const instanceID = "target-session-refresh-ctrl"

	stubTargetTaskWithKill(t, taskID, title)
	stubErasedTargetSessionLoader(t, repoPath)
	seedErasedTargetSessionRow(t, repo.ID, repoPath, title, taskID, instanceID)

	// NewManager → RestoreInstances → refreshDaemonInstances(nil) loads the
	// row through the stub and the startup fence restores the flag.
	m, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)

	m.mu.Lock()
	inst := m.instances[daemonInstanceKey(repo.ID, title)]
	m.mu.Unlock()
	require.NotNil(t, inst, "the row materialized at startup")
	require.True(t, inst.TaskTargetSession,
		"the startup fence restored the flag before armOwedTaskLifecyclesLocked")

	disk := persistedInstanceByTitle(t, repo.ID, title)
	assert.True(t, disk.TaskTargetSession, "the re-derived flag is durable after the startup fence")

	killReached := false
	prevKill := killSessionForLifecycle
	killSessionForLifecycle = func(_ *Manager, _ KillSessionRequest, _ sessionTeardownGuard) error {
		killReached = true
		return errors.New("kill must not be called on a task target session")
	}
	t.Cleanup(func() { killSessionForLifecycle = prevKill })

	require.True(t, endRunOnIdleEdge(t, inst), "precondition: the task run was active before the idle edge")
	m.applyDeferredTaskSessionLifecycle(repo.ID, inst)

	assert.False(t, killReached, "on_complete=kill must not reap a startup-fenced target")
	assert.Equal(t, session.LiveReady, inst.GetLiveness(), "the reusable target stays live")
	assert.Nil(t, inst.OwedOnComplete(), "no on_complete obligation may remain for a restored target")
}
