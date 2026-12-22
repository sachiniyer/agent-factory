package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A hook host paused or destroyed OUTSIDE af (#8339). The "provider" is the pause
// fixture's script pair; the unreachable host is an agent-server that refuses to
// answer until the fixture's resume_cmd has run. These tests shrink package vars
// and exec real scripts in their own temp dirs, so none run in parallel.

func shrinkHostWakeWait(t *testing.T) {
	t.Helper()
	wait, poll := hostWakeAnswerWait, hostWakeAnswerPoll
	hostWakeAnswerWait, hostWakeAnswerPoll = 200*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { hostWakeAnswerWait, hostWakeAnswerPoll = wait, poll })
}

// sleepingServer answers 503 until awake reports true.
func sleepingServer(t *testing.T, awake func() bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !awake() {
			http.Error(w, "asleep", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"alive":true,"ok":true},"error":null}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestWakeUnreachableHostRunsResumeCmdAndReconnects(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	srv := sleepingServer(t, func() bool { return fx.ran(t, "resume-ran.log") })
	inst := fx.launchStyleInstance(t, srv)
	inst.SetUnreachable(errors.New("dial: connection refused"))

	require.NoError(t, inst.WakeUnreachableHost(t.Context(), nil, nil))

	assert.Equal(t, 1, fx.runCount(t, "resume-ran.log"))
	assert.False(t, inst.IsPaused(), "a host that answers again leaves no marker behind")
	assert.False(t, inst.IsResuming())
	assert.Empty(t, inst.HostWakeFailure())
	assert.Nil(t, inst.UnreachableSnapshot(), "the outage ended")
	assert.False(t, fx.ran(t, "delete-ran.log"), "an outage never reaps")
}

func TestWakeUnreachableHostFailureLeavesTheSessionAlone(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "echo 'no such worker' >&2\nexit 3")
	srv := sleepingServer(t, func() bool { return false })
	inst := fx.launchStyleInstance(t, srv)

	err := inst.WakeUnreachableHost(t.Context(), nil, nil)

	var wakeErr *HostWakeError
	require.ErrorAs(t, err, &wakeErr)
	assert.Contains(t, err.Error(), "the host may be paused or stopped; resume_cmd failed")
	assert.Contains(t, err.Error(), "exit status 3")
	assert.NotContains(t, err.Error(), "no such worker",
		"hook output that is not JSON is withheld like every other hook's: this text reaches the row, the log and the API")
	assert.Equal(t, err.Error(), inst.HostWakeFailure())
	inst.mu.RLock()
	rc := inst.remoteClient
	inst.mu.RUnlock()
	assert.NotNil(t, rc, "the client stays: a row without one reads as never provisioned, and that gets replaced")
	assert.False(t, inst.IsPaused())
	assert.False(t, fx.ran(t, "delete-ran.log"))

	explained := inst.ExplainUnreachable(errors.New("connection refused"))
	require.Error(t, explained)
	assert.Less(t, strings.Index(explained.Error(), "resume_cmd failed"), strings.Index(explained.Error(), "connection refused"),
		"the likely cause comes before the symptom")
}

func TestWakeUnreachableHostStillSilentIsAnErrorNotALoss(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	srv := sleepingServer(t, func() bool { return false })
	inst := fx.launchStyleInstance(t, srv)

	err := inst.WakeUnreachableHost(t.Context(), nil, nil)

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrHostWakeNotRun)
	assert.Contains(t, err.Error(), "still does not answer")
	assert.Equal(t, LiveReady, inst.GetLiveness(), "unreachable is not evidence the sandbox is gone")
	assert.False(t, inst.IsPaused())
}

// A host that answers ssh while its agent-server does not gets its transport
// rebuilt behind the durable marker; one that does not answer ssh keeps the
// supervisor it has.
func TestWakeUnreachableHostLeavesTheTunnelWhenSSHIsSilent(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	srv := sleepingServer(t, func() bool { return false })
	inst := fx.launchStyleInstance(t, srv)
	var asked atomic.Int32
	sp := &sandboxProvisioner{sessionDir: "/remote/s"}
	sp.runCommandFn = func(time.Duration, string, io.Reader, bool) ([]byte, error) {
		asked.Add(1)
		return nil, errors.New("ssh: connect: no route to host")
	}
	inst.backend.(*HookBackend).sandbox = sp

	err := inst.WakeUnreachableHost(t.Context(), func(*Instance) error {
		t.Error("nothing to persist: the transport was not touched")
		return nil
	}, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "still does not answer over ssh")
	assert.Equal(t, int32(1), asked.Load())
	assert.False(t, sp.paused, "the supervisor must keep re-dialing")
	assert.False(t, inst.IsPaused())
}

