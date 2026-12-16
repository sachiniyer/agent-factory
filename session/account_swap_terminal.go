package session

// NoteCommittedAccountSwapRecoveryFailure charges one failed retry to the
// committed swap from→to (#8498): a retry that started from a recorded death
// and left the runtime still gone. It returns the transaction's running count,
// and false when no such swap is pending — a retry that raced a retirement or a
// newer swap must not charge a record it never ran. The count rides the pending
// record, so it is durable with the next persist and retires with the swap.
func (i *Instance) NoteCommittedAccountSwapRecoveryFailure(from, to string) (int, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	pending := i.pendingAccountSwap
	if pending == nil || pending.From != from || pending.To != to {
		return 0, false
	}
	pending.RecoveryFailures++
	i.touchLocked()
	return pending.RecoveryFailures, true
}

// FailCommittedAccountSwap retires the committed swap from→to WITHOUT its
// notice or mission having been delivered (#8498): its replacement kept dying,
// so the transaction can no longer finish and must stop owning the row. The
// account selection the checkpoint committed stands — the session keeps the
// incoming identity, and an ordinary restore runs it there — while the launch
// plan retires with the record so tab spawns are not refused on a plan nothing
// will launch. A task-run edge held for the delivery is released: that
// delivery is never coming, and the Lost row's ordinary recovery owns the run
// from here, exactly as it would for any other lost runtime.
//
// A manual swap's ledger entry is marked failed with reason before the record
// goes, as supersedePendingAccountSwapLocked does for an abandoned swap: once
// a later restore clears the row's failure, the handoff history must still say
// this mission was never delivered rather than read as a completed handoff.
// The swap's entry is the trailing one — the pending fence refuses every other
// handoff while the record stands — and the ToAccount guard confirms it.
//
// It returns false when no such swap is pending, so a stale caller can never
// erase a later transaction. The caller records the visible reason on the row
// and persists.
func (i *Instance) FailCommittedAccountSwap(from, to, reason string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	pending := i.pendingAccountSwap
	if pending == nil || pending.From != from || pending.To != to {
		return false
	}
	if pending.Manual && len(i.Tabs) > 0 {
		if h := i.Tabs[0].Handoffs; len(h) > 0 && h[len(h)-1].ToAccount == pending.To {
			entry := &h[len(h)-1]
			entry.Conversation = HandoffConversation{
				Carried:          pending.CarriedConversationID != "",
				CarryFailure:     pending.CarryFallback,
				ResumeUnverified: pending.ResumeUnverifiedReason,
			}
			entry.Failed = reason
		}
	}
	i.pendingAccountSwap = nil
	i.pendingAccountSwapUnwritten = false
	i.accountSwapLaunch = nil
	i.taskRunIdleEdgeHeld = false
	i.taskRunTurnGateHeld = false
	i.touchLocked()
	return true
}
