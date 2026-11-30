package session

import (
	"fmt"
	"time"
)

// CanConfirmPendingAccountSwapDelivery reports whether an operator can
// retire a pending account swap's mission on the attestation that it
// already landed — the same "it is already running" exit the agent-handoff
// path gained in #4429, and the exit an ambiguous AUTOMATIC notice needs when
// its re-verification window closed unanswered or never armed (#6767). Unlike
// the retry predicate this DOES admit startup-unknown and orphaned-fence rows:
// the daemon probes the pane before honoring the attestation, which is the
// runtime proof those rows were missing.
//
// A row recorded Lost/Dead is admitted too (#8022): the attestation there
// retires the delivery obligation only — restore owns the runtime question —
// so it needs no pane-alive proof and none is asked of it.
func (i *Instance) CanConfirmPendingAccountSwapDelivery() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	knownLive := i.liveness == LiveRunning || i.liveness == LiveReady || i.liveness == LiveLimitReached
	restorable := i.liveness == LiveLost || i.liveness == LiveDead
	return !i.userKilled && i.liveness != LiveArchived && (i.startupStateUnknown || knownLive || restorable) &&
		(i.inFlightOp == OpNone || i.inFlightOp == OpRespawning) &&
		i.pendingAccountSwap != nil &&
		i.pendingAccountSwap.ReplacementPanesStarted &&
		confirmableHandoffDelivery(i.pendingAccountSwap.MissionDeliveryStatus)
}

