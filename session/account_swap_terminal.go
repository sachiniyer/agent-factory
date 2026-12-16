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
// It returns false when no such swap is pending, so a stale caller can never
// erase a later transaction. The caller records the visible reason and
// persists.
func (i *Instance) FailCommittedAccountSwap(from, to string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	pending := i.pendingAccountSwap
	if pending == nil || pending.From != from || pending.To != to {
		return false
	}
	i.pendingAccountSwap = nil
	i.pendingAccountSwapUnwritten = false
	i.accountSwapLaunch = nil
	i.taskRunIdleEdgeHeld = false
	i.taskRunTurnGateHeld = false
	i.touchLocked()
	return true
}
