package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// Scratch refs an interrupted earlier move left behind do not fail the next one
// (#8656): they are replaced, even by commits that do not descend from them.
func TestLocalMoveBranchReplacesLeftoverScratchRefs(t *testing.T) {
	local, snap := moveBackFixture(t)
	stale := gitIn(t, local, "commit-tree", "-m", "stale", "main^{tree}")
	gitIn(t, local, "update-ref", move.FetchedHeadRef("id1"), stale)
	gitIn(t, local, "update-ref", move.SnapshotRef("id1"), stale)
	_, err := PrepareLocalMoveBranch(local, "id1", snap)
	require.NoError(t, err)
	require.Equal(t, snap.Head, gitIn(t, local, "rev-parse", move.FetchedHeadRef("id1")))
	require.Equal(t, snap.Commit, gitIn(t, local, "rev-parse", move.SnapshotRef("id1")))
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
		other, err := filepath.EvalSymlinks(other) // git names it resolved
		require.NoError(t, err)
		_, err = PrepareLocalMoveBranch(local, "id1", snap)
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
	nothing := &MoveBackBeyond{}
	clean := WorkspaceFacts{Exists: true, Beyond: nothing}
	require.NoError(t, MoveBackRefusal(clean, false, nil))

	for name, tc := range map[string]struct {
		f    WorkspaceFacts
		want string
	}{
		"unverified":     {WorkspaceFacts{Exists: true, Unverified: []string{"stashes"}}, "could not measure stashes"},
		"gone":           {WorkspaceFacts{}, "workspace is gone"},
		"stash":          {WorkspaceFacts{Exists: true, Stashes: 2}, "2 stash"},
		"not measured":   {WorkspaceFacts{Exists: true}, "upgrade the sandbox's af"},
		"other branches": {WorkspaceFacts{Exists: true, Beyond: &MoveBackBeyond{Commits: 1, Refs: []string{"x"}}}, "1 commit(s) neither on the session's branch nor pushed to a remote outside the sandbox, on x"},
		"ignored":        {WorkspaceFacts{Exists: true, Beyond: nothing, Ignored: []string{".env", "node_modules/"}}, ".env, node_modules/; copy them out, or pass --discard-ignored"},
	} {
		require.ErrorContains(t, MoveBackRefusal(tc.f, false, nil), tc.want, name)
	}

	long := WorkspaceFacts{Exists: true, Beyond: nothing}
	for i := 0; i < 60; i++ {
		long.Ignored = append(long.Ignored, fmt.Sprintf("f%02d\x1b[31m", i))
	}
	err := MoveBackRefusal(long, false, nil)
	require.ErrorContains(t, err, "and 10 more", "the list is capped")
	require.NotContains(t, err.Error(), "\x1b", "and made safe to print")

	withEnv := WorkspaceFacts{Exists: true, Beyond: nothing, Ignored: []string{".env"}}
	require.NoError(t, MoveBackRefusal(withEnv, true, nil), "--discard-ignored admits the list")
	require.NoError(t, MoveBackRefusal(withEnv, true, &withEnv), "and the same list after the stop")
	grown := WorkspaceFacts{Exists: true, Beyond: nothing, Ignored: []string{".env", "build.log"}}
	err = MoveBackRefusal(grown, true, &withEnv)
	require.ErrorContains(t, err, "changed since they were confirmed (new: build.log)")
	require.ErrorContains(t, err, "they are now: "+MoveSafeList(grown.Ignored))
	require.ErrorContains(t, MoveBackRefusal(WorkspaceFacts{Exists: true, Beyond: nothing, Unverified: []string{"ignored"}}, true, &withEnv),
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

// #8656 (review of 5a, P1): a rollback after the local agent started stops it —
// by the tmux name the record holds, so a restart can too — and only a
// confirmed exit lets the rollback remove anything; the sandbox's agent is
// relaunched next, and two must never run. An unconfirmed stop holds the move.
func TestReapDestinationStopsTheLocalAgentFirst(t *testing.T) {
	local, snap := moveBackFixture(t)
	tip, err := PrepareLocalMoveBranch(local, "id1", snap)
	require.NoError(t, err)
	require.NoError(t, ApplyLocalMoveBranch(local, tip))
	gw, data, err := (&Instance{Title: "back", Path: local}).LocalMoveWorktree("feat")
	require.NoError(t, err)
	_, err = SetupLocalMoveWorktree(gw, snap)
	require.NoError(t, err)
	rec := &MoveRecord{Program: "claude", Branch: tip,
		Destination: MoveEndpoint{BackendType: "local", Worktree: &data, TmuxName: "af_back"}}

	var order []string
	restore := SetMoveLocalAgentStopForTest(func(_, name string) error {
		order = append(order, "stop "+name)
		return fmt.Errorf("the pane did not exit")
	})
	err = rec.ReapDestination(context.Background(), "back")
	restore()
	require.ErrorContains(t, err, "could not be confirmed stopped")
	require.DirExists(t, data.WorktreePath, "nothing is removed while the agent may run")
	require.Equal(t, snap.Head, gitIn(t, local, "rev-parse", "feat"))

	defer SetMoveLocalAgentStopForTest(func(_, name string) error { order = append(order, "stop "+name); return nil })()
	require.NoError(t, rec.ReapDestination(context.Background(), "back"))
	require.Equal(t, []string{"stop af_back", "stop af_back"}, order)
	require.NoDirExists(t, data.WorktreePath)
}

// Only the worktree the move made is removed: a path git does not list as this
// repository's worktree on the move's branch is left as it is.
func TestReapDestinationLeavesAWorktreeItDidNotMake(t *testing.T) {
	local, _ := moveBackFixture(t)
	other := filepath.Join(t.TempDir(), "someone-elses")
	require.NoError(t, os.MkdirAll(other, 0o755))
	writeFile(t, other, "keep.txt", "mine")
	rec := &MoveRecord{Destination: MoveEndpoint{BackendType: "local",
		Worktree: &GitWorktreeData{RepoPath: local, WorktreePath: other, BranchName: "feat"}}}
	require.NoError(t, rec.ReapDestination(context.Background(), "back"))
	require.FileExists(t, filepath.Join(other, "keep.txt"))
}

func TestLocalMoveBranchOnlyAheadIsNotDiverged(t *testing.T) {
	local, snap := moveBackFixture(t)
	gitIn(t, local, "fetch", "-q", snap.BundlePath, "refs/heads/feat:refs/heads/feat")
	gitIn(t, local, "checkout", "-q", "feat")
	writeFile(t, local, "more.txt", "x")
	gitIn(t, local, "add", "-A")
	gitIn(t, local, "commit", "-q", "-m", "local only")
	gitIn(t, local, "checkout", "-q", "main")
	_, err := PrepareLocalMoveBranch(local, "id1", snap)
	require.ErrorContains(t, err, "has commits the sandbox's")
	require.NotContains(t, err.Error(), "diverged")
}

func TestMoveSafeList(t *testing.T) {
	require.Equal(t, `a, "b\x1b[2J"`, MoveSafeList([]string{"a", "b\x1b[2J"}), "the escape is escaped, so nothing reaches the terminal raw")
	require.Equal(t, `"new\nline.txt", "\x01ctl.txt"`, MoveSafeList([]string{"new\nline.txt", "\x01ctl.txt"}), "each name reads as the file it is")
	many := make([]string, 53)
	for i := range many {
		many[i] = "x"
	}
	require.True(t, strings.HasSuffix(MoveSafeList(many), "and 3 more"))
}

// A worktree listing that failed is not "not ours": the reap errors, so the
// move holds, rather than leave the worktree and move its branch under it.
func TestReapDestinationHoldsWhenWorktreesCannotBeListed(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-repo")
	rec := &MoveRecord{Destination: MoveEndpoint{BackendType: "local",
		Worktree: &GitWorktreeData{RepoPath: missing, WorktreePath: filepath.Join(missing, "wt"), BranchName: "feat"}}}
	require.ErrorContains(t, rec.ReapDestination(context.Background(), "back"), "listing the repository's worktrees")
}

// #8656 (independent review of 23dda529): a branch checked out between the plan
// and the update is put back and the move refused; a branch that cannot be read
// holds the rollback rather than read as "moved since"; and the local agent is
// stopped only when its pane is in the move's worktree.
func TestLocalMoveBranchRechecksAfterTheUpdate(t *testing.T) {
	local, snap := moveBackFixture(t)
	before := gitIn(t, local, "rev-parse", "feat")
	tip, err := PrepareLocalMoveBranch(local, "id1", snap)
	require.NoError(t, err)
	gitIn(t, local, "worktree", "add", "-q", filepath.Join(t.TempDir(), "late"), "feat") // checked out since the plan
	require.ErrorContains(t, ApplyLocalMoveBranch(local, tip), "was put back")
	require.Equal(t, before, gitIn(t, local, "rev-parse", "feat"))

	require.Error(t, RestoreLocalMoveBranch(filepath.Join(t.TempDir(), "no-repo"), tip), "an unreadable branch holds")
}

func TestWithin(t *testing.T) {
	dir := t.TempDir()
	require.True(t, within(dir, dir))
	require.True(t, within(filepath.Join(dir, "sub"), dir))
	require.False(t, within(filepath.Dir(dir), dir))
	require.False(t, within(dir+"-other", dir))

	// A missing path below a symlinked directory (macOS /var) is still inside
	// it, whichever side is spelled through the link.
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))
	require.True(t, within(filepath.Join(link, "gone"), dir))
	require.True(t, within(filepath.Join(dir, "gone"), link))
	require.False(t, within(filepath.Join(link+"-other", "gone"), dir))
}