func TestHostWakeNeedsAHookSessionWithResumeCmd(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	_, srv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, srv)
	cfg := filepath.Join(fx.repo, ".agent-factory", "config.toml")
	require.NoError(t, os.WriteFile(cfg, []byte(fmt.Sprintf(
		"backend = \"hook\"\n\n[remote_hooks]\nlaunch_cmd = %q\ndelete_cmd = %q\n", fx.launch, fx.del)), 0o644))
	require.ErrorIs(t, inst.WakeUnreachableHost(t.Context(), nil, nil), ErrNoResumeCmd)

	local := &Instance{Title: "local", backend: &LocalBackend{}}
	require.ErrorIs(t, local.WakeUnreachableHost(t.Context(), nil, nil), ErrNoResumeCmd)
}

func TestHostWakeYieldsToAPauseInFlightAndToAPausedRow(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	_, srv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, srv)

	inst.pauseGate = &pauseTransition{done: make(chan struct{})}
	require.ErrorIs(t, inst.WakeUnreachableHost(t.Context(), nil, nil), ErrHostWakeNotRun)
	inst.pauseGate = nil

	inst.paused = &PausedData{Since: time.Now()}
	require.ErrorIs(t, inst.WakeUnreachableHost(t.Context(), nil, nil), ErrHostWakeNotRun,
		"a row af paused is EnsureRemoteAwake's")
	assert.False(t, fx.ran(t, "resume-ran.log"))
}

// A kill that lands while an outage wake runs must not be undone by it: the
// script is stopped and gone before the teardown asks the provider anything.
func TestTeardownStopsAnOutageWakeFirst(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "sleep 30")
	_, srv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, srv)
	done := make(chan error, 1)
	go func() { done <- inst.WakeUnreachableHost(context.Background(), nil, nil) }()
	require.Eventually(t, func() bool { return fx.ran(t, "resume-ran.log") }, 10*time.Second, 5*time.Millisecond)

	start := time.Now()
	inst.settleHostWakeBeforeTeardown()
	assert.Less(t, time.Since(start), 10*time.Second, "the teardown must not wait out the script")
	require.ErrorIs(t, <-done, ErrHostWakeNotRun)
	assert.Empty(t, inst.HostWakeFailure(), "a stopped script said nothing about the host")
}

// delete_cmd that failed while the host slept is asked again after the wake, and
// the kill then settles.
func TestWakeForTeardownLetsTheNextKillFinish(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	_, srv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, srv)

	require.ErrorIs(t, inst.WakeForTeardown(t.Context()), ErrHostWakeNotRun,
		"only a killed session is woken for its teardown")
	assert.False(t, fx.ran(t, "resume-ran.log"))

	inst.userKilled = true
	hp := inst.backend.(*HookBackend).provisioner
	hp.reaped = true
	require.NoError(t, inst.WakeForTeardown(t.Context()))
	assert.Equal(t, 1, fx.runCount(t, "resume-ran.log"))
	assert.False(t, hp.reaped, "the answer recorded while the host slept is dropped")
	assert.False(t, inst.IsResuming(), "a killed row keeps reading as killed")
}

func TestHookRuntimeUnbound(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	_, srv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, srv)
	inst.runtimeTeardown = func() error { return nil }
	assert.False(t, inst.HookRuntimeUnbound(), "a bound client is not the restart shape")

	inst.remoteClient = nil
	assert.True(t, inst.HookRuntimeUnbound())
	for name, change := range map[string]func(*Instance){
		"paused by af": func(i *Instance) { i.paused = &PausedData{} },
		"killed":       func(i *Instance) { i.userKilled = true },
		"archived":     func(i *Instance) { i.liveness = LiveArchived },
		"no runtime":   func(i *Instance) { i.runtimeTeardown = nil },
	} {
		t.Run(name, func(t *testing.T) {
			row := fx.launchStyleInstance(t, srv)
			row.remoteClient, row.runtimeTeardown = nil, func() error { return nil }
			change(row)
			assert.False(t, row.HookRuntimeUnbound())
		})
	}

	require.NoError(t, inst.ReconnectWokenRuntime(nil))
	assert.False(t, inst.HookRuntimeUnbound(), "the recorded endpoint is bound again")
	require.ErrorIs(t, inst.ReconnectWokenRuntime(nil), ErrReattachIneligible)
}

