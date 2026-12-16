package tree

import "github.com/sachiniyer/agent-factory/session"

// RailState is the bucket a rail row reads as, the key the rail's status
// filter partitions by (#8449 TP-2). It is the TUI's port of the web's
// OperatorKind (web/src/status.ts operatorKind): the string values are the
// web's vocabulary verbatim, so parity/rail_state_test.go can compare the two
// lists rather than a translation of them.
type RailState string

const (
	RailStateAttention    RailState = "attention"
	RailStateIdle         RailState = "needs-you"
	RailStateWorking      RailState = "working"
	RailStateWaitingLimit RailState = "waiting-limit"
	RailStateBroken       RailState = "broken"
	RailStateArchived     RailState = "archived"
)

// RailStates is the filter's display order: the live states you act on first,
// then the degraded ones, then the archive — the web's FILTER_KINDS order
// (web/src/filter.ts), pinned by parity/rail_state_test.go.
func RailStates() []RailState {
	return []RailState{
		RailStateAttention,
		RailStateIdle,
		RailStateWorking,
		RailStateWaitingLimit,
		RailStateBroken,
		RailStateArchived,
	}
}

// Label is the state's one-line name, the same words the web's
// OPERATOR_KIND_LABELS gives the filter's checkboxes. Sentence case.
func (k RailState) Label() string {
	switch k {
	case RailStateAttention:
		return "Needs attention"
	case RailStateIdle:
		return "Idle"
	case RailStateWorking:
		return "Working"
	case RailStateWaitingLimit:
		return "Waiting on a limit"
	case RailStateBroken:
		return "Broken"
	case RailStateArchived:
		return "Archived"
	}
	return string(k)
}

// RailStateOf classifies a row by what its status slot shows — the precedence
// Render's status-glyph switch applies — so the filter hides exactly the rows
// the eye would group together, never a row by a liveness its glyph hides.
//
// The order mirrors operatorKind: an attention request first, then any
// in-flight op (a working row whatever its liveness), then the archive, then
// the limit and broken buckets, and Idle for the rest. The idle_reason arms go
// through session.IdleReason.RailKind, the table TP-3 shares with the web, so
// the filter and the glyph cannot disagree about a Ready row whose prompt never
// landed. Like the web, a reason re-buckets any settled liveness, not only
// Ready; on the TUI the daemon derives the limit and exit reasons only under
// their own livenesses, so that reads the same as the glyph does.
func RailStateOf(i *session.Instance) RailState {
	if i == nil {
		return RailStateIdle
	}
	if AttentionShown(i) {
		return RailStateAttention
	}
	if i.GetInFlightOp() != session.OpNone {
		return RailStateWorking
	}
	liveness := i.GetLiveness()
	if liveness == session.LiveArchived {
		return RailStateArchived
	}
	// A committed kill draws the dead glyph until the row goes (#8381), the
	// web's "Kill pending" dead kind — broken, below the limit check.
	killPending := i.KillPendingSnapshot() != nil
	switch liveness {
	case session.LiveRunning, session.LivenessUnset:
		if !killPending {
			return RailStateWorking
		}
	}
	reason, _ := i.IdleReasonSnapshot()
	kind := reason.RailKind()
	if (liveness == session.LiveLimitReached && !killPending) || kind == session.RailKindWaitingLimit {
		return RailStateWaitingLimit
	}
	if killPending || liveness == session.LiveLost || liveness == session.LiveDead || kind == session.RailKindBroken {
		return RailStateBroken
	}
	return RailStateIdle
}
