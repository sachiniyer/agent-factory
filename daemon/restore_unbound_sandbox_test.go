package daemon

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/runtimetoken"
	"github.com/sachiniyer/agent-factory/session"
)

// #5571 W1.6: a listed host that is down when the daemon starts leaves its
// ssh/sandbox rows unbound, Lost and unstarted. On master restore refused such a
// row outright ("is not started"), --force-reap included, so the session came
// back only through a daemon restart after its host returned. Restore now
// reattaches the workspace the row already has, never reaps it unasked, and
// --force-reap replaces it as its help says.

type returningHost struct {
	srv *httptest.Server
	up  atomic.Bool
	// agentDead makes the agent-server answer that its agent is gone.
	agentDead atomic.Bool
	mu        sync.Mutex
	paths     []string
	// watch is the row whose Kill affordance each dial records: the restore's
	// fence must hide Kill for the whole reconnect, as on the ordinary path.
	watch         *session.Instance
	killAtDial    []bool
	projectedKill []bool
	// refusal, when set, is what ssh says instead of a timeout while the host is down.
	refusal string
}

func newReturningHost(t *testing.T) *returningHost {
	t.Helper()
	h := &returningHost{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.paths = append(h.paths, r.URL.Path)
		h.mu.Unlock()
		if r.URL.Path != "/v1/agent/alive" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"alive": !h.agentDead.Load()}})
	}))
	t.Cleanup(h.srv.Close)
	return h
}

// tunnel stands in for the ssh -L reattach opens: it fails while the host is down.
func (h *returningHost) tunnel(string) (*session.AgentServerEndpoint, error) {
	h.mu.Lock()
	if h.watch != nil {
		h.killAtDial = append(h.killAtDial, h.watch.CanKill())
		h.projectedKill = append(h.projectedKill, h.watch.ToInstanceData().CanKill)
	}
	refusal := h.refusal
	h.mu.Unlock()
	if !h.up.Load() {
		if refusal != "" {
			return nil, errors.New(refusal)
		}
		return nil, errors.New("ssh: connect to host sandbox-host port 22: Connection timed out")
	}
	return &session.AgentServerEndpoint{URL: h.srv.URL}, nil
}

func (h *returningHost) requested() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.paths...)
}

// reloadUnboundSandboxRow registers the row a daemon (this version or an older
// one that wrote the W1.1 identity) loads from instances.json for a session whose
// host did not answer at startup. Its reap only counts: the host is reachable
// by the time it would run, so a call is a deleted workspace.
func reloadUnboundSandboxRow(t *testing.T, m *Manager, repoID, repoPath, title, branch string, h *returningHost) (*session.Instance, *atomic.Int32) {
	t.Helper()
	_, err := runtimetoken.EnsureKey()
	require.NoError(t, err)
	ref, err := runtimetoken.NewTokenRef()
	require.NoError(t, err)
	data := session.InstanceData{
		ID: "id-" + title, Title: title, Path: repoPath, Program: "claude", Branch: branch,
		Status: session.Running, Liveness: session.LiveRunning, BackendType: "sandbox",
		RuntimeCleanup: &session.RuntimeCleanupData{Sandbox: &session.SandboxRuntimeCleanupData{
			SSHCommand: "ssh sandbox-host", SessionDir: "/home/af/.af-sessions/" + title, RemotePID: "4242",
			RemoteAddr: "127.0.0.1:7777", AgentServerVersion: session.DaemonVersion(), TokenRef: ref,
		}},
	}
	raw, err := json.Marshal([]session.InstanceData{data})
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, raw))
	inst, err := session.FromInstanceData(data)
	require.NoError(t, err)
	session.SetReattachTunnelForTest(inst, h.tunnel)
	reaps := &atomic.Int32{}
	session.SetRuntimeTeardownForTest(inst, func() error {
		reaps.Add(1)
		return nil
	})
	require.True(t, inst.SandboxRuntimeUnbound(), "setup: the row must be the unbound shape under test")
	require.False(t, inst.Started(), "setup: the loader leaves an unbound row unstarted")
	h.mu.Lock()
	h.watch = inst
	h.mu.Unlock()
	m.mu.Lock()
	m.instances[daemonInstanceKey(repoID, title)] = inst
	m.mu.Unlock()
	return inst, reaps
}

