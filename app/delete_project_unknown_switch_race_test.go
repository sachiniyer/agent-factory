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

// These tests pin the unknown-outcome half of the delete-vs-switch race the
// report names: when the delete's reply is lost (so the daemon may have
// archived the project's sessions and dropped its registration with only the
// reply lost — #4824), handleProjectDeleted's mutationOutcomeUnknown branch
// must STILL cancel a pending switch into that project, exactly as the
// confirmed-outcome paths do. The hazard is identical to the confirmed-path
// race the regression in switch_project_delete_race_test.go pins: the switch
// fetch's guard is generation-only, and the daemon answers a deregistered
// repoID with a successful empty snapshot, so a stale fetch reply that lands
// after the delete's completion would otherwise pass the guard and
// commitProjectSwitch would re-scope the TUI onto the project the delete may
// just have removed — the zombie active scope.
//
// They reuse the async-switch harness from switch_project_async_test.go
// (asyncSwitchHome, heldReply, startSwitch, runAsync, receive, bar) and drive
// the delete the same way TestDeleteCancelsPendingSwitchIntoDeletedProject
// does: a projectDeletedMsg routed through the real m.Update message router,
// which dispatches to handleProjectDeleted (home_update.go).

// TestUnknownDeleteOutcomeCancelsPendingSwitchIntoPossiblyDeletedProject is
// the regression for the unknown-outcome branch. A switch to repoB is pending
// with its snapshot fetch blocked mid-flight; a projectDeletedMsg for repoB
// with a replyLost() error (classified mutationOutcomeUnknown) lands while
// the fetch is still in flight; the fetch is then released as the
// deregistered-repoID fail-open (err==nil, empty snapshot) and its reply is
// routed through Update. Pre-fix the unknown-outcome branch returned early
// without cancelling the pending switch, so the stale reply committed the
// switch and re-scoped the TUI onto repoB — the deleted project. The cancel
// now runs on every completion that may have landed, so the released reply's
// gen check (m.projectSwitch == nil) drops it.
func TestUnknownDeleteOutcomeCancelsPendingSwitchIntoPossiblyDeletedProject(t *testing.T) {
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
			// and would pass the switch's err check. This is the exact hazard
			// the report names: the unknown-outcome branch must cancel the
			// pending switch because this reply would otherwise commit it.
			return daemon.SnapshotResponse{}, nil
		}
		return snapshotWith("repoB-session"), nil
	}

	// Start the switch the way a key handler does; the fetch blocks mid-flight.
	lateFetch := runAsync(startSwitch(t, h, repoB, held))
	require.NotNil(t, h.projectSwitch, "precondition: a switch to repoB is pending")
	require.Equal(t, repoB.ID, h.projectSwitch.repo.ID)
	assert.Contains(t, bar(h), "Loading "+filepath.Base(repoB.Root)+"…",
		"precondition: the bar says what is loading")

	// The delete of repoB completes with a reply-lost error while its fetch is
	// still in flight. replyLost() is mutationOutcomeUnknown, so this routes
	// through the unknown-outcome branch of handleProjectDeleted — the branch
	// the report names as the bug. repoB is NOT the active project, so the
	// rescope does not fire (and the unknown branch never rescopes anyway);
	// the race is purely about the pending switch the completion must cancel.
	h.Update(projectDeletedMsg{
		root:   repoB.Root,
		repoID: repoB.ID,
		name:   filepath.Base(repoB.Root),
		err:    replyLost(),
	})

	// THE FIX: the unknown-outcome delete cancelled the pending switch. Pre-fix
	// the switch stayed pending with an UNCHANGED generation and a still-live
	// fetch ctx, so the late reply passed the gen check and committed the
	// zombie onto the possibly-deleted project.
	assert.Nil(t, h.projectSwitch,
		"an unknown-outcome delete of the switch's target must cancel the pending switch — the delete may have landed")
	assert.NotContains(t, bar(h), "Loading",
		"cancelling the switch clears the loading line — the user is back on the current project")
	// Non-active delete: the active scope (project A) is untouched.
	assert.Equal(t, repoAID, h.repoID, "an unknown-outcome delete must not re-scope on a guess")
	assert.Equal(t, repoARoot, h.repoRoot)
	// The unknown-outcome branch still reports the uncertain outcome.
	retained, failure := h.errBox.RetainedNotice()
	assert.True(t, failure, "the unknown-outcome delete reports a failure")
	assert.Contains(t, retained, "could not be confirmed",
		"the unknown-outcome delete says the outcome is unknown")

	// Release the held fetch and route its reply through Update, the way the
	// program delivers a tea.Cmd's message. Pre-fix this committed repoB.
	held.Release()
	h.Update(receive(t, lateFetch))

	// The stale reply must be dropped: the zombie active scope never lands,
	// even though the delete's outcome was unknown.
	assert.Equal(t, repoAID, h.repoID,
		"the stale fetch reply must not commit a switch into the possibly-deleted project")
	assert.Equal(t, repoARoot, h.repoRoot,
		"the stale fetch reply must not re-scope the active root")
	assert.Nil(t, h.projectSwitch, "no switch is left pending after the dropped reply")
	assert.Nil(t, findSidebarInstance(h, "repoB-session"),
		"the deleted project's reply seeds no sessions in the active project's rail")
	require.NotNil(t, findSidebarInstance(h, "repoA-session"),
		"the active project's session is untouched by the dropped reply")
	// The dropped reply raises nothing of its own on top of the delete's
	// unknown-outcome notice.
	retained, _ = h.errBox.RetainedNotice()
	assert.NotContains(t, retained, "failed to load sessions",
		"the dropped reply raises no switch-failure toast")
}

