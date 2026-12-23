package session

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #8514: an agent that renames or switches the branch in its own checkout is
// ordinary, and a daemon restart (every `af upgrade`) must not strand the
// session for it. The restarted agent-server finds the workspace by where it
// was placed and git's own evidence that it is this session's, never by
// branch name alone and never by guessing.

// spyAgentKill binds a tmux session whose kill is recorded, so a test can prove
// adoption stopped nothing.
func spyAgentKill(inst *Instance) *bool {
	killed := false
	inst.setTmuxLocked(tmux.NewTmuxSessionWithDeps("restart-adopt", "claude", nil, cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			if strings.Contains(strings.Join(c.Args, " "), "kill-session") {
				killed = true
			}
			return nil
		},
		OutputFunc: func(*exec.Cmd) ([]byte, error) { return []byte(""), nil },
	}))
	return &killed
}

// assertUntouched proves a refused adoption rebuilt, stopped and deleted nothing.
func assertUntouched(t *testing.T, inst *Instance, path string, killed *bool) {
	t.Helper()
	assert.Nil(t, inst.gitWorktree, "nothing is adopted")
	assert.False(t, *killed, "the surviving agent is not stopped")
	entries, _ := filepath.Glob(path + "-*")
	assert.Empty(t, entries, "no second checkout was created")
}

func TestAdoptExistingWorktreeFollowsItsAgentOffTheRecordedBranch(t *testing.T) {
	for _, tc := range []struct {
		name string
		move []string
		want string
	}{
		{"renamed with git branch -m", []string{"branch", "-m", "af/restart-adopt", "af/restart-adopt-core"}, "af/restart-adopt-core"},
		{"switched with git checkout -b", []string{"checkout", "-b", "other-branch"}, "other-branch"},
		{"renamed then switched", []string{"branch", "-m", "af/restart-adopt", "renamed"}, "next"},
		// Detached HEAD names no branch: the work keeps the session's, the name
		// an archive publishes HEAD under.
		{"detached", []string{"checkout", "--detach"}, "af/restart-adopt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst, gw, _ := hostedWorkspace(t)
			path := gw.GetWorktreePath()
			require.NoError(t, os.WriteFile(filepath.Join(path, "uncommitted.txt"), []byte("surviving work"), 0o644))
			gitOut(t, path, tc.move...)
			if tc.want == "next" {
				gitOut(t, path, "checkout", "-b", "next")
			}
			killed := spyAgentKill(inst)

			require.NoError(t, inst.adoptExistingWorktree())
			require.NotNil(t, inst.gitWorktree)
			assert.Equal(t, path, inst.gitWorktree.GetWorktreePath(), "adopted where the session's checkout was placed")
			assert.Equal(t, tc.want, inst.Branch, "the row shows the branch the work is on")
			assert.Equal(t, tc.want, inst.gitWorktree.GetBranchName(), "push and archive publish the branch the work is on")
			assert.False(t, inst.gitWorktree.BranchCreatedByUs(), "a cleanup never deletes the agent's branch")
			assert.False(t, *killed, "the surviving agent keeps running")
			data, err := os.ReadFile(filepath.Join(path, "uncommitted.txt"))
			require.NoError(t, err)
			assert.Equal(t, "surviving work", string(data))
			entries, _ := filepath.Glob(path + "-*")
			assert.Empty(t, entries, "no second checkout was created")
		})
	}
}

