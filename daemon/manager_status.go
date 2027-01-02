package daemon

import (
	"sync/atomic"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// nowFunc is the clock used by the pause-poll lease logic (#1160), injectable
// so lease-expiry tests advance time deterministically instead of racing real
// sleeps.
var nowFunc = time.Now

// lastStatusSweepNs is the previous RefreshStatuses walk's duration in
// nanoseconds — the honest floor for how far apart one session's consecutive
// captures legitimately land. A fleet large enough (or remotes slow enough)
// that one serial pass outlasts the poll tick still captures every session on
// schedule; without this floor each of those captures reads as an observation
// hole and the quiet/silent streak never matures (#5221 review). Written once
// per sweep, read per instance — a package var because the daemon runs one
// Manager, same as nowFunc.
var lastStatusSweepNs atomic.Int64

// RefreshStatuses recomputes every started instance's status the way the TUI
// metadata tick used to (#935) and persists each transition through the
// targeted single-writer path. With the daemon the sole owner of session state
// (#960 PR 4/5), status is authoritative here and projected to the TUI via
// Snapshot. The instance list is snapshotted under m.mu, then each slow probe
// runs with that lock released so it cannot block unrelated manager RPCs.
func (m *Manager) RefreshStatuses() {
	sweepStart := nowFunc()
	type entry struct {
		key      string
		repoID   string
		instance *session.Instance
	}
	m.mu.Lock()
	entries := make([]entry, 0, len(m.instances))
	for key, inst := range m.instances {
		repoID, _ := splitDaemonInstanceKey(key)
		entries = append(entries, entry{key: key, repoID: repoID, instance: inst})
	}
	// Reclaim lifecycle intents whose session is gone, in the same hold that
	// already has the instance map (#2595).
	m.sweepDeferredTaskLifecycleLocked()
	m.mu.Unlock()

	// Drop debounce state for sessions that are gone or replaced, colocated with
	// the pass that creates it (#1794), and backstop timers for sessions no longer
	// paused (#2015) — both maps the poll itself populates. Same for the per-run
	// chrome watchers (#5219): a finished run's watcher answers nothing.
	m.sweepRemoteLossStates()
	m.sweepPausedPollState()
	m.sweepTaskRunTurnWatches()
	m.sweepUnverifiedSendWatches()
	m.sweepStagedDraftWatches()
	m.sweepDialogHolds()
	m.sweepHostWakes()

	// Worktree presence first, on its own bounded fan-out (#5102): it is a
	// filesystem probe, not a tmux one, and running it inline here would let one
	// stalled mount cost a deadline per session on it, serially.
	probes := make([]worktreeProbeTarget, 0, len(entries))
	for _, e := range entries {
		probes = append(probes, worktreeProbeTarget{repoID: e.repoID, instance: e.instance})
		// Shell-exit evidence also refreshes here: a web-only client takes no
		// snapshots, so the poll's kick is the only thing that ever looks
		// (#7944 N3). The pass is once-in-flight and never blocks the loop —
		// its stamp lands on a later read, and an edge publishes
		// session.updated itself through the ordered roster channel.
		inst := e.instance
		key := e.key
		inst.KickShellExitProbe(func() {
			m.publishShellExitEdge(key, inst)
		})
	}
	m.refreshWorktreesMissing(probes)

	m.refreshStatusProbes(probes)

	// The idle-pause evaluator rides the same tick (#5571 W11): it samples the
	// remote CPU clock on its own background pass, so a wedged transport cannot
	// hold the sweep, and it never observes a paused row (the probe skip in
	// refreshInstanceStatus and the evaluator's own gate are the two halves of
	// "paused is never read as an outage").
	m.evaluateIdlePauses(probes)

	// The completion-contract notices (#8235 PR 4): ended-without-reporting
	// and idle-without-done, one per open dispatch, once each ever. Runs on
	// the same tick as the probe results it reads — ended sessions are those
	// the pass just found gone or terminal.
	m.sweepDispatchNotices()
	// The mail pump (#8235): wake idle recipients of task mail, and raise
	// needs-you on task mail left unread. Off the tick, one pass at a time.
	m.startMailPump()

	lastStatusSweepNs.Store(int64(nowFunc().Sub(sweepStart)))
}

// statusSweepFloorCap bounds how much of one serial pass's duration may count
// as scheduled spacing between a pane's captures. The floor exists because a
// pass that legitimately overruns the tick still lands every capture on
// schedule — but only this much of it is scheduling: a pass slower than the
// shortest completion arm's window is a stall in which panes went genuinely
// unwatched, and normalizing it as cadence would let a stale streak survive
// blindness long enough to hide a whole turn (#5221 review). A fleet whose
// sweeps routinely exceed it is being asked for evidence its cadence cannot
// produce; capped at the backstop's own scale so that failure is bounded.
var statusSweepFloorCap = 30 * time.Second

// statusSweepExpectedInterval returns the cadence the pane-observation streak
// may assume between consecutive captures of the same session: the larger of
// the caller's scheduled interval and the previous serial sweep's duration,
// floored at statusSweepFloorCap. The tick bounds captures only when the whole
// fleet's pass fits inside it — when a sweep overruns, every capture in it
// lands on schedule anyway, and counting that on-schedule spacing as an
// observation hole would rebase the quiet/silent streak on every frame (#5221
// review). The first sweep after daemon start has no predecessor, so the
// scheduled interval alone applies.
func statusSweepExpectedInterval(scheduled time.Duration) time.Duration {
	if sweep := time.Duration(lastStatusSweepNs.Load()); sweep > scheduled {
		// The sweep is the honest spacing only up to the cap — and the cap
		// itself never goes below the caller's own declared cadence: an
		// operator-set interval slower than the cap already accepts that much
		// spacing, so compressing it to the cap would read every on-schedule
		// capture as a hole (#5221 review).
		return min(sweep, max(scheduled, statusSweepFloorCap))
	}
	return scheduled
}

// refreshInstanceStatus mirrors the old runMetadataTick body for one instance:
//   - skip unstarted instances and any with an in-flight op (an archive/restore
//     mid-teardown, a create/kill overlay — probing or writing either would poke
//     a session whose tmux is being spun up or torn down, #844/#1195);
//   - dismiss a pending trust prompt (CheckAndHandleTrustPrompt), moved here from
//     the TUI so it works whether or not a TUI is attached;
//   - HasUpdated → Running; a waiting prompt remains visible for the user;
//   - otherwise probe liveness: a vanished tmux/remote session → Lost (never
//     repainted Ready, the #935 invariant the hollow status-dot rendering
//     relies on; Lost rather than Dead since #1108 — no kill intent on record
//     means the session is recovery-eligible), a live idle one → Ready;
//   - a failed observation probe (only a remote agent-server can error) →
//     Lost when a second, independent Alive() probe also fails, so an
//     unreachable sandbox stops reading as healthy (#1782);
//   - a session carrying the kill-intent tombstone (#1108) short-circuits all
//     of the above: its interrupted teardown is finished instead.
//
// The poll writes only the liveness axis (SetLiveness), gated on there being no
// in-flight op — so it can never clobber a concurrent kill/archive marker, which
// lives on the separate op axis (#1195). Only a real transition is persisted, and it persists
// under the per-repo start lock (mirroring CreateTab/CloseTab) through
// the targeted writer persistInstanceData — never a whole-list re-marshal, the
// dual-writer clobber surface #960 PR 4 retired — so an idle session never churns
// instances.json.
//
// Every early return below SKIPS the probe, and each one therefore breaks the
// remote-loss debounce's "consecutive" contract: a tick we did not observe tells
// us nothing, so a failure before the gap and a failure after it are not
// consecutive and must not be summed (#1794). Each skip clears the episode —
// a run of unanswerable probes has to be unbroken to mean anything, and the
// alternative is a stale count that survives an arbitrary blind window and lets
// ONE later blip tip a healthy session into a destructive re-provision.
func (m *Manager) refreshInstanceStatus(repoID string, instance *session.Instance) {
	if instance == nil {
		return
	}
	// The kill-intent tombstone outranks the started fence, and the ORDER of these
	// two checks is load-bearing (#1917).
	//
	// A surviving tombstone (#1108) means a previous KillSession was interrupted
	// after committing to the kill. The only valid future for this session is
	// finishing that teardown — never probing it, never marking it Lost, never
	// restoring it.
	//
	// This used to sit BELOW the !Started() return, which was survivable only while
	// every interrupted kill was interrupted BEFORE its teardown: the tombstone is
	// written first, so the record on disk still said started=true and a restarted
	// daemon reloaded it and finished the kill. A kill that now fails AFTER the
	// teardown — the record delete losing a bounded race for the instances lock —
	// leaves the live instance with started=false, so the poll returned here and
	// finishUserKill never ran: the tombstone sat unprocessed for the daemon's whole
	// life, and the error told the user it would be retried automatically. That was
	// a promise the code did not keep.
	key := stableSessionKey(repoID, instance)
	if instance.UserKilled() {
		m.clearRemoteLoss(key)
		instance.ClearUnreachable()
		m.finishUserKill(repoID, instance)
		return
	}
	// A committed account swap that has not delivered its message says so
	// (#8999). Ahead of the startup-unknown return on purpose: a readiness
	// failure fences the row exactly when the user most needs to hear it.
	m.noteSwapUndelivered(repoID, instance)
	// A startup-unknown record is intentionally inert (#2207). The create may
	// have launched a tmux session under a spelling this binding cannot address;
	// probing that requested name cannot establish liveness, and automatically
	// killing after a false "absent" answer could delete its live worktree. Only an
	// explicit user action may move this record into the UserKilled branch above.
	if instance.StartupStateUnknown() {
		m.clearRemoteLoss(key)
		instance.ClearUnreachable()
		return
	}
	// A paused row owns its state completely (#5571 W11): af suspended this
	// session's remote sandbox deliberately, its transport is cut, and it
	// answers nothing — a probe would read a deliberate pause as an outage and
	// feed the remote-loss debounce toward a re-provision over a live host.
	// Like every skip above, the tick leaves no debounce evidence. Only an
	// op's EnsureRemoteAwake (or kill's teardown) moves the row from here;
	// the same covers a mid-suspend/resume transition.
	if instance.PauseTransitioning() {
		m.clearRemoteLoss(key)
		if !instance.WakingUnreachableHost() {
			instance.ClearUnreachable()
		}
		m.announceResumingEdge(repoID, instance)
		return
	}
	manualSwap, _ := instance.PendingManualAccountSwap()
	liveness := instance.GetLiveness()
	recordedGone := liveness == session.LiveLost || liveness == session.LiveDead
	if _, _, pending := instance.PendingAccountSwap(); pending && (manualSwap || liveness == session.LiveLimitReached || recordedGone) {
		// The selected identity is durable but its replacement launch/notice is not
		// complete. ResumeLimitedSessions owns this row later in the same tick; a
		// normal status probe must not rewrite its checkpointed liveness and route
		// it through ordinary recovery. A recorded-dead row under ANY swap kind
		// stays skipped for the same reason in reverse: the pending record owns
		// its recovery door (the committed retry restore re-proves), and an
		// ordinary probe answering alive here would undo the recorded death and
		// strand an automatic swap on Running + pending — restore-ineligible,
		// scheduler-ineligible, kill-only (#8022). Manual checkpoints can also
		// be healthy.
		// Its pane still feeds the notice re-verification watch (#6767): the one
		// observation this row needs while every other consumer stays skipped.
		// The skip protects the checkpointed liveness from an ordinary probe's
		// rewrite — it never protected the row from a CONCLUSIVE absence answer,
		// which is the one observation that hands the row to the pending record's
		// own recovery (#8022).
		m.notePendingSwapNoticeEvidence(repoID, key, instance)
		m.notePendingSwapRuntimeGone(repoID, key, instance)
		m.clearRemoteLoss(key)
		instance.ClearUnreachable()
		return
	}
	if !instance.Started() {
		// An archived row is unstarted; its outage flag must not outlive the archive.
		// An unbound ssh/sandbox row keeps it: it names why the owed reattach
		// last failed, until one succeeds (#5571 W1.6).
		if !instance.SandboxRuntimeUnbound() {
			instance.ClearUnreachable()
		}
		return
	}
	if instance.GetInFlightOp() != session.OpNone {
		// An op is mid-flight (archive/restore teardown, create/kill overlay): the
		// poll must not probe a session whose tmux is being spun up/torn down and
		// mark it Lost — the op's executor writes the settled liveness. Replaces
		// the old Loading/Deleting skip (#1195). The op may also be REPLACING the
		// runtime under us, which is the other reason its failure history dies here.
		m.clearRemoteLoss(key)
		instance.ClearUnreachable()
		return
	}
	if instance.GetLiveness() == session.LiveArchived {
		// Archived (#1028): no tmux to probe, inert (started=false) so already
		// skipped by !Started above — belt-and-suspenders against a future change.
		m.clearRemoteLoss(key)
		instance.ClearUnreachable()
		return
	}
	if m.isPollPaused(repoID, instance.Title, instance.ID) {
		// The pause is not blindness (#8024): a CONCLUSIVE "the runtime is gone"
		// is still observed and recorded while a client is attached — the pause
		// exists to keep capture-pane traffic out of the attached client's way
		// (#1160), not to hide a death the data plane can prove. See
		// notePausedRuntimeGone for the probe and the compatibility argument. A
		// recorded-gone row is done here: RestoreLostSessions owns its respawn
		// later in this same tick, an unanswered probe falls through to the
		// ordinary paused skip, and an in-flight op keeps its own writer.
		if m.notePausedRuntimeGone(repoID, key, instance) {
			m.clearRemoteLoss(key)
			instance.ClearUnreachable()
			return
		}
		// EXCEPT when a task run is still in flight: the concurrency cap (#1892)
		// releases that run's slot when the agent goes idle, and this poll is the
		// only thing that can see that happen. Left un-probed for the whole attach,
		// a run that finished under the user's eyes never released its slot and the
		// task silently stopped launching sessions — no error, because the cap just
		// read as full. Observe on a bounded backstop instead; see
		// observeTaskRunWhilePaused for why it can end a run but never conclude
		// death, and taskRunPollBackstop for why this is not a return to per-tick
		// probing.
		// A pending task-send re-verification earns the same bounded probe: an
		// attached pane's unobserved turn would otherwise expire the watch
		// unanswered even though the queued draft was answered under it
		// (#6592 review).
		// So does an unproven send waiting for its reconnected host's frames
		// (#8417): a manual send arms no task watch, and an attach would
		// otherwise leave it unsettled for as long as the user stays.
		if (instance.TaskRunObservable(nowFunc()) || m.unverifiedSendWatchPending(key) || m.unreachableSendPending(key, instance)) && m.taskRunBackstopDue(key) {
			m.observeTaskRunWhilePaused(repoID, key, instance)
			return
		}
		// A TUI is attached full-screen to this instance (#1160). It owns the
		// shared tmux server for the attach duration; the daemon's capture-pane
		// liveness probe here would needlessly contend with the live attach and
		// hurt input responsiveness (Fix A follow-up to #1157). Skip the probe.
		// Reaching here means the conclusive-absence probe above already answered
		// alive or ambiguous, so the status is left UNCHANGED: an unanswered probe
		// is never evidence of death (#1794). Leak-safe: the pause is
		// lease-bounded (statusPollLease), so a crashed TUI that never sends
		// Resume auto-resumes within one lease — the pause can never permanently
		// blind the daemon.
		//
		// The pause also keeps the remote-loss episode dropped: a pause can
		// outlast remoteLostGracePeriod (the TUI renews it for the whole
		// attach), so a surviving count would let the first blip after detach
		// re-provision a sandbox the user was just typing into.
		m.clearRemoteLoss(key)
		instance.ClearUnreachable()
		return
	}

	// The daemon observes and drives the session ONLY through its agent-server
	// (#1592 Phase 2 PR4) — never the tmux-shaped Backend probes directly, so this
	// poll makes no assumption that the session is local tmux. For the local
	// runtime the agent-server drives tmux in-process.
	// Read the op axis again here (#2997). The skip above
	// ran earlier in this tick: a fence raised in between has already been passed,
	// so this early check only avoids unnecessary I/O. SnapshotAgent samples the
	// authoritative op and epoch after it owns the observation fence; a delivery
	// that won that fence cannot have its post-delivery capture applied with an
	// older epoch. Clearing the episode matches every other skip above — a tick we
	// did not observe cannot be part of a consecutive run (#1794).
	op, _ := instance.InFlightOpAndEpoch()
	if op != session.OpNone {
		m.clearRemoteLoss(key)
		instance.ClearUnreachable()
		return
	}
	before := instance.GetLiveness()
	beforeReset, _ := instance.LimitResetAt()
	beforeEvidence := instance.LimitResetEvidence()
	// The task run's own in-flight marker, captured beside the liveness it will be
	// compared against. Reading it here rather than deriving it later is what makes
	// the completion edge observable: taskRunActive flips true→false exactly once,
	// inside a Transition below, and nothing else in the tick reports it (#2595).
	taskRunWasActive := instance.TaskRunActive()
	// Snapshot dismisses a pending trust prompt then reads the pane in one probe
	// (the exact order the poll used to run CheckAndHandleTrustPrompt then
	// HasUpdated). Content is the capture handed back so the idle branch runs the
	// usage-limit detector (#1146) without a second capture-pane.
	// SnapshotAgent binds the server, epoch, and generation to one runtime-scoped
	// observation lock. It retries transport I/O retired before return; the
	// generation below fences daemon-owned side effects if replacement lands after
	// that final transport check, while the epoch fences Instance mutations.
	// The staged-draft flag (#7545) is raised after the observation fence
	// releases — lock-order hygiene, not deadlock prevention: the raise
	// TryLocks the session op lock and the repo start lock, so even under
	// the fence it could not park the sweep behind a sendPromptGuarded that
	// holds the op lock while it waits on this fence — it would just fail
	// the TryLock and keep the due mark (Codex #7547). noteStagedDraftEvidence
	// below therefore only RECORDS a due flag, and this defer — registered
	// before the fence's own release defer, so LIFO runs it after release —
	// lands it under the opLock→repoStartLock order every other attention
	// write uses. On every early return before the fence is taken the mark
	// simply carries to the next tick.
	defer func() { m.raiseDueStagedDraftFlag(repoID, key, instance) }()
	// The held-dialog notice (#7635) is flagged the same way and for the same
	// reason: recorded under the fence, written after it releases.
	defer func() { m.flushDialogHold(repoID, key, instance) }()
	releaseObservationSettlement := instance.HoldAgentObservationSettlement()
	defer releaseObservationSettlement()
	// Same request-start bound as the paused-path feed below: the pane is
	// captured inside SnapshotAgent, so the boundary-age check measures from
	// before the round trip, not after it (#5221 review).
	capturedAt := nowFunc()
	obs, as, observationGeneration, observedOp, epoch, err := instance.SnapshotAgent()
	if observedOp != session.OpNone {
		m.clearRemoteLoss(key)
		instance.ClearUnreachable()
		return
	}
	m.noteHandoffObservation(key, err == nil && obs.Captured, obs.Content)
	if err != nil {
		// The observation probe failed. The local agent-server never errors here,
		// so this is the REMOTE runtime's path (#1592 Phase 4): the REST call to
		// the in-sandbox agent-server failed — a dead container, a dropped ssh
		// forward, an agent-server crash.
		//
		// A failed probe is not by itself proof of death: a transient blip against
		// a healthy sandbox errors identically, and acting on one is destructive —
		// Lost feeds RestoreLostSessions in this same tick, whose remote Recover
		// RE-PROVISIONS a fresh sandbox and orphans the running one along with its
		// unpushed commits (#1794). So require durable failures before paying for
		// a separate confirmation, and require that confirmation to ANSWER dead
		// before considering Lost (#2589).
		//
		// Lost, not Dead (#1108): no kill intent is on record, so the session
		// vanished out from under a live record and stays recovery-eligible.
		// If both probes are unanswerable, the last-known liveness is deliberately
		// retained: connectivity alone cannot distinguish a dead sandbox from a
		// live one holding unpushed work.
		//
		// A probe that cannot answer is ALSO a blind window for the
		// observed-silence streak: the pane may have churned while the
		// transport was down, so the next success must re-anchor silence from
		// its own instant — not inherit a streak across the outage (#5221
		// review).
		instance.NotePaneCaptureFailed()
		m.settleRemoteProbeFailure(
			repoID,
			key,
			instance,
			as,
			observationGeneration,
			before,
			beforeReset,
			beforeEvidence,
			epoch,
			err,
		)
		return
	}
	// Stamped when the capture RETURNS, not when the request left — a slow
	// remote round-trip is not observed silence (#5221 review). The declared
	// cadence is the configured tick floored at the last serial sweep's
	// duration: a slower operator-set poll interval — or a fleet pass that
	// overruns the tick — is scheduled, not a hole, while a stall past that
	// slack still rebases the observation streak. A snapshot that answered
	// without capturing (obs.Captured false — the local backend swallows
	// transient capture-pane failures into an all-false frame) is a blind
	// window, not a quiet frame: it breaks the streak outright so the next
	// success re-anchors silence from its own instant (#5221 review).
	if obs.Captured {
		pollInterval := time.Duration(m.Config().DaemonPollInterval) * time.Millisecond
		instance.NotePaneCaptureObserved(nowFunc(), statusSweepExpectedInterval(pollInterval))
	} else {
		// A failed capture is not merely absent evidence — it is a blind
		// window in which churn could hide, so the streak breaks outright
		// rather than aging out through the gap horizon (#5221 review).
		instance.NotePaneCaptureFailed()
	}
	projectionChanged := instance.SetAgentModelChangeAtEpoch(obs.ModelChange, epoch)
	updated, hasPrompt, content := obs.Updated, obs.HasPrompt, obs.Content
	settlementCheckpoint := false
	if updated {
		// Observation.Updated proves only that captured pane bytes changed. Record
		// that timestamp without interpreting the bytes as an answer or completion.
		// The first churn after a prompt is checkpointed below even if the row stays
		// Running; later spinner churn does not create an event/write storm.
		_, settlementCheckpoint = instance.RecordPaneChurnCheckpointAtEpoch(nowFunc(), epoch)
	}
	if m.noteTaskRunTurnEvidence(key, instance, obs, capturedAt, epoch) {
		// Feed the run's chrome watcher BEFORE the idle branch may settle the
		// liveness: the turn boundary is what lets a held idle edge release, and
		// it must be recorded while the observation that produced it still owns
		// the epoch. Checkpoint forces a write — a restart must not reopen a
		// window the observation already closed.
		settlementCheckpoint = true
	}
	// The same capture feeds any task send still re-verifying its unproven
	// verdict (#6590, #6819): its watch fires only on the send-bound turn
	// evidence, and a fire promotes the task's recorded verdict to sent.
	m.noteUnverifiedSendEvidence(key, instance, obs, capturedAt)
	// The Snapshot answered, so the transport works and any loss episode is over.
	// This is the ONLY thing the debounce tracks — see remoteloss.go: it counts
	// unanswerable probes, not "looks dead" observations.
	if !m.clearRemoteLossAtGeneration(key, instance, observationGeneration) {
		return
	}
	// The answer retires the outage flag under the same generation gate: a stale
	// predecessor success must not un-mark an outage a successor runtime earned.
	instance.ClearUnreachableAtObservation(observationGeneration)
	// A send that went unproven while this host was silent is settled by the
	// frames it answers with again (#8417): delivered when the send's turn
	// began, not-delivered when the agent sat idle through the window.
	if m.noteUnreachableSendEvidence(key, instance, obs, capturedAt) {
		settlementCheckpoint = true
	}
	// A trust gate holding a launch dialog on an unchanged pane says so on the
	// observation (#7635). Record it; no hold on a later observation withdraws
	// the flag this path raised. "No hold" is evidence only from a snapshot
	// that captured the pane: a snapshot that answered without capturing saw
	// nothing, and counting it would take a notice down — and forget a
	// dismissal — for a dialog nobody observed to be gone.
	if obs.Captured || obs.DialogHold != nil {
		m.noteDialogHold(key, instance, observationGeneration, obs.DialogHold)
	}

	// AFFIRMATIVE liveness evidence for this tick, decided in ONE place and only
	// where the poll actually learned something (#1917 round 7).
	//
	// It is NOT "Snapshot did not error". localAgentServer.Snapshot returns a nil
	// error unconditionally — it wraps HasUpdated, which SUPPRESSES capture and
	// session-gone failures and reports (false,false,"") for a session that is
	// already dead. Counting that as proof of life let the Lost-restore loop read
	// "previously confirmed", clear the failure history, and respawn with no backoff:
	// #1910's hot loop, rebuilt out of an absent error. Absence of an error is not
	// evidence; only something that can say YES is.
	//
	// The four yeses below are exactly the branches that carry one, and the comment
	// on the idle branch names the reason the fourth cannot: (false,false) "a healthy
	// idle session and a dead one both produce — indistinguishable on their own".
	observedAlive := false
	switch {
	case obs.Baseline:
		// The first successful capture after a reattach establishes the pane hash.
		// It proves the runtime answered, but says neither "changed" nor "idle":
		// preserve the last-known liveness and task-run state for the next tick.
		observedAlive = true
	case updated:
		// Fresh output. Only a live pane produces bytes, and a dead one yields "" —
		// so this is affirmative on its own, no probe needed.
		observedAlive = true
		m.settleChurnedLiveness(instance, obs.Captured, content, epoch, obs.Reflow)
	case hasPrompt:
		// A matched prompt means the CAPTURE SUCCEEDED: hasPrompt is a substring test
		// over content, and every failure path in HasUpdated returns content "". So
		// non-empty matched content is itself an answer from a live pane.
		observedAlive = true
		// A waiting prompt with otherwise-unchanged output: leave the status for
		// the next tick to resolve, exactly as runMetadataTick did. The
		// prompt-tap already fired above regardless of `updated`.
	default:
		// Snapshot returned (false,false), which a healthy idle session and a
		// dead one both produce — indistinguishable on their own. Probe liveness
		// only on this idle branch so a vanished session is marked Lost and
		// rendered distinctly rather than repainted as a green Ready dot it can
		// no longer back (#935). Lost, not Dead (#1108): there is no kill
		// intent on record, so the session vanished out from under a live
		// record — an outage/reboot casualty that is recovery-eligible, not a
		// corpse the user wanted gone.
		//
		// A local capture that itself proved the session live already
		// answered what that probe asks, so it is not forked again (#6976).
		probe := probeAlive
		if !obs.AliveByCapture || isRemoteWorkspace(instance) {
			probe = probeLiveness(instance, as)
		}
		switch probe {
		case probeAbsent, probeAnsweredDead:
			// AUTHORITATIVE: the agent-server (or local tmux) was asked and
			// reports the agent gone. No debounce — the evidence is present and
			// bad, not absent. #935's immediacy is unchanged for both runtimes.
			_ = instance.Transition(session.ObserveLiveness(session.LiveLost).AtEpoch(epoch))
		case probeUnknown:
			// Snapshot answered on this tick but Alive did not. That is inconsistent
			// transport evidence, not evidence that this specific sandbox is gone.
			// Preserve the last-known liveness; Lost would authorize destructive
			// remote re-provisioning from pushed state (#2589).
		case probeAlive:
			// The agent-server was asked and reports its agent RUNNING — the
			// codebase's own affirmative signal, sitting one file away the whole time.
			observedAlive = true
			// Idle output: settle to Ready, or LimitReached when the pane shows a
			// usage-limit banner for a claude/codex session (#1146). content is
			// HasUpdated's capture (no re-capture); see resolveIdleLiveness.
			// Only a CONFIRMED capture may settle idle: a failed pane probe
			// proves liveness through Alive() but saw nothing of the pane, and
			// settling Ready off "" would let the still-live observation streak
			// release the quiet arm mid-outage (#5221 review). The row simply
			// keeps its last-known liveness until a real frame lands.
			if obs.Captured {
				m.resolveIdleLiveness(instance, content, epoch)
			}
		}
	}
	if observedAlive {
		accepted := m.noteAliveObservationAtGeneration(repoID, instance, observationGeneration)
		// A terminal restore error belongs to a Lost runtime. Once this same,
		// still-tracked runtime has both answered and crossed back out of Lost, the
		// prior give-up state is stale. Make its retirement a durable checkpoint so
		// the next daemon cannot reload the old outage and suppress recovery again.
		if accepted && instance.GetLiveness() != session.LiveLost &&
			instance.ClearLostRestoreFailureAtObservation(observationGeneration) {
			settlementCheckpoint = true
		}
		if accepted && instance.GetLiveness() != session.LiveLost &&
			instance.ClearLostRestoreWaitAtObservation(observationGeneration) {
			settlementCheckpoint = true
		}
	}

	// The staged-draft recheck (#7545) reads this tick's SETTLED liveness, so
	// it feeds after the resolution above: a row the poll just found Ready
	// with a send still recorded sent-unverified may hold its bound draft in
	// the idle composer, and the watch flags it for attention once the staged
	// reading has been sustained. A mid-turn Running never reaches it — that
	// is the #4622 exclusion. It is fed only here, never on the paused path:
	// its verdict needs its own bounded capture, and a user's attach must not
	// share the pane with a daemon probe.
	m.noteStagedDraftEvidence(repoID, key, instance, as)

	// The run-marker flip is durable on its own: a held gate releasing on a
	// Ready→Ready observation moves no liveness, and with on_complete=keep
	// nothing below writes either — a restart would resurrect the finished
	// run into its held concurrency slot until the fallback matured again
	// (#5221 review).
	if taskRunWasActive && !instance.TaskRunActive() {
		settlementCheckpoint = true
	}
	// A run that ended failed — its initial delivery proven undelivered (#5278)
	// — reports that on the task. Not gated on this tick's edge: the send that
	// ended the run lands between polls, and whichever tick first observes the
	// cleared marker stamps.
	if instance.ConsumeTaskRunFailed() {
		m.stampTaskRunFailed(instance)
	}
	// Persist a liveness OR usage-limit reset-time change (#1146); see limit.go.
	m.persistPollChangeWithIdleEvidence(repoID, instance, before, beforeReset, beforeEvidence, projectionChanged, settlementCheckpoint)

	// The run this session was spawned for may have just finished on the idle edge
	// above. Apply the owning task's declared lifecycle (#2595) — last, after the
	// state it reacts to is durable, so a teardown can never outrun the record of
	// why it happened.
	m.applyTaskSessionLifecycleOnRunEnd(repoID, instance, taskRunWasActive)
	// And drain a lifecycle owed from a run that finished while this session was
	// attached, now that it is being polled normally again.
	m.applyDeferredTaskSessionLifecycle(repoID, instance)
}
