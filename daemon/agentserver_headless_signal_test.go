package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/git"
)

// The real shutdown path over a real worktree (#8737): what a SIGTERM runs on
// a server that never adopted its workspace keeps the worktree, its
// uncommitted file and its branch; the explicit Kill RPC still removes the
// worktree. On master the signal's path ran Kill and the file was gone.
func TestSignalShutdownKeepsTheWorkspaceAndKillRemovesIt(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repo := setupControlRepo(t)
	const branch = "af/signal-keeps"
	gw, _, err := git.NewGitWorktreeNamed(repo, "signal-keeps", branch)
	require.NoError(t, err)
	require.NoError(t, gw.Setup())
	path := gw.GetWorktreePath()
	require.NoError(t, os.WriteFile(filepath.Join(path, "uncommitted.txt"), []byte("unsaved work"), 0o644))

	inst, err := session.NewInstance(session.InstanceOptions{
		Title: "signal-keeps", Path: repo, Program: "claude",
		Backend: session.BackendLocal, HostedRemotely: true, BranchName: branch,
	})
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	hs := &headlessServer{as: inst.AgentServer(), inst: inst}

	require.NoError(t, hs.shutdownWorkspace())
	data, err := os.ReadFile(filepath.Join(path, "uncommitted.txt"))
	require.NoError(t, err, "a signal keeps the uncommitted file")
	require.Equal(t, "unsaved work", string(data))
	out, err := exec.Command("git", "-C", repo, "branch", "--list", branch).CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.True(t, strings.Contains(string(out), branch), "a signal keeps the branch: %q", out)

	inst.SetGitWorktreeForTest(gw) // what the restart's adoption binds again
	hs = &headlessServer{as: inst.AgentServer(), inst: inst}
	var resp agentOKResponse
	require.NoError(t, hs.Kill(struct{}{}, &resp))
	_, err = os.Stat(path)
	require.True(t, os.IsNotExist(err), "the explicit Kill RPC removes the worktree: %v", err)
}
