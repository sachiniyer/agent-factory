package daemon

import (
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/session"
)

// The rails writers for engine moves (#6776 phase 3, R6/R16). An engine move
// is counted before its teardown, so a crash over-counts rather than
// under-counts, and a move that did not land is recorded by
// handoff.ClassifyMoveFailure. Nothing starts an engine move until the tick
// acts on one, so in shadow mode these never run.

// handoffAdmissionError is admitHandoffSwap's refusal. refused marks the
// refusals of every candidate, which back the session off; any other
// refusal means the move never started and records nothing.
type handoffAdmissionError struct {
	err     error
	refused bool
}

func (e *handoffAdmissionError) Error() string { return e.err.Error() }

func (e *handoffAdmissionError) Unwrap() error { return e.err }

// HandoffMoveAction: every candidate refused backs off; anything else waits
// for the next tick.
func (e *handoffAdmissionError) HandoffMoveAction() (handoff.MoveAction, string) {
	if e.refused {
		return handoff.MoveBackoff, ""
	}
	return handoff.MoveNone, ""
}

// HandoffMoveAction: a move that went back to its own account and
// conversation backs off, so the next tick does not repeat it at once (#8714).
func (e *carryRevertedError) HandoffMoveAction() (handoff.MoveAction, string) {
	return handoff.MoveBackoff, ""
}

// handoffMoveResume reports whether a resume carries an engine move: one the
// engine admitted, or the recovery of a committed swap that recorded
// require_carry, which only engine admission sets.
func handoffMoveResume(instance *session.Instance, swap *autoAccountSwap) bool {
	if swap == nil {
		return false
	}
	if swap.engine {
		return true
	}
	pending := instance.ToInstanceData().PendingAccountSwap
	return pending != nil && pending.RequireCarry != nil
}

// countHandoffMove counts an admitted engine move before anything is torn
// down (R6: a crash over-counts, never under) and marks it counted; other
// swaps pass. A count that cannot be written refuses the move, as a move
// that never started: an uncounted move would slip past the switch-loop
// rail.
func (m *Manager) countHandoffMove(repoID string, instance *session.Instance, swap *autoAccountSwap) error {
	if !swap.engine {
		return nil
	}
	store, err := handoff.DefaultRailsStore()
	if err == nil {
		err = store.RecordMove(stableSessionKey(repoID, instance), swap.agent, swap.to, nowFunc())
	}
	if err != nil {
		return &handoffAdmissionError{err: fmt.Errorf("record the automatic move of %q before teardown: %w", instance.Title, err)}
	}
	swap.counted = true
	return nil
}

// recordHandoffMoveOutcome writes the rails action for an engine move that
// did not land: the session's refusal backoff, or the mover halt, under the
// session's own project policy. started says this resume counted the move;
// a committed swap's recovery keeps its own retry budget (#8498), so it
// records only the outcomes that fix their action. A write that fails is
// logged: the move is already over, and the halt's absence is visible on
// status.
func (m *Manager) recordHandoffMoveOutcome(repoID string, instance *session.Instance, moveErr error, started bool) {
	root := instance.GetRepoPath()
	if root == "" {
		root = instance.Path
	}
	policy := config.AccountHandoffConfig{}
	if cfg, err := config.ResolveConfigForIdentityDecisionFromGlobal(root, m.Config()); err == nil && cfg != nil {
		policy = cfg.AccountHandoff
	}
	action, reason := handoff.ClassifyMoveFailure(moveErr, policy.OnFailure, started)
	var err error
	switch action {
	case handoff.MoveBackoff:
		backoff, perr := time.ParseDuration(policy.RefusedBackoff)
		if perr != nil || backoff <= 0 {
			backoff = 2 * time.Hour // the documented default
		}
		var store *handoff.RailsStore
		if store, err = handoff.DefaultRailsStore(); err == nil {
			err = store.SetRefusedUntil(stableSessionKey(repoID, instance), nowFunc().Add(backoff))
		}
	case handoff.MoveHalt:
		var store *handoff.Store
		if store, err = handoff.DefaultStore(); err == nil {
			err = store.RecordHalt(reason, nowFunc())
		}
	}
	if err != nil {
		m.warn().Printf("account-handoff: record the failed move of %q: %v", instance.Title, err)
	}
}
