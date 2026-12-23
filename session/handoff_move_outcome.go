package session

import "github.com/sachiniyer/agent-factory/handoff"

// CarriedLaunchUnverifiableError is a require_carry swap whose carried launch
// lost its runtime while af cannot tell whether it did work on the new
// account (requiredCarryAbandonVerdict): af launches nothing in either
// direction. It halts the mover whatever on_failure says, because only a
// person can settle where the session's turns are (#6776 phase 3).
type CarriedLaunchUnverifiableError struct{ msg string }

func (e *CarriedLaunchUnverifiableError) Error() string { return e.msg }

// HandoffMoveAction fixes the rails action: the mover halt.
func (e *CarriedLaunchUnverifiableError) HandoffMoveAction() (handoff.MoveAction, string) {
	return handoff.MoveHalt, handoff.HaltCarriedLaunchUnverifiable
}
