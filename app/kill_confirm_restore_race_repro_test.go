package app

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// TestHandleKill_ConfirmOnRowRestoredMidDialogSuppressesStartKill reproduces
// the mirror-image of the #8163 race: a row that was ARCHIVED at press time is
// RESTORED to live by another client (web UI, CLI, a second TUI) while the kill
// confirmation dialog is still open, and then the user drives OnConfirm.
//
// The press-time dialog for an archived remote row is bare — the off-box W8.2
// measurement is gated on liveness (WorkspaceRemote && !IsArchived() &&
// UnreachableSnapshot()==nil) and the W8.5 "archived without pushing" warning
// requires an unpushed preserved workspace, which a push-archived row does not
// carry — so the user consents to literally `Delete session "worker"?
// Permanently delete the session.` The daemon kills unconditionally, so
// confirming on that stale consent tears down the just-restored LIVE session
// and any work created since the restore, with no warning.
//
// The fix mirrors the existing live→archived drift guard at the same confirm
// boundary: when wasArchivedAtPress is true but the row is no longer archived
// at confirm time, refuse with a notice and let the user re-press so a fresh
// dialog is derived against the live row (this time running the W8.2
// measurement). The race legs are driven through the real
// Update(snapshotFetchedMsg) reconcile path so the test also proves the
// snapshot handler does NOT dismiss the confirm overlay for either direction
// — the leg that makes the race non-vacuous.
func TestHandleKill_ConfirmOnRowRestoredMidDialogSuppressesStartKill(t *testing.T) {
	h := newTestHome(t)
	inst := killConfirmRefusedRemoteInstance(t, "worker")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	_ = h.selectionChanged()

	// 1. A second client archives the session out-of-band BEFORE this client
	//    opens the kill dialog. The snapshot carries LiveArchived liveness and
	//    a PUSHED ArchivedWorkspace record (the W8.5 warning does not apply to
	//    a pushed archive), so the kill dialog derived against this row will be
	//    bare. Drive the settle through the real Update(snapshotFetchedMsg)
	//    reconcile path (live→archived, in-place: the row pointer survives).
	archived := inst.ToInstanceData()
	archived.Liveness = session.LiveArchived
	archived.Status = session.Archived
	archived.InFlightOp = session.OpNone
	archived.ArchivedWorkspace = &session.ArchivedWorkspaceData{
		Dir:    "/remote/af-sessions/worker",
		Pushed: true,
	}
	model, _ := h.Update(snapshotFetchedMsg{repoID: h.repoID, data: []session.InstanceData{archived}})
	h = model.(*home)
	require.True(t, inst.IsArchived(), "the row must settle to LiveArchived via the snapshot reconcile")

	// 2. Open the kill confirmation on the now-archived row. wasArchivedAtPress
	//    is true; an archived remote row skips the pending off-box measurement
	//    (it is gated on !IsArchived()), so the dialog opens directly. The
	//    rendered dialog is the bare one the bug report quotes — no loss
	//    description and no W8.5 warning — which is the consent the confirm
	//    boundary must refuse to honor once the row is restored.
	resizeHome(h, 80, 24)
	model, _ = h.handleKill()
	h = model.(*home)
	require.Equal(t, stateConfirm, h.state, "killing an archived row opens the confirmation")
	require.NotNil(t, h.confirmationOverlay, "the confirmation overlay must be present")
	copy := flatten(h.View())
	require.Contains(t, copy, "Delete session \"worker\"? Permanently delete the session.",
		"the press-time dialog for a push-archived remote row is the bare one the bug report quotes")
	require.NotContains(t, copy, "archived without pushing",
		"a pushed archive carries no W8.5 warning")
	require.NotContains(t, copy, "Warning",
		"the bare press-time dialog carries no loss description at all")

	// 3. Inject the race: another client (web UI, `af sessions restore`, a
	//    second TUI) restores the session while this dialog is open. Drive it
	//    through the production Update(snapshotFetchedMsg) reconcile path. The
	//    Archived→live transition REBUILDS the row (reconcileSnapshot's
	//    swapInstanceFromSnapshot leg, app/sync.go), so the original pointer is
	//    replaced in the store by a fresh *session.Instance carrying the same
	//    stable ID — which is how the confirm closure re-resolves it.
	live := inst.ToInstanceData()
	live.Liveness = session.LiveReady
	live.Status = session.Ready
	live.InFlightOp = session.OpNone
	live.ArchivedWorkspace = nil
	model, _ = h.Update(snapshotFetchedMsg{repoID: h.repoID, data: []session.InstanceData{live}})
	h = model.(*home)

	// 4. The reconcile neither dismisses the overlay nor re-scrolls the
	//    selection — assert it stayed open and the rebuilt row is live with no
	//    op in flight. This is the leg that makes the race non-vacuous: the
	//    user can still confirm on the stale bare dialog while the row is now
	//    LIVE.
	require.Equal(t, stateConfirm, h.state, "snapshot reconcile must not dismiss the confirmation overlay")
	require.NotNil(t, h.confirmationOverlay, "the confirmation overlay must survive the snapshot reconcile")
	restored := h.resolveSessionActionTarget(captureSessionActionTarget(inst, h.repoID))
	require.NotNil(t, restored, "the rebuilt row must be resolvable by the captured stable ID")
	require.False(t, restored.IsArchived(), "the row must be restored to live via the snapshot reconcile")
	require.Equal(t, session.OpNone, restored.GetInFlightOp(),
		"no optimistic op is raised while the dialog is open")

	// 5. Confirm. The row was ARCHIVED at press time (the bare dialog described
	//    the inert archived copy) and has SINCE been restored to live; the
	//    daemon — which kills unconditionally — would tear down the now-LIVE
	//    session on that stale consent, destroying any work created since the
	//    restore with no warning. The fix refuses: suppress startKillMsg, raise
	//    no optimistic op, AND surface a notice (not a silent close — the
	//    requested delete has not happened, so silence would read as accepted,
	//    #5373 convention). A fresh press re-derives the dialog against the
	//    live row, this time running the W8.2 off-box measurement.
	h.confirmationOverlay.OnConfirm()
	_, isStartKill := h.pendingConfirmMsg.(startKillMsg)
	require.False(t, isStartKill,
		"a confirm on a row restored mid-dialog must not emit startKillMsg (no stale destructive kill)")
	require.Contains(t, h.errBox.FullError(), "was restored by another client",
		"the refused confirm must surface a notice telling the user the state changed and they must re-press")
	require.Equal(t, session.OpNone, restored.GetInFlightOp(),
		"the refused confirm must not raise the optimistic OpKilling fence")
	require.False(t, restored.IsArchived(),
		"the row stays live after the suppressed confirm")
}

