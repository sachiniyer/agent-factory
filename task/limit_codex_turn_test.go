package task

import (
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// #8887: a codex usage-limit banner with a later submitted prompt and a
// finished turn below it is history, not a current wall. These screens are
// the issue's, top to bottom: codex's `■` error cell with a wrapped date, a
// submitted `›` prompt, `▸ Worked for …`, an answer, and the idle `»`
// composer between rules.

const codexOldBanner = "■ You’ve hit your usage limit. Visit https://chatgpt.com/settings/usage to purchase more credits or try again at Dec\n" +
	"21st, 2026 2:56 PM.\n"

const codexIdleComposer = "──────────────────────────────────────────────────\n" +
	"» Ask Codex to do anything\n" +
	"──────────────────────────────────────────────────\n" +
	"  GPT-6.3-Astra ultra · ~/project · Continue handed-off task\n"

func codexTurnNow() time.Time {
	return time.Date(2026, 12, 27, 14, 34, 0, 0, time.UTC)
}

func codexIssue8887Screen() string {
	return "    ▸ Explored files · ran 12 commands\n" +
		codexOldBanner +
		"\n" +
		"› [Agent Factory] Handed off from codex account \"a\" to codex account \"b\". Continue the same task.\n" +
		"  This conversation continues after an account handoff: …\n" +
		"\n" +
		"▸ Worked for 1m 38s • 02:32\n" +
		"\n" +
		"• Everything is complete. The report was sent.\n" +
		"\n" +
		codexIdleComposer
}

func TestCodexBannerAboveFinishedTurnIsHistory(t *testing.T) {
	det := NewLimitDetector(nil)
	if s := det.Sight(codexIssue8887Screen(), tmux.ProgramCodex, codexTurnNow()); s.Hit {
		t.Fatalf("banner above a submitted prompt and its finished turn read as a current limit: %+v", s)
	}
	// The older codex look: `›` composer, "Worked for … —" separator.
	older := codexOldBanner + "\n" +
		"› continue the task\n" +
		"\n" +
		"  Worked for 1m 32s — 02:01\n" +
		"\n" +
		"• Done.\n" +
		"\n" +
		"› Ask Codex to do anything\n"
	if s := det.Sight(older, tmux.ProgramCodex, codexTurnNow()); s.Hit {
		t.Fatalf("older codex look: banner above a finished turn read as a current limit: %+v", s)
	}
	// A turn that is still running below the banner: codex accepted the
	// prompt, so the banner above it is history too.
	working := codexOldBanner + "\n" +
		"› continue the task\n" +
		"\n" +
		"• Working (3s • esc to interrupt)\n" +
		"\n" +
		codexIdleComposer
	if s := det.Sight(working, tmux.ProgramCodex, codexTurnNow()); s.Hit {
		t.Fatalf("banner above a running turn read as a current limit: %+v", s)
	}
}

func TestCodexBannerBelowNewestPromptStillParks(t *testing.T) {
	det := NewLimitDetector(nil)
	now := codexTurnNow()
	fresh := "■ You've hit your usage limit. Upgrade to Pro, or try again in 2 hours 5 minutes.\n"
	cases := map[string]string{
		// The prompt codex refused: the new banner sits right below it.
		"banner directly below the prompt": codexIssue8887Screen()[:strings.Index(codexIssue8887Screen(), "──")] +
			"› continue\n\n" + fresh + "\n" + codexIdleComposer,
		// A wall that lands mid-turn, after some output of the turn.
		"banner after partial output": codexOldBanner + "\n› go on\n\n• Reading files\n" + fresh + "\n" + codexIdleComposer,
		// No submitted prompt at all: today's reading.
		"no prompt below": "• some answer\n\n" + fresh + "\n" + codexIdleComposer,
		// A draft in the composer is not a submitted prompt.
		"draft in composer": fresh + "\n› continue the task\n",
	}
	for name, screen := range cases {
		s := det.Sight(screen, tmux.ProgramCodex, now)
		if !s.Hit || !s.HasResetTime || s.Evidence != "try again in 2 hours 5 minutes." {
			t.Errorf("%s: want a current limit with the new banner's reset, got %+v", name, s)
		}
	}
}

func TestCodexQuotedBannerInAnswerIsNotALimit(t *testing.T) {
	det := NewLimitDetector(nil)
	// The agent quotes the banner in its answer to the newest prompt: the
	// answer's rows are indented under its `•`, so they are not codex's
	// error cell.
	screen := "› what did the old error say?\n\n" +
		"▸ Worked for 4s • 00:04\n\n" +
		"• It said:\n" +
		"  You've hit your usage limit. Please try again at 6:34 AM.\n" +
		"  ■ You've hit your usage limit.\n\n" +
		codexIdleComposer
	if s := det.Sight(screen, tmux.ProgramCodex, codexTurnNow()); s.Hit {
		t.Fatalf("a banner quoted in the answer read as a limit: %+v", s)
	}
	// The answer's text cannot hide a real wall printed after it.
	real := screen[:strings.Index(screen, "──")] + "› next\n\n■ You've hit your usage limit.\n\n" + codexIdleComposer
	if s := det.Sight(real, tmux.ProgramCodex, codexTurnNow()); !s.Hit {
		t.Fatalf("a real banner below the newest prompt was hidden by the answer above it: %+v", s)
	}
}
