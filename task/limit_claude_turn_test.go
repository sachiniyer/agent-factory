package task

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// #8890: a claude usage-limit message with a later submitted `❯` prompt and a
// finished turn below it is history, not a current wall. The screens are
// spliced from the real claude fixtures (task/testdata, Claude Code 2.1.305,
// ANSI styling kept): the limited turn of claude_usage_limit.ansi, the
// finished turn of claude_idle_after_turn.ansi, and its idle boxed composer.

// claudeFixtureRows returns rows [from, to) of a task/testdata fixture, each
// with its newline.
func claudeFixtureRows(t *testing.T, name string, from, to int) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	rows := strings.SplitAfter(string(raw), "\n")
	return strings.Join(rows[from:to], "")
}

// claudeLimitedTurn is the header, the submitted prompt, the turn and its
// `⎿  Claude usage limit reached…` row.
func claudeLimitedTurn(t *testing.T) string {
	return claudeFixtureRows(t, "claude_usage_limit.ansi", 0, 13)
}

// claudeFinishedTurn is a submitted `❯` prompt (styled as claude styles it),
// two `●` cells and the `✻ … · done` line.
func claudeFinishedTurn(t *testing.T, prompt string) string {
	return "\n\x1b[48;5;237m❯ \x1b[38;5;231m" + prompt + "\x1b[39m\x1b[49m\n" +
		claudeFixtureRows(t, "claude_idle_after_turn.ansi", 7, 15)
}

// claudeIdleComposer is the idle boxed composer (`❯ ` between rules) and
// the footer.
func claudeIdleComposer(t *testing.T) string {
	return claudeFixtureRows(t, "claude_idle_after_turn.ansi", 35, 41)
}

const claudeHandoffPrompt = `[Agent Factory] Handed off from claude account "a" to claude account "b". Continue the same task.`

// claudeSightingBrief is the part of a sighting a failure message needs.
func claudeSightingBrief(s LimitSighting) string {
	return fmt.Sprintf("Hit=%v Superseded=%v BannerCount=%d Evidence=%q ResetAt=%s", s.Hit, s.Superseded, s.BannerCount, s.Evidence, s.ResetAt.Format(time.RFC3339))
}

func claudeTurnNow() time.Time {
	return time.Date(2026, 12, 27, 14, 34, 0, 0, time.UTC)
}

func TestClaudeLimitAboveFinishedTurnIsHistory(t *testing.T) {
	det := NewLimitDetector(nil)
	for name, screen := range map[string]string{
		"after an account change": claudeLimitedTurn(t) + claudeFinishedTurn(t, claudeHandoffPrompt) + claudeIdleComposer(t),
		"after a resume":          claudeLimitedTurn(t) + claudeFinishedTurn(t, "continue") + claudeIdleComposer(t),
		"the older look": "> fix the flaky test\n" +
			"  ⎿  You've hit your 5-hour limit · resets 9:40am (America/Los_Angeles)\n\n" +
			"> continue\n⏺ Done — the suite passes.\n\n> ",
		"two finished turns below": claudeLimitedTurn(t) + claudeFinishedTurn(t, claudeHandoffPrompt) +
			claudeFinishedTurn(t, "and the docs") + claudeIdleComposer(t),
	} {
		s := det.Sight(screen, tmux.ProgramClaude, claudeTurnNow())
		if s.Hit || !s.Superseded {
			t.Errorf("%s: a limit above a later submitted prompt and its finished turn read as current: %s", name, claudeSightingBrief(s))
		}
	}
}

// A real limit below the newest submitted prompt parks at once, whatever sits
// above it or around it.
func TestClaudeLimitBelowNewestPromptStillHits(t *testing.T) {
	det := NewLimitDetector(nil)
	refused := "\n\x1b[48;5;237m❯ \x1b[38;5;231mcontinue\x1b[39m\x1b[49m\n" +
		"  ⎿  You've hit your 5-hour limit · resets 9:40am (America/Los_Angeles)\n"
	for name, tc := range map[string]struct {
		screen string
		count  int
	}{
		"the real fixture, mid-turn": {
			screen: claudeFixtureRows(t, "claude_usage_limit.ansi", 0, 41), count: 1,
		},
		"refused directly below the newest prompt": {
			screen: claudeFinishedTurn(t, "earlier work") + refused + claudeIdleComposer(t), count: 1,
		},
		"a second wall below an old one and a finished turn": {
			screen: claudeLimitedTurn(t) + claudeFinishedTurn(t, claudeHandoffPrompt) + refused + claudeIdleComposer(t), count: 2,
		},
		"the native wait footer below the composer": {
			screen: claudeLimitedTurn(t) + claudeFinishedTurn(t, "continue") + claudeRule + "\n❯ \n" + claudeRule + "\n" +
				"  ⚠ Usage limit reached · limit resets 1pm\n", count: 2,
		},
		"a draft in the composer with a column-0 `●` row": {
			screen: claudeLimitedTurn(t) + claudeRule + "\n❯ looks done to me\n● really\n" + claudeRule + "\n" + claudeFooter + "\n", count: 1,
		},
		"a permission menu below the wall": {
			screen: claudeLimitedTurn(t) + claudeRule + "\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n", count: 1,
		},
		"a menu row at column 0 below the wall": {
			screen: claudeLimitedTurn(t) + claudeRule + "\n❯ 1. Yes\n  2. No\n", count: 1,
		},
		"tool output quoting a prompt and a turn above the wall": {
			screen: "❯ run the logs script\n● Reading the log.\n  ⎿  ❯ hello\n     ● hi there\n" +
				"  ⎿  You've hit your 5-hour limit · resets 9:40am (America/Los_Angeles)\n" + claudeIdleComposer(t), count: 1,
		},
		"an answer quoting the message above the real one": {
			screen: claudeFinishedTurn(t, "what did the banner say") +
				"  You've hit your 5-hour limit is what it printed.\n" + refused + claudeIdleComposer(t), count: 2,
		},
		"the capture cut off above the prompt": {
			screen: claudeFixtureRows(t, "claude_usage_limit.ansi", 8, 41), count: 1,
		},
		"the capture cut off at the wall": {
			screen: claudeFixtureRows(t, "claude_usage_limit.ansi", 12, 41), count: 1,
		},
	} {
		s := det.Sight(tc.screen, tmux.ProgramClaude, claudeTurnNow())
		if !s.Hit || s.Superseded {
			t.Errorf("%s: a current limit was missed: %s", name, claudeSightingBrief(s))
			continue
		}
		if s.BannerCount != tc.count {
			t.Errorf("%s: BannerCount = %d, want %d (every banner on screen, history included)", name, s.BannerCount, tc.count)
		}
	}
}

// A turn that has not drawn a `●` cell yet is not proof that claude accepted
// the prompt: the reading stays today's.
func TestClaudeLimitWithoutLaterTurnKeepsTodaysReading(t *testing.T) {
	det := NewLimitDetector(nil)
	for name, screen := range map[string]string{
		"submitted, nothing drawn yet": claudeLimitedTurn(t) + "\n❯ continue\n" + claudeIdleComposer(t),
		"submitted, spinner only":      claudeLimitedTurn(t) + "\n❯ continue\n\n✶ Thinking… (3s · esc to interrupt)\n" + claudeIdleComposer(t),
		"no composer captured":         claudeLimitedTurn(t) + claudeFinishedTurn(t, "continue"),
	} {
		if s := det.Sight(screen, tmux.ProgramClaude, claudeTurnNow()); !s.Hit {
			t.Errorf("%s: want today's reading (a limit), got %s", name, claudeSightingBrief(s))
		}
	}
}