func TestAdoptExistingWorktreeRefusesWhatItCannotProveIsThisSessions(t *testing.T) {
	t.Run("another session's worktree now at that place", func(t *testing.T) {
		inst, gw, _ := hostedWorkspace(t)
		path := gw.GetWorktreePath()
		gitOut(t, inst.Path, "worktree", "remove", "--force", path)
		gitOut(t, inst.Path, "worktree", "add", "-b", "someone-else", path, "main")
		require.NoError(t, os.WriteFile(filepath.Join(path, "theirs.txt"), []byte("their work"), 0o644))
		killed := spyAgentKill(inst)

		err := inst.adoptExistingWorktree()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not record it leaving this session's branch")
		assertUntouched(t, inst, path, killed)
		data, rerr := os.ReadFile(filepath.Join(path, "theirs.txt"))
		require.NoError(t, rerr, "the other session's work is untouched")
		assert.Equal(t, "their work", string(data))
		assert.Equal(t, "someone-else", strings.TrimSpace(gitOut(t, path, "rev-parse", "--abbrev-ref", "HEAD")))
	})

	t.Run("the switched checkout is missing", func(t *testing.T) {
		inst, gw, _ := hostedWorkspace(t)
		path := gw.GetWorktreePath()
		gitOut(t, path, "checkout", "-b", "other-branch")
		require.NoError(t, os.RemoveAll(path))
		killed := spyAgentKill(inst)

		err := inst.adoptExistingWorktree()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not proven to be this session's")
		assertUntouched(t, inst, path, killed)
		_, serr := os.Stat(path)
		assert.True(t, os.IsNotExist(serr), "nothing is rebuilt from a branch that is not the work's")
	})

	t.Run("no branch history to prove it", func(t *testing.T) {
		inst, gw, _ := hostedWorkspace(t)
		path := gw.GetWorktreePath()
		gitOut(t, path, "checkout", "-b", "other-branch")
		leaf := strings.TrimSpace(gitOut(t, path, "rev-parse", "--git-dir"))
		require.NoError(t, os.Remove(filepath.Join(leaf, "logs", "HEAD")))
		require.NoError(t, os.WriteFile(filepath.Join(path, "uncommitted.txt"), []byte("surviving work"), 0o644))
		killed := spyAgentKill(inst)

		err := inst.adoptExistingWorktree()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not record it leaving")
		assertUntouched(t, inst, path, killed)
		data, rerr := os.ReadFile(filepath.Join(path, "uncommitted.txt"))
		require.NoError(t, rerr)
		assert.Equal(t, "surviving work", string(data))
	})

	t.Run("nothing at that place nor on the branch", func(t *testing.T) {
		inst, gw, branch := hostedWorkspace(t)
		path := gw.GetWorktreePath()
		gitOut(t, inst.Path, "worktree", "remove", "--force", path)
		killed := spyAgentKill(inst)

		err := inst.adoptExistingWorktree()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "git lists no worktree on branch")
		assertUntouched(t, inst, path, killed)
		_, serr := os.Stat(path)
		assert.True(t, os.IsNotExist(serr), "an absence proves nothing, so nothing is rebuilt")
		gitOut(t, inst.Path, "rev-parse", "--verify", "refs/heads/"+branch)
	})
}

// The daemon side: a restart adoption's Provision answer carries the branch
// the worktree was adopted on, and the row records it as never seen pushed, so
// a later replacement asks origin before fetching it. A row an older
// agent-server answers (no branch) keeps the one it has.
func TestRestartAdoptionRecordsTheBranchTheHostAdoptedOn(t *testing.T) {
	for _, tc := range []struct {
		name, answer, want string
		unpushed           bool
	}{
		{"moved branch", "af/x-core", "af/x-core", true},
		{"same branch", "af/x", "af/x", false},
		{"older agent-server", "", "af/x", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data := map[string]any{"ok": true}
				if r.URL.Path == "/v1/agent/provision" && tc.answer != "" {
					data["branch"] = tc.answer
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			}))
			t.Cleanup(srv.Close)
			rc, err := newRemoteAgentClient(AgentServerEndpoint{URL: srv.URL}, "x")
			require.NoError(t, err)
			inst := &Instance{Title: "x", Branch: "af/x"}

			require.NoError(t, (&remoteAgentServer{rc: rc, inst: inst, restartAdoption: true}).Provision(false))
			assert.Equal(t, tc.want, inst.GetBranch())
			_, unverified := inst.restoreCheckpointLocked()
			assert.Equal(t, tc.unpushed, unverified)
		})
	}
}
