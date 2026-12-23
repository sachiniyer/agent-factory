package move

import "strings"

// Phase is how far a move has got, as recorded on the session row before the
// effect it guards (#8656). It is the whole of what a daemon restart needs to
// finish or undo a move: Recover maps it to the one action that cannot leave
// two live agents.
//
// What the row looks like on disk during each phase is chosen for an older af
// that predates the record and drops it on load:
//
//   - PhaseStopping and PhaseProvisioning store the row in the SOURCE's shape.
//     No destination agent exists yet, so an older af can at most relaunch the
//     source agent — the only one. A sandbox provisioned in PhaseProvisioning is
//     left behind for the operator to remove (its delete_cmd name is logged).
//   - PhaseStarting and PhaseCommitted store the row in the DESTINATION's
//     shape, written before the destination agent is started. An older af then
//     knows only the destination, whose agent is the only one: the source agent
//     was confirmed stopped before PhaseProvisioning, and an older af holds no
//     handle that could relaunch it. The source workspace stays on disk.
//
// Either way an older af knows exactly one runtime, so it cannot start a
// second agent, and the source workspace is never deleted.
type Phase string

const (
	// PhaseNone: no move in progress (the record is cleared).
	PhaseNone Phase = ""
	// PhaseStopping: the source agent is being stopped and snapshotted. No
	// destination exists.
	PhaseStopping Phase = "stopping"
	// PhaseProvisioning: a destination may exist, identified by the cleanup
	// identity recorded with this phase before anything is made (none recorded:
	// nothing was made); its agent has not been started.
	PhaseProvisioning Phase = "provisioning"
	// PhaseStarting: the destination is verified and its agent may be running;
	// the move has not committed.
	PhaseStarting Phase = "starting"
	// PhaseCommitted: the session belongs to the destination. Only the source's
	// release is owed.
	PhaseCommitted Phase = "committed"
)

// A move back from a sandbox to local (#8656) records the same four steps under
// names of its own. v1.0.388 and older know only the names above, so they hold
// a move-back record rather than act on it as a move to a sandbox — whose
// recovery would neither stop the local agent nor keep the sandbox's cleanup
// identity.
const backPrefix = "back-"

// Back is p's name in a move back to local.
func (p Phase) Back() Phase {
	if p == PhaseNone || strings.HasPrefix(string(p), backPrefix) {
		return p
	}
	return backPrefix + p
}

// Base is p's step, whichever direction recorded it.
func (p Phase) Base() Phase { return Phase(strings.TrimPrefix(string(p), backPrefix)) }

// Action is what a restarted daemon does with a recorded phase.
type Action string

const (
	// ActionNone: nothing is owed.
	ActionNone Action = "none"
	// ActionResumeSource: no destination exists; relaunch the source agent.
	ActionResumeSource Action = "resume-source"
	// ActionReapThenResume: reap the destination by its recorded identity and,
	// only once that is confirmed, relaunch the source agent. A reap that fails
	// leaves the record in place and both agents stopped, to be retried.
	ActionReapThenResume Action = "reap-then-resume"
	// ActionRelease: the move committed; release the source workspace and clear
	// the record.
	ActionRelease Action = "release"
	// ActionHold: a phase this af does not know (written by a newer af). Touch
	// nothing; the row is reported as needing an af upgrade.
	ActionHold Action = "hold"
)

// Recover returns the action a daemon restart takes for a recorded phase.
func Recover(p Phase) Action {
	if b := p.Base(); b != p && b != PhaseNone && b.Back() == p {
		p = b
	}
	switch p {
	case PhaseNone:
		return ActionNone
	case PhaseStopping:
		return ActionResumeSource
	case PhaseProvisioning, PhaseStarting:
		return ActionReapThenResume
	case PhaseCommitted:
		return ActionRelease
	default:
		return ActionHold
	}
}
