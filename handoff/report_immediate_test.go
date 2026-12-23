package handoff

import "testing"

// halted and move-failed are the rows a recipient must hear about at once
// (#6776 phase 3, 11-05 (c)); everything else batches into the digest.
func TestImmediateReport(t *testing.T) {
	for kind, want := range map[EventKind]bool{
		EventHalted: true, EventMoveFailed: true, EventWall: false, EventMove: false,
	} {
		if got := ImmediateReport(EventRow{Kind: kind}); got != want {
			t.Fatalf("ImmediateReport(%s) = %v, want %v", kind, got, want)
		}
	}
}

// The signature names one verdict: kind, reason, session and params, never
// the timestamp, so the engine's reannouncement of an unchanged halt has the
// same signature and a new halt episode (another halted_at) does not.
func TestReportSignature(t *testing.T) {
	halt := EventRow{Kind: EventHalted, ReasonCode: "mover-halted", SessionKey: "mover",
		Params: map[string]string{"halt_reason": "move-failed", "halted_at": "2026-12-23T09:00:00Z"}}
	again := halt
	again.TS = halt.TS.Add(30 * 60e9)
	if ReportSignature(halt) != ReportSignature(again) {
		t.Fatal("a reannouncement changed the signature")
	}
	next := halt
	next.Params = map[string]string{"halt_reason": "move-failed", "halted_at": "2026-12-23T10:00:00Z"}
	if ReportSignature(halt) == ReportSignature(next) {
		t.Fatal("a new halt episode kept the old signature")
	}
	forged := EventRow{Kind: EventHalted, ReasonCode: "mover-halted", SessionKey: "mover",
		Params: map[string]string{"halt_reason": "move-failed;halted_at=2026-12-23T09:00:00Z"}}
	if ReportSignature(halt) == ReportSignature(forged) {
		t.Fatal("a param value forged another row's signature")
	}
}
