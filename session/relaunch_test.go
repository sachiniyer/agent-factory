package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The relaunch route rides the same envelope as every other control call, and
// CanRelaunch reads the /v1/health feature token — so an older sandbox build
// that lacks the token is never sent a route it does not have.
func TestRemoteAgentServer_RelaunchWire(t *testing.T) {
	srv := newTabWireServer(t).
		route("/v1/agent/relaunch", map[string]any{"ok": true}).
		route("/v1/health", map[string]any{"ok": true, "version": "x", "features": []string{"tab-api", RelaunchFeature}})
	httpSrv := httptest.NewServer(srv.mux)
	defer httpSrv.Close()
	as := &remoteAgentServer{rc: srv.client(t, httpSrv.URL)}

	can, err := as.CanRelaunch()
	require.NoError(t, err)
	assert.True(t, can)

	require.NoError(t, as.Relaunch())
	assert.Equal(t, "POST", srv.methods["/v1/agent/relaunch"])
	srv.assertAuth(t, "/v1/agent/relaunch")
}

func TestRemoteAgentServer_CanRelaunchFalseWithoutTheFeature(t *testing.T) {
	srv := newTabWireServer(t).
		route("/v1/health", map[string]any{"ok": true, "version": "old", "features": []string{"tab-api"}})
	httpSrv := httptest.NewServer(srv.mux)
	defer httpSrv.Close()
	as := &remoteAgentServer{rc: srv.client(t, httpSrv.URL)}
	can, err := as.CanRelaunch()
	require.NoError(t, err)
	assert.False(t, can, "an agent-server that does not advertise relaunch must not be sent the route")
}

func TestRemoteAgentServer_CanRelaunchSurfacesUnreachable(t *testing.T) {
	srv := newTabWireServer(t)
	httpSrv := httptest.NewServer(srv.mux)
	url := httpSrv.URL
	httpSrv.Close() // nothing answers: unknown, not "no"
	as := &remoteAgentServer{rc: srv.client(t, url)}
	_, err := as.CanRelaunch()
	assert.Error(t, err, "an unanswered probe must stay distinguishable from 'cannot relaunch'")
}

func TestDeadRemoteAgentServerCannotRelaunch(t *testing.T) {
	as := &deadRemoteAgentServer{title: "t"}
	can, err := as.CanRelaunch()
	assert.False(t, can)
	assert.ErrorIs(t, err, ErrRemoteSandboxNotProvisioned)
	assert.ErrorIs(t, as.Relaunch(), ErrRemoteSandboxNotProvisioned)
}

// Re-provisioning after a failed relaunch is reserved for "cannot relaunch" and
// "no sandbox". A reachable sandbox that refused, or a transport failure, still
// holds the work and must never be replaced.
func TestRelaunchFallsBackToReprovisionOnlyWhenTheSandboxIsAbsentOrOld(t *testing.T) {
	assert.True(t, relaunchFallsBackToReprovision(ErrRelaunchUnsupported))
	assert.True(t, relaunchFallsBackToReprovision(fmt.Errorf("wrapped: %w", ErrRemoteSandboxNotProvisioned)))
	assert.False(t, relaunchFallsBackToReprovision(errors.New("connection refused")))
	assert.False(t, relaunchFallsBackToReprovision(errors.New("relaunch: cannot confirm the agent stopped")))
	assert.False(t, relaunchFallsBackToReprovision(nil))
}

// Two relaunch requests racing — the daemon timed out and retried while the
// first was still running — must run ONE stop/start, not two. The second joins
// the first and gets its result.
func TestRelaunchRequestsRaceOntoOneAttempt(t *testing.T) {
	srv := &localAgentServer{}
	var runs atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{})
	run := func() error {
		if runs.Add(1) == 1 {
			close(started)
		}
		<-release
		return nil
	}
	var wg sync.WaitGroup
	results := make([]error, 2)
	wg.Add(1)
	go func() { defer wg.Done(); results[0] = srv.relaunchWith(run) }()
	<-started // the first is mid-flight: its stop/start has begun
	wg.Add(1)
	go func() { defer wg.Done(); results[1] = srv.relaunchWith(run) }()
	time.Sleep(50 * time.Millisecond) // let the second arrive and join
	close(release)
	wg.Wait()
	assert.EqualValues(t, 1, runs.Load(), "overlapping relaunches must collapse onto one attempt")
	assert.NoError(t, results[0])
	assert.NoError(t, results[1])

	// A request after it finished is a new relaunch, not a stale join.
	require.NoError(t, srv.relaunchWith(func() error { runs.Add(1); return nil }))
	assert.EqualValues(t, 2, runs.Load())
}

