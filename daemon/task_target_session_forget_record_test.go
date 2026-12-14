package daemon

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// TestTaskTargetSessionForgetRecord_FenceRestoresBeforePublish is the core
// regression for the kill --forget-record fallback gap. A target session row
// whose flag a pre-#7880 rollback erased on disk sits in a repo whose project
// config could not be read at startup, so the row is deferred and never reaches
// the startup fence. refreshLocked skips the deferred row without I/O, so it
// never reaches the refresh-path fence either. resolveSessionDataByStableID —
// the disk-restore fallback of `af sessions kill --forget-record` — materializes
// the row straight from disk and publishes it. Without the fix the fallback
// published unfenced: TaskTargetSession stays false, the pointer-reuse check
// (prior == inst) then excluded it from the refresh-path fence for the rest of
// the generation, and the owed on_complete drain reaped the durable, reusable
// target the fence exists to protect. The fix mirrors the refresh-path and
// findSessionByStableID fence at the fallback's publication point.
func TestTaskTargetSessionForgetRecord_FenceRestoresBeforePublish(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	_ = captureWarnings(t)
	pinDeferredConfigForFallbackTest(t)
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)

	const title = "captain"
	const taskID = "forgetRecord01"
	const instanceID = "target-session-forget-record"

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

	// resolveSessionDataByStableID is the disk-restore fallback of `af
	// sessions kill --forget-record`. It reads the row by stable id from
	// disk and materializes and registers it — the fourth session-row
	// materialization-and-registration site.
	inst, _, _, _, _, err := m.resolveSessionDataByStableID(instanceID, repo.ID)
	require.NoError(t, err)
	require.NotNil(t, inst, "the fallback must materialize the row")
	require.Equal(t, 2, *loads, "the fallback loaded the row a second time")

	// ── The fix ──
	// The fence ran inside resolveSessionDataByStableID BEFORE publishing the
	// instance to m.instances, so the flag is re-derived from the task store.
	// Without the fix this is false and the drain below kills the target.
	assert.True(t, inst.TaskTargetSession,
		"the #7880 fence must re-derive the flag on the kill --forget-record fallback path, the same as at restore, refresh, and findSessionByStableID")

	// The restored flag is durable on disk, so a subsequent whole-row write
	// does not re-persist the erased value.
	disk := persistedInstanceByTitle(t, repo.ID, title)
	assert.True(t, disk.TaskTargetSession, "the re-derived flag is durable after the fence persists")

	// A subsequent refreshLocked reuses the same pointer (the pointer-reuse
	// check: prior == inst), so the refresh-path fence skips it — proving the
	// forget-record fallback fence is the one that protected this row.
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

	assert.False(t, killReached, "on_complete=kill must not reap a session whose flag the forget-record-path fence restored")
	assert.Equal(t, session.LiveReady, reused.GetLiveness(), "the reusable target stays live")
	assert.Nil(t, reused.OwedOnComplete(), "no on_complete obligation may remain for a restored target")
}

// TestTaskTargetSessionForgetRecord_ControlFlagTrueNeverKills is the control:
// the identical deferred-config row, identical fallback materialization, and
// identical drain — but the stub materializes the instance with
// TaskTargetSession=true (simulating a row the fence already restored or one
// that was never erased). The drain discharges the marker and never kills,
// proving the missing fence call is the sole difference between the two tests.
func TestTaskTargetSessionForgetRecord_ControlFlagTrueNeverKills(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	_ = captureWarnings(t)
	pinDeferredConfigForFallbackTest(t)
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)

	const title = "captain"
	const taskID = "forgetRecordCtrl01"
	const instanceID = "target-session-forget-record-ctrl"

	stubTargetTaskWithKill(t, taskID, title)
	stubDeferredThenTargetSessionLoader(t, repoPath, title, true)
	seedErasedTargetSessionRow(t, repo.ID, repoPath, title, taskID, instanceID)

	m, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)

	key := daemonInstanceKey(repo.ID, title)
	m.mu.Lock()
	require.Nil(t, m.instances[key], "startup must defer the row")
	m.mu.Unlock()

	// The fallback materializes the row with the flag already true.
	// The fence is a no-op for a row whose flag is already set, and the
	// drain's TaskTargetSession gate discharges the marker instead of killing.
	inst, _, _, _, _, err := m.resolveSessionDataByStableID(instanceID, repo.ID)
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

