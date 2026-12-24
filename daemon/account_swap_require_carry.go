package daemon

import (
	"errors"
	"fmt"

	"github.com/sachiniyer/agent-factory/session"
)

// carryRevertedError is a require_carry swap that could not carry its
// conversation after the outgoing runtime stopped and was handed back to its
// own account and conversation instead of starting fresh (#6776). The resume
// relaunches that conversation on the old account and re-parks the session at
// its wall, then reports this error: the move did not happen.
type carryRevertedError struct{ err error }

func (e *carryRevertedError) Error() string {
	return "the conversation could not be carried, so the session went back to its own account and conversation: " + e.err.Error()
}

func (e *carryRevertedError) Unwrap() error { return e.err }

// restoreOriginBeforeCheckpoint handles the pre-checkpoint copy
// (CarryAccountSwapConversation) under require_carry: the runtime is stopped
// and no identity is selected yet, so dropping the target's launch plan is all
// it takes to leave the session on its own account and conversation.
func restoreOriginBeforeCheckpoint(instance *session.Instance, swap *autoAccountSwap, err error) error {
	var required *session.CarryRequiredError
	if !errors.As(err, &required) {
		return err
	}
	if rerr := instance.RestoreAccountSelectionUnderResumeFence(swap.previousAccount, swap.previousAccountAgent,
		swap.previousAuto, instance.AgentConversation(), nil); rerr != nil {
		return errors.Join(err, rerr)
	}
	return &carryRevertedError{err: err}
}

// revertRequiredCarry handles a committed swap's refusal to start fresh under
// require_carry — a carried launch that died, or a copy that can no longer
// land at the respawn: it returns the session to the origin its pending record
// names and makes that durable before anything is launched. It reports false
// for any other error, or a swap that did not record require_carry; the
// caller then handles cause as before. A revert that cannot be applied is
// returned joined with cause.
func (m *Manager) revertRequiredCarry(repoID, key string, instance *session.Instance, cause error) (bool, error) {
	var required *session.CarryRequiredError
	if !errors.As(cause, &required) {
		return false, nil
	}
	reverted, err := instance.RevertRequiredCarry()
	if err != nil {
		return false, errors.Join(cause, err)
	}
	if !reverted {
		return false, nil
	}
	m.warn().Printf("account swap for %q requires carry and cannot carry its conversation (%v); returning it to its own account and conversation", instance.Title, cause)
	if err := m.persistSettlement(repoID, key, instance); err != nil {
		return true, fmt.Errorf("account swap for %q went back to its own account but could not record that, so nothing was relaunched: %w", instance.Title, err)
	}
	return true, nil
}

// resumeGrownCarry keeps a require_carry swap whose carried launch did work on
// the new account (*session.CarriedConversationGrewError): going back would
// lose those turns, so it resumes them there by exact id. Each such resume is
// charged durably against the committed swap's recovery budget (#8498) before
// anything launches, so a conversation that cannot start does not loop: at the
// budget the swap fails terminally, keeping the new account and its turns,
// with a message that says how to resume them.
func (m *Manager) resumeGrownCarry(repoID, key, title string, instance *session.Instance, swap *autoAccountSwap, grew error) error {
	failures, ok := instance.NoteCommittedAccountSwapRecoveryFailure(swap.from, swap.to)
	if !ok {
		return grew
	}
	if failures >= committedSwapRecoveryBudget {
		err := fmt.Errorf("account swap for %q: %w, but its runtime keeps stopping", title, grew)
		m.failCommittedAccountSwap(repoID, key, instance, title, swap, failures, &err)
		return err
	}
	if err := m.persistSettlement(repoID, key, instance); err != nil {
		return fmt.Errorf("account swap for %q could not record its resume attempt, so nothing was relaunched: %w", title, err)
	}
	return instance.ValidateAccountSwap(swap.to)
}
