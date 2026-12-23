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

// moveOffBranch moves the session's checkout off its branch the way an agent
// does. Checking out the default branch needs it free, as it is in a sandbox
// clone whose agent switched the clone itself off it.
var moveOffBranch = []struct {
	name  string
	moves [][]string
	want  string // the session's branch after adoption
}{
	{"renamed with git branch -m", [][]string{{"branch", "-m", "af/restart-adopt", "af/restart-adopt-core"}}, "af/restart-adopt-core"},
	{"renamed twice", [][]string{{"branch", "-m", "af/restart-adopt", "a"}, {"branch", "-m", "a", "b"}}, "b"},
	{"renamed, switched away and back", [][]string{{"branch", "-m", "af/restart-adopt", "a"}, {"checkout", "-b", "c"}, {"checkout", "a"}}, "a"},
	// A branch the agent only checked out is never the session's: an archive
	// pushes HEAD to the session's branch, so following it would publish a
	// snapshot commit onto someone else's branch (#8697 review).
	{"switched with git checkout -b", [][]string{{"checkout", "-b", "other-branch"}}, "af/restart-adopt"},
	{"renamed then switched", [][]string{{"branch", "-m", "af/restart-adopt", "renamed"}, {"checkout", "-b", "next"}}, "af/restart-adopt"},
	{"on the default branch", [][]string{{"checkout", "main"}}, "af/restart-adopt"},
	{"detached", [][]string{{"checkout", "--detach"}}, "af/restart-adopt"},
}

func TestAdoptExistingWorktreeFollowsItsAgentOffTheRecordedBranch(t *testing.T) {
	for _, tc := range moveOffBranch {
		t.Run(tc.name, func(t *testing.T) {
			inst, gw, branch := hostedWorkspace(t)
			path := gw.GetWorktreePath()
			gitOut(t, inst.Path, "checkout", "--detach")
			require.NoError(t, os.WriteFile(filepath.Join(path, "uncommitted.txt"), []byte("surviving work"), 0o644))
			for _, move := range tc.moves {
				gitOut(t, path, move...)
			}
			killed := spyAgentKill(inst)

			require.NoError(t, inst.adoptExistingWorktree())
			require.NotNil(t, inst.gitWorktree)
			assert.Equal(t, path, inst.gitWorktree.GetWorktreePath(), "adopted where the session's checkout was placed")
			assert.Equal(t, tc.want, inst.Branch, "the row shows the session's branch")
			assert.Equal(t, tc.want, inst.gitWorktree.GetBranchName(), "push and archive publish the session's branch")
			assert.False(t, inst.gitWorktree.BranchCreatedByUs(), "a cleanup never deletes the agent's branch")
			assert.False(t, *killed, "the surviving agent keeps running")
			data, err := os.ReadFile(filepath.Join(path, "uncommitted.txt"))
			require.NoError(t, err)
			assert.Equal(t, "surviving work", string(data))
			entries, _ := filepath.Glob(path + "-*")
			assert.Empty(t, entries, "no second checkout was created")

			// The next restart adopts it again on the same evidence: the
			// restarted agent-server is launched with the recorded branch.
			again := &Instance{Title: inst.Title, Path: inst.Path, branchName: branch, hostedRemotely: true}
			require.NoError(t, again.InstallDurableRebuildTeardown(t.TempDir(), RebuildTeardownKey(inst.Path, inst.Title)))
			require.NoError(t, again.adoptExistingWorktree())
			require.NotNil(t, again.gitWorktree)
			assert.Equal(t, path, again.gitWorktree.GetWorktreePath())
			assert.Equal(t, tc.want, again.Branch)
		})
	}
}

// The archive after such an adoption, through the real push to a local bare
// origin: a branch the agent only checked out, or renamed the session's branch
// onto when it is the default branch, stays exactly as origin has it, and the
// work lands on the session's branch.
func TestArchiveAfterAdoptionNeverPushesToABranchTheAgentOnlyCheckedOut(t *testing.T) {
	for _, tc := range []struct {
		name       string
		originHead string // the branch refs/remotes/origin/HEAD names; "" leaves it missing
		move       []string
	}{
		{"checked out the default branch", "", []string{"checkout", "main"}},
		{"checked out another existing branch", "", []string{"checkout", "feature"}},
		{"renamed onto main with git branch -M", "", []string{"branch", "-M", "main"}},
		{"renamed onto the branch origin/HEAD names", "feature", []string{"branch", "-M", "feature"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst, gw, branch := hostedWorkspace(t)
			path := gw.GetWorktreePath()
			origin := filepath.Join(t.TempDir(), "origin.git")
			gitOut(t, inst.Path, "init", "-q", "--bare", origin)
			gitOut(t, inst.Path, "remote", "add", "origin", origin)
			gitOut(t, inst.Path, "branch", "feature", "main")
			gitOut(t, inst.Path, "push", "-q", "origin", "main", "feature")
			if tc.originHead != "" {
				gitOut(t, inst.Path, "remote", "set-head", "origin", tc.originHead)
			}
			before := gitOut(t, origin, "for-each-ref", "refs/heads/main", "refs/heads/feature")
			gitOut(t, inst.Path, "checkout", "--detach")
			gitOut(t, path, tc.move...)
			require.NoError(t, os.WriteFile(filepath.Join(path, "wip.txt"), []byte("agent wip"), 0o644))

			require.NoError(t, inst.adoptExistingWorktree())
			assert.Equal(t, branch, inst.Branch, "the row keeps the session's branch")
			pushed, err := inst.pushBranchForArchive()
			require.NoError(t, err)

			assert.Equal(t, branch, pushed, "the archive records the session's branch")
			assert.Equal(t, before, gitOut(t, origin, "for-each-ref", "refs/heads/main", "refs/heads/feature"),
				"the branch the agent only checked out is untouched on origin")
			assert.Equal(t, "agent wip", gitOut(t, origin, "show", branch+":wip.txt"), "the work is on the session's branch")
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
		{"renamed branch", "af/x-core", "af/x-core", true},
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
