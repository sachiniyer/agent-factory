package handoffengine

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// claudeSession is shadowSession for a Claude seat, with a transcript reader
// that counts its calls and answers tw.
func claudeSession(calls *int, tw handoff.TranscriptWall) SessionInput {
	in := shadowSession()
	in.Agent, in.HomeDir = tmux.ProgramClaude, ""
	in.TranscriptWall = func(now time.Time) handoff.TranscriptWall {
		*calls++
		if !now.Equal(testNow) {
			panic("transcript read on a clock other than the tick's")
		}
		return tw
	}
	return in
}

func wallRow(t *testing.T, rows []handoff.EventRow) handoff.EventRow {
	t.Helper()
	for _, row := range rows {
		if row.Kind == handoff.EventWall {
			return row
		}
	}
	t.Fatalf("no wall row in %+v", rows)
	return handoff.EventRow{}
}

// #6776 phase 3: a parked Claude session's own refusal record confirms its
// wall on the shadow row, so there is data before anything moves.
func TestTickClaudeTranscriptRefusalConfirmsWall(t *testing.T) {
	d := &depCounts{mode: "shadow"}
	calls := 0
	reset := testNow.Add(96 * time.Hour)
	in := claudeSession(&calls, handoff.TranscriptWall{
		Confirmed: true, Reason: handoff.TranscriptRefusal, Kind: "seven_day", ResetsAt: reset,
	})
	if _, err := New(d.deps()).Tick([]SessionInput{in}); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if calls != 1 {
		t.Fatalf("transcript read %d times, want 1", calls)
	}
	row := wallRow(t, d.rows)
	if row.ReasonCode != handoff.TranscriptRefusal || row.Params["confirmed"] != "true" ||
		row.Params["limit"] != "seven_day" || row.Params["resets_at"] != reset.Format(time.RFC3339) {
		t.Fatalf("wall row = %+v", row)
	}
}

func TestTickClaudeUnconfirmedTranscriptNamesItsReason(t *testing.T) {
	d := &depCounts{mode: "shadow"}
	calls := 0
	in := claudeSession(&calls, handoff.TranscriptWall{Reason: "turn-served"})
	if _, err := New(d.deps()).Tick([]SessionInput{in}); err != nil {
		t.Fatalf("tick: %v", err)
	}
	row := wallRow(t, d.rows)
	if row.ReasonCode != "wall-unconfirmed" || row.Params["confirmed"] != "false" ||
		row.Params["transcript"] != "turn-served" {
		t.Fatalf("wall row = %+v", row)
	}
}

// Cheap: a session that is neither parked nor showing a limit never has its
// transcript read, and neither does a non-Claude session.
func TestTickReadsTranscriptOnlyForWalledClaude(t *testing.T) {
	d := &depCounts{mode: "shadow"}
	calls := 0
	healthy := claudeSession(&calls, handoff.TranscriptWall{Confirmed: true, Reason: handoff.TranscriptRefusal})
	healthy.Parked = false
	codex := shadowSession()
	codex.Key = "sess-2"
	codex.TranscriptWall = healthy.TranscriptWall
	if _, err := New(d.deps()).Tick([]SessionInput{healthy, codex}); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if calls != 0 {
		t.Fatalf("transcript read %d times for sessions with no Claude wall", calls)
	}

	// The banner alone is a wall trigger, so it earns the read.
	banner := healthy
	banner.Content = "You've hit your usage limit"
	if _, err := New(d.deps()).Tick([]SessionInput{banner}); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if calls != 1 {
		t.Fatalf("banner-walled Claude session: transcript read %d times, want 1", calls)
	}
}