func TestTunnelDiagnosticLeadsWithAFailedResume(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "echo 'worker is gone' >&2\nexit 1")
	_, srv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, srv)
	sp := &sandboxProvisioner{sessionDir: "/remote/s"}
	inst.backend.(*HookBackend).sandbox = sp
	assert.Empty(t, sp.hostWakeFailureNote())

	require.Error(t, inst.WakeUnreachableHost(t.Context(), nil, nil))
	assert.Contains(t, sp.hostWakeFailureNote(), "resume_cmd failed: exit status 1")

	inst.agentObservationGeneration.Store(7)
	inst.ClearUnreachableAtObservation(AgentObservationGeneration{value: 7})
	assert.Empty(t, sp.hostWakeFailureNote(), "an answered probe retires the note")
}

func TestTunnelNeverListenedLeadsWithAFailedResume(t *testing.T) {
	p := &sandboxProvisioner{backendLabel: string(BackendHook), socketPath: "/nonexistent/af-tunnel.sock"}
	note := (&HostWakeError{cause: "exit status 1"}).Error()
	p.hostWakeNote.Store(&note)
	err := waitForSandboxTunnelWithin(p, 100*time.Millisecond, 20*time.Millisecond)
	require.Error(t, err)
	msg := err.Error()
	require.Contains(t, msg, note)
	require.Contains(t, msg, "never started listening")
	assert.Less(t, strings.Index(msg, note), strings.Index(msg, "never started listening"))
	assert.Less(t, strings.Index(msg, note), strings.Index(msg, sandboxTransportConfigKey(string(BackendHook))),
		"the ssh checklist comes after the likelier cause")
}

// The row a restarted daemon loads while its host sleeps: no client, teardown
// retained. Waking and reconnecting it must not provision or delete anything.
func TestReloadedHookRowIsWokenAndReconnected(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	srv := sleepingServer(t, func() bool { return fx.ran(t, "resume-ran.log") })
	inst, err := FromInstanceData(InstanceData{
		ID: "id-1", Title: "pause-me", Path: fx.repo, Program: "claude",
		Status: Ready, Liveness: LiveReady, BackendType: "remote",
		RuntimeCleanup: &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{
			DeleteCmd: fx.del, Slug: "pause-me",
			Endpoint: &HookEndpointData{URL: srv.URL, Token: "test-token"},
		}},
	})
	require.NoError(t, err)
	require.True(t, inst.HookRuntimeUnbound())
	require.Error(t, inst.ReconnectWokenRuntime(nil), "the host is asleep")
	require.True(t, inst.HookRuntimeUnbound(), "a failed reconnect leaves the row as it was")

	require.NoError(t, inst.WakeUnreachableHost(t.Context(), nil, nil))
	require.NoError(t, inst.ReconnectWokenRuntime(nil))
	assert.False(t, inst.HookRuntimeUnbound())
	assert.False(t, fx.ran(t, "delete-ran.log"))
}

// A launch_cmd row has no transport of af's own to re-dial, so the startup
// reattach must bind its recorded endpoint or say that it did not answer.
// "Ineligible" would mean there is nothing to recover.
func TestReattachBindsARecordedHookEndpoint(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	var awake atomic.Bool
	inst := fx.launchStyleInstance(t, sleepingServer(t, awake.Load))
	inst.remoteClient, inst.runtimeTeardown = nil, func() error { return nil }
	inst.started, inst.liveness = false, LiveLost

	err := inst.ReattachSandbox()
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrReattachIneligible, "the caller must learn that this host still needs waking")
	assert.True(t, inst.HookRuntimeUnbound())
	assert.Equal(t, LiveLost, inst.GetLiveness())

	inst.paused = &PausedData{}
	require.ErrorIs(t, inst.ReattachSandbox(), ErrReattachIneligible, "a row af paused is left asleep")
	inst.paused = nil

	awake.Store(true)
	require.NoError(t, inst.ReattachSandbox())
	assert.False(t, inst.HookRuntimeUnbound())
	assert.True(t, inst.Started(), "the status sweep owns it again")
	assert.Equal(t, LiveRunning, inst.GetLiveness())
	require.ErrorIs(t, inst.ReattachSandbox(), ErrReattachIneligible, "already bound")
	assert.False(t, fx.ran(t, "resume-ran.log"))
	assert.False(t, fx.ran(t, "delete-ran.log"))
}

