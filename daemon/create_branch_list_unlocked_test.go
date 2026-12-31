package daemon

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// branchListingCall is what one `git worktree list` saw of the locks around it.
type branchListingCall struct {
	mainLockHeld  bool
	admissionHeld bool
}

// recordBranchListings replaces the listing seam with one that records, at
// each call, whether m.mu is held and whether the repository's worktree
// admission lock is held, then answers with fail or the real listing.
func recordBranchListings(t *testing.T, m *Manager, repoID string, fail error) *[]branchListingCall {
	t.Helper()
	var calls []branchListingCall
	// Resolved once, here: worktreeAdmissionLockForRepo takes m.mu, so asking
	// for it inside the seam would deadlock exactly when the listing runs
	// under m.mu, instead of recording that it did. The seam itself takes no
	// lock it could wait on: TryLock never blocks.
	admission := m.worktreeAdmissionLockForRepo(repoID)
	prev := branchesHeldByWorktrees
	branchesHeldByWorktrees = func(repo string) (map[string][]string, error) {
		free := admission.TryLock()
		if free {
			admission.Unlock()
		}
		calls = append(calls, branchListingCall{mainLockHeld: m.mu.holder.Load() != nil, admissionHeld: !free})
		if fail != nil {
			return nil, fail
		}
		return prev(repo)
	}
	t.Cleanup(func() { branchesHeldByWorktrees = prev })
	return &calls
}

// TestCreateListsWorktreeBranchesBeforeTheMainLock (#8861): `git worktree list`
// took 1.2 s in a repository with ~1,100 worktrees, and a create ran it under
// m.mu. A local create now lists once, before m.mu and while it holds the
// repository's worktree admission lock, for both the suffix walk (title_base)
// and the live-branch check (explicit title). A hook create, which derives no
// local branch, lists nothing.
func TestCreateListsWorktreeBranchesBeforeTheMainLock(t *testing.T) {
	f := newPollRowsFixture(t)
	calls := recordBranchListings(t, f.m, f.repoA.ID, nil)
	reserve := func(req CreateSessionRequest) string {
		_, title, release, _, err := f.m.reserveCreateForSession(req)
		require.NoError(t, err)
		release()
		return title
	}

	for _, req := range []CreateSessionRequest{
		{RepoPath: f.repoA.WorkspacePath(), TitleBase: "nightly-task", Program: "claude"},
		{RepoPath: f.repoA.WorkspacePath(), Title: "fresh-title", Program: "claude"},
	} {
		*calls = nil
		reserve(req)
		require.Len(t, *calls, 1, "one listing per create: %+v", req)
		require.False(t, (*calls)[0].mainLockHeld, "the listing ran under m.mu: %+v", req)
		require.True(t, (*calls)[0].admissionHeld, "the listing ran without worktree admission: %+v", req)
	}

	*calls = nil
	reserve(CreateSessionRequest{RepoPath: f.repoA.WorkspacePath(), Title: "a-hook", Program: "claude", Backend: string(session.BackendHook)})
	require.Empty(t, *calls, "a hook create pays for no listing")
}

// A failed early listing acts as a failed listing always has: the create goes
// ahead without holds, warns once, and does not list again under m.mu.
func TestCreateWhoseEarlyBranchListingFailsGoesAheadWithoutHolds(t *testing.T) {
	f := newPollRowsFixture(t)
	warn := captureWarnings(t)
	calls := recordBranchListings(t, f.m, f.repoA.ID, errors.New("git exploded"))

	_, title, release, _, err := f.m.reserveCreateForSession(CreateSessionRequest{RepoPath: f.repoA.WorkspacePath(), TitleBase: "nightly-task", Program: "claude"})
	require.NoError(t, err)
	release()
	require.Equal(t, "nightly-task", title)
	require.Len(t, *calls, 1, "no second listing after the failed one")
	require.False(t, (*calls)[0].mainLockHeld)
	require.Contains(t, warn.String(), "could not list worktree branch holds")
}
