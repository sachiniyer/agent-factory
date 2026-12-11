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
	i.touchLocked()
	return true
}