func TestRelaunchJoinerSharesALeaderFailureAndNeverStartsASecond(t *testing.T) {
	srv := &localAgentServer{}
	var runs atomic.Int32
	release, started := make(chan struct{}), make(chan struct{})
	boom := errors.New("cannot confirm the agent stopped")
	leader := make(chan error, 1)
	go func() {
		leader <- srv.relaunchWith(func() error { runs.Add(1); close(started); <-release; return boom })
	}()
	<-started
	joined := make(chan error, 1)
	go func() { joined <- srv.relaunchWith(func() error { runs.Add(1); return nil }) }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	assert.ErrorIs(t, <-leader, boom)
	assert.ErrorIs(t, <-joined, boom)
	assert.EqualValues(t, 1, runs.Load())
}

type fakeStopper struct {
	state tmux.PaneState
	blind bool
	err   error
	calls int
	// leftovers counts the calls that took the #8851 leftover-clearing close.
	leftovers int
	// onClose runs while the stop is in progress.
	onClose func()
}

func (f *fakeStopper) CloseAndWaitForPaneExitReportingBlindness() (tmux.PaneState, bool, error) {
	f.calls++
	if f.onClose != nil {
		f.onClose()
	}
	return f.state, f.blind, f.err
}

func (f *fakeStopper) CloseAndWaitForPaneExitClearingOwnLeftovers() (tmux.PaneState, bool, error) {
	f.leftovers++
	return f.CloseAndWaitForPaneExitReportingBlindness()
}

// A capture bound to the agent a relaunch stopped must record nothing from
// the confirmed stop on, one already mid-poll included: the stopped agent's
// rollout landing after the respawn planned a fresh start would be resumed by
// the next restore as though it were the running conversation (#8581). A write
// during the stop may land: it is there when the plan is made, which resumes it.
func TestRelaunchRetiresTheStoppingAgentsCapture(t *testing.T) {
	inst, old := codexInstanceWithCapture(t)
	stopped := AgentConversationData{Agent: tmux.ProgramCodex, ID: "stopped-conversation"}
	later := AgentConversationData{Agent: tmux.ProgramCodex, ID: "found-after-the-stop"}
	var duringStop, duringRespawn bool
	stopper := &fakeStopper{state: tmux.PaneStateKnown, onClose: func() {
		duringStop = inst.SetAgentConversationForRuntime(old, stopped)
	}}
	require.NoError(t, stopThenRespawn("t", stopper, true, inst.noteAgentRuntimeReplaced, func() error {
		duringRespawn = inst.SetAgentConversationForRuntime(old, later)
		return nil
	}))
	assert.True(t, duringStop, "a write before the stop is confirmed belongs to the agent still running")
	assert.False(t, duringRespawn, "the stopped agent's capture recorded a conversation during the respawn")
	assert.Equal(t, stopped.ID, inst.AgentConversation().ID)
}

// A stop that refuses leaves the agent it could not stop running, so its
// capture must still be able to record the conversation it is in.
func TestRefusedRelaunchStopLeavesTheCaptureRecording(t *testing.T) {
	inst, old := codexInstanceWithCapture(t)
	stuck := &fakeStopper{state: tmux.PaneStateUnknown, err: errors.New("kill failed")}
	require.Error(t, stopThenRespawn("t", stuck, true, inst.noteAgentRuntimeReplaced, func() error {
		t.Fatal("a refused stop must not respawn")
		return nil
	}))
	assert.True(t, inst.SetAgentConversationForRuntime(old, AgentConversationData{Agent: tmux.ProgramCodex, ID: "live"}),
		"a refused stop retired the surviving agent's capture")
}

// codexInstanceWithCapture is a Codex instance with an agent tab and the
// runtime token a capture of its current agent holds.
func codexInstanceWithCapture(t *testing.T) (*Instance, AgentRuntimeToken) {
	t.Helper()
	inst, err := NewInstance(InstanceOptions{Title: "t", Path: t.TempDir(), Program: tmux.ProgramCodex})
	require.NoError(t, err)
	inst.Tabs = []*Tab{newRemoteAgentTab()}
	return inst, inst.AgentRuntimeToken()
}

// The agent's tmux session is gone but a child it spawned survives: the stop's
// survivor sweep refuses, and the relaunch must NOT start a replacement beside
// it. The stop has to run for a session that is already dead — skipping it
// because the agent "is not alive" is exactly what let that child through.
func TestRelaunchStopsADeadSessionAndRefusesWhenAChildSurvives(t *testing.T) {
	survivor := &fakeStopper{state: tmux.PaneStateUnknown, blind: true,
		err: errors.New("pane processes 4242 are still alive after bounded teardown")}
	respawned := 0
	err := stopThenRespawn("t", survivor, false, func() {}, func() error { respawned++; return nil })
	require.Error(t, err)
	assert.Equal(t, 1, survivor.calls, "the stop (and its survivor sweep) must run even though the session is gone")
	assert.Zero(t, respawned, "no replacement may start beside a surviving child")
}