// TestHandleKill_ConfirmOnRowRestoredMidDialogRePressRunsOffBoxMeasurement
// covers the fix's second leg and the reason refusal alone is not enough: the
// refusal sends the user back to re-press, and that fresh press must re-derive
// the dialog against the now-LIVE row — running the off-box W8.2 measurement
// that a live remote row's dialog always runs, and that the bare archived
// press-time dialog skipped entirely. A push-archived remote row that was
// restored mid-dialog is the case the bug report flags as skipping W8.2
// altogether; this test proves the re-press lands on the pending-measurement
// path and completes with the measured loss description.
func TestHandleKill_ConfirmOnRowRestoredMidDialogRePressRunsOffBoxMeasurement(t *testing.T) {
	h := newTestHome(t)
	inst := killConfirmRefusedRemoteInstance(t, "worker")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	_ = h.selectionChanged()

	// Settle to a pushed archive, open the bare kill dialog, then restore the
	// row to live mid-dialog — the same race as the suppression test above.
	archived := inst.ToInstanceData()
	archived.Liveness = session.LiveArchived
	archived.Status = session.Archived
	archived.InFlightOp = session.OpNone
	archived.ArchivedWorkspace = &session.ArchivedWorkspaceData{
		Dir:    "/remote/af-sessions/worker",
		Pushed: true,
	}
	model, _ := h.Update(snapshotFetchedMsg{repoID: h.repoID, data: []session.InstanceData{archived}})
	h = model.(*home)
	require.True(t, inst.IsArchived())

	resizeHome(h, 80, 24)
	model, _ = h.handleKill()
	h = model.(*home)
	require.Equal(t, stateConfirm, h.state)

	live := inst.ToInstanceData()
	live.Liveness = session.LiveReady
	live.Status = session.Ready
	live.InFlightOp = session.OpNone
	live.ArchivedWorkspace = nil
	model, _ = h.Update(snapshotFetchedMsg{repoID: h.repoID, data: []session.InstanceData{live}})
	h = model.(*home)
	require.Equal(t, stateConfirm, h.state, "the overlay survives the restore reconcile")

	// Confirm is refused by the mirror guard; the overlay has already flipped
	// to stateDefault, so a fresh press re-opens the dialog.
	h.confirmationOverlay.OnConfirm()
	_, isStartKill := h.pendingConfirmMsg.(startKillMsg)
	require.False(t, isStartKill,
		"the refused confirm must not emit a startKillMsg")

	// Re-press kill against the now-live row. The off-box W8.2 measurement is
	// gated on liveness (WorkspaceRemote && !IsArchived() &&
	// UnreachableSnapshot()==nil), so a LIVE remote row opens the PENDING
	// measurement path rather than the direct dialog the archived press-time
	// row opened — the leg the bug report marks as skipped on the bare
	// archived press-time dialog. Stub the off-box seam so the measurement
	// returns a known severe finding without dialing a real daemon.
	origRemote := remoteKillLossCheck
	remoteKillLossCheck = func(target sessionActionTarget) killLossAssessment {
		require.Equal(t, inst.ID, target.id, "the off-box measurement targets the restored live row")
		return killLossAssessment{
			remote: true,
			severe: "Warning: 3 commits exist only in this workspace (not pushed to any remote) and will be permanently lost!",
		}
	}
	t.Cleanup(func() { remoteKillLossCheck = origRemote })

	resizeHome(h, 80, 24)
	model, cmd := h.handleKill()
	h = model.(*home)
	require.Equal(t, stateConfirm, h.state,
		"a fresh press on the now-live remote row re-opens the confirmation")
	require.NotNil(t, h.confirmationOverlay,
		"the re-derived dialog must open a confirmation overlay")
	require.NotEmpty(t, h.confirmationOverlay.Pending(),
		"the re-derived live-row dialog must be pending the off-box W8.2 measurement (not the direct archived-style dialog)")

	// Deliver the measured result the way the event loop would. The pending
	// dialog is replaced by the completed one carrying the measured severe
	// warning — the W8.2 finding that the bare archived press-time dialog
	// skipped entirely.
	settleKillCheck(t, h, cmd)
	require.Empty(t, h.confirmationOverlay.Pending(),
		"the completed dialog is no longer pending once the W8.2 measurement returns")
	requireViewSized(t, h.View(), 80, 24)
	completed := strings.ReplaceAll(flatten(h.View()), " ", "")
	require.Contains(t, completed, "3commitsexistonlyinthisworkspace",
		"the re-derived dialog must carry the measured W8.2 severe warning for the restored live row")
}

