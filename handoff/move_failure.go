package handoff

import (
	"errors"

	"github.com/sachiniyer/agent-factory/config"
)

// MoveAction is what the rails record after an engine move that did not land.
type MoveAction int

const (
	MoveNone    MoveAction = iota // the move never started: record nothing
	MoveBackoff                   // the session's refused_backoff
	MoveHalt                      // the mover halt
)

// Halt reasons, printed by status and reports.
const (
	HaltMoveFailed                = "move-failed"
	HaltCarriedLaunchUnverifiable = "carried-launch-unverifiable"
)

// MoveOutcome is an error whose rails action is fixed whatever on_failure says.
type MoveOutcome interface {
	HandoffMoveAction() (action MoveAction, haltReason string)
}

// ClassifyMoveFailure is the rails action for an engine move's error: its own
// fixed action if it has one, else on_failure's, but only once the move
// started: an earlier failure records nothing.
func ClassifyMoveFailure(err error, onFailure string, started bool) (MoveAction, string) {
	var fixed MoveOutcome
	switch {
	case err == nil:
		return MoveNone, ""
	case errors.As(err, &fixed):
		return fixed.HandoffMoveAction()
	case !started:
		return MoveNone, ""
	case onFailure == config.AccountHandoffOnFailureSkip:
		return MoveBackoff, ""
	}
	return MoveHalt, HaltMoveFailed
}
