package session

import (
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
}{
	{"renamed with git branch -m", [][]string{{"branch", "-m", "af/restart-adopt", "af/restart-adopt-core"}}},
	{"renamed twice", [][]string{{"branch", "-m", "af/restart-adopt", "a"}, {"branch", "-m", "a", "b"}}},
	{"switched with git checkout -b", [][]string{{"checkout", "-b", "other-branch"}}},
	{"renamed then switched", [][]string{{"branch", "-m", "af/restart-adopt", "renamed"}, {"checkout", "-b", "next"}}},
	{"on the default branch", [][]string{{"checkout", "main"}}},
	{"detached", [][]string{{"checkout", "--detach"}}},
}

// Whatever the agent did to the branch, the adopted worktree keeps the
// session's recorded branch, as a session whose daemon never restarted does:
// af owns that branch and no other (#8697 review).
func TestAdoptExistingWorktreeKeepsTheRecordedBranchAfterItsAgentMovedOff(t *testing.T) {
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
			assert.Equal(t, branch, inst.Branch, "the row keeps the session's branch")
			assert.Equal(t, branch, inst.gitWorktree.GetBranchName(), "push and archive publish the session's branch")
			assert.False(t, inst.gitWorktree.BranchCreatedByUs(), "a cleanup never deletes the agent's branch")
			assert.False(t, *killed, "the surviving agent keeps running")
			data, err := os.ReadFile(filepath.Join(path, "uncommitted.txt"))
			require.NoError(t, err)
			assert.Equal(t, "surviving work", string(data))
			entries, _ := filepath.Glob(path + "-*")
			assert.Empty(t, entries, "no second checkout was created")

			// The next restart adopts it again on the same evidence.
			again := &Instance{Title: inst.Title, Path: inst.Path, branchName: branch, hostedRemotely: true}
			require.NoError(t, again.InstallDurableRebuildTeardown(t.TempDir(), RebuildTeardownKey(inst.Path, inst.Title)))
			require.NoError(t, again.adoptExistingWorktree())
			require.NotNil(t, again.gitWorktree)
			assert.Equal(t, path, again.gitWorktree.GetWorktreePath())
			assert.Equal(t, branch, again.Branch)
		})
	}
}

// The archive after such an adoption, through the real push to a local bare
// origin: whatever branch the agent checked out or renamed the session's onto,
// every other branch on origin stays exactly as it was, no renamed name is
// created there, and the work lands on the session's recorded branch.
func TestArchiveAfterAdoptionNeverPushesToABranchTheAgentOnlyCheckedOut(t *testing.T) {
	for _, tc := range []struct {
		name string
		move []string
	}{
		{"checked out the default branch", []string{"checkout", "main"}},
		{"checked out another existing branch", []string{"checkout", "feature"}},
		{"renamed onto a new name", []string{"branch", "-m", "af/restart-adopt-core"}},
		{"renamed onto main", []string{"branch", "-M", "main"}},
		{"renamed onto a name that exists on origin", []string{"branch", "-M", "feature"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst, gw, branch := hostedWorkspace(t)
			path := gw.GetWorktreePath()
			origin := filepath.Join(t.TempDir(), "origin.git")
			gitOut(t, inst.Path, "init", "-q", "--bare", origin)
			gitOut(t, inst.Path, "remote", "add", "origin", origin)
			gitOut(t, inst.Path, "branch", "feature", "main")
			gitOut(t, inst.Path, "push", "-q", "origin", "main", "feature")
			before := gitOut(t, origin, "for-each-ref", "refs/heads/")
			gitOut(t, inst.Path, "checkout", "--detach")
			gitOut(t, path, tc.move...)
			require.NoError(t, os.WriteFile(filepath.Join(path, "wip.txt"), []byte("agent wip"), 0o644))

			require.NoError(t, inst.adoptExistingWorktree())
			assert.Equal(t, branch, inst.Branch, "the row keeps the session's branch")
			pushed, err := inst.pushBranchForArchive()
			require.NoError(t, err)

			assert.Equal(t, branch, pushed, "the archive records the session's branch")
			var others []string
			for _, ref := range strings.Split(strings.TrimSpace(gitOut(t, origin, "for-each-ref", "refs/heads/")), "\n") {
				if !strings.HasSuffix(ref, "\trefs/heads/"+branch) {
					others = append(others, ref)
				}
			}
			assert.Equal(t, strings.TrimSpace(before), strings.Join(others, "\n"),
				"every other branch on origin is untouched, and no renamed name was created")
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
