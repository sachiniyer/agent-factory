package handoff

import (
	"errors"

	"github.com/sachiniyer/agent-factory/config"
)

// MoveAction is what the rails record after an engine move that did not land
// (#6776 phase 3, R6/R16).
type MoveAction int

const (
	// MoveNone: nothing is recorded — the move never started (another move
	// in flight, a VS Code tab, a session no longer at its wall), so the next
	// tick may simply try again.
	MoveNone MoveAction = iota
	// MoveBackoff: the session's refusal backoff (refused_backoff), so the
	// next tick does not retry the same move at once.
	MoveBackoff
	// MoveHalt: the mover halt, which stops every engine move until an
	// operator clears it.
	MoveHalt
)

// Halt reasons are codes, never prose: status and reports print them.
const (
	// HaltMoveFailed: a move failed under on_failure = "halt".
	HaltMoveFailed = "move-failed"
	// HaltCarriedLaunchUnverifiable: a carried launch lost its runtime and af
	// cannot tell whether it did work on the new account, so it launched
	// nothing in either direction (#8714).
	HaltCarriedLaunchUnverifiable = "carried-launch-unverifiable"
)

// MoveOutcome is an error whose rails action is fixed whatever on_failure
// says.
type MoveOutcome interface {
	HandoffMoveAction() (action MoveAction, haltReason string)
}

// ClassifyMoveFailure is the rails action for an engine move's error: the
// error's own action when it fixes one (MoveOutcome, found through
// wrapping), else on_failure's — backoff under "skip", the halt otherwise,
// "halt" being the default. on_failure applies only once the move started
// (it was counted): an earlier failure, such as a session no longer at its
// wall, records nothing.
func ClassifyMoveFailure(err error, onFailure string, started bool) (MoveAction, string) {
	if err == nil {
		return MoveNone, ""
	}
	var fixed MoveOutcome
	if errors.As(err, &fixed) {
		return fixed.HandoffMoveAction()
	}
	if !started {
		return MoveNone, ""
	}
	if onFailure == config.AccountHandoffOnFailureSkip {
		return MoveBackoff, ""
	}
	return MoveHalt, HaltMoveFailed
}
