package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/move"
)

// moveBackFixture is a local repo whose session branch went to a sandbox, the
// sandbox's clone of it with new commits and uncommitted work, and that
// sandbox's snapshot bundle: the git half of a local → hook → local round trip.
func moveBackFixture(t *testing.T) (local string, snap *move.Snapshot) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	local = filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(local, 0o755))
	gitIn(t, local, "init", "-q", "-b", "main")
	writeFile(t, local, "a.txt", "one\n")
	gitIn(t, local, "add", "-A")
	gitIn(t, local, "commit", "-q", "-m", "base")
	gitIn(t, local, "branch", "feat")

	sandbox := filepath.Join(t.TempDir(), "sandbox")
	gitIn(t, filepath.Dir(sandbox), "clone", "-q", "-b", "feat", local, sandbox)
	writeFile(t, sandbox, "a.txt", "two\n")
	gitIn(t, sandbox, "commit", "-q", "-am", "work in the sandbox")
	writeFile(t, sandbox, "wip.txt", "uncommitted\n")
	snap, err := move.TakeSnapshot(context.Background(), sandbox, "feat", "sandbox", t.TempDir())
	require.NoError(t, err)
	t.Cleanup(snap.Cleanup)
	return local, snap
}

// #8656 PR 5: the session's branch comes back only by a fast-forward, the
// worktree is made by the local create's code with the sandbox's work verified
// before any hook runs, and a rollback removes what the move made — the
// worktree, and the branch tip only while it is still the one the move set.
func TestLocalMoveBranchAndWorktree(t *testing.T) {
	local, snap := moveBackFixture(t)
	before := gitIn(t, local, "rev-parse", "feat")

	tip, err := PrepareLocalMoveBranch(local, "id1", snap)
	require.NoError(t, err)
	require.Equal(t, before, gitIn(t, local, "rev-parse", "feat"), "planning moves nothing")
	require.NoError(t, ApplyLocalMoveBranch(local, tip))
	require.Equal(t, snap.Head, gitIn(t, local, "rev-parse", "feat"), "fast-forwarded")

	inst := &Instance{Title: "back", Path: local}
	gw, data, err := inst.LocalMoveWorktree("feat")
	require.NoError(t, err)
	tree, err := SetupLocalMoveWorktree(gw, snap)
	require.NoError(t, err)
	require.Equal(t, snap.Tree, tree)
	body, err := os.ReadFile(filepath.Join(data.WorktreePath, "wip.txt"))
	require.NoError(t, err)
	require.Equal(t, "uncommitted\n", string(body))

	rec := &MoveRecord{Destination: MoveEndpoint{BackendType: "local", Worktree: &data}, Branch: tip}
	require.NoError(t, rec.ReapDestination(context.Background(), "back"))
	require.NoDirExists(t, data.WorktreePath)
	require.Equal(t, before, gitIn(t, local, "rev-parse", "feat"), "the rollback restores the tip the move replaced")
}

func TestLocalMoveBranchRefusals(t *testing.T) {
	t.Run("diverged", func(t *testing.T) {
		local, snap := moveBackFixture(t)
		gitIn(t, local, "checkout", "-q", "feat")
		writeFile(t, local, "local.txt", "x")
		gitIn(t, local, "add", "-A")
		gitIn(t, local, "commit", "-q", "-m", "local work")
		gitIn(t, local, "checkout", "-q", "main")
		_, err := PrepareLocalMoveBranch(local, "id1", snap)
		require.ErrorContains(t, err, "have diverged")
	})
	t.Run("checked out elsewhere", func(t *testing.T) {
		local, snap := moveBackFixture(t)
		other := filepath.Join(t.TempDir(), "other")
		gitIn(t, local, "worktree", "add", "-q", other, "feat")
		_, err := PrepareLocalMoveBranch(local, "id1", snap)
		require.ErrorContains(t, err, "checked out in the worktree "+other)
	})
	t.Run("extra ref in the bundle", func(t *testing.T) {
		local, snap := moveBackFixture(t)
		snap.Commit = snap.Head // the reply's commit disagrees with the bundle
		_, err := PrepareLocalMoveBranch(local, "id1", snap)
		require.ErrorContains(t, err, "refs other than its snapshot")
	})
	t.Run("created, and a moved branch is left alone", func(t *testing.T) {
		local, snap := moveBackFixture(t)
		gitIn(t, local, "branch", "-D", "feat")
		tip, err := PrepareLocalMoveBranch(local, "id1", snap)
		require.NoError(t, err)
		require.Empty(t, tip.Before)
		require.NoError(t, ApplyLocalMoveBranch(local, tip))
		gitIn(t, local, "branch", "-f", "feat", "main") // someone moved it since
		require.NoError(t, RestoreLocalMoveBranch(local, tip))
		require.Equal(t, gitIn(t, local, "rev-parse", "main"), gitIn(t, local, "rev-parse", "feat"), "a branch that moved since is not touched")
	})
}
