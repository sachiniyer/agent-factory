package session

// RailKind is the row kind an idle Ready row's mechanical reason re-classifies
// it into — the two arms of the web's operatorKind (web/src/status.ts) keyed on
// idle_reason. Liveness, an in-flight op, and an attention request classify a
// row first; this table is the remaining piece both rails must agree on, so it
// lives in one place (#8449 TP-3). The string values are the web's vocabulary
// verbatim so the parity derivation can compare them rather than a translation.
type RailKind string

const (
	// RailKindUnset leaves the row on the glyph its liveness earned.
	RailKindUnset RailKind = ""
	// RailKindBroken is a settled row the evidence says never took its last
	// prompt — the web's "broken" bucket, drawn with the dead glyph on both
	// surfaces even though the liveness underneath is still Ready.
	RailKindBroken RailKind = "broken"
	// RailKindWaitingLimit is a row blocked on a usage limit — the web's
	// "waiting-limit" bucket, drawn with the limit glyph.
	RailKindWaitingLimit RailKind = "waiting-limit"
)

// RailKind maps the mechanically established reason onto the operator bucket
// web/src/status.ts's operatorKind assigns it. The Ready dot claims the session
// waits for input; these reasons falsify that — a prompt the pane provably
// never took, or a limit block the liveness has not caught up to — so the row
// reads broken or waiting on its limit instead. Reasons with no rail meaning
// (an ordinary idle, an unclassified future value) return RailKindUnset: the
// row keeps its Ready dot rather than a client interpreting, the same rule
// Label applies.
func (r IdleReason) RailKind() RailKind {
	switch r {
	case IdleReasonUsageLimit:
		return RailKindWaitingLimit
	case IdleReasonProcessExited, IdleReasonPromptNotDelivered:
		return RailKindBroken
	default:
		return RailKindUnset
	}
}
