package app

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// killConfirmRefusedRemoteInstance builds a started, mock-backed remote-workspace
// (WorkspaceRemote) instance for the kill-confirmation race tests. It is the kill
// analogue of archiveActionInstance: a FakeBackend double that reports itself as a
// remote hook backend (remoteFakeBackend, see handle_enter_remote_terminal_test.go)
// so Capabilities().Workspace == WorkspaceRemote — the workspace kind the W8.5
// "archived without pushing" warning is about — without standing up a real
// HookBackend. The row starts live (LiveReady) so a test can open the kill dialog
// against a live row and then settle it to Archived via the real snapshot
// reconcile, exactly the race the bug report describes.
func killConfirmRefusedRemoteInstance(t *testing.T, title string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)
	inst.SetBackend(remoteFakeBackend{session.NewFakeBackend()})
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Ready)
	return inst
}

// TestHandleKill_ConfirmArchivedMidDialogSuppressesStartKill reproduces the race
// the bug report marks as the kill flow's silent outlier against an enforced
// invariant: a background snapshot poll settles a row to LiveArchived WHILE the
// kill confirmation overlay is still open (the row was LIVE at press time, so
// the press-time dialog ran the W8.2 off-box measurement and warned about the
// live workspace but never carried the W8.5 "archived without pushing" framing),
// then the user drives OnConfirm. Unlike the sibling archive/restore/tab-delete
// confirmed destructive verbs, the old kill confirm only re-checked row EXISTENCE
// at the boundary — never the row's state — so it emitted startKillMsg from stale
// press-time consent and the daemon (which supports killing an archived row) reaped
// the preserved workspace with no warning.
//
// The fix mirrors the sibling verbs at the confirm boundary: re-check that the row
// has not settled to Archived since the dialog opened (captured as wasArchivedAtPress
// when the dialog opens) and refuse — emit no startKillMsg and raise no optimistic
// op — so the user re-presses against the row's current state.
//
// The race leg is driven through the real Update(snapshotFetchedMsg) reconcile path
// (not a hand-rolled SetArchived), so it also proves the snapshot handler does NOT
// dismiss the confirm overlay — the user can still press confirm on the now-stale
// row, which is the leg that makes the race non-vacuous (pinned by
// archive_confirm_refused_test.go for the sibling verb).
func TestHandleKill_ConfirmArchivedMidDialogSuppressesStartKill(t *testing.T) {
	h := newTestHome(t)
	inst := archiveActionInstance(t, "worker", session.Ready)
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)

	// 1. Open the kill confirmation on a live row. wasArchivedAtPress is false;
	//    the confirm closure will refuse only if the row settles to Archived
	//    while the dialog is open. A local row opens the dialog directly (no
	//    pending measurement), so OnConfirm runs the action at once.
	model, _ := h.handleKill()
	h = model.(*home)
	require.Equal(t, stateConfirm, h.state, "killing a live row opens the confirmation")
	require.NotNil(t, h.confirmationOverlay, "the confirmation overlay must be present")

	// 2. Inject the race: another client (af sessions archive, web, a second
	//    TUI) archives the session while this dialog is open. Drive it through
	//    the production Update(snapshotFetchedMsg) reconcile path, whose
	//    ObserveLiveness is total and preserves the row's op at OpNone — leaving
	//    the row LiveArchived while the overlay stays open.
	archived := inst.ToInstanceData()
	archived.Liveness = session.LiveArchived
	archived.Status = session.Archived
	archived.InFlightOp = session.OpNone
	model, _ = h.Update(snapshotFetchedMsg{repoID: h.repoID, data: []session.InstanceData{archived}})
	h = model.(*home)

	// 3. The reconcile neither dismisses the overlay nor re-scrolls the
	//    selection — assert it stayed open and the row settled to LiveArchived
	//    with no op in flight. This is the leg that makes the race non-vacuous:
	//    the user can still confirm on the now-Archived row.
	require.Equal(t, stateConfirm, h.state, "snapshot reconcile must not dismiss the confirmation overlay")
	require.NotNil(t, h.confirmationOverlay, "the confirmation overlay must survive the snapshot reconcile")
	require.True(t, inst.IsArchived(), "the row must settle to LiveArchived via the snapshot reconcile")
	require.Equal(t, session.OpNone, inst.GetInFlightOp(), "no optimistic op is raised while the dialog is open")

	// 4. Confirm. The row was LIVE at press time and has since been archived;
	//    the press-time dialog never carried the W8.5 warning the codebase
	//    promises before killing an archived row that keeps a preserved
	//    workspace. The daemon supports killing an archived row and reaps the
	//    preserved workspace, so confirming on the stale dialog would destroy it
	//    with no warning. The fix refuses: suppress startKillMsg, raise no
	//    optimistic op, AND surface a notice (not a silent close — the requested
	//    delete has not happened, so silence would read as accepted). A fresh
	//    press re-derives the dialog (now carrying W8.5, see
	//    TestHandleKill_ArchivedMidDialogMirrorsArchivedWorkspaceForRePress).
	h.confirmationOverlay.OnConfirm()
	// No destructive kill is emitted: the pending message is the notice-clear
	// cmd (a tea.Cmd), never a startKillMsg.
	_, isStartKill := h.pendingConfirmMsg.(startKillMsg)
	require.False(t, isStartKill,
		"a confirm on a row archived mid-dialog must not emit startKillMsg (no stale destructive kill)")
	require.Contains(t, h.errBox.FullError(), "was archived by another client",
		"the refused confirm must surface a notice telling the user the state changed and they must re-press")
	require.Equal(t, session.OpNone, inst.GetInFlightOp(),
		"the refused confirm must not raise the optimistic OpKilling fence")
	require.True(t, inst.IsArchived(),
		"the row stays archived after the suppressed confirm")
}