func TestRestoreReattachesAnUnboundSandboxRowInsteadOfReplacingIt(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	host := newReturningHost(t)
	inst, reaps := reloadUnboundSandboxRow(t, manager, repoID, repoPath, "host-was-down", "", host)

	// The host is still down: nothing proves the workspace gone, so restore refuses.
	_, _, err := manager.RestoreSession(RestoreSessionRequest{Title: "host-was-down", RepoID: repoID})
	require.Error(t, err, "restore replaced a sandbox it could not reach")
	assert.Contains(t, err.Error(), "could not reconnect")
	assert.Contains(t, err.Error(), "discard anything it has not pushed")
	assert.Zero(t, reaps.Load(), "the workspace was reaped while its host was down")
	assert.Equal(t, session.LiveLost, inst.GetLiveness())
	assert.True(t, inst.SandboxRuntimeUnbound(), "a refused restore leaves the row reattachable")
	assert.False(t, inst.Started(), "a refused restore leaves the row as the loader gave it")

	// The host returns: restore reattaches the workspace it already has.
	host.up.Store(true)
	_, _, err = manager.RestoreSession(RestoreSessionRequest{Title: "host-was-down", RepoID: repoID})
	require.NoError(t, err)
	assert.Zero(t, reaps.Load(), "restore reaped the workspace (and its unpushed work) on a host that came back")
	assert.NotEqual(t, session.LiveLost, inst.GetLiveness())
	assert.False(t, inst.SandboxRuntimeUnbound(), "the row is bound to its agent-server again")
	host.mu.Lock()
	killAtDial, projected := append([]bool(nil), host.killAtDial...), append([]bool(nil), host.projectedKill...)
	host.mu.Unlock()
	require.Len(t, killAtDial, 2, "each restore dialled the host once")
	for i := range killAtDial {
		assert.False(t, killAtDial[i], "Kill was offered while the restore's reconnect held the claim (dial %d)", i)
		assert.False(t, projected[i], "the projected can_kill offered Kill during the reconnect (dial %d)", i)
	}
	assert.True(t, inst.CanKill(), "the fence is released once the restore returns")
	for _, p := range host.requested() {
		assert.False(t, strings.Contains(p, "provision") || strings.Contains(p, "launch"),
			"a reattach sends no provision or launch, got %s", p)
	}
}

func TestForceReapOfAnUnboundSandboxRowWithoutADurableBranchRefusesAndUnadmits(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	host := newReturningHost(t)
	host.up.Store(true)
	inst, reaps := reloadUnboundSandboxRow(t, manager, repoID, repoPath, "force-no-branch", "", host)

	// --force-reap is admitted past the started rule, skips the reattach, and
	// reaches the indeterminate arm, whose durable-branch guard refuses a row with
	// no recorded branch rather than cloning the default branch.
	_, _, err := manager.RestoreSession(RestoreSessionRequest{Title: "force-no-branch", RepoID: repoID, ForceReap: true})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "is not started", "--force-reap must reach the replacement path")
	assert.Contains(t, err.Error(), "cannot replace the sandbox")
	assert.Zero(t, reaps.Load())
	assert.Empty(t, host.requested(), "--force-reap skips the reattach")
	assert.False(t, inst.Started(), "a forced restore that replaced nothing un-admits the row")
	assert.True(t, inst.SandboxRuntimeUnbound())
}

func TestForceReapOfAnUnboundSandboxRowReapsItsWorkspace(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	host := newReturningHost(t)
	host.up.Store(true)
	_, reaps := reloadUnboundSandboxRow(t, manager, repoID, repoPath, "force-branch", "af/force-branch", host)

	// With the branch durable, the flag does what its help says: the recorded
	// workspace is reaped for a replacement (which this fixture cannot provision).
	_, _, _ = manager.RestoreSession(RestoreSessionRequest{Title: "force-branch", RepoID: repoID, ForceReap: true})
	assert.Equal(t, int32(1), reaps.Load(), "--force-reap did not replace the unbound sandbox")
	assert.Empty(t, host.requested(), "--force-reap skips the reattach")
}

