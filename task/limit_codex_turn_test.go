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

// Review P3 1: a composer draft with a line reading "Worked for …" must not
// make the composer a submitted prompt and hide the wall above it. Nothing at
// or below the bottom-most `›`/`»` row counts as a turn.
func TestCodexComposerDraftCannotHideWall(t *testing.T) {
	screen := codexOldBanner + "\n" +
		"› I think it\n" +
		"  Worked for 3 hours yesterday\n"
	if s := NewLimitDetector(nil).Sight(screen, tmux.ProgramCodex, codexTurnNow()); !s.Hit {
		t.Fatalf("a draft line in the composer hid the wall above it: %+v", s)
	}
}

// Review P3 2: below the newest prompt any unindented banner row counts — a
// column-0 banner alone or behind any error-cell lead marker — while the
// indented rows of an answer or a tool cell do not.
func TestCodexBannerBelowPromptAnyUnindentedLead(t *testing.T) {
	det := NewLimitDetector(nil)
	turn := "› go on\n\n▸ Worked for 2s • 00:02\n\n• Reading files\n"
	for _, row := range []string{
		"■ You've hit your usage limit.",
		"⚠ You've hit your usage limit.",
		"✗ You've hit your usage limit.",
		"You've hit your usage limit.",
	} {
		screen := turn + row + "\n\n" + codexIdleComposer
		if s := det.Sight(screen, tmux.ProgramCodex, codexTurnNow()); !s.Hit {
			t.Errorf("%q below the newest prompt: want a limit, got %+v", row, s)
		}
	}
	for _, row := range []string{
		"  ⚠ You've hit your usage limit.",
		"■ ⚠ You've hit your usage limit.", // one lead rune, not two
		"    ▸ Running echo\n      You've hit your usage limit.",
	} {
		screen := turn + row + "\n\n" + codexIdleComposer
		if s := det.Sight(screen, tmux.ProgramCodex, codexTurnNow()); s.Hit {
			t.Errorf("indented %q below the newest prompt: want no limit, got %+v", row, s)
		}
	}
}

// Review P3 3: each turn-row shape and the `»` prompt glyph on its own, and a
// limit_patterns override, which keeps the history rule but not the
// unindented-row rule (its regex decides where it may match).
func TestCodexTurnShapesAndOverride(t *testing.T) {
	det := NewLimitDetector(nil)
	for name, below := range map[string]string{
		"only a ▸ cell":           "› go on\n\n▸ Ran 3 commands\n",
		"only the Worked for row": "› go on\n\n  Worked for 9s — 00:09\n",
		"a submitted » prompt":    "» go on\n\n• Done.\n",
	} {
		screen := codexOldBanner + "\n" + below + "\n" + codexIdleComposer
		if s := det.Sight(screen, tmux.ProgramCodex, codexTurnNow()); s.Hit || !s.Superseded {
			t.Errorf("%s: want the wall superseded, got %+v", name, s)
		}
	}
	override := NewLimitDetector(map[string]string{tmux.ProgramCodex: `usage limit`})
	if s := override.Sight(codexIssue8887Screen(), tmux.ProgramCodex, codexTurnNow()); s.Hit {
		t.Errorf("override: a wall above a finished turn is history too, got %+v", s)
	}
	quoted := "› go on\n\n• It said:\n  You've hit your usage limit.\n\n" + codexIdleComposer
	if s := override.Sight(quoted, tmux.ProgramCodex, codexTurnNow()); !s.Hit {
		t.Errorf("override: its own regex decides where it matches below the prompt, got %+v", s)
	}
}

// #8887 comment: on the real session af sent `continue` twice, the second
// after the old banner re-parked a session it had just prompted. These are the
// screens right after af's `continue`.
func TestCodexScreenAfterResumeSend(t *testing.T) {
	det := NewLimitDetector(nil)
	beforeComposer := codexIssue8887Screen()[:strings.Index(codexIssue8887Screen(), "──")]
	// The issue's shape: an earlier finished turn already sits below the
	// banner, so whether codex has drawn a turn row for `continue` yet does
	// not matter — the banner stays history and nothing re-parks.
	for name, after := range map[string]string{
		"submitted, no turn row yet": "› continue\n\n",
		"turn started":               "› continue\n\n• Working (1s • esc to interrupt)\n\n",
	} {
		if s := det.Sight(beforeComposer+after+codexIdleComposer, tmux.ProgramCodex, codexTurnNow()); s.Hit {
			t.Errorf("%s: the old banner re-read as a current limit: %+v", name, s)
		}
	}
	// The residual: a banner that is the newest thing on screen before af's
	// `continue` still reads as current until codex draws a turn row.
	wall := codexOldBanner + "\n› continue\n\n" + codexIdleComposer
	if s := det.Sight(wall, tmux.ProgramCodex, codexTurnNow()); !s.Hit {
		t.Errorf("a wall with only a just-submitted prompt below it: want today's reading (a limit), got %+v", s)
	}
}
