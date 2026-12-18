package task

import (
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The codex reset parser (parseCodexReset) was once an unbounded scan of the
// whole pane tail with absolute "try again at" tried before relative "try
// again in". That let any post-banner prose — an agent reply, a user draft, a
// composer draft — that happened to contain a "try again at/in <time>" phrase
// hijack or fabricate the wall's reset time, which the downstream residue
// classifier then read as a *new wall* (a differing evidence phrase),
// re-parking the session, dropping the promptSent tombstone, and re-delivering
// the resume prompt. These tests pin the bounded, leftmost scan: the reset
// must come from the banner's own message rows, and any "try again at/in"
// phrase that sits in post-banner prose is rejected.

func codexNow(t *testing.T) (time.Time, *time.Location) {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}
	// 2026-07-04 10:00 America/New_York (Saturday) — the same fixed clock
	// task/limit_test.go uses, so the relative-countdown expectations line up
	// with the rest of the suite.
	return time.Date(2026, 7, 4, 10, 0, 0, 0, loc), loc
}

// relativeBanner is the genuine Codex relative-countdown banner (openai/codex#3031):
// it carries its own reset ("try again in 4 days 2 hours 46 minutes.") and is
// the banner the post-banner-prose hijack once overrode.
const codexRelativeBanner = "■ You've hit your usage limit, try again in 4 days 2 hours 46 minutes."

func TestCodexResetIgnoresPostBannerAbsoluteProse(t *testing.T) {
	now, _ := codexNow(t)
	det := NewLimitDetector(nil)

	// Baseline: the relative banner alone parses its own countdown.
	wantReset := now.Add(4*24*time.Hour + 2*time.Hour + 46*time.Minute).UTC()
	wantEvidence := "try again in 4 days 2 hours 46 minutes."
	baseline := det.Sight(codexRelativeBanner, tmux.ProgramCodex, now)
	if !baseline.Hit || !baseline.HasResetTime {
		t.Fatalf("baseline: expected hit with reset, got %+v", baseline)
	}
	if !baseline.ResetAt.Equal(wantReset) {
		t.Fatalf("baseline resetAt = %v, want %v", baseline.ResetAt.UTC(), wantReset)
	}
	if baseline.Evidence != wantEvidence {
		t.Fatalf("baseline evidence = %q, want %q", baseline.Evidence, wantEvidence)
	}

	// The same banner immediately followed by an agent-reply line whose "try
	// again at 9am" the old absolute-first, unbounded scan adopted (resolving
	// to a spent 9:00am the same day). The banner's own relative countdown
	// must stand; the prose must not move the reset or change the evidence.
	withProse := codexRelativeBanner + "\nI will try again at 9am tomorrow if you want."
	s := det.Sight(withProse, tmux.ProgramCodex, now)
	if !s.HasResetTime {
		t.Fatalf("prose case: expected the banner's own reset to still parse, got %+v", s)
	}
	if !s.ResetAt.Equal(wantReset) {
		t.Fatalf("prose hijacked the reset time: resetAt = %v, want %v (the banner's own countdown)", s.ResetAt.UTC(), wantReset)
	}
	if s.Evidence != wantEvidence {
		t.Fatalf("prose hijacked the evidence: evidence = %q, want %q", s.Evidence, wantEvidence)
	}
}

func TestCodexResetIgnoresPostBannerRelativeProse(t *testing.T) {
	now, _ := codexNow(t)
	det := NewLimitDetector(nil)
	wantReset := now.Add(4*24*time.Hour + 2*time.Hour + 46*time.Minute).UTC()
	wantEvidence := "try again in 4 days 2 hours 46 minutes."

	// A post-banner relative-countdown sentence ("I will try again in 5
	// minutes.") must not override the banner's own longer countdown.
	withProse := codexRelativeBanner + "\nSure, I will try again in 5 minutes."
	s := det.Sight(withProse, tmux.ProgramCodex, now)
	if !s.HasResetTime {
		t.Fatalf("expected the banner's own reset to parse, got %+v", s)
	}
	if !s.ResetAt.Equal(wantReset) {
		t.Fatalf("relative prose hijacked the reset time: resetAt = %v, want %v", s.ResetAt.UTC(), wantReset)
	}
	if s.Evidence != wantEvidence {
		t.Fatalf("relative prose hijacked the evidence: evidence = %q, want %q", s.Evidence, wantEvidence)
	}
}