// TestHandleKill_ConfirmOnLiveRowStillEmitsStartKill is the non-regression guard
// for the happy path: a confirm time with NO mid-dialog state change (the row is
// still live) must still emit startKillMsg and dispatch the background kill. This
// guards the narrowed fix against an over-broad guard that would suppress a
// legitimate kill; the archived-mid-dialog-only suppression must not leak into the
// normal kill flow.
func TestHandleKill_ConfirmOnLiveRowStillEmitsStartKill(t *testing.T) {
	h := newTestHome(t)
	inst := archiveActionInstance(t, "worker", session.Ready)
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)

	model, _ := h.handleKill()
	h = model.(*home)
	require.Equal(t, stateConfirm, h.state)
	require.NotNil(t, h.confirmationOverlay)

	// No background snapshot intervenes; the row stays LiveReady/OpNone, so the
	// mid-dialog guard does not match and the closure falls through to emit.
	h.confirmationOverlay.OnConfirm()
	require.NotNil(t, h.pendingConfirmMsg, "confirming a live row must emit startKillMsg")
	emit, ok := h.pendingConfirmMsg.(startKillMsg)
	require.True(t, ok, "the pending confirm message must be a startKillMsg")
	require.Equal(t, inst.ID, emit.target.id, "the emit must target the same session")
	require.Equal(t, session.OpKilling, inst.GetInFlightOp(),
		"the accepted transition must raise the optimistic OpKilling fence")
}

// TestHandleKill_ConfirmOnRowArchivedAtPressStillEmitsStartKill pins the
// narrowing from the OTHER side: the mid-dialog guard suppresses ONLY a row that
// was LIVE at press time and has SINCE been archived. A row that was ALREADY
// archived when the dialog opened (wasArchivedAtPress) already carried the W8.5
// warning at press time (or is not a preserved-workspace archive at all), so its
// confirm is informed consent and must still dispatch. Guards against an
// over-broad guard that would make every archived row unkillable.
func TestHandleKill_ConfirmOnRowArchivedAtPressStillEmitsStartKill(t *testing.T) {
	h := newTestHome(t)
	inst := archiveActionInstance(t, "worker", session.Archived)
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)

	model, _ := h.handleKill()
	h = model.(*home)
	require.Equal(t, stateConfirm, h.state, "an archived row is still killable (the deliberate escape hatch)")
	require.NotNil(t, h.confirmationOverlay)

	// The row was ALREADY archived when the dialog opened, so wasArchivedAtPress
	// is true and the mid-dialog guard (IsArchived && !wasArchivedAtPress) does
	// NOT match. The confirm falls through and emits startKillMsg.
	h.confirmationOverlay.OnConfirm()
	require.NotNil(t, h.pendingConfirmMsg, "an archived-at-press row's confirm must still emit startKillMsg")
	emit, ok := h.pendingConfirmMsg.(startKillMsg)
	require.True(t, ok, "the pending confirm message must be a startKillMsg")
	require.Equal(t, inst.ID, emit.target.id)
	require.Equal(t, session.OpKilling, inst.GetInFlightOp(),
		"the accepted transition must raise the optimistic OpKilling fence")
}

