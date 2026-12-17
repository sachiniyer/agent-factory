package app

import (
	"context"
	"path/filepath"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
)

// These tests pin the race the report names: a project-delete completion that
// lands while a switch's snapshot fetch is still in flight for the SAME project
// must cancel that switch, so the stale fetch reply — which the daemon answers
// for a deregistered repoID with a successful empty snapshot — can never commit
// the TUI onto the just-deleted project (#7379's async window vs the delete
// round-trip). They reuse the async-switch harness from
// switch_project_async_test.go (asyncSwitchHome, heldReply, startSwitch,
// runAsync, receive, bar) and drive the delete the way the program delivers it:
// a projectDeletedMsg routed through the real m.Update message router, which
// dispatches to handleProjectDeleted (home_update.go), the same path the live
// TUI takes.

// TestDeleteCancelsPendingSwitchIntoDeletedProject is the regression for the
// delete-vs-switch race. The sequence the full report reproduces: a switch is
// started to project B with its snapshot fetch blocked mid-flight; a confirmed
// projectDeletedMsg for B lands while the fetch is still in flight; the fetch is
// then released and its reply routed through Update. Pre-fix the delete's
// completion tombstoned B but left the pending switch untouched (its gen-only
// guard), so the released reply committed the switch and re-scoped the TUI onto
// the deleted project — the zombie active scope. handleProjectDeleted now cancels
// the pending switch when the deleted project is its target, so the released
// reply's gen check (m.projectSwitch == nil) drops it.
func TestDeleteCancelsPendingSwitchIntoDeletedProject(t *testing.T) {
	h, repoB, _ := asyncSwitchHome(t)
	repoAID, repoARoot := h.repoID, h.repoRoot
	// refreshSidebarProjects runs inside handleProjectDeleted; keep its clean
	// on-loop registry+snapshot read from reaching the unstubbed all-repos
	// seam so the completion path is hermetic and deterministic.
	t.Cleanup(SetAllReposSnapshotFetcherForTest(func(context.Context) ([]session.InstanceData, error) {
		return nil, nil
	}))
	held := newHeldReply(t)
	h.snapshotFetcher = func(_ context.Context, repoID string) (daemon.SnapshotResponse, error) {
		if repoID == repoB.ID {
			held.wait()
			// Mirrors the daemon's fail-open: a deregistered repoID returns an
			// empty snapshot with no error, so the stale reply carries err==nil
			// and would pass the switch's err check.
			return daemon.SnapshotResponse{}, nil
		}
		return snapshotWith("repoB-session"), nil
	}

	// Start the switch the way a key handler does; the fetch blocks mid-flight.
	lateFetch := runAsync(startSwitch(t, h, repoB, held))
	require.NotNil(t, h.projectSwitch, "precondition: a switch to repoB is pending")
	require.Equal(t, repoB.ID, h.projectSwitch.repo.ID)
	switchGen := h.projectSwitch.gen
	assert.Contains(t, bar(h), "Loading "+filepath.Base(repoB.Root)+"…",
		"precondition: the bar says what is loading")

	// The confirmed delete of repoB completes while its fetch is still in flight.
	// repoB is NOT the active project, so the rescope does not fire — the race
	// is purely about the pending switch the delete must cancel.
	h.Update(projectDeletedMsg{root: repoB.Root, repoID: repoB.ID, name: filepath.Base(repoB.Root)})

	// THE FIX: the delete cancelled the pending switch. Pre-fix the switch stayed
	// pending with an UNCHANGED generation and a still-live fetch ctx, so the late
	// reply passed the gen check and committed the zombie.
	assert.Nil(t, h.projectSwitch,
		"a confirmed delete of the switch's target must cancel the pending switch")
	assert.NotContains(t, bar(h), "Loading",
		"cancelling the switch clears the loading line — the user is back on the current project")
	// Non-active delete: the active scope (project A) is untouched.
	assert.Equal(t, repoAID, h.repoID, "a delete of a non-active project must not re-scope")
	assert.Equal(t, repoARoot, h.repoRoot)

	// The tombstone the delete recorded may already be gone: handleProjectDeleted
	// calls refreshSidebarProjects, whose clean read runs clearGoneProjectRows, and
	// the switch fetch never registers with noteSnapshotFetchStarted — so nothing
	// retains it. This is exactly why a tombstone check in handleProjectSwitchFetched
	// must NOT be relied on alone (the report's belt-and-braces caveat): the cancel
	// here, which runs before the refresh, is the reliable close.
	assert.Empty(t, h.goneProjectRepoIDs[repoB.ID],
		"the tombstone does not survive the delete's own clean refresh; the cancel above — not a tombstone read — is what drops the reply")

	// Release the held fetch and route its reply through Update, the way the
	// program delivers a tea.Cmd's message. Pre-fix this committed repoB.
	held.Release()
	h.Update(receive(t, lateFetch))

	// The stale reply must be dropped: the zombie active scope never lands.
	assert.Equal(t, repoAID, h.repoID,
		"the stale fetch reply must not commit a switch into the deleted project")
	assert.Equal(t, repoARoot, h.repoRoot,
		"the stale fetch reply must not re-scope the active root")
	assert.Nil(t, h.projectSwitch, "no switch is left pending after the dropped reply")
	assert.Nil(t, findSidebarInstance(h, "repoB-session"),
		"the deleted project's reply seeds no sessions in the active project's rail")
	require.NotNil(t, findSidebarInstance(h, "repoA-session"),
		"the active project's session is untouched by the dropped reply")
	// A dropped reply raises nothing of its own: the only notice on the bar is
	// the delete completion's success line (failure == false), never a
	// switch-failure toast from the stale reply.
	retained, failure := h.errBox.RetainedNotice()
	assert.False(t, failure, "a dropped stale reply raises no failure")
	assert.NotContains(t, retained, "failed to load sessions",
		"the dropped reply raises no switch-failure toast")

	// The switch's generation was never bumped by the delete (the cancel nils
	// the switch rather than superseding it with a newer gen), so a stray late
	// message carrying the old gen cannot match anything.
	_ = switchGen
}

