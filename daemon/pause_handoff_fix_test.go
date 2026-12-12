package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// idlePauseTestManager builds a Manager via NewManager after the idlePauseFixture
// has registered its project on disk — so the Manager's refreshLocked can find
// the repo, and the lock maps are initialized.
func idlePauseTestManager(t *testing.T, fx *idlePauseFixture) *Manager {
	t.Helper()
	require.NoError(t, config.SaveConfig(config.DefaultConfig()))
	m, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)
	return m
}

// addRemoteHooksConfig writes a remote_hooks config block (pause_cmd, resume_cmd,
// etc.) into the .agent-factory/config.toml of repoPath, so pauseHooks() and
// EnsureRemoteAwake can resolve the hooks at runtime.
func addRemoteHooksConfig(t *testing.T, repoPath, launch, del, pause, resume, pauseAfter string) {
	t.Helper()
	cfgDir := filepath.Join(repoPath, config.InRepoConfigDirName)
	require.NoError(t, os.MkdirAll(cfgDir, 0o755))
	body := fmt.Sprintf(`backend = "hook"

[remote_hooks]
launch_cmd = %q
delete_cmd = %q
pause_cmd = %q
resume_cmd = %q
pause_after = %q
`, launch, del, pause, resume, pauseAfter)
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, config.TomlConfigFileName), []byte(body), 0o644))
}

// T1: A hook-remote row with a pending handoff mission is never paused,
// even when every other idle condition holds.
func TestIdlePauseEvaluatorSkipsARowOwingAPendingHandoffMission(t *testing.T) {
	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	base := time.Now().Add(-time.Minute)
	srv := newCPUScriptServer(t, []map[string]any{
		cpuReading(100, base),
		cpuReading(100.0005, base.Add(2*time.Second)),
	})
	srv.pane.Store(claudeIdlePane)
	inst := fx.hookInstance(t, srv, "owed")
	fx.agentTab(inst)
	inst.SetStatusForTest(session.Ready)
	inst.SetPendingHandoffMission("continue the inherited work")
	require.NoError(t, inst.RecordPendingHandoffMissionDelivery("continue the inherited work", session.PromptCouldNotConfirm))
	fx.seedStorage(t, inst)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	fx.evalOnce(m, inst)
	assert.False(t, inst.IsPaused())
	time.Sleep(80 * time.Millisecond)
	fx.evalOnce(m, inst)

	m.backgroundMutationWG.Wait()
	assert.False(t, inst.IsPaused(), "a row that owes a handoff brief must not be paused")
	assert.False(t, fx.ran(t, "pause-ran.log"), "pause_cmd never ran")
	_, have := idlePauseEvidenceMap.Load(inst)
	assert.False(t, have, "the pending-mission leg reset the window")
}

// T2: The exclusion is dynamic — once the mission is cleared, a row that
// satisfies every other idle condition CAN be paused.
func TestIdlePauseEvaluatorPausesAfterHandoffMissionClears(t *testing.T) {
	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	base := time.Now().Add(-time.Minute)
	srv := newCPUScriptServer(t, []map[string]any{
		cpuReading(100, base),
		cpuReading(100.0005, base.Add(2*time.Second)),
	})
	srv.pane.Store(claudeIdlePane)
	inst := fx.hookInstance(t, srv, "cleared")
	fx.agentTab(inst)
	inst.SetStatusForTest(session.Ready)
	inst.SetPendingHandoffMission("continue the inherited work")
	require.NoError(t, inst.RecordPendingHandoffMissionDelivery("continue the inherited work", session.PromptCouldNotConfirm))
	fx.seedStorage(t, inst)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	// With the mission pending, the row is never paused.
	fx.evalOnce(m, inst)
	time.Sleep(80 * time.Millisecond)
	fx.evalOnce(m, inst)
	m.backgroundMutationWG.Wait()
	assert.False(t, inst.IsPaused(), "the pending mission excludes the row from pausing")

	// Clear the mission — the row is now eligible.
	require.True(t, inst.ClearPendingHandoffMission("continue the inherited work"))
	fx.evalOnce(m, inst) // re-opens the window
	assert.False(t, inst.IsPaused())
	time.Sleep(80 * time.Millisecond)
	fx.evalOnce(m, inst) // closes the window — suspend runs
	m.backgroundMutationWG.Wait()
	assert.True(t, inst.IsPaused(), "once the mission is cleared the row can be paused")
	assert.True(t, fx.ran(t, "pause-ran.log"), "pause_cmd ran after the mission cleared")
}

