package session

// InertRowPrefix leads every sentence that says why a managed row cannot be
// opened. The web rail's hover title (web/src/ui.ts inertRowReason) and the
// TUI's row detail and Enter refusal all spell it this way (#4394, #8449).
const InertRowPrefix = "cannot be opened"

// InertCause names why a managed row cannot be opened, or "" when it can be,
// when nothing could tear it down, or when the cause is one the row already
// reports elsewhere. It mirrors the web's inertRowReason: a row with no
// lifecycle verb that can still be killed is managed but inert, and the
// projection says which durable cause withheld the verb.
//
// The kill tombstone ("kill pending") is included for completeness, though
// the TUI's own kill-pending detail and guard already say more than this.
// The web's bare "cannot be opened" (no named cause, e.g. a row that is only
// unreachable or pruned) is "" here: the TUI's outage detail already explains
// an unreachable row, and its existing guards answer Enter on the rest.
func (i *Instance) InertCause() string {
	if i == nil || i.LifecycleAction() != LifecycleActionNone || !i.CanKill() {
		return ""
	}
	switch {
	case i.UserKilled():
		return "kill pending"
	case i.StartupStateUnknown():
		return "startup could not be confirmed"
	}
	if _, _, pending := i.PendingAccountSwap(); pending {
		return "account swap in progress"
	}
	return ""
}

// InertReason is InertCause as the sentence every surface renders:
// "cannot be opened · startup could not be confirmed". "" when InertCause is.
func (i *Instance) InertReason() string {
	cause := i.InertCause()
	if cause == "" {
		return ""
	}
	return InertRowPrefix + " · " + cause
}