// The branch tip is read exactly: a branch feat/sub does not answer for feat.
func TestBranchTipIsExact(t *testing.T) {
	local, _ := moveBackFixture(t)
	gitIn(t, local, "branch", "-m", "feat", "feat/sub")
	tip, err := branchTip(local, "refs/heads/feat")
	require.NoError(t, err)
	require.Empty(t, tip)
	tip, err = branchTip(local, "refs/heads/feat/sub")
	require.NoError(t, err)
	require.NotEmpty(t, tip)
}

// #8656 5b review: a move back needs only what deletes the sandbox, which the
// row records — not the project's current hooks — and the record must show a
// provision_cmd sandbox: a launch_cmd one is refused, naming why.
func TestMoveBackTeardownRefusal(t *testing.T) {
	inst := &Instance{Title: "back"}
	require.ErrorContains(t, inst.MoveBackTeardownRefusal(), "records no delete_cmd")

	for name, provisioned := range map[string]bool{"provision_cmd": true, "launch_cmd": false} {
		t.Run(name, func(t *testing.T) {
			backend, teardown, err := restoreRuntimeCleanup("back", "remote", &RuntimeCleanupData{
				Hook: &HookRuntimeCleanupData{DeleteCmd: "true", Slug: "back-1", HasKnownHostsDir: provisioned}})
			require.NoError(t, err)
			inst := &Instance{Title: "back", backend: backend, runtimeTeardown: teardown}
			if provisioned {
				require.NoError(t, inst.MoveBackTeardownRefusal())
			} else {
				require.ErrorContains(t, inst.MoveBackTeardownRefusal(), "not made by provision_cmd")
			}
		})
	}
}