// TestTaskTargetSessionForgetRecord_FenceHoldsThroughForgetRefusal drives the
// end-to-end `af sessions kill --forget-record` flow: the forget's own verdict
// refuses a live (Running) row as Killable, but the instance was already
// published by resolveSessionDataByStableID's fallback before the verdict ran.
// The fix's fence must have restored the flag during that publication, so the
// refusal leaves a defended, tracked instance — not the unfenced raw publish
// the bug produced. A later refresh pointer-reuses it, and the owed
// on_complete drain discharges the marker instead of killing the target.
func TestTaskTargetSessionForgetRecord_FenceHoldsThroughForgetRefusal(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	_ = captureWarnings(t)
	pinDeferredConfigForFallbackTest(t)
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)

	const title = "captain"
	const taskID = "forgetRecordE2E01"
	const instanceID = "target-session-forget-record-e2e"

	stubTargetTaskWithKill(t, taskID, title)
	stubDeferredThenTargetSessionLoader(t, repoPath, title, false)
	seedErasedTargetSessionRow(t, repo.ID, repoPath, title, taskID, instanceID)

	m, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)

	key := daemonInstanceKey(repo.ID, title)
	m.mu.Lock()
	require.Nil(t, m.instances[key], "startup must defer the row")
	m.mu.Unlock()

	// Drive the forget-record flow by stable id. resolveActionSession's id arm
	// calls refreshLocked (which defers the row, zero I/O) and then returns
	// errSessionNotFound — so ForgetSessionRecord falls back to
	// resolveSessionDataByStableID, which materializes and publishes the row.
	// The verdict then refuses: a live (Running) row is Killable and the
	// forget is NOT a lazy kill. But the instance was already published.
	_, _, err = m.ForgetSessionRecord(ForgetSessionRecordRequest{ID: instanceID, RepoID: repo.ID})
	require.Error(t, err, "a live row must be refused by the forget verdict")
	assert.Contains(t, err.Error(), "the session is live",
		"the refusal must be the verdict's Killable reason, not a pre-verdict error")

	// The refusal left the fallback-published instance tracked. The fix's
	// fence must have restored the flag before that publication.
	m.mu.Lock()
	inst := m.instances[key]
	m.mu.Unlock()
	require.NotNil(t, inst, "the forget's refusal must leave the fallback-published instance tracked")
	assert.True(t, inst.TaskTargetSession,
		"the #7880 fence must re-derive the flag on the kill --forget-record fallback path even when the forget verdict later refuses")

	// The restored flag is durable on disk.
	disk := persistedInstanceByTitle(t, repo.ID, title)
	assert.True(t, disk.TaskTargetSession, "the re-derived flag is durable after the fence persists")

	// A subsequent refreshLocked reuses the same pointer (prior == inst), so
	// the refresh-path fence skips it — proving the forget-record fallback
	// fence is the one that protected this row.
	m.mu.Lock()
	require.NoError(t, m.refreshLocked())
	reused := m.instances[key]
	m.mu.Unlock()
	require.NotNil(t, reused, "the row is still tracked after a poll")
	require.Same(t, inst, reused, "the poll reuses the fallback-registered pointer (prior == inst)")
	assert.True(t, reused.TaskTargetSession, "the reused pointer keeps the restored flag")

	// The drain does not kill the target.
	killReached := false
	prevKill := killSessionForLifecycle
	killSessionForLifecycle = func(_ *Manager, _ KillSessionRequest, _ sessionTeardownGuard) error {
		killReached = true
		return errors.New("kill must not be called on a task target session")
	}
	t.Cleanup(func() { killSessionForLifecycle = prevKill })

	require.True(t, endRunOnIdleEdge(t, reused), "precondition: the task run was active before the idle edge")
	m.applyDeferredTaskSessionLifecycle(repo.ID, reused)

	assert.False(t, killReached, "on_complete=kill must not reap a session whose flag the forget-record-path fence restored")
	assert.Equal(t, session.LiveReady, reused.GetLiveness(), "the reusable target stays live")
	assert.Nil(t, reused.OwedOnComplete(), "no on_complete obligation may remain for a restored target")
}