func TestCodexResetDoesNotFabricateFromNoResetBannerAndProse(t *testing.T) {
	now, _ := codexNow(t)
	det := NewLimitDetector(nil)

	// A banner with no parseable reset phrase degrades to hit=true,
	// hasResetTime=false. Post-banner prose containing "try again at 9am"
	// must NOT fabricate a reset — the unbounded scan once did, minting a
	// 9:00am reset (already past) from "ok, I will try again at 9am tomorrow
	// then." and triggering an immediate auto-resume re-send.
	noResetBanner := "■ You've hit your usage limit."
	s := det.Sight(noResetBanner, tmux.ProgramCodex, now)
	if !s.Hit {
		t.Fatalf("the banner must still detect: %+v", s)
	}
	if s.HasResetTime || s.Evidence != "" || !s.ResetAt.IsZero() {
		t.Fatalf("a no-reset banner must degrade to hit=true, hasResetTime=false, got %+v", s)
	}

	withProse := noResetBanner + "\nok, I will try again at 9am tomorrow then."
	s = det.Sight(withProse, tmux.ProgramCodex, now)
	if !s.Hit {
		t.Fatalf("the banner must still detect with prose present: %+v", s)
	}
	if s.HasResetTime {
		t.Fatalf("post-banner prose fabricated a reset time: %+v", s)
	}
	if s.Evidence != "" {
		t.Fatalf("post-banner prose fabricated evidence: %q", s.Evidence)
	}
	if !s.ResetAt.IsZero() {
		t.Fatalf("post-banner prose fabricated a reset instant: %v", s.ResetAt)
	}
}

func TestCodexResetIgnoresProseAfterBlankLineAndComposer(t *testing.T) {
	now, _ := codexNow(t)
	det := NewLimitDetector(nil)
	wantReset := now.Add(4*24*time.Hour + 2*time.Hour + 46*time.Minute).UTC()
	wantEvidence := "try again in 4 days 2 hours 46 minutes."

	// The realistic shape: the banner, a blank row, the Codex composer, and
	// then the agent's reply after a resume. The composer line and the
	// reply both sit outside the banner's own message rows.
	pane := strings.Join([]string{
		codexRelativeBanner,
		"",
		"› Ask Codex to do anything",
		"I will try again at 9am tomorrow if you want.",
	}, "\n")
	s := det.Sight(pane, tmux.ProgramCodex, now)
	if !s.HasResetTime {
		t.Fatalf("expected the banner's own reset to parse, got %+v", s)
	}
	if !s.ResetAt.Equal(wantReset) {
		t.Fatalf("resetAt = %v, want %v", s.ResetAt.UTC(), wantReset)
	}
	if s.Evidence != wantEvidence {
		t.Fatalf("evidence = %q, want %q", s.Evidence, wantEvidence)
	}
}

func TestCodexResetAbsoluteBannerLeftmostBeatsLaterProse(t *testing.T) {
	now, _ := codexNow(t)
	det := NewLimitDetector(nil)

	// The verbatim #4718 banner (column-0 wrapped continuation, absolute
	// reset) followed by prose containing a later "try again at 11pm
	// tonight". The banner's own absolute phrase is the leftmost match, so
	// it wins — this is the bug report's counter-check: leftmost-match
	// keeps the in-banner phrase ahead of the prose, so the genuine reset
	// stands.
	banner := "■ You've hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to\n" +
		"purchase more credits or try again at Sep 20th, 2026 9:16 AM."
	wantReset := time.Date(2026, 9, 20, 9, 16, 0, 0, now.Location()).UTC()
	wantEvidence := "try again at Sep 20th, 2026 9:16 AM"

	withProse := banner + "\nI will try again at 11pm tonight."
	s := det.Sight(withProse, tmux.ProgramCodex, now)
	if !s.HasResetTime {
		t.Fatalf("expected the banner's own absolute reset to parse, got %+v", s)
	}
	if !s.ResetAt.Equal(wantReset) {
		t.Fatalf("later prose moved the reset: resetAt = %v, want %v", s.ResetAt.UTC(), wantReset)
	}
	if s.Evidence != wantEvidence {
		t.Fatalf("later prose changed the evidence: evidence = %q, want %q", s.Evidence, wantEvidence)
	}
}