// TestHandleKill_ArchivedMidDialogMirrorsArchivedWorkspaceForRePress covers the
// fix's second leg and the reason suppression alone is not enough: the in-place
// snapshot reconcile (app/sync_update.go) used to flip a row to Archived without
// ever mirroring the snapshot's ArchivedWorkspace record — only FromInstanceData
// (cold start / project switch) applied that field — so even after another client
// archived the session, a fresh kill press in the SAME running client could not
// re-derive the W8.5 "archived without pushing" warning (the field stayed nil).
//
// The fix mirrors ArchivedWorkspace from the snapshot whenever the row is settled
// Archived, so the re-press the refusal sends the user to surfaces the correct
// dialog. This test drives the race through the real Update(snapshotFetchedMsg)
// reconcile, asserts the field is mirrored, then re-presses kill and asserts the
// W8.5 warning (with the recorded dir) renders — the end-to-end leg the bug report
// marks as missing.
func TestHandleKill_ArchivedMidDialogMirrorsArchivedWorkspaceForRePress(t *testing.T) {
	h := newTestHome(t)
	inst := killConfirmRefusedRemoteInstance(t, "worker")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	_ = h.selectionChanged()

	// 1. A second client archives the session out-of-band. The daemon snapshot
	//    the TUI receives carries the LiveArchived liveness AND the
	//    ArchivedWorkspace record naming where the preserved workspace lives
	//    (and that it was not pushed). Drive it through the real
	//    Update(snapshotFetchedMsg) reconcile path.
	archived := inst.ToInstanceData()
	archived.Liveness = session.LiveArchived
	archived.Status = session.Archived
	archived.InFlightOp = session.OpNone
	archived.ArchivedWorkspace = &session.ArchivedWorkspaceData{
		Dir:    "/remote/af-sessions/worker",
		Pushed: false,
	}
	model, _ := h.Update(snapshotFetchedMsg{repoID: h.repoID, data: []session.InstanceData{archived}})
	h = model.(*home)

	require.True(t, inst.IsArchived(), "the row must settle to LiveArchived via the snapshot reconcile")

	// 2. The fix's second leg: the in-place reconcile mirrors ArchivedWorkspace
	//    from the snapshot onto a row the client already holds open — the path
	//    FromInstanceData never runs. Before the fix this field stayed nil even
	//    after the row was archived, so the kill confirmation's W8.5 warning
	//    could never be re-derived on a press.
	w := inst.ArchivedWorkspace()
	require.NotNil(t, w, "the reconcile must mirror ArchivedWorkspace from the snapshot")
	require.Equal(t, "/remote/af-sessions/worker", w.Dir, "the mirrored record names the preserved workspace dir")
	require.False(t, w.Pushed, "the mirrored record reports the workspace was not pushed")

	// 3. A fresh kill press against the now-archived row re-derives the dialog
	//    from the row's current state. Because ArchivedWorkspace is now
	//    mirrored, the W8.5 "archived without pushing" warning the codebase
	//    promises before killing such a row renders — the leg the bug report
	//    marks as missing. (An archived remote row opens the dialog directly: the
	//    off-box measurement is skipped because IsArchived() is true.)
	resizeHome(h, 80, 24)
	model, _ = h.handleKill()
	h = model.(*home)
	require.Equal(t, stateConfirm, h.state, "killing an archived row opens the confirmation")
	require.NotNil(t, h.confirmationOverlay)
	requireViewSized(t, h.View(), 80, 24)
	copy := flatten(h.View())
	require.Contains(t, copy, "archived without pushing",
		"the re-derived kill dialog must carry the W8.5 warning for an archived row that kept its preserved workspace")
	// The W8.5 warning names the preserved workspace's recorded dir. The dialog
	// wraps at its fixed 50-char width, so match the path against the
	// space-stripped render rather than the wrap-broken flattened one.
	require.Contains(t, strings.ReplaceAll(copy, " ", ""), "/remote/af-sessions/worker",
		"the W8.5 warning must name the preserved workspace's recorded dir")
}

