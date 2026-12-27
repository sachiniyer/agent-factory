package task

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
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

// The Codex finding on #8889, for claude: a resumed claude turn that hits a
// second wall with the same reset phrase is a new wall, not residue of the
// first — through the real path: Sight, park, the resume's clear, Sight
// again, then the residue verdict. The history filter must not shrink the
// count that tells the two apart.
func TestClaudeSecondWallSamePhraseIsNotResidue(t *testing.T) {
	const wall = "  ⎿  You've hit your 5-hour limit · resets in 2 hours\n"
	turn := "\n❯ continue\n\n● Picking up where I stopped.\n"
	for name, tc := range map[string]struct{ first, second string }{
		"first wall at the top of the pane": {
			first:  wall + claudeIdleComposer(t),
			second: wall + turn + wall + claudeIdleComposer(t),
		},
		"first wall below other output": {
			first:  "❯ fix the flaky test\n● Running the suite.\n" + wall + claudeIdleComposer(t),
			second: "❯ fix the flaky test\n● Running the suite.\n" + wall + turn + wall + claudeIdleComposer(t),
		},
	} {
		t.Run(name, func(t *testing.T) {
			det := NewLimitDetector(nil)
			now := time.Now().Add(-3 * time.Hour) // the residue verdict reads the real clock
			inst := &session.Instance{Title: "s", Program: tmux.ProgramClaude}
			s1 := det.Sight(tc.first, tmux.ProgramClaude, now)
			if !s1.Hit {
				t.Fatalf("first wall: want a limit, got %s", claudeSightingBrief(s1))
			}
			inst.SetLimitReachedAtEvidence(s1.ResetAt, s1.Evidence,
				session.LimitBanner{Prefix: s1.BannerPrefix, Count: s1.BannerCount}, false)
			now = time.Now()
			inst.ClearLimitReachedSent()

			s2 := det.Sight(tc.second, tmux.ProgramClaude, now)
			if !s2.Hit || s2.Evidence != s1.Evidence || s2.BannerCount != 2 {
				t.Fatalf("second wall: want a limit with the same phrase and both banners counted, got %s", claudeSightingBrief(s2))
			}
			residue, _ := inst.LimitSightingIsResidue(now, s2.BannerPrefix, s2.BannerCount,
				s2.Evidence, s2.BannerText, s2.DatedReset(), false)
			if residue {
				t.Fatalf("the second wall was read as residue of the first: first=%s second=%s", claudeSightingBrief(s1), claudeSightingBrief(s2))
			}
			// Control: the first wall alone, after its reset, is residue.
			if residue, _ := inst.LimitSightingIsResidue(now, s1.BannerPrefix, s1.BannerCount,
				s1.Evidence, s1.BannerText, s1.DatedReset(), false); !residue {
				t.Fatal("control: the first wall re-read after its reset must be residue")
			}
		})
	}
}

// Only a superseded claude screen carries the sighting the transcript can
// reinstate; codex keeps #8889's plain miss.
func TestSupersededStandingSighting(t *testing.T) {
	det := NewLimitDetector(nil)
	claude := det.Sight(claudeLimitedTurn(t)+claudeFinishedTurn(t, "continue")+claudeIdleComposer(t), tmux.ProgramClaude, claudeTurnNow())
	standing, ok := claude.Standing()
	if !claude.Superseded || !ok || !standing.Hit || standing.BannerCount != 1 || standing.Evidence == "" {
		t.Fatalf("claude: want a superseded miss carrying the standing hit, got %s / %s (ok=%v)", claudeSightingBrief(claude), claudeSightingBrief(standing), ok)
	}
	codex := det.Sight(codexIssue8887Screen(), tmux.ProgramCodex, codexTurnNow())
	if _, ok := codex.Standing(); !codex.Superseded || ok {
		t.Fatalf("codex: want #8889's plain superseded miss, got %s (standing=%v)", claudeSightingBrief(codex), ok)
	}
	if hit := det.Sight(claudeFixtureRows(t, "claude_usage_limit.ansi", 0, 41), tmux.ProgramClaude, claudeTurnNow()); hit.Superseded {
		t.Fatal("a hit is never superseded")
	} else if _, ok := hit.Standing(); ok {
		t.Fatal("a hit carries no standing sighting")
	}
}

// standingTarget is a ReadinessTarget whose transcript answers standing; the
// rest of the interface is never called by limitParkError.
type standingTarget struct {
	ReadinessTarget
	standing bool
}

func (s standingTarget) ClaudeRefusalStanding(time.Time) bool { return s.standing }

// The task-run park reads the same overrule as the daemon poll: a transcript
// showing a standing refusal for this run parks a screen that reads the
// message as history; without that evidence the screen's reading stands.
func TestLimitParkErrorClaudeTranscriptOverrulesHistory(t *testing.T) {
	det := NewLimitDetector(nil)
	screen := claudeLimitedTurn(t) + claudeFinishedTurn(t, claudeHandoffPrompt) + claudeIdleComposer(t)
	if err := limitParkError(det, screen, tmux.ProgramClaude, standingTarget{standing: true}); err == nil {
		t.Fatal("a standing transcript refusal must park the task run")
	}
	if err := limitParkError(det, screen, tmux.ProgramClaude, standingTarget{}); err != nil {
		t.Fatalf("no standing refusal: the message is history, got %v", err)
	}
	if err := limitParkError(det, screen, tmux.ProgramClaude, nil); err != nil {
		t.Fatalf("no transcript: the screen's reading stands, got %v", err)
	}
}
