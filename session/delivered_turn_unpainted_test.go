package session

import (
	"testing"
	"time"
)

// TestDeliveredTurnUnpainted pins the #8317 pre-paint hold: a confirmed
// delivery with no pane change since is not a finished turn, while any change
// after the attempt — a turn that starts, asks or finishes before the next
// poll — releases it, and so does an unconfirmed send or the bound.
func TestDeliveredTurnUnpainted(t *testing.T) {
	attempt := time.Date(2026, 12, 23, 1, 53, 0, 0, time.UTC)
	cases := []struct {
		name   string
		status PromptDeliveryStatus
		churn  time.Time
		now    time.Time
		want   bool
	}{
		{"delivered, pane unchanged since", PromptDelivered, time.Time{}, attempt.Add(2 * time.Second), true},
		{"delivered, churn only before the attempt", PromptDelivered, attempt.Add(-time.Second), attempt.Add(2 * time.Second), true},
		{"delivered, pane changed after the attempt", PromptDelivered, attempt.Add(time.Second), attempt.Add(2 * time.Second), false},
		{"sent-unverified is not held", PromptSentUnverified, time.Time{}, attempt.Add(2 * time.Second), false},
		{"the hold is bounded", PromptDelivered, time.Time{}, attempt.Add(deliveredTurnPaintGrace), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst := &Instance{}
			if !tc.churn.IsZero() && tc.churn.Before(attempt) {
				inst.RecordPaneChurnCheckpointAtEpoch(tc.churn, 0)
			}
			if !inst.RecordPromptAttempt(tc.status, attempt) {
				t.Fatalf("RecordPromptAttempt(%v) refused", tc.status)
			}
			if !tc.churn.IsZero() && tc.churn.After(attempt) {
				inst.RecordPaneChurnCheckpointAtEpoch(tc.churn, inst.stateEpoch)
			}
			if got := inst.DeliveredTurnUnpainted(tc.now); got != tc.want {
				t.Errorf("DeliveredTurnUnpainted = %v, want %v", got, tc.want)
			}
		})
	}
}
