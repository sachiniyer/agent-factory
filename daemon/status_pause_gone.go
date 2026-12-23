package daemon

import (
	"github.com/sachiniyer/agent-factory/session"
)

// notePausedRuntimeGone is the attach-pause counterpart of
// notePendingSwapRuntimeGone (#8023): while a client holds the status-poll
// pause (#1160), refreshInstanceStatus skips the whole SnapshotAgent probe —
// and used to skip liveness along with it, so a runtime that died under an
// attached client stayed invisible: the row kept projecting live with a dead
// runtime_pid, the pane rendered stale scrollback as live, and keystrokes
// were swallowed until detach (#8024).
//
// What the pause protects is unchanged. It exists to keep the poll's
// capture-pane traffic out of the attached client's way on the shared tmux
// server (detach round-trips, input responsiveness) — not to blind the
// daemon. Nor is the attach itself evidence of life here: the stream's data
// plane is the clientless broker, whose read loop parks on a FIFO the dead
// pane can no longer feed, so an attached client keeps receiving a live WS
// stream long after the pane behind it is gone.
//
// This observation is compatible with that protection because it sends NO
// capture-pane traffic: locally Alive() is a bare `has-session`, remotely the
// sandbox's own liveness endpoint — both strictly cheaper than the skipped
// snapshot, and neither touches the pane the client is driving.
//
// Only a CONCLUSIVE absence answer — the tmux session positively gone, or the
// sandbox's own not-provisioned/agent-gone answer — is recorded, as
// ObserveLiveness(LiveLost) fenced to the epoch read before the probe: an
// answered-alive or unanswered probe keeps today's behaviour exactly, and an
// in-flight op or unstarted row keeps its own writer. The record then opens
// the ordinary doors: persistPollChange makes the loss durable and publishes
// the session update (the pane's bind predicate, liveSessionName, refuses
// Lost rows, so the attached pane leaves its live projection for the
// preview's "no longer running" surface), and RestoreLostSessions owns the
// respawn later in the same tick — the same recovery a detach would have
// triggered, only sooner.
//
// Returns true when the row is recorded-gone after this call, so the caller
// returns early: a provably dead runtime owns neither the task-run backstop
// observation nor the plain paused skip.
func (m *Manager) notePausedRuntimeGone(repoID, key string, instance *session.Instance) bool {
	op, epoch := instance.InFlightOpAndEpoch()
	if op != session.OpNone || !instance.Started() {
		return false
	}
	as, generation := instance.AgentServerAtObservation()
	probe := probeLiveness(instance, as)
	if probe == probeAlive || probe == probeAnsweredDead {
		// An answer from the host ends a confirmed outage while a client is
		// attached, as it does on the plain poll (#8672).
		instance.ClearUnreachableAtObservation(generation)
	}
	switch probe {
	case probeAbsent, probeAnsweredDead:
	default:
		return false
	}
	before := instance.GetLiveness()
	if before == session.LiveLost || before == session.LiveDead {
		return true // already converged — nothing left to record
	}
	beforeReset, _ := instance.LimitResetAt()
	beforeEvidence := instance.LimitResetEvidence()
	if err := instance.Transition(session.ObserveLiveness(session.LiveLost).AtEpoch(epoch)); err != nil {
		return false
	}
	m.warn().Printf("session %q's runtime is provably gone while a client holds the status-poll pause — marking it lost so the attach stops projecting it live (#8024)", instance.Title)
	m.persistPollChange(repoID, instance, before, beforeReset, beforeEvidence, false)
	return true
}