func TestCodexResetComposerDraftDoesNotFabricate(t *testing.T) {
	now, _ := codexNow(t)
	det := NewLimitDetector(nil)

	// A no-reset banner followed by a composer draft (the user typed, but
	// has not sent, "try again at 9am" in the composer). The composer row
	// ends the banner's message even without a preceding blank row, so the
	// draft supplies no reset.
	noResetBanner := "■ You've hit your usage limit. Upgrade your plan for more."
	pane := noResetBanner + "\n› I will try again at 9am tomorrow"
	s := det.Sight(pane, tmux.ProgramCodex, now)
	if !s.Hit {
		t.Fatalf("the banner must still detect: %+v", s)
	}
	if s.HasResetTime || s.Evidence != "" {
		t.Fatalf("a composer draft fabricated a reset: %+v", s)
	}
}

func TestCodexResetWrappedAbsoluteBannerStillParses(t *testing.T) {
	// Regression guard: the bound must still admit the banner's own wrapped
	// continuation (the #4718 verbatim shape and the #4226 indented shape),
	// whose prior row ends mid-sentence ("…usage to") — not treat it as
	// prose and drop the reset.
	now, _ := codexNow(t)
	det := NewLimitDetector(nil)

	verbatim := "■ You've hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to\n" +
		"purchase more credits or try again at Sep 20th, 2026 9:16 AM."
	indented := "■ You've hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to\n" +
		"  purchase more credits or try again at Sep 17th, 2026 1:34 PM."
	wantVerbatim := time.Date(2026, 9, 20, 9, 16, 0, 0, now.Location()).UTC()
	wantIndented := time.Date(2026, 9, 17, 13, 34, 0, 0, now.Location()).UTC()

	for _, tc := range []struct {
		name   string
		pane   string
		want   time.Time
		wantEv string
	}{
		{"verbatim #4718 column-0 continuation", verbatim, wantVerbatim, "try again at Sep 20th, 2026 9:16 AM"},
		{"#4226 indented continuation", indented, wantIndented, "try again at Sep 17th, 2026 1:34 PM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := det.Sight(tc.pane, tmux.ProgramCodex, now)
			if !s.HasResetTime {
				t.Fatalf("the banner's own wrapped reset must still parse: %+v", s)
			}
			if !s.ResetAt.Equal(tc.want) {
				t.Fatalf("resetAt = %v, want %v", s.ResetAt.UTC(), tc.want)
			}
			if s.Evidence != tc.wantEv {
				t.Fatalf("evidence = %q, want %q", s.Evidence, tc.wantEv)
			}
		})
	}
}

func TestCodexResetWrappedMultiSentenceBannerParses(t *testing.T) {
	// Regression guard for the chatgpt-codex P2 finding: a narrow pane wrapping
	// a multi-sentence Codex banner immediately after "You've hit your usage
	// limit." must still parse the wrapped reset sentence. The supported Codex
	// banners in task/limit_test.go are multi-sentence, so a sentence-end
	// period cannot establish the message boundary — the wrapped "Please try
	// again at <time>." (5h) and "You can try again at <date> <time>." (weekly)
	// continuations must be absorbed, not treated as a different speaker's row
	// and dropped. The single-line shapes (task/limit_test.go) already cover
	// the unwrapped parse; this pins the wrapped shape end-to-end.
	now, _ := codexNow(t)
	det := NewLimitDetector(nil)

	for _, tc := range []struct {
		name   string
		pane   string
		want   time.Time
		wantEv string
	}{
		{
			name:   "5h time-only banner wrapped after the first sentence",
			pane:   "■ You've hit your usage limit.\nPlease try again at 6:34 AM.",
			want:   time.Date(2026, 7, 4, 6, 34, 0, 0, now.Location()).UTC(),
			wantEv: "try again at 6:34 AM",
		},
		{
			name:   "weekly date+time banner wrapped after the first sentence",
			pane:   "■ You've hit your usage limit.\nYou can try again at Jul 25th, 2026 5:55 PM.",
			want:   time.Date(2026, 7, 25, 17, 55, 0, 0, now.Location()).UTC(),
			wantEv: "try again at Jul 25th, 2026 5:55 PM",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := det.Sight(tc.pane, tmux.ProgramCodex, now)
			if !s.HasResetTime {
				t.Fatalf("a wrapped multi-sentence banner must still parse its reset: %+v", s)
			}
			if !s.ResetAt.Equal(tc.want) {
				t.Fatalf("wrapped resetAt = %v, want %v", s.ResetAt.UTC(), tc.want)
			}
			if s.Evidence != tc.wantEv {
				t.Fatalf("wrapped evidence = %q, want %q", s.Evidence, tc.wantEv)
			}
		})
	}
}