// TestReconcile_ArchivedRowMirrorsArchivedWorkspaceFromSnapshot is the focused
// unit guard for the fix's second leg: the in-place snapshot reconcile mirrors the
// daemon's ArchivedWorkspace record onto an already-open projection whenever the
// row is settled Archived, and keeps it current across polls (idempotent when the
// record is unchanged, updated when the daemon reports a push that retires it). It
// is the daemon-truth analogue of the liveness reconcile the bug report quotes as
// flipping the row in place without applying ArchivedWorkspace.
func TestReconcile_ArchivedRowMirrorsArchivedWorkspaceFromSnapshot(t *testing.T) {
	h := newTestHome(t)
	inst := killConfirmRefusedRemoteInstance(t, "worker")
	h.store.AddInstance(inst)
	_ = h.selectionChanged()

	// Settle the row to Archived with a preserved, unpushed workspace. Before
	// the fix, ArchivedWorkspace stayed nil on the in-place-updated row even
	// though the snapshot carried the record.
	settled := inst.ToInstanceData()
	settled.Liveness = session.LiveArchived
	settled.Status = session.Archived
	settled.InFlightOp = session.OpNone
	settled.ArchivedWorkspace = &session.ArchivedWorkspaceData{
		Host: "box1", Dir: "/remote/af-sessions/worker", Pushed: false,
	}
	h.reconcileSnapshot([]session.InstanceData{settled})
	require.True(t, inst.IsArchived())
	w := inst.ArchivedWorkspace()
	require.NotNil(t, w, "the first archived snapshot must mirror ArchivedWorkspace onto the row")
	require.Equal(t, "box1", w.Host)
	require.Equal(t, "/remote/af-sessions/worker", w.Dir)
	require.False(t, w.Pushed)

	// A second snapshot with the same record is idempotent (no spurious change /
	// churn), and a later snapshot reporting the push retires the record in
	// place — so the W8.5 warning correctly no longer applies after a push.
	h.reconcileSnapshot([]session.InstanceData{settled})
	require.Equal(t, "/remote/af-sessions/worker", inst.ArchivedWorkspace().Dir,
		"a repeat snapshot carrying the same record is idempotent")

	pushed := inst.ToInstanceData()
	pushed.Liveness = session.LiveArchived
	pushed.Status = session.Archived
	pushed.InFlightOp = session.OpNone
	pushed.ArchivedWorkspace = &session.ArchivedWorkspaceData{Pushed: true, Branch: "af/worker"}
	h.reconcileSnapshot([]session.InstanceData{pushed})
	w = inst.ArchivedWorkspace()
	require.NotNil(t, w, "an archived row still carries its (now pushed) record")
	require.True(t, w.Pushed, "the push retire is mirrored in place")
	require.Equal(t, "af/worker", w.Branch)
}

// TestReconcile_NonArchivedRowLeavesArchivedWorkspaceUntouched documents the
// deliberate scope of the mirror: it applies only while the row is settled
// Archived (the field is meaningful only for an archived row), so a live row's
// (always-nil) snapshot ArchivedWorkspace never clears a stale value some other
// path set — the Archived→live restore rebuilds the row (reconcileSnapshot) so
// FromInstanceData re-applies the cleared field there, not this mirror.
func TestReconcile_NonArchivedRowLeavesArchivedWorkspaceUntouched(t *testing.T) {
	h := newTestHome(t)
	inst := killConfirmRefusedRemoteInstance(t, "worker")
	h.store.AddInstance(inst)
	_ = h.selectionChanged()

	// A live row's snapshot carries a nil ArchivedWorkspace; the mirror is gated
	// on LiveArchived and so does not run. The field (already nil) stays nil.
	live := inst.ToInstanceData()
	live.Liveness = session.LiveReady
	live.Status = session.Ready
	live.InFlightOp = session.OpNone
	live.ArchivedWorkspace = nil
	h.reconcileSnapshot([]session.InstanceData{live})
	require.False(t, inst.IsArchived())
	require.Nil(t, inst.ArchivedWorkspace(), "a live row carries no preserved-workspace record")
}