// TestHandleKill_ConfirmOnRowStillArchivedAtPressStillEmitsStartKill pins the
// narrowing from the archived-at-press side: the mirror guard suppresses ONLY
// a row that was archived at press time and has SINCE been restored. A row
// that was ALREADY archived when the dialog opened and STAYS archived through
// the confirm (no mid-dialog state change) is the case the existing
// TestHandleKill_ConfirmOnRowArchivedAtPressStillEmitsStartKill already pins
// for a local-workspace row; this test adds the remote-workspace analogue with
// a PUSHED archive — the exact row whose press-time dialog is bare — so the
// mirror guard cannot be over-broad and refuse a kill the user is informed
// about (or, for a pushed archive, that there is nothing to be informed
// about).
func TestHandleKill_ConfirmOnRowStillArchivedAtPressStillEmitsStartKill(t *testing.T) {
	h := newTestHome(t)
	inst := killConfirmRefusedRemoteInstance(t, "worker")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	_ = h.selectionChanged()

	archived := inst.ToInstanceData()
	archived.Liveness = session.LiveArchived
	archived.Status = session.Archived
	archived.InFlightOp = session.OpNone
	archived.ArchivedWorkspace = &session.ArchivedWorkspaceData{
		Dir:    "/remote/af-sessions/worker",
		Pushed: true,
	}
	model, _ := h.Update(snapshotFetchedMsg{repoID: h.repoID, data: []session.InstanceData{archived}})
	h = model.(*home)
	require.True(t, inst.IsArchived())

	resizeHome(h, 80, 24)
	model, _ = h.handleKill()
	h = model.(*home)
	require.Equal(t, stateConfirm, h.state, "an archived row is still killable (the deliberate escape hatch)")
	require.NotNil(t, h.confirmationOverlay)

	// No background snapshot intervenes; the row stays LiveArchived, so the
	// mirror guard (!IsArchived() && wasArchivedAtPress) does NOT match and the
	// closure falls through to emit — the bare-dialog consent is honored
	// because the row is still the inert archived copy the dialog described.
	h.confirmationOverlay.OnConfirm()
	require.NotNil(t, h.pendingConfirmMsg, "an archived-at-press row that stays archived must still emit startKillMsg")
	emit, ok := h.pendingConfirmMsg.(startKillMsg)
	require.True(t, ok, "the pending confirm message must be a startKillMsg")
	require.Equal(t, inst.ID, emit.target.id)
	require.Equal(t, session.OpKilling, inst.GetInFlightOp(),
		"the accepted transition must raise the optimistic OpKilling fence")
}