func TestUnboundSandboxRowCarryingTheOutageFlagTakesTheReattachPath(t *testing.T) {
	// The one state both restore paths could seem to claim: an unbound
	// ssh/sandbox row that also carries the W1.3 outage flag. #8672's in-place
	// restore serves live hook rows; this row is Lost and ssh/sandbox, so it is
	// reattached here and is never refused as "still marked live".
	manager, repoID, repoPath := newStatusTestManager(t)
	host := newReturningHost(t)
	host.up.Store(true)
	inst, reaps := reloadUnboundSandboxRow(t, manager, repoID, repoPath, "flagged-unbound", "", host)
	inst.SetUnreachable(errors.New("ssh: connect to host sandbox-host port 22: Connection timed out"))
	require.NotNil(t, inst.UnreachableSnapshot())

	_, _, err := manager.RestoreSession(RestoreSessionRequest{Title: "flagged-unbound", RepoID: repoID})
	require.NoError(t, err)
	assert.Zero(t, reaps.Load())
	assert.False(t, inst.SandboxRuntimeUnbound(), "the row is bound to its agent-server again")
	assert.Nil(t, inst.UnreachableSnapshot(), "the answered reattach retires the outage flag")
}

func TestRestoreOfAnUnboundRowWhoseAgentDiedTakesTheRecoveryNotTheHeal(t *testing.T) {
	// Codex on 3d3d5565: the host returns with its agent-server up but the agent
	// dead. The reattach succeeds, so it must not leave the row Running: the
	// restore's probe answers dead and the recovery that follows needs Lost.
	// This stand-in advertises no relaunch and refuses the push, so the
	// preserve-first recovery refuses, and the row stays Lost and unreaped.
	manager, repoID, repoPath := newStatusTestManager(t)
	host := newReturningHost(t)
	host.up.Store(true)
	host.agentDead.Store(true)
	inst, reaps := reloadUnboundSandboxRow(t, manager, repoID, repoPath, "agent-died", "", host)

	_, _, err := manager.RestoreSession(RestoreSessionRequest{Title: "agent-died", RepoID: repoID})
	require.Error(t, err, "a dead agent was healed as if it were alive")
	assert.NotContains(t, err.Error(), "is not lost", "the recovery was refused because the reattach marked the row Running")
	assert.Equal(t, session.LiveLost, inst.GetLiveness(), "a dead agent must not be left marked Running")
	assert.Zero(t, reaps.Load())
	assert.Contains(t, host.requested(), "/v1/agent/archive", "the preserve-first recovery ran")
}

// autoReattachClock pins nowFunc so a test can step over the owed-reconnect
// backoff.
func autoReattachClock(t *testing.T) func(time.Duration) {
	t.Helper()
	clock := &atomic.Int64{}
	clock.Store(time.Now().UnixNano())
	prev := nowFunc
	nowFunc = func() time.Time { return time.Unix(0, clock.Load()) }
	t.Cleanup(func() { nowFunc = prev })
	return func(d time.Duration) { clock.Add(int64(d)) }
}

func (h *returningHost) dials() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.killAtDial)
}

// sweepOnce runs one status-sweep pass over the owed reconnects and waits for
// the attempts it started.
func sweepOnce(m *Manager) {
	m.sweepHostWakes()
	m.backgroundMutationWG.Wait()
}