func TestRelaunchOfADeadSessionWithNoSurvivorsRespawns(t *testing.T) {
	clean := &fakeStopper{state: tmux.PaneStateKnown, blind: true} // vanished, sweep found nothing
	respawned := 0
	require.NoError(t, stopThenRespawn("t", clean, false, func() {}, func() error { respawned++; return nil }))
	assert.Equal(t, 1, clean.calls)
	assert.Equal(t, 1, respawned)
}

func TestRelaunchOfARunningAgentRefusesAnUnobservedVanish(t *testing.T) {
	vanished := &fakeStopper{state: tmux.PaneStateKnown, blind: true}
	respawned := 0
	err := stopThenRespawn("t", vanished, true, func() {}, func() error { respawned++; return nil })
	require.ErrorContains(t, err, "detached child")
	assert.Zero(t, respawned)

	stuck := &fakeStopper{state: tmux.PaneStateKnown, err: errors.New("kill failed")}
	require.Error(t, stopThenRespawn("t", stuck, true, func() {}, func() error { respawned++; return nil }))
	assert.Zero(t, respawned)
}

// --force-reap asks for the sandbox to be replaced. Relaunching instead would keep
// the work the operator asked to discard — and against an unreachable sandbox the
// relaunch's own probe would fail before the replacement ever ran.
func TestForceReapBypassesRelaunch(t *testing.T) {
	inst := &Instance{Title: "t"}
	inst.SetForceSandboxReplacement(true)
	relaunched, replaced := 0, 0
	err := decideRecovery(inst,
		func(*Instance) error { relaunched++; return errors.New("health probe failed") },
		func(*Instance) error { replaced++; return nil })
	require.NoError(t, err)
	assert.Zero(t, relaunched, "a forced replacement must not try the relaunch first")
	assert.Equal(t, 1, replaced)
}

func TestWithoutForceAnUnreachableSandboxIsNotReplaced(t *testing.T) {
	inst := &Instance{Title: "t"}
	replaced := 0
	err := decideRecovery(inst,
		func(*Instance) error { return errors.New("connection refused") },
		func(*Instance) error { replaced++; return nil })
	require.Error(t, err)
	assert.Zero(t, replaced)

	err = decideRecovery(inst,
		func(*Instance) error { return ErrRelaunchUnsupported },
		func(*Instance) error { replaced++; return nil })
	require.NoError(t, err)
	assert.Equal(t, 1, replaced, "an older sandbox falls back to replacement")
}

// After an in-place relaunch the sandbox repaints ITS subscribers, but the
// daemon's broker is a subscriber of the old pane whose socket survives: a
// client still attached must be re-seeded with the replacement's screen, from a
// fresh upstream dial, with no reconnect of its own (#5871).
func TestRemoteRelaunchRepaintsAClientThatStaysConnected(t *testing.T) {
	var (
		mu     sync.Mutex
		screen = "OLD SCREEN"
		dials  int
		sinces []string
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sessions/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		dials++
		n := dials
		sinces = append(sinces, r.URL.Query().Get("since"))
		mu.Unlock()
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		ctx := context.Background()
		_ = agentproto.WriteFrame(ctx, conn, agentproto.HelloFrame(0))
		if n >= 2 {
			// The replacement's own output, emitted after the relaunch.
			_ = agentproto.WriteFrame(ctx, conn, agentproto.PTYOutFrame([]byte("replacement output")))
		}
		<-conn.CloseRead(ctx).Done()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	})
	mux.HandleFunc("/v1/agent/preview", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		s := screen
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"content": s}, "error": nil})
	})
	mux.HandleFunc("/v1/agent/relaunch", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"ok": true}, "error": nil})
	})
	httpSrv := httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)
	rc, err := newRemoteAgentClient(AgentServerEndpoint{URL: httpSrv.URL, Token: "tok"}, "probe")
	require.NoError(t, err)
	as := &remoteAgentServer{rc: rc}
	t.Cleanup(func() { _ = as.Kill(false) })

	sub, err := as.Subscribe(0, 0)
	require.NoError(t, err)
	defer sub.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	first, err := sub.NextEvent(ctx)
	require.NoError(t, err)
	require.Equal(t, PTYRepaint, first.Kind)
	require.Contains(t, string(first.Data), "OLD SCREEN")

	mu.Lock()
	screen = "NEW SCREEN"
	mu.Unlock()
	require.NoError(t, as.Relaunch())

	var repainted, sawOutput bool
	for !(repainted && sawOutput) {
		ev, err := sub.NextEvent(ctx)
		require.NoError(t, err, "the attached client missed the replacement's screen or its output (repainted=%v output=%v)", repainted, sawOutput)
		switch {
		case ev.Kind == PTYRepaint && strings.Contains(string(ev.Data), "NEW SCREEN"):
			repainted = true
		case ev.Kind == PTYData && strings.Contains(string(ev.Data), "replacement output"):
			require.True(t, repainted, "output must land after the repaint, never under it")
			sawOutput = true
		}
	}
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 2, dials, "the upstream must be re-dialled, not left on the old pane's socket")
	require.Empty(t, sinces[1], "a cursor into the old pane's ring means nothing to the replacement")
}

