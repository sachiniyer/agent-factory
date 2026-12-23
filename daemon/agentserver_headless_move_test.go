package daemon

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// #8656 PR 4: the move snapshot's routes sit behind the agent-server's bearer
// check like every other route — a snapshot carries the workspace's uncommitted
// work — and /v1/health advertises them, which is how a driving daemon tells an
// older agent-server from one that failed.
func TestHeadlessMoveSnapshotRoutesRequireTheToken(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	hs := &headlessServer{as: newFakeHeadlessAgentServer(), title: "probe", events: newEventsHub()}
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	closeTCP, info, err := startTCPListener(hs.newMux(), cfg.ListenAddr, cfg, tokenGatePolicy{}, withoutWebShell, nil, nil)
	require.NoError(t, err)
	defer func() { _ = closeTCP.close() }()
	client := &http.Client{Timeout: 5 * time.Second}
	base := "http://" + info.Addr

	for _, r := range []struct{ method, path string }{
		{http.MethodPost, "/v1/agent/move-snapshot"},
		{http.MethodGet, "/v1/agent/move-bundle?id=x"},
		{http.MethodPost, "/v1/agent/workspace-facts"},
	} {
		req, err := http.NewRequest(r.method, base+r.path, strings.NewReader(`{"include_ignored":true}`))
		require.NoError(t, err)
		// Declared, so the JSON-body rule passes and the token is what refuses.
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s %s must refuse without the token", r.method, r.path)
	}
	require.Contains(t, agentServerWireFeatures, session.MoveSnapshotFeature)
}

// moveStopAgentServer is the fake headless agent-server plus the move's stop and
// the relaunch, counted, so the real headlessServer handlers can be driven end
// to end.
type moveStopAgentServer struct {
	*fakeHeadlessAgentServer
	stops, relaunches int
}

func (f *moveStopAgentServer) StopAgentForMove() error    { f.stops++; return nil }
func (f *moveStopAgentServer) Relaunch() error            { f.relaunches++; return nil }
func (f *moveStopAgentServer) CanRelaunch() (bool, error) { return true, nil }

// #8656 (independent review of 23dda529, P1): a move back stops the sandbox's
// agent and then needs its agent-server for the snapshot, the bundle, the
// rechecks and, on a rollback, the relaunch. Driven through the REAL
// headlessServer handlers by the real client — a fake server cannot hide an
// exit after the stop — the server answers every one of them after the stop.
func TestHeadlessMoveBackStepsAfterTheStop(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	git := func(dir string, args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	clone := filepath.Join(t.TempDir(), "clone")
	require.NoError(t, os.MkdirAll(clone, 0o755))
	git(clone, "init", "-q", "-b", "main")
	git(clone, "commit", "-q", "--allow-empty", "-m", "base")
	wt := filepath.Join(t.TempDir(), "wt")
	git(clone, "worktree", "add", "-q", "-b", "feat", wt)
	require.NoError(t, os.WriteFile(filepath.Join(wt, "wip.txt"), []byte("uncommitted\n"), 0o644))
	inst, err := session.FromInstanceData(session.InstanceData{Title: "probe", Path: clone, Branch: "feat", Status: session.Lost,
		Worktree: session.GitWorktreeData{RepoPath: clone, WorktreePath: wt, SessionName: "probe", BranchName: "feat"}})
	require.NoError(t, err)

	as := &moveStopAgentServer{fakeHeadlessAgentServer: newFakeHeadlessAgentServer()}
	hs := &headlessServer{as: as, inst: inst, title: "probe", events: newEventsHub()}
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	closeTCP, info, err := startTCPListener(hs.newMux(), cfg.ListenAddr, cfg, tokenGatePolicy{}, withoutWebShell, nil, nil)
	require.NoError(t, err)
	defer func() { _ = closeTCP.close() }()

	local := t.TempDir()
	git(local, "init", "-q")
	client, err := session.NewInstance(session.InstanceOptions{Title: "probe", Path: local, Program: "claude",
		RemoteAgentServer: &session.AgentServerEndpoint{URL: "http://" + info.Addr, Token: info.Token}})
	require.NoError(t, err)
	client.Branch = "feat"

	require.NoError(t, client.StopRemoteAgentForMove())
	require.Equal(t, 1, as.stops)
	snap, facts, err := client.RemoteMoveSnapshot(t.TempDir())
	require.NoError(t, err, "the server still serves the snapshot and its bundle after the stop")
	require.FileExists(t, snap.BundlePath)
	require.True(t, facts.Exists)
	again, _, err := client.RemoteMoveRecheck()
	require.NoError(t, err)
	require.Equal(t, snap.Tree, again.Tree)
	require.NoError(t, client.RelaunchInPlace(), "and the rollback's relaunch")
	require.Equal(t, 1, as.relaunches)
}