// T3: retryPendingHandoff wakes a paused row before reaching the readiness
// wait / probe — resume_cmd runs and the retry does not burn the readiness
// budget against the deadRemoteAgentServer sentinel.
func TestRetryPendingHandoffWakesPausedRowBeforeDelivery(t *testing.T) {
	restore := task.SetWaitForReadyTimingForTest(2*time.Second, 20*time.Millisecond)
	t.Cleanup(restore)
	t.Cleanup(task.SetTrustPromptTimingForTest(time.Millisecond))

	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil)
	srv.pane.Store(claudeIdlePane)
	mission := "continue the inherited work"
	inst, err := session.FromInstanceData(session.InstanceData{
		Title:       "paused-retry",
		Path:        fx.repo,
		BackendType: "remote",
		Liveness:    session.LiveReady,
		Paused:      &session.PausedData{Since: time.Now(), Reason: "idle for 15m"},
		Worktree: session.GitWorktreeData{
			RepoPath:     fx.repo,
			WorktreePath: fx.repo,
			SessionName:  "paused-retry",
			BranchName:   "main",
		},
		RuntimeCleanup: &session.RuntimeCleanupData{
			Hook: &session.HookRuntimeCleanupData{
				DeleteCmd: filepath.Join(fx.dir, "delete.sh"),
				Slug:      "paused-retry",
				Agent:     "claude",
				Endpoint:  &session.HookEndpointData{URL: srv.srv.URL, Token: "test-token"},
			},
		},
	})
	require.NoError(t, err)
	inst.SetPendingHandoffMission(mission)
	require.NoError(t, inst.RecordPendingHandoffMissionDelivery(mission, session.PromptCouldNotConfirm))
	require.True(t, inst.IsPaused(), "fixture: the row is paused")
	require.True(t, inst.CanRetryPendingHandoffMissionDelivery(), "fixture: ambiguous verdict admits explicit retry")
	fx.seedStorage(t, inst)
	key := daemonInstanceKey(fx.repoID, inst.Title)
	// Background mutations and settlement need the row-write infrastructure:
	// startLockForRepo, targetLocks, instanceOpLocks, killsInFlight. The
	// fixture already registers the repo on disk, but NewManager starts a
	// poll loop we don't want — the minimal struct with the maps the retry
	// path reaches is sufficient and faster.
	m := &Manager{
		cfg:                    &config.Config{},
		instances:              map[string]*session.Instance{key: inst},
		events:                 newEventsHub(),
		targetLocks:            make(map[string]*sync.Mutex),
		instanceOpLocks:        make(map[string]*sync.Mutex),
		repoStartLocks:         make(map[string]*sync.Mutex),
		killsInFlight:          make(map[string]struct{}),
		handoffRetryDue:        map[string]time.Time{},
		settleOwed:             make(map[string]settleOwedEntry),
		backgroundMutationStop: make(chan struct{}),
	}

	entry := pendingHandoffEntry{repoID: fx.repoID, key: key, instance: inst}
	_, err = m.retryPendingHandoff(entry, mission, true)

	require.True(t, fx.ran(t, "resume-ran.log"),
		"resume_cmd must run to wake the paused row before the readiness wait")
	assert.False(t, inst.IsPaused(), "the wake cleared the pause marker")
	// The retry may still fail on delivery (the test agent-server does not
	// serve a send endpoint), but the failure must NOT be ErrAgentReadiness —
	// that error only fires when the readiness wait burns against the sentinel,
	// which the wake prevents.
	if err != nil {
		assert.False(t, errors.Is(err, task.ErrAgentReadiness),
			"the retry must not burn the readiness budget against the sentinel; got: %v", err)
	}
}

