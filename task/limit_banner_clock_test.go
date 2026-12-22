package task

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// TestRelativeClockBannerParsesToFutureReset pins the banner form the daemon's
// limit-park fixture renders (futureLimitBanner in daemon/limit_park_test.go):
// a bare 12-hour clock time with minutes, two hours after the base clock, in a
// named zone. #8556: the fixture used a fixed "2pm", which resolves to today's
// spent wall from 14:02 until tomorrow's 2pm comes within fiveHourLimitWindow,
// so a test reading it on the real clock failed most of the day. Whatever the
// base time — before the old 2pm, just after it, across midnight, overnight —
// the rendered form must parse to a reset in the future, lead after the base to
// the minute.
func TestRelativeClockBannerParsesToFutureReset(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}
	const lead = 2 * time.Hour
	det := NewLimitDetector(nil)
	for _, base := range []time.Time{
		time.Date(2026, 12, 21, 13, 0, 0, 0, loc),
		time.Date(2026, 12, 21, 14, 30, 0, 0, loc),
		time.Date(2026, 12, 21, 23, 30, 0, 0, loc),
		time.Date(2026, 12, 22, 3, 0, 0, 0, loc),
		// Seconds past the minute are dropped by the rendering, never past now.
		time.Date(2026, 12, 21, 14, 2, 59, 0, loc),
		// DST transitions: spring forward and fall back.
		time.Date(2026, 3, 8, 0, 30, 0, 0, loc),
		time.Date(2026, 11, 1, 0, 15, 0, 0, loc),
	} {
		t.Run(base.Format("2006-01-02T15:04:05"), func(t *testing.T) {
			banner := "Claude usage limit reached. Your limit will reset at " +
				base.Add(lead).In(loc).Format("3:04pm") + " (America/New_York)"
			hit, reset, has, _ := det.Check(banner, tmux.ProgramClaude, base)
			if !hit || !has {
				t.Fatalf("banner %q: hit=%v hasReset=%v, want a parsed reset", banner, hit, has)
			}
			if !reset.After(base) {
				t.Fatalf("banner %q at %v parsed to %v, want a future reset", banner, base, reset)
			}
			// The parse must name the instant the banner was rendered from, to
			// the minute; an ambiguous fall-back wall clock may resolve to the
			// earlier of its two instants, which is still in the future.
			want := base.Add(lead).Truncate(time.Minute)
			if d := want.Sub(reset); d != 0 && d != time.Hour {
				t.Fatalf("banner %q at %v parsed to %v, want %v", banner, base, reset, want)
			}
		})
	}
}