// wokenProvisionInstance is a provision_cmd-style session on a host that answers
// ssh and, until the rebuild re-dials it, has no agent-server answering.
func wokenProvisionInstance(t *testing.T, fx *pauseFixture) (*Instance, *sandboxProvisioner) {
	t.Helper()
	_, sp := reattachFixture(t, "")
	inst := fx.launchStyleInstance(t, sleepingServer(t, func() bool { return false }))
	inst.runtimeTeardown = func() error { return nil }
	inst.backend.(*HookBackend).sandbox = sp
	sp.runCommandFn = func(time.Duration, string, io.Reader, bool) ([]byte, error) { return nil, nil }
	return inst, sp
}

func TestWokenHostRebuildIsExclusiveAndDurable(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst, _ := wokenProvisionInstance(t, fx)

	var markers []bool
	persist := func(i *Instance) error { markers = append(markers, i.ToInstanceData().Paused != nil); return nil }
	entered := 0
	require.NoError(t, inst.WakeUnreachableHost(t.Context(), persist, func(rebuild func() error) error {
		entered++
		assert.Empty(t, markers, "nothing is touched before the session is held")
		return rebuild()
	}))
	assert.Equal(t, 1, entered)
	require.NotEmpty(t, markers)
	assert.True(t, markers[0], "the marker is durable before the client is dropped")
	assert.False(t, markers[len(markers)-1])
	assert.False(t, inst.IsPaused())
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	assert.NotNil(t, inst.remoteClient)
}

func TestWokenHostRebuildYieldsToAnotherOperation(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst, sp := wokenProvisionInstance(t, fx)
	busy := errors.New("another operation is running")

	err := inst.WakeUnreachableHost(t.Context(), nil, func(func() error) error { return busy })
	require.ErrorIs(t, err, busy)
	assert.False(t, inst.IsPaused())
	assert.False(t, sp.paused, "the transport the operation is using was not cut")
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	assert.NotNil(t, inst.remoteClient)
}

// The failed-rebuild half of rebuildWokenTransport: the host answered ssh (so
// it is awake) but the transport rebind failed. The durable marker stays (it is
// what keeps the half-rebuilt row from reading as never-provisioned), and the
// failure must stamp ReconnectOwed so the daemon's reconnect sweep drives the
// retry — the in-memory reconnectOwed settleHostWake arms is lost on a daemon
// restart, and the startup reattach refuses paused rows.
func TestWokenHostRebuildFailureStampsReconnectOwed(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst, sp := wokenProvisionInstance(t, fx)
	// The rebuild's rebind must fail: the tunnel cannot be re-established.
	sp.startTunnelFn = func(string) (*AgentServerEndpoint, error) {
		return nil, errors.New("the tunnel could not be re-established")
	}

	var persisted []InstanceData
	persist := func(i *Instance) error { persisted = append(persisted, i.ToInstanceData()); return nil }

	err := inst.WakeUnreachableHost(t.Context(), persist, nil)
	require.Error(t, err)
	assert.True(t, inst.IsPaused(), "the marker stays behind the failed rebuild")

	snap := inst.PausedSnapshot()
	require.NotNil(t, snap)
	assert.True(t, snap.ReconnectOwed, "a failed rebind over an awake host stamps the durable flag")
	assert.Equal(t, "reconnecting to a host that was paused or stopped outside af", snap.Reason)

	require.Len(t, persisted, 2, "the marker persisted before and after the failed rebind")
	require.NotNil(t, persisted[0].Paused)
	assert.False(t, persisted[0].Paused.ReconnectOwed, "the marker is stamped only on the failure branch")
	last := persisted[1].Paused
	require.NotNil(t, last)
	assert.True(t, last.ReconnectOwed, "the reconnect-owed flag is durable")
}
