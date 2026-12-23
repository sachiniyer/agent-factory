package daemon

import "github.com/sachiniyer/agent-factory/session"

// statusOnlyFlip reports whether a poll that moved a row from before to
// data.Liveness changed nothing a write needs to carry (#6976): a plain
// running↔ready flip of a local row with no task run and no pending work.
// Such a flip is published but not written. The row's next write for any
// other reason carries it, and so does the clean-stop checkpoint
// (SaveInstancesForShutdown); after a crash the first tick re-derives it
// from the pane. Before, every flip rewrote the project's whole instances
// file, so on a home with thousands of archived rows one session that
// flipped every few seconds kept the daemon busy rewriting rows.
//
// "No pending work" is every field a restarted daemon reads a stored
// liveness or pane-churn time beside: a task run (the watch cap counts
// stored rows), an owed on_complete (whose adoption evidence is
// last_pane_churn_at), a pending handoff, swap, tab, rebuild or kill, and a
// startup or cleanup state not yet known. TestStatusOnlyFlipCoversEveryPendingField
// fails when a new field of that kind is added without being listed here.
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
