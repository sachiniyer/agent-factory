package task

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// TestNextTimeOfDayStaleBanner pins the fix for the time-only reset form's
// stale-banner handling (#8516's sibling): when a bare clock-time reset phrase
// ("resets 2pm", "try again at 6:34 AM") is first parsed AFTER the stated clock
// time has already passed — the daemon-down-across-the-reset case — the banner
// on screen names today's spent wall, not tomorrow's occurrence. The
// yearless-date form was fixed for this in #8516; the time-only form was not,
// so a stale parse rolled the wall ~24h into the future and parked a free
// session for a day. (The weekly weekday form is the sibling this fix does NOT
// extend to the parser — see TestNextWeekdayStaleBanner.)
//
// fiveHourLimitWindow bounds it: a 5h-window banner names a reset within 5h,
// so tomorrow's occurrence is only a candidate once it is within that window
// of now. The deep-stale cases (6h and 18h after the reset) are the ones the
// 5h-stale heuristic from the report does NOT cover — tomorrow is still ~18h
// away there, so it cannot be a fresh banner's reset and today's wall stands.
func TestNextTimeOfDayStaleBanner(t *testing.T) {
	loc := nyLoc(t)

	claude5h := "  ⎿  You've hit your 5-hour limit · resets 2pm (America/New_York)\n"
	codex5h := "■ You've hit your usage limit. Please try again at 6:34 AM."
	// reset 2am gives a wide same-day window to exercise the 5h-19h range a
	// plain "stale within 5h" bound would still mis-handle: a banner read at 8am
	// (6h past 2am) or 8pm (18h past 2am) is still today's spent wall, because
	// a fresh banner for tomorrow's 2am cannot be printed until ~7pm.
	claudeEarly := "  ⎿  You've hit your 5-hour limit · resets 2am (America/New_York)\n"

	cases := []struct {
		name    string
		content string
		agent   string
		now     time.Time
		want    time.Time
	}{
		// Claude 5h, "resets 2pm": read after the stated time → spent wall.
		{
			name:    "claude 2pm read 30s after reset names today's spent wall",
			content: claude5h,
			agent:   tmux.ProgramClaude,
			now:     time.Date(2026, 7, 5, 14, 0, 30, 0, loc), // 2:00:30pm
			want:    time.Date(2026, 7, 5, 14, 0, 0, 0, loc),  // today 2pm (just passed)
		},
		{
			name:    "claude 2pm read 1h before reset resolves to today (future)",
			content: claude5h,
			agent:   tmux.ProgramClaude,
			now:     time.Date(2026, 7, 5, 13, 0, 0, 0, loc), // 1pm, before 2pm
			want:    time.Date(2026, 7, 5, 14, 0, 0, 0, loc), // today 2pm (future)
		},
		// Codex 5h, no timezone → resolves in now's location.
		{
			name:    "codex 6:34am read 1m after reset names today's spent wall",
			content: codex5h,
			agent:   tmux.ProgramCodex,
			now:     time.Date(2026, 7, 5, 6, 35, 0, 0, loc),
			want:    time.Date(2026, 7, 5, 6, 34, 0, 0, loc), // today 6:34 (1m ago)
		},
		{
			name:    "codex 6:34am read before reset resolves to today (future)",
			content: codex5h,
			agent:   tmux.ProgramCodex,
			now:     time.Date(2026, 7, 5, 6, 30, 0, 0, loc),
			want:    time.Date(2026, 7, 5, 6, 34, 0, 0, loc), // today 6:34 (future)
		},
		// Deep-stale cases (the 5h-stale heuristic would roll these to tomorrow,
		// but tomorrow's occurrence is still >5h away so the banner is stale).
		{
			name:    "claude 2am read 6h after reset still names today's spent wall",
			content: claudeEarly,
			agent:   tmux.ProgramClaude,
			now:     time.Date(2026, 7, 5, 8, 0, 0, 0, loc), // 8am, 6h past 2am
			want:    time.Date(2026, 7, 5, 2, 0, 0, 0, loc), // today 2am (spent)
		},
		{
			name:    "claude 2am read 18h after reset still names today's spent wall",
			content: claudeEarly,
			agent:   tmux.ProgramClaude,
			now:     time.Date(2026, 7, 5, 20, 0, 0, 0, loc), // 8pm, 18h past 2am
			want:    time.Date(2026, 7, 5, 2, 0, 0, 0, loc),  // today 2am (spent)
		},
		// Once tomorrow's occurrence is within the 5h window a fresh banner for
		// it is possible, so the parse rolls forward.
		{
			name:    "claude 2am read 20h after reset rolls to tomorrow (fresh possible)",
			content: claudeEarly,
			agent:   tmux.ProgramClaude,
			now:     time.Date(2026, 7, 5, 22, 0, 0, 0, loc), // 10pm, 4h before tomorrow 2am
			want:    time.Date(2026, 7, 6, 2, 0, 0, 0, loc),  // tomorrow 2am
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewLimitDetector(nil).Sight(tc.content, tc.agent, tc.now)
			if !s.Hit || !s.HasResetTime {
				t.Fatalf("Sight = %+v, want a hit with a parsed reset", s)
			}
			if !s.ResetAt.Equal(tc.want) {
				t.Fatalf("ResetAt = %v, want %v (now=%v)", s.ResetAt.In(loc), tc.want, tc.now)
			}
			if s.ResetAt.Location() != time.UTC {
				t.Fatalf("ResetAt location = %v, want UTC", s.ResetAt.Location())
			}
		})
	}
}

