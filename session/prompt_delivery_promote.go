package session

import "time"

// PromoteRecordedPromptDelivered upgrades the recorded verdict of exactly the
// send stamped attemptedAt from an unproven status — sent-unverified, or
// could-not-confirm — to delivered, once the caller holds positive evidence
// bound to that send: the agent's own turn began after it (#4429, #8318).
//
// The compare-and-set is the safety property. A newer send, a runtime
// replacement that cleared the evidence, or a verdict that is already settled
// (delivered, or a proven not-delivered) all leave the record untouched, so a
// promotion can only ever describe the send whose turn was observed. It reports
// whether the record changed.
func (i *Instance) PromoteRecordedPromptDelivered(attemptedAt time.Time) bool {
	if attemptedAt.IsZero() {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.lastPromptAttemptAt.Equal(attemptedAt) {
		return false
	}
	if i.lastPromptDeliveryStatus != PromptSentUnverified && i.lastPromptDeliveryStatus != PromptCouldNotConfirm {
		return false
	}
	i.lastPromptDeliveryStatus = PromptDelivered
	i.lastPromptDeliveryNote = ""
	i.touchLocked()
	return true
}

// SettleRecordedPromptNotDelivered is the negative twin of
// PromoteRecordedPromptDelivered (#8417): it settles the recorded unproven
// verdict of exactly the send stamped attemptedAt as not-delivered, with note
// telling the caller what to do about it. The caller must hold evidence bound to
// that send that its turn never began; the same compare-and-set applies, so a
// newer send, a replaced runtime or an already settled verdict are left alone.
//
// Only the session's delivery record moves. A task run's own prompt boundary is
// not touched: the send that bound it was not proven undelivered when it was
// made, and the run's gate keeps its own evidence. It reports whether the
// record changed.
func (i *Instance) SettleRecordedPromptNotDelivered(attemptedAt time.Time, note string) bool {
	if attemptedAt.IsZero() {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.lastPromptAttemptAt.Equal(attemptedAt) {
		return false
	}
	if i.lastPromptDeliveryStatus != PromptSentUnverified && i.lastPromptDeliveryStatus != PromptCouldNotConfirm {
		return false
	}
	i.lastPromptDeliveryStatus = PromptNotDelivered
	i.lastPromptDeliveryNote = note
	i.touchLocked()
	return true
}

// NoteRecordedPromptUnproven attaches note to the still-unproven verdict of
// exactly the send stamped attemptedAt, leaving the verdict itself alone
// (#8417): the daemon looked again and found nothing bound to the send either
// way, and says so rather than letting silence read as an answer. The same
// compare-and-set as the settlements above; it reports whether the record
// changed.
func (i *Instance) NoteRecordedPromptUnproven(attemptedAt time.Time, note string) bool {
	if attemptedAt.IsZero() {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.lastPromptAttemptAt.Equal(attemptedAt) || i.lastPromptDeliveryNote == note {
		return false
	}
	if i.lastPromptDeliveryStatus != PromptSentUnverified && i.lastPromptDeliveryStatus != PromptCouldNotConfirm {
		return false
	}
	i.lastPromptDeliveryNote = note
	i.touchLocked()
	return true
}

// LastPromptDeliveryNote returns the note a settled verdict carries, if any.
func (i *Instance) LastPromptDeliveryNote() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.lastPromptDeliveryNote
}
