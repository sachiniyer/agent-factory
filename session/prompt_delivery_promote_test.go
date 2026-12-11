package session

import (
	"testing"
	"time"
)

// #8318: the promotion is bound to one send. It upgrades only that send's
// unproven verdict, and never a newer send's or a settled one.
func TestPromoteRecordedPromptDelivered(t *testing.T) {
	at := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		recorded PromptDeliveryStatus
		promote  time.Time
		want     PromptDeliveryStatus
		changed  bool
	}{
		{"could-not-confirm promotes", PromptCouldNotConfirm, at, PromptDelivered, true},
		{"sent-unverified promotes", PromptSentUnverified, at, PromptDelivered, true},
		{"not-delivered is settled", PromptNotDelivered, at, PromptNotDelivered, false},
		{"delivered is unchanged", PromptDelivered, at, PromptDelivered, false},
		{"another send's instant is refused", PromptCouldNotConfirm, at.Add(-time.Second), PromptCouldNotConfirm, false},
		{"a zero instant is refused", PromptCouldNotConfirm, time.Time{}, PromptCouldNotConfirm, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := &Instance{}
			inst.RecordPromptAttempt(tc.recorded, at)
			if got := inst.PromoteRecordedPromptDelivered(tc.promote); got != tc.changed {
				t.Fatalf("changed = %v, want %v", got, tc.changed)
			}
			gotAt, got := inst.LastPromptDelivery()
			if !gotAt.Equal(at) || got != tc.want {
				t.Fatalf("record = (%v, %q), want (%v, %q)", gotAt, got, at, tc.want)
			}
		})
	}
}
