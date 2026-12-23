package daemon

import "github.com/sachiniyer/agent-factory/session"

// statusOnlyFlip reports whether a poll that moved a row from before to
// data.Liveness changed nothing a write needs to carry (#6976): a plain
// running↔ready flip of a local row with no task run and no pending work.
// Such a flip is published but not written; the row's next write for any
// other reason carries it. Before, every flip rewrote the project's whole
// instances file, so on a home with thousands of archived rows one session
// that flipped every few seconds kept the daemon busy rewriting rows.
//
// The argument holds as if every stop were a crash; it does not count on the
// clean-stop save, which a large home can abandon. After a start, each local
// row keeps its stored liveness only until its first capture re-derives
// running or ready from the pane (a failed capture holds the stored value but
// proves nothing, so no pane-gated decision acts on it). Everything that acts
// on the stored value before that capture is excluded here: a task run (the
// watch cap counts stored rows), an owed on_complete (whose adoption evidence
// is last_pane_churn_at), a pending handoff, swap, tab, rebuild or kill, an
// unknown startup or cleanup state, and every non-local row, whose first poll
// may not answer for a long time. A flip that moves an attention request is
// written as its own durable change (AttentionUnpersisted).
// TestStatusOnlyFlipCoversEveryPendingField fails when a new pending-work
// field is added without being listed here.
func statusOnlyFlip(before session.Liveness, data session.InstanceData) bool {
	idle := func(l session.Liveness) bool { return l == session.LiveRunning || l == session.LiveReady }
	if !idle(before) || !idle(data.Liveness) || !data.UsesLocalTmux() {
		return false
	}
	noTaskRun := !data.TaskRunActive && !data.TaskRunFailurePending
	noPendingWork := data.InFlightOp == session.OpNone && data.PendingOnComplete == nil &&
		data.PendingHandoffMission == "" && data.HandoffOriginalStartupStateUnknown == nil &&
		data.PendingAccountSwap == nil && data.OffBoxSwapInFlight == nil &&
		len(data.PendingTabCleanup) == 0 && len(data.PendingRemoteTabClose) == 0 && len(data.PendingTabs) == 0 &&
		!data.RebuildTeardownPending && data.RebuildTeardownOriginalStartupStateUnknown == nil &&
		data.KillPending == nil && data.KillNeedsOperator == nil && !data.KilledWithoutLiveRuntime && !data.UserKilled &&
		!data.StartupStateUnknown && !data.RuntimeCleanupStateUnknown && data.OriginalRuntimeCleanupStateUnknown == nil
	return noTaskRun && noPendingWork
}
