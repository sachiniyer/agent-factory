package handoff

import (
	"testing"
	"time"
)

// claudeWallFacts is wallConfirmedFacts for a Claude session: no usage
// reading exists, so only the transcript can confirm its wall (#6776 phase 3).
func claudeWallFacts(tw TranscriptWall) Facts {
	f := wallConfirmedFacts()
	f.Session.Agent = "claude"
	f.Session.Reading = ReadingFacts{Status: ReadingNone}
	f.Session.TranscriptWall = tw
	for i := range f.Accounts {
		f.Accounts[i].Reading = ReadingFacts{Status: ReadingNone}
	}
	return f
}

func TestDecideTranscriptRefusalConfirmsClaudeWall(t *testing.T) {
	reset := testNow.Add(72 * time.Hour)
	for _, kind := range []string{"five_hour", "seven_day"} {
		d := Decide(claudeWallFacts(TranscriptWall{Confirmed: true, Reason: TranscriptRefusal, Kind: kind, ResetsAt: reset}))
		if d.Kind != KindMove || d.To != "backup" {
			t.Fatalf("%s: decision = %s/%s to %q, want a move to backup", kind, d.Kind, d.Reason, d.To)
		}
		wantEvent(t, d, EventWall, TranscriptRefusal)
		p := d.Events[0].Params
		if p["confirmed"] != "true" || p["transcript"] != TranscriptRefusal || p["limit"] != kind ||
			p["resets_at"] != reset.UTC().Format(time.RFC3339) {
			t.Fatalf("%s: wall params = %v", kind, p)
		}
	}
}

func TestDecideTranscriptUnconfirmedStaysReportOnly(t *testing.T) {
	for _, tw := range []TranscriptWall{
		{},                                // not read: the banner and park alone
		{Reason: "no-refusal"},            // nothing in the transcript
		{Reason: "refusal-expired"},       // the reset already passed
		{Reason: "turn-served"},           // the wall ended early
		{Reason: "transcript-unreadable"}, // no access at all
	} {
		d := Decide(claudeWallFacts(tw))
		if d.Kind != KindReportOnly || d.Reason != reasonWallUnconfirmed {
			t.Fatalf("%+v: decision = %s/%s, want report-only wall-unconfirmed", tw, d.Kind, d.Reason)
		}
		p := d.Events[0].Params
		if p["confirmed"] != "false" || p["transcript"] != tw.Reason {
			t.Fatalf("%+v: wall params = %v", tw, p)
		}
	}
}

// A changed transcript verdict is a changed wall verdict: the edge must fire
// again rather than staying suppressed under the old signature.
func TestTranscriptReasonIsEdgeSignature(t *testing.T) {
	tracker := NewEdgeTracker()
	first := Decide(claudeWallFacts(TranscriptWall{Reason: "no-refusal"}))
	if got := tracker.Filter("s", first.Events, testNow, time.Hour); len(got) == 0 {
		t.Fatal("first verdict was suppressed")
	}
	second := Decide(claudeWallFacts(TranscriptWall{Reason: "turn-served"}))
	if got := tracker.Filter("s", second.Events, testNow.Add(time.Minute), time.Hour); len(got) == 0 {
		t.Fatal("a new transcript reason did not re-emit the wall row")
	}
}

// A banner-only Claude wall on a working pane: the record may predate a new
// prompt still in flight, so it does not confirm until the pane is idle.
func TestDecideTranscriptRefusalNeedsAnIdleSession(t *testing.T) {
	f := claudeWallFacts(TranscriptWall{Confirmed: true, Reason: TranscriptRefusal, ResetsAt: testNow.Add(time.Hour)})
	f.Session.Parked = false
	f.Session.Working = true
	if d := Decide(f); d.Kind != KindReportOnly || d.Reason != reasonTranscriptWorking {
		t.Fatalf("working: decision = %s/%s, want report-only %s", d.Kind, d.Reason, reasonTranscriptWorking)
	}
	f.Session.Working = false
	if d := Decide(f); d.Kind != KindMove {
		t.Fatalf("idle: decision = %s/%s, want a move", d.Kind, d.Reason)
	}
	f.Session.Captured = false
	if d := Decide(f); d.Kind == KindMove {
		t.Fatalf("unproven pane: decision = %s/%s, must not move", d.Kind, d.Reason)
	}
}