// TestDeleteOfUnrelatedProjectDoesNotCancelPendingSwitch is the regression guard
// against the fix over-reaching: a delete of a project that is NOT the pending
// switch's target must leave the switch pending and its fetch in flight, so the
// switch still commits when its reply lands. The cancel is keyed on
// msg.repoID == m.projectSwitch.repo.ID and nothing else.
func TestDeleteOfUnrelatedProjectDoesNotCancelPendingSwitch(t *testing.T) {
	h, repoB, _ := asyncSwitchHome(t)
	repoAID := h.repoID
	t.Cleanup(SetAllReposSnapshotFetcherForTest(func(context.Context) ([]session.InstanceData, error) {
		return nil, nil
	}))
	held := newHeldReply(t)
	h.snapshotFetcher = func(_ context.Context, repoID string) (daemon.SnapshotResponse, error) {
		if repoID == repoB.ID {
			held.wait()
			return snapshotWith("repoB-session"), nil
		}
		return snapshotWith("repoB-session"), nil
	}

	// Start a switch to repoB; its fetch blocks mid-flight.
	lateFetch := runAsync(startSwitch(t, h, repoB, held))
	require.NotNil(t, h.projectSwitch)
	require.Equal(t, repoB.ID, h.projectSwitch.repo.ID)
	switchGen := h.projectSwitch.gen

	// An UNRELATED project completes its delete while repoB's switch is pending.
	unrelatedRepoID := "unrelated-deleted-repo"
	h.Update(projectDeletedMsg{root: "/repos/unrelated", repoID: unrelatedRepoID, name: "unrelated"})

	// The pending switch to repoB is untouched: the delete was for a different
	// project, so neither the cancel nor any supersede fired.
	require.NotNil(t, h.projectSwitch, "an unrelated delete must not cancel the pending switch")
	assert.Equal(t, switchGen, h.projectSwitch.gen, "an unrelated delete must not bump the switch's generation")
	assert.Equal(t, repoB.ID, h.projectSwitch.repo.ID)
	assert.Contains(t, bar(h), "Loading "+filepath.Base(repoB.Root)+"…",
		"the loading line stays up — the switch to repoB is still in flight")
	assert.Equal(t, repoAID, h.repoID, "the active scope is unchanged while the switch is still pending")

	// Release the fetch and route its reply; the switch commits normally.
	held.Release()
	h.Update(receive(t, lateFetch))

	assert.Equal(t, repoB.ID, h.repoID, "the switch to repoB still commits when its reply lands")
	assert.Equal(t, repoB.Root, h.repoRoot)
	require.NotNil(t, findSidebarInstance(h, "repoB-session"),
		"repoB's sessions land in the rail once the switch commits")
	assert.Nil(t, h.projectSwitch, "the switch is no longer pending after committing")
	assert.NotContains(t, bar(h), "Loading", "the loading line clears once the switch commits")
}