// ConfirmPendingAccountSwapDelivery retires the pending account swap on the
// operator's attestation that its mission already landed (#4429; any swap kind
// since #6767). It is the account-swap half of ConfirmPendingHandoffDelivery:
// the daemon has already probed the pane alive, so this method re-checks the
// durable facts and then clears the transaction and its admitted launch plan,
// lifts any orphaned replacement fence, and resolves a startup-unknown flag
// the probe just disproved — all in one critical section so no later reader
// can rebuild the wedge.
//
// The attestation also decides the row's liveness (#5023): a mission the
// replacement agent already received means the agent HAS work, including on a
// row a failed delivery left reading idle — clearing the marker there would
// publish a record indistinguishable from an ordinary settled-idle session,
// and fleet watch would emit the working → idle edge an automated driver acts
// on. The row therefore settles on LiveRunning, the same state a successfully
// delivered prompt leaves, and only the status monitor's own idle observation
// — real pane evidence — moves it back.
//
// The exception is a row already recorded Lost/Dead (#8022): there the
// attestation speaks only for the obligation, so the transaction retires and
// the recorded liveness stands — the ordinary restore path then owns the
// runtime question under the committed incoming account, never the swapped-
// away one the pending record's From names. A startup-unknown flag on such a
// row stands too: it is runtime proof the skipped probe never supplied, and
// it keeps the lost-restore loop out of a worktree a detached child may still
// be writing until a recovery's own probe resolves it.
//
// A row parked at its usage-limit wall splits on the wall's ATTRIBUTION, not
// the swap's kind (#6799). Either kind may be parked at the INCOMING
// identity's own wall — a manual swap whose replacement hit its quota before
// mission submission (ParkManualAccountSwapAtLimit), an automatic swap whose
// retry's readiness wait found the replacement's own quota
// (ParkAutomaticAccountSwapAtLimit), or a committed swap whose pre-spawn wall
// re-check found the committed identity limited before launch
// (ParkCommittedAccountSwapAtLimit, #6925) — and LiveLimitReached is still the
// honest state, it already publishes not-idle to fleet watch, and
// ResumeLimitedSessions only owns rows that still carry it — flattening it
// would strand a session whose poll is paused by an attach. The wall is the
// incoming identity's only when its attribution matches on BOTH axes — the
// account label (limit_account == pending.To) and the agent namespace
// (limit_agent == pending.AccountAgent): a cross-agent manual swap may reuse
// the outgoing label in a different provider's namespace (Claude `work` →
// Codex `work`), where the account axis alone misattributes the outgoing
// provider's wall to the incoming identity. Any OTHER parked wall is the
// OUTGOING/ambient identity's (the #6764 shape): the confirm nils the
// PendingAccountSwap pointer that AccountLimitEvidenceFromData guards
// against re-attributing that wall to the committed replacement, so the
// wall retires with the transaction — a confirmed notice already runs on
// the incoming identity's own quota.
func (i *Instance) ConfirmPendingAccountSwapDelivery(from, to string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	pending := i.pendingAccountSwap
	if pending == nil || pending.From != from || pending.To != to {
		return fmt.Errorf("account swap from %q to %q is no longer pending", from, to)
	}
	if !pending.ReplacementPanesStarted {
		return fmt.Errorf("account swap from %q to %q has no replacement panes; nothing could have been delivered", from, to)
	}
	if !confirmableHandoffDelivery(pending.MissionDeliveryStatus) {
		return fmt.Errorf("account swap from %q to %q has no ambiguous delivery to confirm (status %q); retry-limit owns the resend", from, to, pending.MissionDeliveryStatus)
	}
	if i.userKilled {
		return fmt.Errorf("session %q has a pending kill", i.Title)
	}
	if i.liveness == LiveArchived {
		return fmt.Errorf("session %q is archived; restore owns this row", i.Title)
	}
	if i.inFlightOp != OpNone && i.inFlightOp != OpRespawning {
		return fmt.Errorf("session %q is busy (%v)", i.Title, i.inFlightOp)
	}
	lv, op, resetAt := i.lifecycleStateLocked()
	if i.liveness != LiveLost && i.liveness != LiveDead {
		// The daemon probed the pane alive before honoring this attestation —
		// the runtime proof that discharges a startup-unknown flag. A
		// recorded-dead row was attested WITHOUT that probe (#8022): the
		// attestation retires only the delivery obligation, so a blind-teardown
		// marker (ErrAccountSwapAgentTeardownBlind's suppress-retries record)
		// stays until a recovery's own probe proves the binding — clearing it
		// here would let the lost-restore loop respawn into a worktree a
		// detached child may still be writing.
		i.resolveStartupStateLocked()
	}
	if i.inFlightOp == OpRespawning {
		// The daemon holds the op lock while calling, so a respawn fence still
		// up here is orphaned bookkeeping — a crashed/abandoned resume — not a
		// live operation. ClearOp preserves liveness and releases the row.
		if err := i.transitionLocked(ClearOp()); err != nil {
			return err
		}
	}
	// Retire the launch plan with the transaction, as ClearPendingAccountSwap
	// does: tabSpawnBlockedLocked refuses on either, so leaving the plan behind
	// would keep new tabs refused until the daemon restarted.
	i.stampHandoffConversationLocked()
	i.pendingAccountSwap = nil
	i.pendingAccountSwapUnwritten = false
	i.accountSwapLaunch = nil
	// The confirmed mission is work the incoming agent already has (#5023):
	// publish working — the same liveness a delivered prompt produces — and
	// leave the settle back to Ready to the monitor's own pane evidence. A
	// limit-blocked row splits on the wall's attribution alone (doc comment
	// above): either kind parked at the incoming identity's own wall keeps
	// it, while a wall recorded against any other identity retires with the
	// transaction it justified.
	if !pending.Manual {
		i.taskRunIdleEdgeHeld = false
		i.taskRunTurnGateHeld = false
	}
	switch {
	case i.liveness == LiveLost || i.liveness == LiveDead:
		// The runtime is already recorded gone: the attestation retires only
		// the obligation — restore owns the runtime question — so the recorded
		// liveness stands rather than publishing Running for a pane nothing
		// proved alive (#8022).
	case i.liveness == LiveLimitReached:
		if !i.pendingSwapIncomingWallLocked(pending) {
			i.assignLivenessLocked(LiveRunning)
			i.limitResetAt = time.Time{}
			i.limitAgent = ""
			i.limitAccount = ""
			i.lastLimitWall.retired = true
			i.lastLimitWall.retiredKnown = true
			i.limitWallUnpersisted = true
		}
	default:
		_ = i.transitionLocked(ObserveLiveness(LiveRunning))
	}
	i.touchLocked()
	i.noteStateChangeLocked(lv, op, resetAt)
	return nil
}