// T4: confirmHandoffDelivery wakes a paused row before the liveness probe —
// resume_cmd runs and the confirm does not refuse with "its pane is gone."
func TestConfirmHandoffDeliveryWakesPausedRowBeforeProbe(t *testing.T) {
	withRemoteConfirmProbeTimeout(t, 30*time.Second)

	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil)
	mission := "continue the inherited work"
	inst, err := session.FromInstanceData(session.InstanceData{
		Title:       "paused-confirm",
		Path:        fx.repo,
		BackendType: "remote",
		Liveness:    session.LiveReady,
		Paused:      &session.PausedData{Since: time.Now(), Reason: "idle for 15m"},
		Worktree: session.GitWorktreeData{
			RepoPath:     fx.repo,
			WorktreePath: fx.repo,
			SessionName:  "paused-confirm",
			BranchName:   "main",
		},
		RuntimeCleanup: &session.RuntimeCleanupData{
			Hook: &session.HookRuntimeCleanupData{
				DeleteCmd: filepath.Join(fx.dir, "delete.sh"),
				Slug:      "paused-confirm",
				Agent:     "claude",
				Endpoint:  &session.HookEndpointData{URL: srv.srv.URL, Token: "test-token"},
			},
		},
	})
	require.NoError(t, err)
	inst.SetPendingHandoffMission(mission)
	require.NoError(t, inst.RecordPendingHandoffMissionDelivery(mission, session.PromptCouldNotConfirm))
	require.True(t, inst.IsPaused(), "fixture: the row is paused")
	require.True(t, inst.CanConfirmPendingHandoffDelivery(), "fixture: ambiguous verdict admits confirm")
	fx.seedStorage(t, inst)
	key := daemonInstanceKey(fx.repoID, inst.Title)
	m := &Manager{
		cfg:                    &config.Config{},
		instances:              map[string]*session.Instance{key: inst},
		events:                 newEventsHub(),
		targetLocks:            make(map[string]*sync.Mutex),
		instanceOpLocks:        make(map[string]*sync.Mutex),
		repoStartLocks:         make(map[string]*sync.Mutex),
		killsInFlight:          make(map[string]struct{}),
		settleOwed:             make(map[string]settleOwedEntry),
		backgroundMutationStop: make(chan struct{}),
	}

	performed, err := m.confirmHandoffDelivery(ConfirmHandoffDeliveryRequest{
		Title: inst.Title, RepoID: fx.repoID,
	})

	require.True(t, fx.ran(t, "resume-ran.log"),
		"resume_cmd must run to wake the paused row before the liveness probe")
	assert.False(t, inst.IsPaused(), "the wake cleared the pause marker")
	if err != nil {
		assert.NotContains(t, err.Error(), "its pane is gone",
			"the confirm must not refuse with a probeAbsent verdict on a paused-then-woken row")
	}
	// After the wake, the probe hits the real agent-server which serves
	// /v1/agent/alive → probeAlive, so the confirm should succeed.
	require.NoError(t, err, "the confirm should succeed after the wake")
	assert.True(t, performed, "the mission was retired")
	assert.Empty(t, inst.PendingHandoffMission(), "the pending mission is cleared")
}

// T5: On an awake row (not paused), ensureRemoteAwake is a no-op —
// resume_cmd does not run. This is the no-regression control for T3.
func TestRetryPendingHandoffOnAwakeRowDoesNotWake(t *testing.T) {
	t.Cleanup(task.SetWaitForReadyTimingForTest(200*time.Millisecond, 10*time.Millisecond))
	t.Cleanup(task.SetTrustPromptTimingForTest(time.Millisecond))

	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil)
	srv.pane.Store(claudeIdlePane)
	manager, repoID, repoPath := newStatusTestManager(t)
	addRemoteHooksConfig(t, repoPath,
		filepath.Join(fx.dir, "launch.sh"), filepath.Join(fx.dir, "delete.sh"),
		fx.pause, fx.resume, "60ms")
	mission := "continue the inherited work"
	inst, _ := registerStartedRemote(t, manager, repoID, repoPath, "awake-retry", srv.srv.URL, session.Ready)
	inst.SetPendingHandoffMission(mission)
	require.NoError(t, inst.RecordPendingHandoffMissionDelivery(mission, session.PromptCouldNotConfirm))
	require.False(t, inst.IsPaused(), "fixture: the row is NOT paused")
	require.True(t, inst.CanRetryPendingHandoffMissionDelivery(), "fixture: ambiguous verdict admits explicit retry")

	key := daemonInstanceKey(repoID, inst.Title)
	entry := pendingHandoffEntry{repoID: repoID, key: key, instance: inst}
	_, _ = manager.retryPendingHandoff(entry, mission, true)

	// resume_cmd must NOT run — the row was already awake.
	assert.False(t, fx.ran(t, "resume-ran.log"),
		"ensureRemoteAwake is a no-op on an awake row — resume_cmd must not run")
}

