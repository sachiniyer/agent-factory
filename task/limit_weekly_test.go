package task

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// claudeWeeklyBanner8473 is the pane #8473 captured verbatim: Claude Code's
// weekly-limit refusal with its yearless "<Mon> <D>, <h><am/pm> (<zone>)"
// reset clause and the /usage-credits continuation row under the gutter.
const claudeWeeklyBanner8473 = "  ⎿  You've hit your weekly limit · resets Dec 16, 5am (America/Los_Angeles)\n" +
	"     /usage-credits to finish what you're working on.\n"

func laLoc(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatalf("load America/Los_Angeles: %v", err)
	}
	return loc
}

// TestClaudeWeeklyBannerReset pins #8473's banner and the yearless reset
// date's year choice. The weekly window is at most seven days, so a yearless
// date that passed within the last week is that date, not next year's —
// "next year whenever this year's date has passed" read a banner still
// on screen an hour after its reset as a wall a year away and parked the
// session until then instead of letting the expired claim retire.
func TestClaudeWeeklyBannerReset(t *testing.T) {
	la := laLoc(t)
	cases := []struct {
		name    string
		content string
		now     time.Time
		want    time.Time
	}{
		{
			name:    "issue banner verbatim, read the night before",
			content: claudeWeeklyBanner8473,
			now:     time.Date(2026, 12, 15, 2, 7, 0, 0, la),
			want:    time.Date(2026, 12, 16, 5, 0, 0, 0, la),
		},
		{
			name:    "issue banner read an hour after its reset stays this year",
			content: claudeWeeklyBanner8473,
			now:     time.Date(2026, 12, 16, 6, 0, 0, 0, la),
			want:    time.Date(2026, 12, 16, 5, 0, 0, 0, la),
		},
		{
			name:    "month boundary: Nov 28 reading, resets Dec 3",
			content: "  ⎿  You've hit your weekly limit · resets Dec 3, 5am (America/Los_Angeles)\n",
			now:     time.Date(2026, 11, 28, 9, 0, 0, 0, la),
			want:    time.Date(2026, 12, 3, 5, 0, 0, 0, la),
		},
		{
			name:    "year boundary forward: Dec 30 reading, resets Jan 2",
			content: "  ⎿  You've hit your weekly limit · resets Jan 2, 5am (America/Los_Angeles)\n",
			now:     time.Date(2026, 12, 30, 9, 0, 0, 0, la),
			want:    time.Date(2027, 1, 2, 5, 0, 0, 0, la),
		},
		{
			name:    "year boundary backward: Jan 1 reading of a Dec 31 reset already passed",
			content: "  ⎿  You've hit your weekly limit · resets Dec 31, 5am (America/Los_Angeles)\n",
			now:     time.Date(2027, 1, 1, 9, 0, 0, 0, la),
			want:    time.Date(2026, 12, 31, 5, 0, 0, 0, la),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewLimitDetector(nil).Sight(tc.content, tmux.ProgramClaude, tc.now)
			if !s.Hit || !s.HasResetTime {
				t.Fatalf("Sight = %+v, want a hit with a parsed reset", s)
			}
			if s.BannerText != "You've hit your weekly limit" {
				t.Errorf("BannerText = %q", s.BannerText)
			}
			if !s.ResetAt.Equal(tc.want) {
				t.Errorf("ResetAt = %v, want %v", s.ResetAt.In(la), tc.want)
			}
		})
	}
}

// TestClaudeLimitSiblingsShareDateParse checks that the 5-hour and Opus
// banners, which share parseClaudeReset with the weekly one, resolve a
// yearless calendar date the same way.
func TestClaudeLimitSiblingsShareDateParse(t *testing.T) {
	la := laLoc(t)
	now := time.Date(2026, 12, 30, 9, 0, 0, 0, la)
	want := time.Date(2027, 1, 2, 5, 0, 0, 0, la)
	for _, lead := range []string{"5-hour", "Opus", "weekly"} {
		content := "  ⎿  You've hit your " + lead + " limit · resets Jan 2, 5am (America/Los_Angeles)\n"
		s := NewLimitDetector(nil).Sight(content, tmux.ProgramClaude, now)
		if !s.Hit || !s.ResetAt.Equal(want) {
			t.Errorf("%s: Sight = %+v, want reset %v", lead, s, want)
		}
	}
}

// TestClaudeTimeOnlyResetWindowByBannerKind pins #8634's time-only case.
// Claude prints a bare clock time for any wall less than a day from its
// reset, so a weekly (or other non-5-hour) banner read after that clock time
// names tomorrow's occurrence: "resets 7am" printed at 10am is a wall 21
// hours away. The 5-hour bound #8546 gave nextTimeOfDay resolved it to
// today's 7am, already spent, so the row parked on an expired claim and the
// sweep resumed it at once into the dead quota. Only kinds known to be long
// get the day; the 5-hour and session banners, the classic and native forms
// that name no kind, and any unknown kind keep that bound.
func TestClaudeTimeOnlyResetWindowByBannerKind(t *testing.T) {
	la := laLoc(t)
	tenAM := time.Date(2026, 12, 23, 10, 0, 0, 0, la)
	today7 := time.Date(2026, 12, 23, 7, 0, 0, 0, la)
	tomorrow7 := time.Date(2026, 12, 24, 7, 0, 0, 0, la)
	cases := []struct {
		name    string
		content string
		now     time.Time
		want    time.Time
	}{
		{"weekly read after its clock time is tomorrow's wall",
			"  ⎿  You've hit your weekly limit · resets 7am (America/Los_Angeles)\n", tenAM, tomorrow7},
		{"Opus read after its clock time is tomorrow's wall",
			"  ⎿  You've hit your Opus limit · resets 7am (America/Los_Angeles)\n", tenAM, tomorrow7},
		{"weekly read before its clock time is today's wall",
			"  ⎿  You've hit your weekly limit · resets 7am (America/Los_Angeles)\n",
			time.Date(2026, 12, 23, 6, 0, 0, 0, la), today7},
		{"5-hour read after its clock time keeps #8546's spent wall",
			"  ⎿  You've hit your 5-hour limit · resets 7am (America/Los_Angeles)\n", tenAM, today7},
		{"session limit is the short window and keeps the 5-hour bound",
			"  ⎿  You've hit your session limit · resets 7am (America/Los_Angeles)\n", tenAM, today7},
		{"an unknown kind keeps the 5-hour bound",
			"  ⎿  You've hit your hourly-burst limit · resets 7am (America/Los_Angeles)\n", tenAM, today7},
		{"Sonnet read after its clock time is tomorrow's wall",
			"  ⎿  You've hit your Sonnet limit · resets 7am (America/Los_Angeles)\n", tenAM, tomorrow7},
		{"classic banner names no kind and keeps the 5-hour bound",
			"Claude usage limit reached. Your limit will reset at 7am (America/Los_Angeles)\n", tenAM, today7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewLimitDetector(nil).Sight(tc.content, tmux.ProgramClaude, tc.now)
			if !s.Hit || !s.HasResetTime {
				t.Fatalf("Sight = %+v, want a hit with a parsed reset", s)
			}
			if !s.ResetAt.Equal(tc.want) {
				t.Errorf("ResetAt = %v, want %v", s.ResetAt.In(la), tc.want)
			}
		})
	}
}
