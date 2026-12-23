package session

import "github.com/sachiniyer/agent-factory/handoff"

// CarriedLaunchUnverifiableError: a require_carry swap's carried launch lost
// its runtime and af cannot tell whether it did work, so it launched nothing.
// Only a person can settle where the turns are, so it halts the mover.
type CarriedLaunchUnverifiableError struct{ msg string }

func (e *CarriedLaunchUnverifiableError) Error() string { return e.msg }

func (e *CarriedLaunchUnverifiableError) HandoffMoveAction() (handoff.MoveAction, string) {
	return handoff.MoveHalt, handoff.HaltCarriedLaunchUnverifiable
}