// T6: On an awake row (not paused), ensureRemoteAwake is a no-op —
// resume_cmd does not run. This is the no-regression control for T4.
func TestConfirmHandoffDeliveryOnAwakeRowDoesNotWake(t *testing.T) {
	withRemoteConfirmProbeTimeout(t, 30*time.Second)

	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil)
	manager, repoID, repoPath := newStatusTestManager(t)
	addRemoteHooksConfig(t, repoPath,
		filepath.Join(fx.dir, "launch.sh"), filepath.Join(fx.dir, "delete.sh"),
		fx.pause, fx.resume, "60ms")
	mission := "continue the inherited work"
	inst, _ := registerStartedRemote(t, manager, repoID, repoPath, "awake-confirm", srv.srv.URL, session.Ready)
	inst.SetPendingHandoffMission(mission)
	require.NoError(t, inst.RecordPendingHandoffMissionDelivery(mission, session.PromptCouldNotConfirm))
	require.False(t, inst.IsPaused(), "fixture: the row is NOT paused")
	require.True(t, inst.CanConfirmPendingHandoffDelivery(), "fixture: ambiguous verdict admits confirm")

	_, _ = manager.confirmHandoffDelivery(ConfirmHandoffDeliveryRequest{
		Title: inst.Title, RepoID: repoID,
	})

	// resume_cmd must NOT run — the row was already awake.
	assert.False(t, fx.ran(t, "resume-ran.log"),
		"ensureRemoteAwake is a no-op on an awake row — resume_cmd must not run")
}

// T9: A row WITHOUT a pending mission that satisfies all idle conditions is
// still paused (no regression in the evaluator's core function).
func TestIdlePauseEvaluatorStillPausesRowsWithoutPendingMission(t *testing.T) {
	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	base := time.Now().Add(-time.Minute)
	srv := newCPUScriptServer(t, []map[string]any{
		cpuReading(100, base),
		cpuReading(100.0005, base.Add(2*time.Second)),
	})
	srv.pane.Store(claudeIdlePane)
	inst := fx.hookInstance(t, srv, "nomission")
	fx.agentTab(inst)
	inst.SetStatusForTest(session.Ready)
	fx.seedStorage(t, inst)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	fx.evalOnce(m, inst)
	assert.False(t, inst.IsPaused())
	time.Sleep(80 * time.Millisecond)
	fx.evalOnce(m, inst)

	m.backgroundMutationWG.Wait()
	assert.True(t, inst.IsPaused(), "a row without a pending mission is paused as before")
	assert.True(t, fx.ran(t, "pause-ran.log"))
}

// T11: A mission recorded MID-WINDOW resets the evidence — the close pass
// refuses instead of carrying a stale verdict through to suspend.
func TestIdlePauseEvaluatorResetsWindowWhenAMissionIsRecordedMidWindow(t *testing.T) {
	fx := newIdlePauseFixture(t, "80ms", "exit 0", "exit 0")
	base := time.Now().Add(-time.Minute)
	srv := newCPUScriptServer(t, []map[string]any{
		cpuReading(100, base),
		cpuReading(100.0005, base.Add(2*time.Second)),
	})
	srv.pane.Store(claudeIdlePane)
	inst := fx.hookInstance(t, srv, "midwindow")
	fx.agentTab(inst)
	inst.SetStatusForTest(session.Ready)
	fx.seedStorage(t, inst)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	// Open the window — no mission yet.
	fx.evalOnce(m, inst)
	_, have := idlePauseEvidenceMap.Load(inst)
	require.True(t, have, "the window opened")

	// Record a mission mid-window — the next pass must reset.
	inst.SetPendingHandoffMission("continue the inherited work")
	require.NoError(t, inst.RecordPendingHandoffMissionDelivery("continue the inherited work", session.PromptCouldNotConfirm))
	time.Sleep(120 * time.Millisecond)
	fx.evalOnce(m, inst)

	m.backgroundMutationWG.Wait()
	assert.False(t, inst.IsPaused(), "the pending mission resets the window before suspend")
	assert.False(t, fx.ran(t, "pause-ran.log"))
	_, have = idlePauseEvidenceMap.Load(inst)
	assert.False(t, have, "the mission leg deleted the evidence entry")
}