// #8851: only an agent that was already gone is stopped with the close that
// clears its own leftovers. A running agent keeps the strict close, so a
// relaunch of a live agent behaves exactly as before.
func TestRelaunchClearsLeftoversOnlyForAnAgentAlreadyGone(t *testing.T) {
	gone := &fakeStopper{state: tmux.PaneStateKnown, blind: true}
	require.NoError(t, stopThenRespawn("t", gone, false, func() {}, func() error { return nil }))
	assert.Equal(t, 1, gone.leftovers, "a vanished agent's stop must clear its own leftovers")

	live := &fakeStopper{state: tmux.PaneStateKnown}
	require.NoError(t, stopThenRespawn("t", live, true, func() {}, func() error { return nil }))
	assert.Zero(t, live.leftovers, "a running agent's stop must keep the strict close")
	assert.Equal(t, 1, live.calls)
}

// #8851: a refused relaunch reaches web and phone users as the session's
// restore failure, so its first sentence says what they can do; the evidence
// follows for an operator.
func TestRefusedRelaunchLeadsWithWhatTheUserCanDo(t *testing.T) {
	stuck := &fakeStopper{state: tmux.PaneStateUnknown, blind: true, err: errors.New("pid 4242 cannot be proven a member")}
	err := stopThenRespawn("my-task", stuck, false, func() {}, func() error { return nil })
	require.Error(t, err)
	first, rest, _ := strings.Cut(err.Error(), ". ")
	assert.Equal(t, `"my-task" was not restarted: af retries for a few minutes; if it still fails, `+
		`stop the leftover processes named after this from a shell tab in this session, if it still opens one, then restore the session`, first)
	second, _, _ := strings.Cut(rest, ". ")
	assert.Equal(t, "Killing the session clears them too, but any work in its sandbox that was not pushed is lost", second,
		"kill advice must warn that unpushed work is lost")
	assert.Contains(t, err.Error(), "pid 4242", "the evidence still follows")
}

// #8851: Launch starts a tmux session under this session's name, so it holds
// agentOpMu and never runs beside a relaunch, whose leftover sweep relies on
// no same-name replacement appearing mid-call.
func TestLaunchWaitsForARelaunchInFlight(t *testing.T) {
	be := NewFakeBackend()
	inst, err := NewInstance(InstanceOptions{Title: "serial", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.SetBackend(be)
	s := &localAgentServer{inst: inst}

	relaunching := make(chan struct{})
	release := make(chan struct{})
	relaunched := make(chan error, 1)
	go func() {
		relaunched <- s.relaunchWith(func() error {
			close(relaunching)
			<-release
			return nil
		})
	}()
	<-relaunching
	launched := make(chan error, 1)
	go func() { launched <- s.Launch(false) }()
	select {
	case <-be.StartCalled():
		t.Fatal("Launch ran beside a relaunch in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-relaunched)
	select {
	case <-be.StartCalled():
	case <-time.After(5 * time.Second):
		t.Fatal("Launch never ran after the relaunch finished")
	}
	be.CompleteStart()
	require.NoError(t, <-launched)
}

// #8851: the adopted launch respawns under this session's name too, so it
// holds the same agentOpMu as Launch and a relaunch.
func TestLaunchAdoptedWaitsForARelaunchInFlight(t *testing.T) {
	inst, err := NewInstance(InstanceOptions{Title: "adopted", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.SetBackend(&LocalBackend{})
	s, ok := inst.AgentServer().(*localAgentServer)
	require.True(t, ok)

	respawned := make(chan struct{})
	prev := adoptedRespawn
	adoptedRespawn = func(*LocalBackend, *Instance) error { close(respawned); return nil }
	t.Cleanup(func() { adoptedRespawn = prev })

	relaunching := make(chan struct{})
	release := make(chan struct{})
	relaunched := make(chan error, 1)
	go func() {
		relaunched <- s.relaunchWith(func() error {
			close(relaunching)
			<-release
			return nil
		})
	}()
	<-relaunching
	launched := make(chan error, 1)
	go func() { launched <- inst.LaunchAdopted(nil) }()
	select {
	case <-respawned:
		t.Fatal("LaunchAdopted respawned beside a relaunch in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-relaunched)
	require.NoError(t, <-launched)
	select {
	case <-respawned:
	default:
		t.Fatal("LaunchAdopted never respawned")
	}
}