// TestCodexBannerMessageBoundary pins codexBannerMessage's row-boundary rules
// directly: the bound is the message boundary (a blank row, the composer/prompt
// glyph, or a row that opens a different speaker's turn — a first-person
// subject pronoun — not the gutter's text column, because Codex wraps its
// continuation at column 0 (#4718). Terminal punctuation alone does NOT bound
// the message: the supported Codex banners are multi-sentence, and a narrow
// pane wrapping one immediately after "You've hit your usage limit." must
// still absorb the wrapped reset sentence.
func TestCodexBannerMessageBoundary(t *testing.T) {
	cases := []struct {
		name    string
		rowLead string
		content string
		want    string
	}{
		{
			name:    "single row, no continuation",
			rowLead: "■ ",
			content: "You've hit your usage limit, try again in 4 days 2 hours 46 minutes.",
			want:    "You've hit your usage limit, try again in 4 days 2 hours 46 minutes.",
		},
		{
			name:    "column-0 continuation after a mid-sentence row (#4718 verbatim)",
			rowLead: "■ ",
			content: "You've hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to\n" +
				"purchase more credits or try again at Sep 20th, 2026 9:16 AM.\n\nlater row",
			want: "You've hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to " +
				"purchase more credits or try again at Sep 20th, 2026 9:16 AM.",
		},
		{
			name:    "indented continuation after a mid-sentence row (#4226)",
			rowLead: "■ ",
			content: "You've hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to\n" +
				"  purchase more credits or try again at Sep 17th, 2026 1:34 PM.",
			want: "You've hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to " +
				"purchase more credits or try again at Sep 17th, 2026 1:34 PM.",
		},
		{
			name:    "blank row ends the message",
			rowLead: "■ ",
			content: "You've hit your usage limit, try again in 4 days 2 hours 46 minutes.\n\nI will try again at 9am tomorrow.",
			want:    "You've hit your usage limit, try again in 4 days 2 hours 46 minutes.",
		},
		{
			name:    "composer row ends the message without a blank row",
			rowLead: "■ ",
			content: "You've hit your usage limit. Upgrade your plan for more.\n› I will try again at 9am tomorrow",
			want:    "You've hit your usage limit. Upgrade your plan for more.",
		},
		{
			name:    "a row after a sentence-closing row is a new speaker's row",
			rowLead: "■ ",
			content: "You've hit your usage limit.\nok, I will try again at 9am tomorrow then.",
			want:    "You've hit your usage limit.",
		},
		{
			name:    "a sentence-ending row does NOT bound when the next row is the banner's own wrapped reset sentence",
			rowLead: "■ ",
			content: "You've hit your usage limit.\nPlease try again at 6:34 AM.",
			want:    "You've hit your usage limit. Please try again at 6:34 AM.",
		},
		{
			name:    "a sentence-ending row does NOT bound for the weekly You-can continuation",
			rowLead: "■ ",
			content: "You've hit your usage limit.\nYou can try again at Jul 25th, 2026 5:55 PM.",
			want:    "You've hit your usage limit. You can try again at Jul 25th, 2026 5:55 PM.",
		},
		{
			name:    "Ultra-tier composer glyph ends the message",
			rowLead: "■ ",
			content: "You've hit your usage limit. Upgrade your plan for more.\n» I will try again at 9am",
			want:    "You've hit your usage limit. Upgrade your plan for more.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := codexBannerMessage(tc.rowLead, tc.content)
			if got != tc.want {
				t.Fatalf("codexBannerMessage = %q, want %q", got, tc.want)
			}
		})
	}
}
