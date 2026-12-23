package daemon

import (
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/session"
)

// handoffRefusedError: admission refused every candidate; the session backs off.
type handoffRefusedError struct{ err error }

func (e *handoffRefusedError) Error() string { return e.err.Error() }

func (e *handoffRefusedError) Unwrap() error { return e.err }

func (e *handoffRefusedError) HandoffMoveAction() (handoff.MoveAction, string) {
	return handoff.MoveBackoff, ""
}

// A move that went back to its own account backs off, so the next tick does
// not repeat it at once.
func (e *carryRevertedError) HandoffMoveAction() (handoff.MoveAction, string) {
	return handoff.MoveBackoff, ""
}

// handoffMoveResume: an engine move, or the recovery of a swap that recorded
// require_carry (only engine admission sets it).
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

// countHandoffMove records an admitted engine move before anything is torn
// down, so a crash over-counts; the count stays even if the move is refused
// later. A count that cannot be written refuses the move (uncounted, so the
// rails record nothing for it).
func (m *Manager) countHandoffMove(repoID string, instance *session.Instance, swap *autoAccountSwap) error {
	if !swap.engine {
		return nil
	}
	store, err := handoff.DefaultRailsStore()
	if err == nil {
		err = store.RecordMove(stableSessionKey(repoID, instance), swap.agent, swap.to, nowFunc())
	}
	if err != nil {
		return fmt.Errorf("record the automatic move of %q: %w", instance.Title, err)
	}
	swap.counted = true
	return nil
}

// handoffPolicy is the session's account_handoff policy, or the default when
// its project's config cannot resolve.
func (m *Manager) handoffPolicy(instance *session.Instance) config.AccountHandoffConfig {
	root := instance.GetRepoPath()
	if root == "" {
		root = instance.Path
	}
	if cfg, err := config.ResolveConfigForIdentityDecisionFromGlobal(root, m.Config()); err == nil && cfg != nil {
		return cfg.AccountHandoff
	}
	return config.DefaultConfig().AccountHandoff
}

// recordHandoffMoveOutcome writes the backoff or halt for an engine move that
// did not land, under the session's own policy. started: this resume counted
// the move (a recovery keeps its own retry budget, #8498).
func (m *Manager) recordHandoffMoveOutcome(repoID string, instance *session.Instance, moveErr error, started bool) {
	policy := m.handoffPolicy(instance)
	action, reason := handoff.ClassifyMoveFailure(moveErr, policy.OnFailure, started)
	var err error
	switch action {
	case handoff.MoveBackoff:
		backoff, perr := time.ParseDuration(policy.RefusedBackoff)
		if perr != nil || backoff <= 0 {
			break // "" or non-positive: the documented disabled backoff
		}
		var store *handoff.RailsStore
		if store, err = handoff.DefaultRailsStore(); err == nil {
			err = store.SetRefusedUntil(stableSessionKey(repoID, instance), nowFunc().Add(backoff))
		}
	case handoff.MoveHalt:
		var store *handoff.Store
		if store, err = handoff.DefaultStore(); err == nil {
			err = store.RecordHalt(reason, stableSessionKey(repoID, instance), instance.Title, nowFunc())
		}
		m.warn().Printf("account-handoff: %q's move failed (%v); the mover is halted (%s) · settle %q, then clear with af accounts handoff reset halt", instance.Title, moveErr, reason, instance.Title)
	}
	if err != nil {
		m.warn().Printf("account-handoff: record the failed move of %q: %v", instance.Title, err)
	}
}