// TestDeleteCancelsPendingSwitchDropsErrNilFailOpenReply pins that the cancel —
// not the reply's error field — is what drops the stale reply. The daemon answers
// a deregistered repoID with err==nil and an empty snapshot, so a guard that
// relied on msg.err would still reach commitProjectSwitch for this reply. The
// cancel must drop the reply regardless of its payload, exactly as it does for a
// reply the user's Esc cancelled. This routes an err==nil empty reply (the
// deregistered-repoID fail-open) AFTER the cancel and asserts nothing is
// committed — the delete-path complement to TestSwitchProjectEscCancelsAndDropsTheLateReply.
func TestDeleteCancelsPendingSwitchDropsErrNilFailOpenReply(t *testing.T) {
	h, repoB, _ := asyncSwitchHome(t)
	repoAID := h.repoID
	t.Cleanup(SetAllReposSnapshotFetcherForTest(func(context.Context) ([]session.InstanceData, error) {
		return nil, nil
	}))
	held := newHeldReply(t)
	// The fetch returns the deregistered-repoID fail-open: err==nil, empty data.
	// Pre-fix the stale reply would pass both the gen check and the err check
	// and commit the zombie scope.
	h.snapshotFetcher = func(_ context.Context, repoID string) (daemon.SnapshotResponse, error) {
		if repoID == repoB.ID {
			held.wait()
			return daemon.SnapshotResponse{}, nil
		}
		return snapshotWith("repoB-session"), nil
	}

	lateFetch := runAsync(startSwitch(t, h, repoB, held))
	h.Update(projectDeletedMsg{root: repoB.Root, repoID: repoB.ID, name: filepath.Base(repoB.Root)})
	require.Nil(t, h.projectSwitch, "the delete cancelled the pending switch")

	held.Release()
	// The reply is err==nil with empty data — exactly the success a
	// deregistered repoID gets. It must still be dropped.
	reply := receive(t, lateFetch)
	fetchedMsg, ok := reply.(projectSwitchFetchedMsg)
	require.True(t, ok, "the cmd must emit a projectSwitchFetchedMsg")
	assert.Nil(t, fetchedMsg.err, "precondition: the deregistered-repoID reply carries no error")
	h.Update(reply)

	assert.Equal(t, repoAID, h.repoID, "an err==nil stale reply is still dropped after the cancel")
	assert.Nil(t, h.projectSwitch)
	retained, failure := h.errBox.RetainedNotice()
	assert.False(t, failure, "the dropped stale reply raises no failure")
	assert.NotContains(t, retained, "failed to load sessions",
		"the dropped reply raises no switch-failure toast")
}

// TestDeleteCancelsPendingSwitchPreservesActiveScopeOnCommittedWarning covers
// the committed-warning branch of handleProjectDeleted: the archive transaction
// committed (so the delete is durable) but a non-transactional follow-up failed.
// The delete CONFIRMED the project is gone, so the cancel must fire here too —
// the pending switch would otherwise commit onto a project whose sessions the
// daemon already archived. This mirrors TestDeleteActiveProjectReScopesOnCommittedWarning
// for the switch-cancel concern: the cancel runs on the committed-warning path,
// not just the clean-success path.
func TestDeleteCancelsPendingSwitchPreservesActiveScopeOnCommittedWarning(t *testing.T) {
	h, repoB, _ := asyncSwitchHome(t)
	repoAID := h.repoID
	t.Cleanup(SetAllReposSnapshotFetcherForTest(func(context.Context) ([]session.InstanceData, error) {
		return nil, nil
	}))
	held := newHeldReply(t)
	h.snapshotFetcher = func(_ context.Context, repoID string) (daemon.SnapshotResponse, error) {
		if repoID == repoB.ID {
			held.wait()
			return daemon.SnapshotResponse{}, nil
		}
		return snapshotWith("repoB-session"), nil
	}

	lateFetch := runAsync(startSwitch(t, h, repoB, held))
	require.NotNil(t, h.projectSwitch)

	// A committed-warning delete completion: archive committed (OK), but the
	// reply carries a MutationCommitted error. handleProjectDeleted treats this
	// path as a confirmed delete (it re-scopes and tombstones), so the cancel
	// must fire here too.
	h.Update(projectDeletedMsg{
		root:     repoB.Root,
		repoID:   repoB.ID,
		name:     filepath.Base(repoB.Root),
		archived: 1,
		err:      &testMutationCommittedError{msg: "registry removal failed after archive committed"},
	})

	assert.Nil(t, h.projectSwitch,
		"a committed-warning delete confirmed the project is gone; the pending switch must be cancelled")
	assert.Equal(t, repoAID, h.repoID, "a non-active delete (committed warning) does not re-scope")

	held.Release()
	h.Update(receive(t, lateFetch))
	assert.Equal(t, repoAID, h.repoID, "the stale reply is dropped on the committed-warning path too")
	assert.Nil(t, h.projectSwitch)
}

// Compile-time guard that projectSwitchFetchedMsg is a tea.Msg.
var _ tea.Msg = projectSwitchFetchedMsg{}
