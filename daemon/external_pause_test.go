package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// Hook sandboxes paused or destroyed outside af (#8339), from the daemon's side:
// when resume_cmd runs, how often, and what a kill or a restore says when it
// fails. The scripts are real; the host is an agent-server that answers only
// once the fixture's `awake` file exists.

type hostWakeFixture struct {
	*idlePauseFixture
	m     *Manager
	logs  managerLogs
	srv   *cpuScriptServer
	clock *atomic.Int64
}

// wakesWhenAllowed is a resume_cmd that fails until allow() and then wakes the host.
func newHostWakeFixture(t *testing.T) *hostWakeFixture {
	t.Helper()
	fx := newIdlePauseFixture(t, "15m", "exit 0", "")
	writePauseScript(t, fx.resume, fmt.Sprintf("echo \"$name\" >> '%s'\n[ -f '%s' ] || exit 7\ntouch '%s'\n",
		fx.log("resume-ran.log"), fx.log("allowed"), fx.log("awake")))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !fx.ran(t, "awake") {
			http.Error(w, "asleep", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"alive":true,"ok":true},"error":null}`))
	}))
	t.Cleanup(srv.Close)
	m, logs := newManagerCapturingLogs(t, config.DefaultConfig())

	clock := &atomic.Int64{}
	clock.Store(time.Now().UnixNano())
	prevNow := nowFunc
	nowFunc = func() time.Time { return time.Unix(0, clock.Load()) }
	t.Cleanup(func() { joinIdlePauseSweep(); nowFunc = prevNow })
	return &hostWakeFixture{idlePauseFixture: fx, m: m, logs: logs, srv: &cpuScriptServer{srv: srv}, clock: clock}
}

func (fx *hostWakeFixture) allow(t *testing.T) {
	t.Helper()
	require.NoError(t, os.WriteFile(fx.log("allowed"), nil, 0o644))
}

func (fx *hostWakeFixture) advance(d time.Duration) { fx.clock.Add(int64(d)) }

func (fx *hostWakeFixture) resumes(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(fx.log("resume-ran.log"))
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "\n")
}

// track registers a live hook session whose reap cannot reach the sleeping host.
func (fx *hostWakeFixture) track(t *testing.T, title string) (*session.Instance, *atomic.Int32) {
	t.Helper()
	inst := fx.hookInstance(t, fx.srv, title)
	inst.SetStatusForTest(session.Ready)
	inst.SetStartedForTest(true)
	reaps := &atomic.Int32{}
	session.SetRuntimeTeardownForTest(inst, func() error {
		reaps.Add(1)
		if !fx.ran(t, "awake") {
			return fmt.Errorf("ssh: connect timed out: %w", session.ErrWorkspaceStateUnknown)
		}
		return nil
	})
	fx.seedStorage(t, inst)
	fx.m.mu.Lock()
	fx.m.instances[daemonInstanceKey(fx.repoID, title)] = inst
	fx.m.mu.Unlock()
	return inst, reaps
}

// reloaded registers the row a restarted daemon loads for a sleeping host.
func (fx *hostWakeFixture) reloaded(t *testing.T, title string) *session.Instance {
	t.Helper()
	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "id-" + title, Title: title, Path: fx.repo, Program: "claude",
		Status: session.Ready, Liveness: session.LiveReady, BackendType: "remote",
		RuntimeCleanup: &session.RuntimeCleanupData{Hook: &session.HookRuntimeCleanupData{
			DeleteCmd: "/bin/false", Slug: title,
			Endpoint: &session.HookEndpointData{URL: fx.srv.srv.URL, Token: "test-token"},
		}},
	})
	require.NoError(t, err)
	fx.seedStorage(t, inst)
	fx.m.mu.Lock()
	fx.m.instances[daemonInstanceKey(fx.repoID, title)] = inst
	fx.m.mu.Unlock()
	return inst
}

func TestHostWakeBackoffDoublesToItsCap(t *testing.T) {
	for attempts, want := range map[int]time.Duration{
		0: time.Minute, 1: time.Minute, 2: 2 * time.Minute, 5: 16 * time.Minute, 6: 30 * time.Minute, 99: 30 * time.Minute,
	} {
		assert.Equal(t, want, hostWakeBackoff(attempts), "after %d attempts", attempts)
	}
}

func TestUnreachableHookHostIsResumedThenReconnected(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, reaps := fx.track(t, "napper")

	fx.m.wakeUnreachableHost(fx.repoID, inst)
	fx.m.backgroundMutationWG.Wait()
	require.Equal(t, 1, fx.resumes(t))
	assert.Contains(t, inst.HostWakeFailure(), "the host may be paused or stopped; resume_cmd failed")
	assert.Contains(t, fx.logs.warnings.String(), "unreachable is not evidence that its sandbox is gone")
	assert.Equal(t, session.LiveReady, inst.GetLiveness(), "a failed wake changes nothing about the session")

	fx.m.wakeUnreachableHost(fx.repoID, inst)
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 1, fx.resumes(t), "the outage repeats every sweep; resume_cmd must not")

	fx.allow(t)
	fx.advance(hostWakeBackoffBase + time.Second)
	fx.m.wakeUnreachableHost(fx.repoID, inst)
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 2, fx.resumes(t))
	assert.Empty(t, inst.HostWakeFailure())
	assert.False(t, inst.IsPaused())

	fx.advance(hostWakeBackoffBase + time.Second)
	fx.m.wakeUnreachableHost(fx.repoID, inst)
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 2, fx.resumes(t), "a successful wake spends backoff too, or a host the provider re-suspends is woken in a loop")
	assert.Zero(t, reaps.Load(), "an outage never tears a sandbox down")
	assert.False(t, fx.ran(t, "delete-ran.log"))
}

func TestDurableOutageRunsResumeCmdAndExplainsIt(t *testing.T) {
	withRemoteLossThresholds(t, 2, time.Second, time.Second)
	fx := newHostWakeFixture(t)
	inst, reaps := fx.track(t, "outage")

	driveDurableRemoteLoss(fx.m, fx.advance)
	fx.m.backgroundMutationWG.Wait()
	require.Equal(t, 1, fx.resumes(t), "a confirmed, unexplained outage tries resume_cmd")

	driveDurableRemoteLoss(fx.m, fx.advance)
	fx.m.backgroundMutationWG.Wait()
	down := inst.UnreachableSnapshot()
	require.NotNil(t, down)
	assert.Contains(t, down.Error, "resume_cmd failed", "the row names the likely cause")
	assert.NotEqual(t, session.LiveLost, inst.GetLiveness())
	assert.Zero(t, reaps.Load())
}

func TestHostWakeConcurrencyIsBoundedExceptForAnOperator(t *testing.T) {
	m := &Manager{instances: map[string]*session.Instance{}}
	var rows []*session.Instance
	for n := 0; n <= hostWakeConcurrency; n++ {
		inst := &session.Instance{Title: fmt.Sprintf("s%d", n)}
		m.instances[daemonInstanceKey("repo", inst.Title)] = inst
		rows = append(rows, inst)
	}
	for _, inst := range rows[:hostWakeConcurrency] {
		require.NotNil(t, m.admitHostWake("repo", inst, hostWakeAutomatic))
		assert.Nil(t, m.admitHostWake("repo", inst, hostWakeOperator), "one attempt per session at a time")
	}
	last := rows[hostWakeConcurrency]
	assert.Nil(t, m.admitHostWake("repo", last, hostWakeAutomatic), "a dead uplink must not wake every host at once")
	assert.NotNil(t, m.admitHostWake("repo", last, hostWakeOperator), "a waiting person is not queued behind the sweep")

	gone := &session.Instance{Title: "gone"}
	assert.Nil(t, m.admitHostWake("repo", gone, hostWakeOperator), "an untracked row is never woken")
}

// A row the startup reattach could not bind is never probed, so the sweep is
// what retries it.
func TestOwedReconnectIsRetriedWhenDueAndDroppedWithItsRow(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst := fx.reloaded(t, "rebooted")
	require.True(t, inst.HookRuntimeUnbound())

	fx.m.oweHostReconnect(fx.repoID, inst, nil)
	fx.m.backgroundMutationWG.Wait()
	require.Equal(t, 1, fx.resumes(t))

	fx.m.sweepHostWakes()
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 1, fx.resumes(t), "not due yet")

	fx.advance(hostWakeBackoffBase + time.Second)
	fx.m.sweepHostWakes()
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 2, fx.resumes(t), "nothing else would ever retry this row")

	fx.m.mu.Lock()
	delete(fx.m.instances, daemonInstanceKey(fx.repoID, "rebooted"))
	fx.m.mu.Unlock()
	fx.advance(time.Hour)
	fx.m.sweepHostWakes()
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 2, fx.resumes(t))
	fx.m.mu.Lock()
	defer fx.m.mu.Unlock()
	assert.Empty(t, fx.m.hostWakes)
}

// An owed (unbound) row whose first wake attempt cannot even resolve
// resume_cmd — its repo config is temporarily unreadable, collapsing to
// ErrNoResumeCmd — must stay armed for the sweep. Once the operator repairs
// the config, the next due sweep re-reads it from disk and runs resume_cmd.
// Clearing reconnectOwed on ErrNoResumeCmd abandons an unbound row for the
// daemon's lifetime: no probe ever visits a row with no bound client, so
// nothing else would ever retry it.
func TestOwedReconnectStaysArmedAcrossErrNoResumeCmd(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst := fx.reloaded(t, "lost")
	require.True(t, inst.HookRuntimeUnbound())

	cfgPath := config.InRepoTomlConfigPath(fx.repo)
	orig, err := os.ReadFile(cfgPath)
	require.NoError(t, err)

	// Corrupt the in-repo config so pauseHooks() cannot resolve it: the
	// first attempt collapses to ErrNoResumeCmd without running resume_cmd.
	require.NoError(t, os.WriteFile(cfgPath, []byte("= not valid toml [[[[\n"), 0o644))

	fx.m.oweHostReconnect(fx.repoID, inst, nil)
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 0, fx.resumes(t), "resume_cmd never ran: the config was unreadable")

	fx.m.mu.Lock()
	st := fx.m.hostWakes[stableSessionKey(fx.repoID, inst)]
	require.NotNil(t, st)
	assert.True(t, st.reconnectOwed, "an unreadable config is transient: the sweep must keep retrying")
	fx.m.mu.Unlock()

	// The operator repairs the config.
	require.NoError(t, os.WriteFile(cfgPath, orig, 0o644))

	// Not due yet — the base-interval spacing applies to ErrNoResumeCmd.
	fx.m.sweepHostWakes()
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 0, fx.resumes(t), "not due yet")

	fx.advance(hostWakeBackoffBase + time.Second)
	fx.m.sweepHostWakes()
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 1, fx.resumes(t), "after the config is repaired, the sweep re-reads it and runs resume_cmd")
}

// The whole startup path for a launch_cmd session, which has only its recorded
// endpoint: an awake host is bound without resume_cmd, and a sleeping one is owed
// a wake that ends with the session bound.
func TestStartupRecoversALaunchCmdSession(t *testing.T) {
	startup := func(t *testing.T, fx *hostWakeFixture) {
		t.Helper()
		fx.m.reattachRestoredRuntimes()
		fx.m.reattachRuns.wg.Wait()
		fx.m.backgroundMutationWG.Wait()
	}
	t.Run("awake", func(t *testing.T) {
		fx := newHostWakeFixture(t)
		require.NoError(t, os.WriteFile(fx.log("awake"), nil, 0o644))
		inst := fx.reloaded(t, "awake")
		startup(t, fx)
		assert.False(t, inst.HookRuntimeUnbound())
		assert.True(t, inst.Started())
		assert.Zero(t, fx.resumes(t), "a host that answers is not woken")
	})
	t.Run("asleep", func(t *testing.T) {
		fx := newHostWakeFixture(t)
		inst := fx.reloaded(t, "asleep")
		startup(t, fx)
		require.Equal(t, 1, fx.resumes(t))
		require.True(t, inst.HookRuntimeUnbound())

		fx.allow(t)
		fx.advance(hostWakeBackoffBase + time.Second)
		fx.m.sweepHostWakes()
		fx.m.backgroundMutationWG.Wait()
		assert.Equal(t, 2, fx.resumes(t))
		assert.False(t, inst.HookRuntimeUnbound(), "woken is not recovered until a client is bound")
		assert.True(t, inst.Started())
		assert.False(t, fx.ran(t, "delete-ran.log"))
	})
}

func TestManualRestoreWakesASleepingHostInsteadOfReplacingIt(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst := fx.reloaded(t, "restoreme")
	key := daemonInstanceKey(fx.repoID, "restoreme")

	liveness, err := fx.m.manualRestoreLiveness(fx.repoID, key, inst, true)
	require.NoError(t, err)
	assert.Equal(t, probeAbsent, liveness, "--force-reap asked for the replacement")
	assert.Zero(t, fx.resumes(t))

	_, err = fx.m.manualRestoreLiveness(fx.repoID, key, inst, false)
	require.Error(t, err, "a host that will not wake is refused, never replaced")
	assert.Contains(t, err.Error(), "resume_cmd failed")
	assert.Contains(t, err.Error(), "may only be paused")
	assert.True(t, inst.HookRuntimeUnbound())

	fx.allow(t)
	liveness, err = fx.m.manualRestoreLiveness(fx.repoID, key, inst, false)
	require.NoError(t, err, "an operator's restore does not wait out the sweep's backoff")
	assert.Equal(t, probeAlive, liveness, "the sandbox it already had is back")
	assert.False(t, fx.ran(t, "delete-ran.log"))
}

func TestKillWakesAHostItCannotReachThenFinishes(t *testing.T) {
	fx := newHostWakeFixture(t)
	_, reaps := fx.track(t, "doomed")
	fx.allow(t)

	_, err := fx.m.KillSession(KillSessionRequest{Title: "doomed", RepoID: fx.repoID})
	require.NoError(t, err)
	assert.Equal(t, 1, fx.resumes(t))
	assert.Equal(t, int32(2), reaps.Load(), "one attempt against the sleeping host, one against the woken one")
	assert.Nil(t, recordFor(t, fx.repoID, "doomed"))
}

func TestKillThatCannotWakeTheHostNamesBothWaysOut(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, reaps := fx.track(t, "stuck")

	_, err := fx.m.KillSession(KillSessionRequest{Title: "stuck", RepoID: fx.repoID})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resume_cmd failed")
	assert.Contains(t, err.Error(), "af sessions kill --forget-record stuck")
	assert.True(t, session.TeardownStateUnknown(err), "the record is still the only handle on the sandbox")
	assert.Equal(t, int32(1), reaps.Load())
	require.NotNil(t, recordFor(t, fx.repoID, "stuck"))
	require.True(t, inst.UserKilled())

	// The daemon's own retry never blocks the sweep on resume_cmd: it starts the
	// wake, and the kill finishes on the sweep after the wake succeeds.
	fx.allow(t)
	fx.advance(10 * time.Minute)
	fx.m.RefreshStatuses()
	fx.m.backgroundMutationWG.Wait()
	require.Equal(t, 2, fx.resumes(t))
	fx.m.RefreshStatuses()
	fx.m.backgroundMutationWG.Wait()
	assert.Nil(t, recordFor(t, fx.repoID, "stuck"), "the retried kill deleted the row")
}

func TestKillWithoutResumeCmdKeepsItsOwnError(t *testing.T) {
	m := &Manager{instances: map[string]*session.Instance{}}
	local := &session.Instance{Title: "local"}
	local.SetBackend(session.NewFakeBackend())
	teardownErr := fmt.Errorf("cut off: %w", session.ErrWorkspaceStateUnknown)
	assert.Equal(t, teardownErr, m.retryKillAfterWake("repo", local, &killStage{}, teardownErr))
	assert.Equal(t, teardownErr, explainKillWake(local, teardownErr))

	plain := errors.New("the agent-server did not answer")
	assert.Equal(t, plain, m.retryKillAfterWake("repo", local, &killStage{}, plain))
	assert.NoError(t, m.retryKillAfterWake("repo", local, &killStage{}, nil))
}

// A host that comes back without its agent-server gets a new one, which ends the
// session's in-flight task run. The wake owes the task that news like any reattach.
func TestHostWakeStampsTheTaskRunItInterrupted(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	seedCronTask(t, "task-wake", repoPath)
	inst := registerTaskSpawnedSession(t, m, repoID, repoPath, "nightly", "task-wake")
	stubTaskLifecycle(t, "task-wake", "")

	err := m.runHostWake(t.Context(), repoID, inst, hostWakeOperator, func(context.Context) error {
		require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveLost)))
		require.NoError(t, inst.Transition(session.MarkRestoring()))
		inst.MarkAgentRuntimeReplacedForTest(true)
		return inst.Transition(session.ConfirmLive())
	})
	require.NoError(t, err)
	require.False(t, inst.TaskRunActive())
	assert.Equal(t, taskStatusAbortedRuntimeReplaced, lastRunStatus(t, "task-wake"))
}

func TestExclusiveRebuildHoldsTheSessionOrYields(t *testing.T) {
	inst := &session.Instance{Title: "s"}
	key := daemonInstanceKey("repo", "s")
	m := &Manager{instances: map[string]*session.Instance{key: inst}, instanceOpLocks: map[string]*sync.Mutex{}}
	lock := m.opLockFor(key)

	ran := 0
	require.NoError(t, m.exclusiveRebuild("repo", inst)(func() error {
		ran++
		assert.False(t, lock.TryLock(), "a kill cannot commit during the rebuild")
		return nil
	}))
	require.True(t, lock.TryLock(), "the lock is released after it")
	require.Error(t, m.exclusiveRebuild("repo", inst)(func() error { ran++; return nil }),
		"it never waits: the holder may be waiting on the pause gate")
	lock.Unlock()

	m.instances[key] = &session.Instance{Title: "s"}
	require.ErrorIs(t, m.exclusiveRebuild("repo", inst)(func() error { ran++; return nil }), session.ErrHostWakeNotRun)
	assert.Equal(t, 1, ran)
}
