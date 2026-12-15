package session

import (
	"testing"
	"time"
)

// TestIdleReasonRailKind pins the shared table web/src/status.ts's
// operatorKind mirrors (#8449 TP-3): the reasons that re-bucket a settled
// Ready row, and the ones that leave its green dot alone — including an
// unclassified future value, which must fall back to the liveness glyph
// rather than inherit a class.
func TestIdleReasonRailKind(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		reason IdleReason
		want   RailKind
	}{
		{IdleReasonUsageLimit, RailKindWaitingLimit},
		{IdleReasonProcessExited, RailKindBroken},
		{IdleReasonPromptNotDelivered, RailKindBroken},
		{IdleReasonNone, RailKindUnset},
		{IdleReasonRestoreGaveUp, RailKindUnset},
		{IdleReasonRestoreWaitingOnEnvironment, RailKindUnset},
		{IdleReasonDeliveryUnconfirmed, RailKindUnset},
		{IdleReasonNoPaneChangeSinceDelivery, RailKindUnset},
		{IdleReasonSettledAfterPaneChange, RailKindUnset},
		{IdleReason("future-value"), RailKindUnset},
	} {
		if got := tc.reason.RailKind(); got != tc.want {
			t.Errorf("IdleReason(%q).RailKind() = %q, want %q", tc.reason, got, tc.want)
		}
	}
}

// TestRailKindCoversEveryReadyReason documents the one reachable override on
// the TUI: IdleReasonFor only produces the prompt-evidence reasons for a
// LiveReady row, so prompt-not-delivered is the reason a Ready row can carry
// that re-buckets it. The limit/process-exited arms exist because the web
// reads the projected field defensively — the table is the contract it
// mirrors, not a claim the TUI can reach.
func TestRailKindCoversEveryReadyReason(t *testing.T) {
	t.Parallel()

	ready := InstanceData{Liveness: LiveReady}
	for _, status := range []PromptDeliveryStatus{
		PromptNotDelivered, PromptSentUnverified, PromptCouldNotConfirm, PromptDelivered,
	} {
		data := ready
		data.LastPromptAttemptAt = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
		data.LastPromptDeliveryStatus = status
		reason := IdleReasonFor(data)
		if status == PromptNotDelivered && reason.RailKind() != RailKindBroken {
			t.Errorf("a Ready row whose prompt provably never delivered must classify broken, got %q", reason.RailKind())
		}
		if status != PromptNotDelivered && reason.RailKind() != RailKindUnset {
			t.Errorf("Ready + %v reason %q must not re-bucket the row, got %q", status, reason, reason.RailKind())
		}
	}
}