// TestNextWeekdayStaleBanner documents that the weekly weekday reset form
// deliberately has NO parser-level stale-banner handling: when "resets Monday
// at 2pm" is read on its target weekday AFTER the clock time has passed, the
// banner COULD be today's spent wall — but a fresh banner printed on Monday at
// 3pm legitimately refers to next Monday (less than seven days away), and
// nextWeekday's inputs (now, loc, target, hour, minute) carry no signal that
// distinguishes those. A same-weekday past clock time is therefore always
// rolled a full week forward (the pre-existing behavior), and the unchanged
// banner's spent-wall property is what the daemon's evidence dedupe (#6765)
// keeps on a re-read of a recorded banner — that is the layer with the "this
// banner is unchanged" evidence the parser lacks. A genuinely future weekday
// still resolves to its next occurrence.
func TestNextWeekdayStaleBanner(t *testing.T) {
	loc := nyLoc(t)
	weekly := "  ⎿  You've hit your weekly limit · resets Monday at 2pm (America/New_York)\n"

	// 2026-07-06 is the Monday following the TestIsLimitContent fixture's
	// Saturday 2026-07-04.
	monday := time.Date(2026, 7, 6, 2, 0, 0, 0, loc)
	if monday.Weekday() != time.Monday {
		t.Fatalf("fixture clock must be Monday; got %s", monday.Weekday())
	}

	cases := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{
			name: "read 30m after Monday's 2pm clock rolls a week forward (fresh banner for next Monday is possible)",
			now:  time.Date(2026, 7, 6, 14, 30, 0, 0, loc), // Mon 2:30pm
			want: time.Date(2026, 7, 13, 14, 0, 0, 0, loc), // next Mon 2pm
		},
		{
			name: "read before Monday's 2pm resolves to today (future)",
			now:  time.Date(2026, 7, 6, 13, 30, 0, 0, loc), // Mon 1:30pm, before 2pm
			want: time.Date(2026, 7, 6, 14, 0, 0, 0, loc),  // Mon 2pm today (future)
		},
		{
			name: "read on Sunday resolves to next Monday (future)",
			now:  time.Date(2026, 7, 5, 14, 30, 0, 0, loc), // Sun 2:30pm
			want: time.Date(2026, 7, 6, 14, 0, 0, 0, loc),  // next Mon 2pm
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewLimitDetector(nil).Sight(weekly, tmux.ProgramClaude, tc.now)
			if !s.Hit || !s.HasResetTime {
				t.Fatalf("Sight = %+v, want a hit with a parsed reset", s)
			}
			if !s.ResetAt.Equal(tc.want) {
				t.Fatalf("ResetAt = %v, want %v (now=%v)", s.ResetAt.In(loc), tc.want, tc.now)
			}
			if s.ResetAt.Location() != time.UTC {
				t.Fatalf("ResetAt location = %v, want UTC", s.ResetAt.Location())
			}
		})
	}
}

// TestNextTimeOfDayEvidenceStableAcrossStaleAndFresh confirms the evidence
// contract (#6765) survives the stale-banner fix: an unchanged banner
// reproduces identical evidence whether read before or after the stated clock
// time, and both reads resolve to the SAME instant (today's clock time) —
// future before the wall, the spent wall after — so the dedupe that keeps the
// first parse's reset holds regardless of when the read lands.
func TestNextTimeOfDayEvidenceStableAcrossStaleAndFresh(t *testing.T) {
	loc := nyLoc(t)
	pane := "  ⎿  You've hit your 5-hour limit · resets 2pm (America/New_York)\n"
	det := NewLimitDetector(nil)

	freshNow := time.Date(2026, 7, 5, 13, 0, 0, 0, loc)  // 1pm, before 2pm
	staleNow := time.Date(2026, 7, 5, 14, 30, 0, 0, loc) // 2:30pm, after 2pm
	_, fresh, _, ev1 := det.Check(pane, tmux.ProgramClaude, freshNow)
	_, stale, _, ev2 := det.Check(pane, tmux.ProgramClaude, staleNow)
	if !fresh.After(freshNow) {
		t.Fatalf("read before the reset must resolve to a future reset: %v not after %v", fresh, freshNow)
	}
	if stale.After(staleNow) {
		t.Fatalf("read after the reset must resolve to the spent wall: %v after %v", stale, staleNow)
	}
	if !fresh.Equal(stale) {
		t.Fatalf("both reads resolve to today 2pm: %v != %v", fresh, stale)
	}
	if ev1 != ev2 {
		t.Fatalf("an unchanged banner must reproduce identical evidence: %q != %q", ev1, ev2)
	}
	if ev1 != "resets 2pm (America/New_York)" {
		t.Fatalf("evidence = %q, want the banner's reset phrase", ev1)
	}
}