func TestUnboundSandboxRowIsReattachedAutomaticallyWhenItsHostReturns(t *testing.T) {
	// #5571 W1.6 follow-up: on master nothing ever dialed this row again after the
	// startup reattach failed, so it came back only through a manual restore or a
	// daemon restart. The owed-reconnect sweep now retries the same reattach, with
	// backoff, and never provisions, reaps or launches anything.
	advance := autoReattachClock(t)
	manager, repoID, repoPath := newStatusTestManager(t)
	host := newReturningHost(t)
	inst, reaps := reloadUnboundSandboxRow(t, manager, repoID, repoPath, "auto-back", "", host)
	_, events := manager.events.subscribe()
	// The host refuses af's login: the row must say so, in ssh's words, rather
	// than read plain Lost while the retry runs (independent review on f9acbf03).
	host.mu.Lock()
	host.refusal = "sandbox@sandbox-host: Permission denied (publickey)."
	host.mu.Unlock()
	causeOnRow := func(when string) {
		t.Helper()
		u := inst.UnreachableSnapshot()
		require.NotNil(t, u, "%s: the row does not show why the reattach failed", when)
		assert.Contains(t, u.Error, "Permission denied (publickey)", when)
		projected := inst.ToInstanceData().Unreachable
		require.NotNil(t, projected, "%s: list, get and the clients do not see the cause", when)
		assert.Contains(t, projected.Error, "Permission denied (publickey)", when)
	}

	// Daemon start, login refused: the startup reattach fails and the row is owed.
	manager.reattachRestoredRuntimes()
	manager.reattachRuns.wg.Wait()
	manager.backgroundMutationWG.Wait()
	require.Equal(t, 1, host.dials(), "the startup reattach dialed once")
	require.True(t, inst.SandboxRuntimeUnbound())
	causeOnRow("after the startup reattach")
	// A status tick must not wipe it: the poll skips an unstarted row.
	manager.refreshInstanceStatus(repoID, inst)
	causeOnRow("after a status tick")

	sweepOnce(manager)
	assert.Equal(t, 1, host.dials(), "the retry waits for its backoff")

	advance(hostWakeBackoffBase + time.Second)
	sweepOnce(manager)
	assert.Equal(t, 2, host.dials(), "the sweep retried the reattach, refused login or not")
	assert.True(t, inst.SandboxRuntimeUnbound(), "a refused host leaves the row as it was")
	assert.False(t, inst.Started())
	assert.Equal(t, session.LiveLost, inst.GetLiveness())
	causeOnRow("after a failed retry")

	// The host returns: the next due sweep binds the workspace the row recorded.
	host.up.Store(true)
	advance(hostWakeBackoffCap)
	sweepOnce(manager)
	assert.Equal(t, 3, host.dials())
	assert.False(t, inst.SandboxRuntimeUnbound(), "the row is bound to its agent-server again")
	assert.True(t, inst.Started())
	assert.NotEqual(t, session.LiveLost, inst.GetLiveness())
	assert.Nil(t, inst.UnreachableSnapshot(), "the answered reattach retires the outage note and its cause")
	assert.Zero(t, reaps.Load(), "the automatic recovery reaped the workspace")
	for _, p := range host.requested() {
		assert.False(t, strings.Contains(p, "provision") || strings.Contains(p, "launch"),
			"a reattach sends no provision or launch, got %s", p)
	}

	// Clients see the session return without a refresh: the recovered row is published.
	published := false
	for !published {
		select {
		case ev := <-events:
			var data session.InstanceData
			if ev.Type != agentproto.EventSessionUpdated || json.Unmarshal(ev.Data, &data) != nil || data.Title != "auto-back" {
				continue
			}
			published = data.Liveness != session.LiveLost && data.Unreachable == nil
		case <-time.After(3 * time.Second):
			t.Fatal("the recovered row was never published")
		}
	}

	// The obligation is settled: nothing dials a bound row again.
	advance(time.Hour)
	sweepOnce(manager)
	assert.Equal(t, 3, host.dials())
}

func TestOwedSandboxReattachIsDroppedOnceARestoreBoundTheRow(t *testing.T) {
	advance := autoReattachClock(t)
	manager, repoID, repoPath := newStatusTestManager(t)
	host := newReturningHost(t)
	inst, reaps := reloadUnboundSandboxRow(t, manager, repoID, repoPath, "restored-first", "", host)

	manager.reattachRestoredRuntimes()
	manager.reattachRuns.wg.Wait()
	manager.backgroundMutationWG.Wait()
	require.Equal(t, 1, host.dials())

	host.up.Store(true)
	_, _, err := manager.RestoreSession(RestoreSessionRequest{Title: "restored-first", RepoID: repoID})
	require.NoError(t, err)
	require.Equal(t, 2, host.dials())
	require.False(t, inst.SandboxRuntimeUnbound())

	advance(hostWakeBackoffBase + time.Second)
	sweepOnce(manager)
	assert.Equal(t, 2, host.dials(), "the sweep re-dialed a row the restore had already bound")
	assert.Zero(t, reaps.Load())
	manager.mu.Lock()
	st := manager.hostWakes[stableSessionKey(repoID, inst)]
	manager.mu.Unlock()
	require.NotNil(t, st)
	assert.False(t, st.reconnectOwed, "the settled row is no longer owed")
}
