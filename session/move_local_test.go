package session

import (
	"context"
	"fmt"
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

// #8656 PR 5a: everything the sandbox holds that would not move refuses the
// move back — at admission and again after the stop — and an unknown is not
// an empty: a measurement that failed refuses too. Ignored files go only with
// --discard-ignored, and then only those admitted.
func TestMoveBackRefusal(t *testing.T) {
	clean := WorkspaceFacts{Exists: true}
	require.NoError(t, MoveBackRefusal(clean, false, nil))

	for name, tc := range map[string]struct {
		f    WorkspaceFacts
		want string
	}{
		"unverified":     {WorkspaceFacts{Exists: true, Unverified: []string{"stashes"}}, "could not measure stashes"},
		"gone":           {WorkspaceFacts{}, "workspace is gone"},
		"stash":          {WorkspaceFacts{Exists: true, Stashes: 2}, "2 stash"},
		"other branches": {WorkspaceFacts{Exists: true, ExtraBranches: 1}, "1 other branch"},
		"ignored":        {WorkspaceFacts{Exists: true, Ignored: []string{".env", "node_modules/"}}, ".env, node_modules/; copy them out, or pass --discard-ignored"},
	} {
		require.ErrorContains(t, MoveBackRefusal(tc.f, false, nil), tc.want, name)
	}

	long := WorkspaceFacts{Exists: true}
	for i := 0; i < 60; i++ {
		long.Ignored = append(long.Ignored, fmt.Sprintf("f%02d\x1b[31m", i))
	}
	err := MoveBackRefusal(long, false, nil)
	require.ErrorContains(t, err, "and 10 more", "the list is capped")
	require.NotContains(t, err.Error(), "\x1b", "and made safe to print")

	withEnv := WorkspaceFacts{Exists: true, Ignored: []string{".env"}}
	require.NoError(t, MoveBackRefusal(withEnv, true, nil), "--discard-ignored admits the list")
	require.NoError(t, MoveBackRefusal(withEnv, true, &withEnv), "and the same list after the stop")
	grown := WorkspaceFacts{Exists: true, Ignored: []string{".env", "build.log"}}
	require.ErrorContains(t, MoveBackRefusal(grown, true, &withEnv), "appeared after admission: build.log")
	require.ErrorContains(t, MoveBackRefusal(WorkspaceFacts{Exists: true, Unverified: []string{"ignored"}}, true, &withEnv),
		"could not measure ignored", "discarding does not cover a list that could not be taken")
}

// The sandbox a move back leaves is its source: a rollback rebuilds its row
// with its cleanup identity, and nothing keeps a restart from reattaching it.
func TestMoveBackSourceRow(t *testing.T) {
	cleanup := &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{DeleteCmd: "./d", Slug: "t"}}
	rec := &MoveRecord{Phase: move.PhaseStarting,
		Source:      MoveEndpoint{BackendType: "remote", RuntimeCleanup: cleanup},
		Destination: MoveEndpoint{BackendType: "local", Worktree: &GitWorktreeData{RepoPath: "/r", WorktreePath: "/r/wt", BranchName: "feat"}}}
	dst := InstanceData{Title: "t", BackendType: "local", Worktree: *rec.Destination.Worktree, TmuxName: "af_t"}
	src := MoveSourceData(dst, rec)
	require.Equal(t, "remote", src.BackendType)
	require.Equal(t, cleanup, src.RuntimeCleanup)
	require.Empty(t, src.Worktree.WorktreePath, "the local worktree is the destination's, not the sandbox's")
	require.False(t, (&Instance{move: rec}).MoveOwnsDestination(), "the sandbox is the source here")
}
