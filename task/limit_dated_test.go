package task

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// TestLimitSightingResetDated pins which reset phrases count as dated
// (#8634): only a phrase naming an explicit calendar date resolves to the
// same instant whenever it is re-read, so only it may tell the session's
// residue verdict that the wall still stands. Every clock is fixed (#8556).
func TestLimitSightingResetDated(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 20, 2, 7, 0, 0, la)
	for _, tc := range []struct {
		name      string
		agent     string
		pane      string
		wantDated bool
		wantReset time.Time
	}{
		{
			name:      "claude weekly banner with a yearless date",
			agent:     tmux.ProgramClaude,
			pane:      "  ⎿  You've hit your weekly limit · resets Dec 23, 5am (America/Los_Angeles)\n",
			wantDated: true,
			wantReset: time.Date(2026, 12, 23, 5, 0, 0, 0, la),
		},
		{
			name:      "claude banner with a dated reset and a year",
			agent:     tmux.ProgramClaude,
			pane:      "Claude usage limit reached. Your limit will reset at Dec 24, 2026 7am (America/Los_Angeles)\n",
			wantDated: true,
			wantReset: time.Date(2026, 12, 24, 7, 0, 0, 0, la),
		},
		{
			name:      "claude weekly banner with no zone still names its date",
			agent:     tmux.ProgramClaude,
			pane:      "  ⎿  You've hit your weekly limit · resets Dec 24, 7am\n",
			wantDated: true,
			wantReset: time.Date(2026, 12, 24, 7, 0, 0, 0, la),
		},
		{
			name:  "claude time-only banner is not dated",
			agent: tmux.ProgramClaude,
			pane:  "  ⎿  You've hit your 5-hour limit · resets 5am (America/Los_Angeles)\n",
		},
		{
			name:  "claude weekday banner is not dated",
			agent: tmux.ProgramClaude,
			pane:  "  ⎿  You've hit your weekly limit · resets Mon 9am (America/Los_Angeles)\n",
		},
		{
			name:      "codex dated reset",
			agent:     tmux.ProgramCodex,
			pane:      "■ You've hit your usage limit. Upgrade or try again at Dec 23rd, 2026 5:00 AM.",
			wantDated: true,
			wantReset: time.Date(2026, 12, 23, 5, 0, 0, 0, la),
		},
		{
			name:  "codex time-only reset is not dated",
			agent: tmux.ProgramCodex,
			pane:  "■ You've hit your usage limit. Please try again at 6:34 AM.",
		},
		{
			name:  "codex relative reset is not dated",
			agent: tmux.ProgramCodex,
			pane:  "■ You've hit your usage limit, try again in 2 hours 5 minutes.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewLimitDetector(nil).Sight(tc.pane, tc.agent, now)
			if !s.Hit || !s.HasResetTime {
				t.Fatalf("the fixture must hit and parse a reset, got %+v", s)
			}
			if s.ResetDated != tc.wantDated {
				t.Fatalf("ResetDated = %v, want %v (evidence %q)", s.ResetDated, tc.wantDated, s.Evidence)
			}
			if !tc.wantDated {
				if !s.DatedReset().IsZero() {
					t.Fatalf("an undated phrase must report no dated reset, got %v", s.DatedReset())
				}
				return
			}
			if !s.ResetAt.Equal(tc.wantReset) || !s.DatedReset().Equal(tc.wantReset) {
				t.Fatalf("ResetAt = %v, DatedReset = %v, want %v", s.ResetAt, s.DatedReset(), tc.wantReset)
			}
		})
	}
}

// TestWaitForReadyParksOnALiveDatedBanner is the readiness half of #8634: a
// row whose recorded wall carries the banner's own phrase at a reset that has
// already passed must not send past a banner whose own date is still ahead.
// The wait reports the wall with that date, marked as fresh evidence, and the
// park that consumes it takes the banner's reset rather than the spent one.
func TestWaitForReadyParksOnALiveDatedBanner(t *testing.T) {
	const pane = "> nightly release check\n" +
		"  ⎿  You've hit your weekly limit · resets Dec 23, 5am (America/Los_Angeles)\n" +
		"     /usage-credits to finish what you're working on.\n"
	now := time.Date(2026, 12, 20, 10, 7, 0, 0, time.UTC)
	bannerReset := time.Date(2026, 12, 23, 13, 0, 0, 0, time.UTC)
	spentReset := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	defer setWaitForReadyTimingForTest(2*time.Second, time.Millisecond)()
	defer setWaitLimitForTest(NewLimitDetector(nil), func() time.Time { return now })()

	sighting := NewLimitDetector(nil).Sight(pane, tmux.ProgramClaude, now)
	if !sighting.Hit || !sighting.ResetDated {
		t.Fatalf("the fixture pane must hit a dated weekly banner, got %+v", sighting)
	}
	inst := newPreviewInstanceWithProgram(t, tmux.ProgramClaude, func() (string, error) { return pane, nil })
	inst.SetLimitReachedAtEvidence(spentReset, sighting.Evidence,
		session.LimitBanner{Prefix: sighting.BannerPrefix, Count: sighting.BannerCount}, false)

	var limitErr *LimitReachedError
	if err := WaitForReady(context.Background(), inst); !errors.As(err, &limitErr) {
		t.Fatalf("a banner naming a reset still ahead is a wall, got %v", err)
	}
	if !limitErr.FreshRefusal {
		t.Fatal("the readiness error must mark the dated sighting as fresh evidence")
	}
	if !limitErr.DatedResetAt.Equal(bannerReset) {
		t.Fatalf("DatedResetAt = %v, want %v", limitErr.DatedResetAt, bannerReset)
	}
	inst.SetLimitReachedAtEvidence(limitErr.ResetAt, limitErr.Evidence, session.LimitBanner{
		Prefix: limitErr.BannerPrefix, Count: limitErr.BannerCount, FreshRefusal: limitErr.FreshRefusal,
	}, false)
	if got, ok := inst.LimitResetAt(); !ok || !got.Equal(bannerReset) {
		t.Fatalf("the park must take the banner's reset %v, got %v (ok=%v)", bannerReset, got, ok)
	}
}
