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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/runtimetoken"
	"github.com/sachiniyer/agent-factory/session"
)

// #5571 W1.6: a listed host that is down when the daemon starts leaves its
// ssh/sandbox rows unbound and Lost. Restoring one once the host is back must
// reattach the workspace it already has. Before the fix the clientless row
// answered "not provisioned", restore read that as probeAbsent, and the
// replacement reaped the session dir (workspace, uncommitted files, unpushed
// commits) on the host that had just come back.

type returningHost struct {
	srv   *httptest.Server
	up    atomic.Bool
	mu    sync.Mutex
	paths []string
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
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"alive": true}})
	}))
	t.Cleanup(h.srv.Close)
	return h
}

// tunnel stands in for the ssh -L reattach opens: it fails while the host is down.
func (h *returningHost) tunnel(string) (*session.AgentServerEndpoint, error) {
	if !h.up.Load() {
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
func reloadUnboundSandboxRow(t *testing.T, m *Manager, repoID, repoPath, title string, h *returningHost) (*session.Instance, *atomic.Int32) {
	t.Helper()
	_, err := runtimetoken.EnsureKey()
	require.NoError(t, err)
	ref, err := runtimetoken.NewTokenRef()
	require.NoError(t, err)
	data := session.InstanceData{
		ID: "id-" + title, Title: title, Path: repoPath, Program: "claude",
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
	m.mu.Lock()
	m.instances[daemonInstanceKey(repoID, title)] = inst
	m.mu.Unlock()
	return inst, reaps
}

func TestRestoreReattachesAnUnboundSandboxRowInsteadOfReplacingIt(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	host := newReturningHost(t)
	inst, reaps := reloadUnboundSandboxRow(t, manager, repoID, repoPath, "host-was-down", host)

	// The host is still down: nothing proves the workspace gone, so restore refuses.
	_, _, err := manager.RestoreSession(RestoreSessionRequest{Title: "host-was-down", RepoID: repoID})
	require.Error(t, err, "restore replaced a sandbox it could not reach")
	assert.Contains(t, err.Error(), "could not reconnect")
	assert.Contains(t, err.Error(), "discard anything it has not pushed")
	assert.Zero(t, reaps.Load(), "the workspace was reaped while its host was down")
	assert.Equal(t, session.LiveLost, inst.GetLiveness())
	assert.True(t, inst.SandboxRuntimeUnbound(), "a refused restore leaves the row reattachable")

	// The host returns: restore reattaches the workspace it already has.
	host.up.Store(true)
	_, _, err = manager.RestoreSession(RestoreSessionRequest{Title: "host-was-down", RepoID: repoID})
	require.NoError(t, err)
	assert.Zero(t, reaps.Load(), "restore reaped the workspace (and its unpushed work) on a host that came back")
	assert.NotEqual(t, session.LiveLost, inst.GetLiveness())
	assert.False(t, inst.SandboxRuntimeUnbound(), "the row is bound to its agent-server again")
	for _, p := range host.requested() {
		assert.False(t, strings.Contains(p, "provision") || strings.Contains(p, "launch"),
			"a reattach sends no provision or launch, got %s", p)
	}
}

func TestForceReapOfAnUnboundSandboxRowSkipsTheReattachAndNeedsADurableBranch(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	host := newReturningHost(t)
	host.up.Store(true)
	_, reaps := reloadUnboundSandboxRow(t, manager, repoID, repoPath, "force-unbound", host)

	// --force-reap no longer rides the absence arm, which replaced unconditionally:
	// it takes the indeterminate one, whose durable-branch guard refuses a row
	// with no recorded branch instead of cloning the default branch.
	_, _, err := manager.RestoreSession(RestoreSessionRequest{Title: "force-unbound", RepoID: repoID, ForceReap: true})
	require.Error(t, err)
	assert.Zero(t, reaps.Load())
	assert.Empty(t, host.requested(), "--force-reap skips the reattach")
}