// TestUnknownDeleteOutcomeOfUnrelatedProjectDoesNotCancelPendingSwitch is the
// regression guard against the fix over-reaching on the unknown-outcome path:
// an unknown-outcome delete of a project that is NOT the pending switch's
// target must leave the switch pending and its fetch in flight, so the switch
// still commits when its reply lands. The cancel is keyed on
// msg.repoID == m.projectSwitch.repo.ID and nothing else — the unknown
// outcome does not broaden it.
func TestUnknownDeleteOutcomeOfUnrelatedProjectDoesNotCancelPendingSwitch(t *testing.T) {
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

	// An UNRELATED project completes an unknown-outcome delete while repoB's
	// switch is pending.
	unrelatedRepoID := "unrelated-unknown-deleted-repo"
	h.Update(projectDeletedMsg{
		root:   "/repos/unrelated",
		repoID: unrelatedRepoID,
		name:   "unrelated",
		err:    replyLost(),
	})

	// The pending switch to repoB is untouched: the unknown-outcome delete
	// was for a different project, so neither the cancel nor any supersede
	// fired.
	require.NotNil(t, h.projectSwitch, "an unrelated unknown-outcome delete must not cancel the pending switch")
	assert.Equal(t, switchGen, h.projectSwitch.gen, "an unrelated unknown-outcome delete must not bump the switch's generation")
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

// TestDefinitiveRefusalDeleteDoesNotCancelPendingSwitch pins the
// definitive-refusal branch: a delete that provably never reached the daemon
// (neverSent) leaves the project registered, so a pending switch into it
// must NOT be cancelled — the switch still commits when its reply lands.
// This guards against the hoisted cancel over-reaching onto the refusal
// branch (the report notes hoisting above all returns is "acceptable" but
// the cancel is a no-op there only if it is keyed on the switch's target
// matching the deleted repoID; a refusal for the SAME project still cancels
// the switch, which is the documented minor UX cost). This test asserts the
// refusal for an UNRELATED project is a no-op, matching
// TestDeleteOfUnrelatedProjectDoesNotCancelPendingSwitch for the refusal
// branch.
func TestDefinitiveRefusalDeleteOfUnrelatedProjectDoesNotCancelPendingSwitch(t *testing.T) {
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

	lateFetch := runAsync(startSwitch(t, h, repoB, held))
	require.NotNil(t, h.projectSwitch)
	require.Equal(t, repoB.ID, h.projectSwitch.repo.ID)

	// An UNRELATED project completes a definitive-refusal delete while
	// repoB's switch is pending.
	unrelatedRepoID := "unrelated-refused-repo"
	h.Update(projectDeletedMsg{
		root:   "/repos/unrelated",
		repoID: unrelatedRepoID,
		name:   "unrelated",
		err:    neverSent(),
	})

	require.NotNil(t, h.projectSwitch, "an unrelated definitive-refusal delete must not cancel the pending switch")
	assert.Equal(t, repoB.ID, h.projectSwitch.repo.ID)
	assert.Equal(t, repoAID, h.repoID)

	held.Release()
	h.Update(receive(t, lateFetch))

	assert.Equal(t, repoB.ID, h.repoID, "the switch to repoB still commits")
	require.NotNil(t, findSidebarInstance(h, "repoB-session"))
	assert.Nil(t, h.projectSwitch)
}

// Compile-time guard that projectSwitchFetchedMsg is a tea.Msg (mirrors the
// sibling race-test file).
var _ tea.Msg = projectSwitchFetchedMsg{}
