package bugreport

import "github.com/sachiniyer/agent-factory/session"

// clearConversationIDs clears every provider conversation id a recorded
// conversation holds: its own, and the thread an operator repair's stamp
// says the runtime held when the repair was made (#7122), which resumes a
// provider session just the same. Cleared, not marked, like the id itself.
func clearConversationIDs(conv *session.AgentConversationData) {
	conv.ID = ""
	conv.RepairHeldID = ""
}

func redactHandoffAccount(entry *session.AgentHandoff) {
	clearConversationIDs(&entry.From)
	if entry.FromAccount != "" {
		entry.FromAccount = redactedMarker
	}
	if entry.ToAccount != "" {
		entry.ToAccount = redactedMarker
	}
	// The ledger's carry-failure reason (#6768) is the same prose the pending
	// record's CarryFallback gets the marker for: it can name the previous
	// account ("the previous account %q is no longer registered"), and once
	// that account is unregistered the registry scrub cannot find it — so the
	// label would ship verbatim. Presence survives via Carried, the text does
	// not.
	if entry.Conversation.CarryFailure != "" {
		entry.Conversation.CarryFailure = redactedMarker
	}
	// The superseded-swap failure verdict (#8145) names the superseding
	// handoff's destination account label ("superseded by a handoff to %s
	// account %q") — the same unregistered-label leak as CarryFailure. The
	// failed verdict survives via presence; the prose does not.
	if entry.Failed != "" {
		entry.Failed = redactedMarker
	}
}

func redactAccountSwapMission(pending *session.AccountSwapData) {
	pending.ConversationID = ""
	// A carried conversation id (#4367) is the same resumable handle, and is
	// cleared the same way.
	pending.CarriedConversationID = ""
	// So is the launched-conversation proof (#7596): it names the id the
	// replacement's panes started on, which --resume takes verbatim.
	pending.LaunchedConversationID = ""
	if pending.Mission != "" {
		pending.Mission = redactedMarker
	}
	// The carry-fallback reason is af's own prose, but it can name the
	// previous account ("the previous account %q is no longer registered"), so
	// it takes the label's trade: presence survives, the text does not.
	if pending.CarryFallback != "" {
		pending.CarryFallback = redactedMarker
	}
}
