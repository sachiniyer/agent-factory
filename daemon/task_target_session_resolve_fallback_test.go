package daemon

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// pinDeferredConfigForFallbackTest isolates the deferred-config registry and
// pins it so a row that surfaces *session.ProjectConfigUnknownError at startup
// is never re-read during the test: startDeferredConfigProbe is a no-op so
// no off-lock prime succeeds, and deferredConfigBackoff returns 1h so the
// row's next probe is never due. This keeps the row absent from m.instances
// across every refreshLocked call, forcing findSessionByStableID's fallback to
// materialize it — exactly the production window (config flap / rows failure /
// legacy-ID write failure) the bug report describes, exercised here through the
// deferred-config shape.
func pinDeferredConfigForFallbackTest(t *testing.T) {
	t.Helper()
	isolateDeferredConfigRows(t)
	prevBackoff := deferredConfigBackoff
	deferredConfigBackoff = func(int) time.Duration { return time.Hour }
	t.Cleanup(func() { deferredConfigBackoff = prevBackoff })
}

// stubDeferredThenTargetSessionLoader swaps fromInstanceDataForRefresh for a
// stub that surfaces *session.ProjectConfigUnknownError on the first load (so
// the row enters the deferral registry at startup and is skipped without I/O
// on every subsequent refresh) and materializes the Instance with the given
// TaskTargetSession flag (targetSession) and the durable PendingOnComplete
// marker on the second load (the resolver fallback's call in
// findSessionByStableID). The instance starts mid-run (Running, TaskRunActive)
// so the test can drive the idle edge and drain the parked lifecycle exactly as
// the poll loop does. targetSession=false models the additive field erased by a
// rolled-back binary; targetSession=true is the control.
func stubDeferredThenTargetSessionLoader(t *testing.T, repoPath, title string, targetSession bool) *int {
	t.Helper()
	loads := 0
	prev := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(d session.InstanceData, rc *session.RestoreContext) (*session.Instance, error) {
		if d.Title != title {
			return &session.Instance{ID: d.ID, Title: d.Title}, nil
		}
		loads++
		if loads == 1 {
			return nil, unknownProjectConfig(repoPath)
		}
		inst, err := session.NewInstance(session.InstanceOptions{
			ID:                d.ID,
			Title:             d.Title,
			Path:              repoPath,
			Program:           "claude",
			TaskID:            d.TaskID,
			TaskTargetSession: targetSession,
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
	return &loads
}

// TestTaskTargetSessionResolveFallback_FenceRestoresBeforePublish is the core
// regression for the resolver-fallback gap. A target session row whose flag a
// pre-#7880 rollback erased on disk sits in a repo whose project config could
// not be read at startup, so the row is deferred and never reaches the startup
// fence. refreshLocked skips the deferred row without I/O, so it never reaches
// the refresh-path fence either. findSessionByStableID's disk-restore fallback
// materializes the row straight from disk and publishes it. Without the fix
// the fallback published unfenced: TaskTargetSession stays false, the
// pointer-reuse check (prior == inst) then excluded it from the refresh-path
// fence for the rest of the generation, and the owed on_complete drain reaped
// the durable, reusable target the fence exists to protect. The fix mirrors
// the refresh-path fence at the fallback's publication point.
func TestTaskTargetSessionResolveFallback_FenceRestoresBeforePublish(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	_ = captureWarnings(t)
	pinDeferredConfigForFallbackTest(t)
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)

	const title = "captain"
	const taskID = "resolveFallback01"
	const instanceID = "target-session-resolve-fallback"

	// Stage the task store evidence the fence re-derives from: the task's
	// canonical target_session names the row's title, and on_complete is kill
	// (the store-error / hand-edited shape that arms the drain while the
	// target is still named).
	stubTargetTaskWithKill(t, taskID, title)

	// The loader surfaces ProjectConfigUnknownError on the first call (startup)
	// and materializes the erased-flag instance on the second (fallback).
	loads := stubDeferredThenTargetSessionLoader(t, repoPath, title, false)

	// Write the erased row to disk with the durable PendingOnComplete marker.
	seedErasedTargetSessionRow(t, repo.ID, repoPath, title, taskID, instanceID)

	m, err := NewManager(config.DefaultConfig())
	require.NoError(t, err, "startup must not fail on a deferred-config repo")

	key := daemonInstanceKey(repo.ID, title)

	// Startup deferred the row, so it is absent from m.instances and the
	// startup fence never ran on it.
	m.mu.Lock()
	require.Nil(t, m.instances[key], "startup must defer the row whose project config is unknown")
	m.mu.Unlock()
	require.Equal(t, 1, *loads, "startup loaded the row once and deferred it")

	// A refreshLocked poll does NOT reload the deferred row.
	m.mu.Lock()
	require.NoError(t, m.refreshLocked(), "refresh of a deferred-config repo must not error")
	require.Nil(t, m.instances[key], "a deferred row stays absent from m.instances after a poll")
	m.mu.Unlock()
	require.Equal(t, 1, *loads, "the deferred row is not reloaded on refresh")

	// findSession resolves by {title, repoID}. The refresh inside it still
	// defers the row with zero I/O, so the fallback materializes and
	// registers it.
	inst, _, _, err := m.findSession(title, repo.ID)
	require.NoError(t, err)
	require.NotNil(t, inst, "the fallback must materialize the row")
	require.Equal(t, 2, *loads, "the fallback loaded the row a second time")

	// ── The fix ──
	// The fence ran inside findSessionByStableID BEFORE publishing the
	// instance to m.instances, so the flag is re-derived from the task store.
	// Without the fix this is false and the drain below kills the target.
	assert.True(t, inst.TaskTargetSession,
		"the #7880 fence must re-derive the flag on the resolver fallback path, the same as at restore and refresh")

	// The restored flag is durable on disk, so a subsequent whole-row write
	// does not re-persist the erased value.
	disk := persistedInstanceByTitle(t, repo.ID, title)
	assert.True(t, disk.TaskTargetSession, "the re-derived flag is durable after the fence persists")

	// A subsequent refreshLocked reuses the same pointer (the pointer-reuse
	// check: prior == inst), so the refresh-path fence skips it — proving the
	// fallback fence is the one that protected this row.
	m.mu.Lock()
	require.NoError(t, m.refreshLocked())
	reused := m.instances[key]
	m.mu.Unlock()
	require.NotNil(t, reused, "the row is still tracked after a poll")
	require.Same(t, inst, reused, "the poll reuses the fallback-registered pointer (prior == inst)")
	assert.True(t, reused.TaskTargetSession, "the reused pointer keeps the restored flag")

	// ── The drain does not kill the target ──
	// armOwedTaskLifecyclesLocked (called from the fallback and again from the
	// poll) parked the owed intent in m.deferredTaskLifecycle. Drive the idle
	// edge (the run finishing) and drain the parked intent the way the
	// unpaused poll tick does.
	killReached := false
	prevKill := killSessionForLifecycle
	killSessionForLifecycle = func(_ *Manager, _ KillSessionRequest, _ sessionTeardownGuard) error {
		killReached = true
		return errors.New("kill must not be called on a task target session")
	}
	t.Cleanup(func() { killSessionForLifecycle = prevKill })

	require.True(t, endRunOnIdleEdge(t, reused), "precondition: the task run was active before the idle edge")
	m.applyDeferredTaskSessionLifecycle(repo.ID, reused)

	assert.False(t, killReached, "on_complete=kill must not reap a session whose flag the fallback-path fence restored")
	assert.Equal(t, session.LiveReady, reused.GetLiveness(), "the reusable target stays live")
	assert.Nil(t, reused.OwedOnComplete(), "no on_complete obligation may remain for a restored target")
}

// TestTaskTargetSessionResolveFallback_ControlFlagTrueNeverKills is the control:
// the identical deferred-config row, identical fallback materialization, and
// identical drain — but the stub materializes the instance with
// TaskTargetSession=true (simulating a row the fence already restored or one
// that was never erased). The drain discharges the marker and never kills,
// proving the missing fence call is the sole difference between the two tests.
func TestTaskTargetSessionResolveFallback_ControlFlagTrueNeverKills(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	_ = captureWarnings(t)
	pinDeferredConfigForFallbackTest(t)
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)

	const title = "captain"
	const taskID = "resolveFallbackCtrl01"
	const instanceID = "target-session-resolve-fallback-ctrl"

	stubTargetTaskWithKill(t, taskID, title)
	stubDeferredThenTargetSessionLoader(t, repoPath, title, true)
	seedErasedTargetSessionRow(t, repo.ID, repoPath, title, taskID, instanceID)

	m, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)

	key := daemonInstanceKey(repo.ID, title)
	m.mu.Lock()
	require.Nil(t, m.instances[key], "startup must defer the row")
	m.mu.Unlock()

	// findSession's fallback materializes the row with the flag already true.
	// The fence is a no-op for a row whose flag is already set, and the
	// drain's TaskTargetSession gate discharges the marker instead of killing.
	inst, _, _, err := m.findSession(title, repo.ID)
	require.NoError(t, err)
	require.NotNil(t, inst)
	assert.True(t, inst.TaskTargetSession, "the control row's flag is true from materialization")

	m.mu.Lock()
	require.NoError(t, m.refreshLocked())
	reused := m.instances[key]
	m.mu.Unlock()
	require.NotNil(t, reused)
	require.Same(t, inst, reused, "the poll reuses the fallback-registered pointer")

	killReached := false
	prevKill := killSessionForLifecycle
	killSessionForLifecycle = func(_ *Manager, _ KillSessionRequest, _ sessionTeardownGuard) error {
		killReached = true
		return errors.New("kill must not be called on a task target session")
	}
	t.Cleanup(func() { killSessionForLifecycle = prevKill })

	require.True(t, endRunOnIdleEdge(t, reused), "precondition: the task run was active before the idle edge")
	m.applyDeferredTaskSessionLifecycle(repo.ID, reused)

	assert.False(t, killReached, "on_complete=kill must not reap a task target session")
	assert.Equal(t, session.LiveReady, reused.GetLiveness(), "the reusable target stays live")
	assert.Nil(t, reused.OwedOnComplete(), "no on_complete obligation may remain for a restored target")
}
