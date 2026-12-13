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

// #8417: the negative settlement is bound the same way, carries its note
// through a storage round trip, and the next send clears that note.
func TestSettleRecordedPromptNotDelivered(t *testing.T) {
	at := time.Date(2026, 12, 13, 11, 26, 21, 0, time.UTC)
	const note = "send it again"
	for _, tc := range []struct {
		name     string
		recorded PromptDeliveryStatus
		settle   time.Time
		want     PromptDeliveryStatus
		changed  bool
	}{
		{"could-not-confirm settles", PromptCouldNotConfirm, at, PromptNotDelivered, true},
		{"sent-unverified settles", PromptSentUnverified, at, PromptNotDelivered, true},
		{"delivered is never refuted", PromptDelivered, at, PromptDelivered, false},
		{"not-delivered is unchanged", PromptNotDelivered, at, PromptNotDelivered, false},
		{"another send's instant is refused", PromptSentUnverified, at.Add(time.Second), PromptSentUnverified, false},
		{"a zero instant is refused", PromptSentUnverified, time.Time{}, PromptSentUnverified, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := &Instance{}
			inst.RecordPromptAttempt(tc.recorded, at)
			if got := inst.SettleRecordedPromptNotDelivered(tc.settle, note); got != tc.changed {
				t.Fatalf("changed = %v, want %v", got, tc.changed)
			}
			if _, got := inst.LastPromptDelivery(); got != tc.want {
				t.Fatalf("status = %q, want %q", got, tc.want)
			}
			wantNote := ""
			if tc.changed {
				wantNote = note
			}
			if got := inst.LastPromptDeliveryNote(); got != wantNote {
				t.Fatalf("note = %q, want %q", got, wantNote)
			}
		})
	}

	inst := &Instance{}
	inst.RecordPromptAttempt(PromptSentUnverified, at)
	inst.SettleRecordedPromptNotDelivered(at, note)
	if got := inst.ToInstanceData().ForStorage().LastPromptDeliveryNote; got != note {
		t.Fatalf("stored note = %q, want %q", got, note)
	}
	inst.RecordPromptAttempt(PromptSentUnverified, at.Add(time.Minute))
	if got := inst.LastPromptDeliveryNote(); got != "" {
		t.Fatalf("a new send must clear the old verdict's note, got %q", got)
	}
}

// #8417: a look that found nothing either way annotates the unproven verdict and
// never changes it; a settled verdict or another send's record is left alone.
func TestNoteRecordedPromptUnproven(t *testing.T) {
	at := time.Date(2026, 12, 13, 11, 26, 21, 0, time.UTC)
	const note = "check the pane"
	for _, tc := range []struct {
		name     string
		recorded PromptDeliveryStatus
		noteAt   time.Time
		changed  bool
	}{
		{"could-not-confirm is annotated", PromptCouldNotConfirm, at, true},
		{"sent-unverified is annotated", PromptSentUnverified, at, true},
		{"delivered is settled", PromptDelivered, at, false},
		{"not-delivered is settled", PromptNotDelivered, at, false},
		{"another send's instant is refused", PromptSentUnverified, at.Add(time.Second), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := &Instance{}
			inst.RecordPromptAttempt(tc.recorded, at)
			if got := inst.NoteRecordedPromptUnproven(tc.noteAt, note); got != tc.changed {
				t.Fatalf("changed = %v, want %v", got, tc.changed)
			}
			if _, got := inst.LastPromptDelivery(); got != tc.recorded {
				t.Fatalf("status = %q, want it untouched at %q", got, tc.recorded)
			}
			if got := inst.LastPromptDeliveryNote(); (got == note) != tc.changed {
				t.Fatalf("note = %q", got)
			}
		})
	}
}
