package session

import "time"

// AttentionOriginSwapUndelivered marks the request the daemon raises when a
// committed account swap has not delivered its continue message in time
// (#8999). It is owned like the held-dialog notice: the daemon clears it when
// the swap ends, and never clears a request without this marker.
const AttentionOriginSwapUndelivered = "swap-undelivered"

// UndeliveredAccountSwap is what the daemon's undelivered-handoff notice reads
// off a committed account swap (#8999).
type UndeliveredAccountSwap struct {
	From, To     string
	AccountAgent string
	StartedAt    time.Time
	// NoticeRaised says the one notice for this swap was already raised.
	NoticeRaised bool
}

// PendingUndeliveredAccountSwap reports a committed account swap whose
// replacement started and whose message has not been confirmed delivered.
// ok is false when there is none. A record older than ReplacementStartedAt
// gets its clock stamped at now, the first time it is read here.
func (i *Instance) PendingUndeliveredAccountSwap(now time.Time) (UndeliveredAccountSwap, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	pending := i.pendingAccountSwap
	if pending == nil || !pending.ReplacementPanesStarted || pending.MissionDeliveryStatus == PromptDelivered {
		return UndeliveredAccountSwap{}, false
	}
	if pending.ReplacementStartedAt.IsZero() {
		pending.ReplacementStartedAt = now.UTC()
		i.touchLocked()
	}
	return UndeliveredAccountSwap{
		From: pending.From, To: pending.To, AccountAgent: pending.AccountAgent,
		StartedAt: pending.ReplacementStartedAt, NoticeRaised: pending.UndeliveredNoticeRaised,
	}, true
}

// SetAccountSwapUndeliveredNoticeRaised records (or, for a caller whose persist
// failed, takes back) that the notice was raised for the swap from → to. It
// reports false when that swap is no longer the pending one.
func (i *Instance) SetAccountSwapUndeliveredNoticeRaised(from, to string, raised bool) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	pending := i.pendingAccountSwap
	if pending == nil || pending.From != from || pending.To != to {
		return false
	}
	if pending.UndeliveredNoticeRaised != raised {
		pending.UndeliveredNoticeRaised = raised
		i.touchLocked()
	}
	return true
}
