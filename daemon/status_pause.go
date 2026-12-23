package daemon

import (
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// The status-poll pause machinery: the server-side lease a client holds to
// silence one session's daemon capture-pane liveness poll while its TUI is
// attached (#1160), the task-run probe backstop that keeps an in-flight run's
// completion observable through a pause (#1892), the lease map keys, the
// pause/resume entry points the control server calls, the expiry sweep
// RefreshStatuses runs each tick, and the one bounded observation a paused
// task-run session still gets. Everything here is the paused side of the
// status loop; the unpaused sweep lives in manager_status.go.

// statusPollLease bounds how long a single PauseStatusPoll silences an
// instance's daemon capture-pane liveness poll (#1160). The attached TUI
// renews it with a heartbeat every statusPollRenewInterval (< this lease) and
// clears it on clean detach, but this fixed SERVER-SIDE lease — never a
// client-supplied duration — is the leak-safety guarantee: a crashed TUI that
// never renews or resumes auto-resumes within one lease, so real tmux death is
// still detected on the next tick and the daemon can never be permanently
// blinded. var, not const, so tests can shrink it.
var statusPollLease = 3 * time.Second

// taskRunPollBackstop bounds how long an attached TUI may hide a task run's
// COMPLETION from the watch-task concurrency cap (#1892).
//
// The pause (#1160) exists because a probe is NEEDLESS while a user is looking at
// the pane: they can see the session, so the status dot does not need refreshing,
// and capture-pane contends with the attach. The cap broke that premise. A task
// run's slot is released when its agent goes idle, and the ONLY observer of
// agent-idleness is the pane — an agent that finishes a turn does not exit, so
// there is no process/tmux signal to listen for (see tmux HasUpdated: idleness is
// literally "the pane hash did not change"). So while the poll was paused, the
// completion was never seen, the slot was never released, and the task quietly
// stopped launching sessions with no error at all — the cap simply read as full.
//
// This is deliberately a backstop, not a return to per-tick probing: the attach
// keeps its fast path and pays one probe per interval instead of one per tick. It
// is also self-limiting — it applies ONLY while a task run is in flight, so the
// probe that observes the run finishing is also the last one it forces.
//
// A var so tests can shrink it; production never reassigns.
var taskRunPollBackstop = 30 * time.Second

const (
	statusPollIDPrefix    = "id:"
	statusPollTitlePrefix = "title:"
)

func statusPollIDKey(id string) string { return statusPollIDPrefix + id }

func statusPollTitleKey(repoID, title string) string {
	return statusPollTitlePrefix + daemonInstanceKey(repoID, title)
}

// statusPollLeaseKey makes stable identity the default lease namespace. The
// title key remains only for ID-less legacy clients.
func statusPollLeaseKey(repoID, title, id string) string {
	if id != "" {
		return statusPollIDKey(id)
	}
	return statusPollTitleKey(repoID, title)
}

// PauseStatusPollFor is PauseStatusPoll for a client that identifies itself, so a
// release only lifts the pause when the LAST holder leaves (#3027).
//
// A holder is required because the obvious alternative does not work: counting
// pauses and resumes would treat the attached TUI's once-a-second heartbeat as a
// new acquisition and the count would climb forever. Keyed by holder, a renewal is
// an overwrite of that holder's expiry — which is what a heartbeat means.
//
// An empty holder is the legacy shared slot. Clients that omit it share one entry
// among themselves, which is exactly the pre-#3027 behaviour, so nothing that
// exists today changes until it starts sending one.
func (m *Manager) PauseStatusPollFor(repoID, title, id, holder string) {
	key := statusPollLeaseKey(repoID, title, id)
	m.pausedMu.Lock()
	holders := m.pausedPolls[key]
	if holders == nil {
		holders = make(map[string]time.Time)
		m.pausedPolls[key] = holders
	}
	holders[holder] = nowFunc().Add(statusPollLease)
	m.pausedMu.Unlock()
}

// ResumeStatusPollFor is ResumeStatusPoll for an identified holder; see
// PauseStatusPollFor.
func (m *Manager) ResumeStatusPollFor(repoID, title, id, holder string) {
	key := statusPollLeaseKey(repoID, title, id)
	probeKey := m.taskRunProbeKey(repoID, title, id)
	m.pausedMu.Lock()
	holders := m.pausedPolls[key]
	delete(holders, holder)
	if len(holders) == 0 {
		delete(m.pausedPolls, key)
	}
	// The backstop entry belongs to the PAUSE, not to any one holder: it is armed
	// while the session is paused and exists to bound how long that pause may hide a
	// task run's completion (#1892). Dropping it while the session is still paused
	// would disarm the backstop for a pause still in effect — the same one-slot
	// mistake this change fixes, one map over.
	//
	// Asked of the PAUSE rather than of this key, because a session can be held
	// under two namespaces at once: an ID-bearing client keys by stable id and a
	// legacy one by title, and isPollPaused treats EITHER as an active pause. Judging
	// by "this key is now empty" would disarm the backstop while the other namespace
	// still holds the session, and the next paused refresh would rearm it from
	// scratch — delaying task-run completion, and the concurrency slot it releases,
	// by another full taskRunPollBackstop.
	//
	// probeKey is the session's stable id (the same value isPollPaused is asked of
	// via instance.ID), so it always names the ID-keyed namespace — even when the
	// resuming caller is legacy (id=""). Passing the raw id instead would check only
	// the title namespace for a legacy resume and miss an ID-keyed holder still
	// pausing the session, disarming the backstop while the pause is still in
	// effect (#3028). When the caller is ID-bearing, probeKey == id, so this is
	// unchanged for that path.
	if probeKey != "" && !m.pollLeaseActiveLocked(repoID, title, probeKey, nowFunc()) {
		delete(m.taskRunProbeDue, probeKey)
	}
	m.pausedMu.Unlock()
}

// taskRunProbeKey resolves the taskRunProbeDue key (stableSessionKey — the stable
// instance ID) for a tracked session, or "" when the session is no longer tracked
// (already torn down; the sweep drops any orphaned entry). Reads m.instances under
// m.mu and is never called with pausedMu held, so the two locks stay unnested.
func (m *Manager) taskRunProbeKey(repoID, title, id string) string {
	if id != "" {
		return id
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if inst := m.instances[daemonInstanceKey(repoID, title)]; inst != nil {
		return stableSessionKey(repoID, inst)
	}
	return ""
}

// taskRunBackstopDue reports whether a PAUSED session with an in-flight task run
// is due its backstop observation, recording the next one when it is (#1892).
//
// The first paused tick only arms the timer, so an attach still gets its quiet
// window; the completion is then observed within one taskRunPollBackstop. Shares
// pausedMu with pausedPolls: same lifetime, same lock discipline, and never m.mu
// (the poll deliberately runs its probes with that released).
func (m *Manager) taskRunBackstopDue(key string) bool {
	m.pausedMu.Lock()
	defer m.pausedMu.Unlock()
	now := nowFunc()
	due, armed := m.taskRunProbeDue[key]
	if !armed || now.Before(due) {
		if !armed {
			m.taskRunProbeDue[key] = now.Add(taskRunPollBackstop)
		}
		return false
	}
	m.taskRunProbeDue[key] = now.Add(taskRunPollBackstop)
	return true
}

// sweepPausedPollState drops expired pause leases and backstop-timer entries
// whose session is no longer PAUSED (#2015): a clean detach already reclaims
// its own via ResumeStatusPoll, but a crashed TUI that never resumes and a
// session killed mid-pause leave no caller to clean up. A backstop entry is
// armed and read ONLY in refreshInstanceStatus's paused branch, so once the
// pause is gone it is dead weight; without this GC both maps grow across old
// session identities. Called once per poll from RefreshStatuses, beside the
// sibling sweepRemoteLossStates.
//
// That sibling keys garbage on "session gone", but a session stays live across a
// detach, so this keys garbage on "not currently paused" instead.
// taskRunProbeDue is keyed by stableSessionKey (the stable instance ID), while
// pausedPolls also admits a legacy title key, so the live set is bridged by
// walking m.instances. m.mu and pausedMu are taken SEPARATELY, never nested —
// the poll deliberately keeps them apart so a slow probe under one can't block
// RPCs behind the other (see pausedPolls' field doc).
func (m *Manager) sweepPausedPollState() {
	now := nowFunc()
	m.pausedMu.Lock()
	// Stable IDs make lease ownership safe under title reuse, but they also make
	// every session lifetime a distinct map key. Reclaim expired leases even when
	// their session was deleted and will never call isPollPaused again.
	for key, holders := range m.pausedPolls {
		for holder, expiry := range holders {
			if !now.Before(expiry) {
				delete(holders, holder)
			}
		}
		if len(holders) == 0 {
			delete(m.pausedPolls, key)
		}
	}
	empty := len(m.taskRunProbeDue) == 0
	m.pausedMu.Unlock()
	if empty {
		return // nothing armed: skip the instance walk in the common case
	}

	type keyPair struct {
		repoID   string
		title    string
		id       string
		probeKey string
	}
	m.mu.Lock()
	pairs := make([]keyPair, 0, len(m.instances))
	for key, inst := range m.instances {
		repoID, _ := splitDaemonInstanceKey(key)
		pairs = append(pairs, keyPair{
			repoID: repoID, title: inst.Title, id: inst.ID,
			probeKey: stableSessionKey(repoID, inst),
		})
	}
	m.mu.Unlock()

	now = nowFunc()
	m.pausedMu.Lock()
	defer m.pausedMu.Unlock()
	live := make(map[string]struct{}, len(m.pausedPolls))
	for _, p := range pairs {
		// An expired lease is treated as unpaused even before isPollPaused lazily
		// deletes it, so the entry is reclaimed the same tick the lease lapses.
		if m.pollLeaseActiveLocked(p.repoID, p.title, p.id, now) {
			live[p.probeKey] = struct{}{}
		}
	}
	for key := range m.taskRunProbeDue {
		if _, ok := live[key]; !ok {
			delete(m.taskRunProbeDue, key)
		}
	}
}

// taskRunTurnWatchEntry keys a run's chrome watcher by the evidence it may
// legitimately observe: the resolved agent (a mid-run handoff swaps the pane's
// signatures) and the task-prompt boundary (a redelivery discards primed rows
// that predate it, so an already-running turn cannot release the fresh window
// as though it were the new prompt's — #5221 review).
type taskRunTurnWatchEntry struct {
	agent    string
	boundary time.Time
	watch    *task.TurnWatch
}

// isPollPaused reports whether an instance's poll is currently paused (#1160).
// A present-but-expired lease is lazily deleted and reported unpaused, so a
// crashed TUI that never sent Resume auto-resumes within one lease — the
// crash-safety property that keeps a pause from ever permanently blinding the
// daemon.
func (m *Manager) isPollPaused(repoID, title, id string) bool {
	m.pausedMu.Lock()
	defer m.pausedMu.Unlock()
	return m.pollLeaseActiveLocked(repoID, title, id, nowFunc())
}

// pollLeaseActiveLocked checks the stable-ID lease first, then the explicit
// title fallback written only by legacy clients. Expired entries are reclaimed
// lazily. The caller holds pausedMu.
func (m *Manager) pollLeaseActiveLocked(repoID, title, id string, now time.Time) bool {
	// With no pauses outstanding — the steady state of a daemon with no TUI
	// attached — the answer is known without minting either lookup key (#6845).
	if len(m.pausedPolls) == 0 {
		return false
	}
	keys := []string{statusPollTitleKey(repoID, title)}
	if id != "" {
		keys = append([]string{statusPollIDKey(id)}, keys...)
	}
	for _, key := range keys {
		holders, ok := m.pausedPolls[key]
		if !ok {
			continue
		}
		// ANY unexpired holder keeps the pause in effect; expired ones are reclaimed
		// lazily, exactly as the single-entry version did.
		live := false
		for holder, expiry := range holders {
			if now.Before(expiry) {
				live = true
				continue
			}
			delete(holders, holder)
		}
		if live {
			return true
		}
		delete(m.pausedPolls, key)
	}
	return false
}

// observeTaskRunWhilePaused runs ONE bounded observation of an attached session
// whose task run is still in flight, so the concurrency cap learns the run ended
// even though the poll is paused (#1892). Called only from the pause branch of
// refreshInstanceStatus, at most once per taskRunPollBackstop.
//
// It can END a run and it can never conclude DEATH, and both halves are
// deliberate:
//
//   - It ends a run by resolving the idle branch exactly as the normal poll does
//     (resolveIdleLiveness → Ready, or LimitReached when the pane shows a limit
//     banner). That transition is what releases the slot.
//   - It never marks the session Lost, and never accumulates a remote-loss
//     failure. The attach is positive evidence of life — a client is streaming
//     this session's PTY, which no dead session can serve — and #1794's warning
//     applies with full force here: a pause outlasts remoteLostGracePeriod, so
//     letting a blip during an attach settle Lost would feed
//     RestoreLostSessions a session the user is typing into, and a remote Recover
//     RE-PROVISIONS, orphaning the live sandbox and its unpushed commits. A probe
//     that cannot answer therefore tells us nothing and is dropped, exactly as the
//     plain pause does.
//
// It also does not TapEnter: a user is attached and can answer their own prompt.
// Keeping this to the one question the
// cap needs is what keeps a bounded probe from quietly becoming the whole poll.
func (m *Manager) observeTaskRunWhilePaused(repoID, key string, instance *session.Instance) {
	before := instance.GetLiveness()
	beforeReset, _ := instance.LimitResetAt()
	beforeEvidence := instance.LimitResetEvidence()
	taskRunWasActive := instance.TaskRunActive()
	// Paired with the op axis, and skipped on, for the same reason as the plain poll
	// (#2997). This is a SECOND path out of refreshInstanceStatus and it returns
	// before that one's paired check, so it needs its own: the op skip up there ran
	// earlier in the tick, and a fence raised since would leave this helper reading a
	// post-fence epoch. Its observation would then look current and be APPLIED — here
	// that means settling LiveReady from the empty snapshot of a runtime being torn
	// down, which ends the task run early and leaves a failed respawn unretryable.
	op, _ := instance.InFlightOpAndEpoch()
	if op != session.OpNone {
		m.clearRemoteLoss(key)
		instance.ClearUnreachable()
		return
	}
	releaseObservationSettlement := instance.HoldAgentObservationSettlement()
	defer releaseObservationSettlement()
	// The pane capture happens inside SnapshotAgent — possibly across a remote
	// transport — so the request's start is the earliest moment the frame could
	// have been taken. Feeding it to the turn watch keeps the boundary-age
	// check from being inflated by the round trip's own latency (#5221 review).
	capturedAt := nowFunc()
	obs, _, backstopGeneration, observedOp, epoch, err := instance.SnapshotAgent()
	// Whatever happened, no loss episode (or outage flag, #5571 W1.3) survives an attach.
	m.clearRemoteLoss(key)
	instance.ClearUnreachable()
	if observedOp != session.OpNone {
		return
	}
	m.noteHandoffObservation(key, err == nil && obs.Captured, obs.Content)
	if err != nil {
		// A transport error is the same blind window a failed capture is: the
		// streak must break here too, not merely fail to extend, or the next
		// success inside the gap horizon inherits silence nobody watched
		// (#5221 review).
		instance.NotePaneCaptureFailed()
		markUnreachableIfCurrent(instance, backstopGeneration, err)
		return
	}
	// It answered: a confirmed outage ends here too, under the same generation
	// gate as the plain poll's answer (#8672).
	instance.ClearUnreachableAtObservation(backstopGeneration)
	// A probe that cannot answer is dropped whole — the doc above's own rule.
	// A local capture-pane failure returns inside SnapshotAgent as an
	// all-false observation with no error; settling it would read the pane
	// IDLE on no evidence, and with the last confirmed capture's streak still
	// live the quiet arm could release mid-outage. The streak breaks outright
	// too: the blind window could hide churn, so the next success must
	// re-anchor observed silence from its own instant (#5221 review).
	if !obs.Captured {
		instance.NotePaneCaptureFailed()
		return
	}
	// Stamped when the capture RETURNS, not when the request left — a slow
	// remote round-trip is not observed silence (#5221 review). The declared
	// cadence is the backstop probe's own floored at the sweep's: captures
	// arriving one probe period — or one slow serial pass — apart are
	// scheduled, not a hole (#5221 review). The request-start `capturedAt`
	// stays the turn-age bound below: that check needs the earliest instant
	// the frame could exist, this one needs the moment its knowledge actually
	// landed.
	instance.NotePaneCaptureObserved(nowFunc(), statusSweepExpectedInterval(taskRunPollBackstop))
	projectionChanged := instance.SetAgentModelChangeAtEpoch(obs.ModelChange, epoch)
	churnCheckpoint := false
	if obs.Updated {
		_, churnCheckpoint = instance.RecordPaneChurnCheckpointAtEpoch(nowFunc(), epoch)
	}
	if m.noteTaskRunTurnEvidence(key, instance, obs, capturedAt, epoch) {
		// The turn boundary is durable evidence: checkpoint it even when nothing
		// else this tick writes, so a restart cannot reopen a closed window.
		churnCheckpoint = true
	}
	// Pending task-send re-verifications feed on the same paused-path captures
	// (#6590) — an attached target's poll is still the daemon's.
	m.noteUnverifiedSendEvidence(key, instance, obs, capturedAt)
	// And an unproven send settling after its host reconnected (#8417).
	if m.noteUnreachableSendEvidence(key, instance, obs, capturedAt) {
		churnCheckpoint = true
	}
	if obs.Baseline || obs.Updated || obs.HasPrompt {
		// Updated/prompt proves the run remains active; a baseline cannot establish
		// that it finished. Either way, the cap has no completion to learn this tick.
		m.persistPollChangeWithIdleEvidence(repoID, instance, before, beforeReset, beforeEvidence, projectionChanged, churnCheckpoint)
		return
	}
	// Idle output. The normal poll would probe liveness here to tell a healthy idle
	// session from a vanished one; this path deliberately does not, because it must
	// never conclude death. The attach already answers that question.
	m.resolveIdleLiveness(instance, obs.Content, epoch)
	// The same runtime just answered and crossed out of Lost; its restore
	// give-up/wait verdict is stale, the same rule as the unpaused poll's
	// observedAlive block. Make the retirement durable so a restart cannot
	// reload the old outage and suppress a later genuine loss's recovery.
	if instance.GetLiveness() != session.LiveLost {
		if instance.ClearLostRestoreFailureAtObservation(backstopGeneration) {
			churnCheckpoint = true
		}
		if instance.ClearLostRestoreWaitAtObservation(backstopGeneration) {
			churnCheckpoint = true
		}
	}
	// The run-marker flip is durable on its own: a held gate releasing on a
	// Ready→Ready observation moves no liveness, and nothing else on this
	// path writes — a restart would resurrect the finished run into its held
	// concurrency slot until the fallback matured again (#5221 review).
	if taskRunWasActive && !instance.TaskRunActive() {
		churnCheckpoint = true
	}
	// A run that ended failed — its initial delivery proven undelivered (#5278)
	// — reports that on the task. Not gated on this tick's edge: the send that
	// ended the run lands between polls, and whichever tick first observes the
	// cleared marker stamps.
	if instance.ConsumeTaskRunFailed() {
		m.stampTaskRunFailed(instance)
	}
	m.persistPollChangeWithIdleEvidence(repoID, instance, before, beforeReset, beforeEvidence, projectionChanged, churnCheckpoint)
	// The run may have just ended here, on the one path that cannot act on it: the
	// attach owns this session's tmux. Park the declared lifecycle so the first
	// unpaused tick applies it, instead of losing the edge entirely (#2595).
	m.deferTaskSessionLifecycleWhilePaused(repoID, instance, taskRunWasActive)
}
