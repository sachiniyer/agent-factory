package session

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A signal to a sandbox's agent-server (a reboot, docker stop, an OOM stop of
// its unit) takes the workspace-preserving stop (#8737): the agent and tabs
// stop, and the tree, its uncommitted work, its branch and an owed rebuild
// teardown stay. A second stop (StopPreserving's own SIGTERM) changes nothing,
// the restarted server adopts the kept tree, and only an explicit Kill
// removes it.
func TestSignalStopKeepsUncommittedWorkAndKillRemovesIt(t *testing.T) {
	_, gw, branch := hostedWorkspace(t)
	path := gw.GetWorktreePath()
	require.NoError(t, os.WriteFile(filepath.Join(path, "uncommitted.txt"), []byte("unsaved work"), 0o644))
	hosted := func() *Instance {
		inst, err := NewInstance(InstanceOptions{
			Title: "restart-adopt", Path: gw.GetRepoPath(), Program: "claude",
			Backend: BackendLocal, HostedRemotely: true, BranchName: branch,
		})
		require.NoError(t, err)
		return inst
	}

	// A server that was never given the workspace stops cleanly.
	require.NoError(t, hosted().AgentServer().(WorkspaceStopper).StopPreservingWorkspace())

	inst := hosted()
	inst.mu.Lock()
	inst.setGitWorktreeLocked(gw)
	inst.mu.Unlock()
	markerDir := t.TempDir()
	key := RebuildTeardownKey(gw.GetRepoPath(), inst.Title)
	require.NoError(t, inst.InstallDurableRebuildTeardown(markerDir, key))
	require.NoError(t, inst.SetRebuildTeardownPending(true))

	stopper := inst.AgentServer().(WorkspaceStopper)
	require.NoError(t, stopper.StopPreservingWorkspace())
	require.NoError(t, stopper.StopPreservingWorkspace(), "a second stop is a no-op")
	data, rerr := os.ReadFile(filepath.Join(path, "uncommitted.txt"))
	require.NoError(t, rerr, "the signal's stop keeps the uncommitted file")
	assert.Equal(t, "unsaved work", string(data))
	assert.Contains(t, gitOut(t, gw.GetRepoPath(), "branch", "--list", branch), branch, "and the branch")
	assert.FileExists(t, filepath.Join(markerDir, RebuildTeardownMarkerName(key)), "and the owed rebuild teardown")

	restarted := hosted()
	require.NoError(t, restarted.adoptExistingWorktree(), "the restarted server adopts the kept tree")
	require.Equal(t, path, restarted.gitWorktree.GetWorktreePath())

	_ = restarted.AgentServer().Kill(false)
	_, statErr := os.Stat(path)
	assert.True(t, os.IsNotExist(statErr), "the explicit Kill still removes the workspace: %v", statErr)
}

// A fresh sandbox whose agent failed to start no longer has its workspace
// removed by the reap's signal (#8737), so its clean-up asks the agent-server
// for the Kill explicitly before reaping the sandbox.
func TestFailedStartAsksForTheKillBeforeTheReap(t *testing.T) {
	srv := newTabWireServer(t).route("/v1/agent/kill", map[string]any{"ok": true})
	httpSrv := httptest.NewServer(srv.mux)
	defer httpSrv.Close()
	var killedBeforeReap bool
	i := &Instance{Title: "s", remoteClient: srv.client(t, httpSrv.URL)}
	i.runtimeTeardown = func() error {
		killedBeforeReap = srv.methods["/v1/agent/kill"] == "POST"
		return nil
	}
	require.NoError(t, i.teardownAfterStartFailure())
	assert.True(t, killedBeforeReap, "the explicit Kill reached the agent-server before the reap")
}
