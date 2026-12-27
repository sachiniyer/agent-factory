package task

import (
	"strings"
	"unicode/utf8"

	xansi "github.com/charmbracelet/x/ansi"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// currentMatches drops the banner matches a later turn has made history: codex
// (codexCurrentMatches, #8887) and claude (claudeCurrentMatches, #8890). Every
// other agent's matches are returned unchanged.
func currentMatches(content, agent string, matches [][]int, cellOnly bool) [][]int {
	if len(matches) == 0 {
		return matches
	}
	switch agent {
	case tmux.ProgramCodex:
		return codexCurrentMatches(content, matches, cellOnly)
	case tmux.ProgramClaude:
		return claudeCurrentMatches(content, matches)
	}
	return matches
}

// Standing is the sighting a superseded claude screen would have given
// without the history rule, for a caller whose stronger evidence — the
// session's own transcript showing a standing refusal for this run and
// account (session.Instance.ClaudeTranscriptWall) — overrules the screen's
// "history" (#8890). ok is false for any other sighting.
func (s LimitSighting) Standing() (LimitSighting, bool) {
	if s.standing == nil {
		return LimitSighting{}, false
	}
	return *s.standing, true
}

// claudeCurrentMatches drops the claude banner matches that sit above the
// newest submitted prompt (#8890). Claude keeps its conversation on screen,
// and `claude --resume` redraws it, so an old limit message stays visible
// above every prompt sent after it: a wall the account has since passed, or
// another account's wall after a handoff.
//
//   - The newest submitted prompt is the latest column-0 `❯`/`>` row with one
//     of claude's own turn cells below it: a `●`/`⏺` row at column 0.
//   - The bottom-most `❯`/`>` row (or the older boxed `│ >` row) is the
//     composer or a menu, so nothing at or below it counts as a turn: a draft
//     cannot make the composer a submitted prompt and hide the wall above it.
//   - A message above that prompt is history: the account served a turn
//     after it. Everything below it stays, whatever it is: claude prints its
//     own refusal indented under `⎿`, so no row rule can tell it from a quote,
//     and a miss is the expensive error.
//
// With no such prompt on screen — no turn drawn yet, or a capture that does
// not reach that far — the matches are returned unchanged.
func claudeCurrentMatches(content string, matches [][]int) [][]int {
	prompt := claudeNewestSubmittedPrompt(content)
	if prompt < 0 {
		return matches
	}
	kept := matches[:0:0]
	for _, m := range matches {
		if m[0] >= prompt {
			kept = append(kept, m)
		}
	}
	return kept
}

// claudeNewestSubmittedPrompt returns the byte offset of the newest submitted
// prompt row (see claudeCurrentMatches), or -1 when there is none.
func claudeNewestSubmittedPrompt(content string) int {
	rows := strings.SplitAfter(content, "\n")
	end := len(content)
	turnBelow, composerSeen := false, false
	for i := len(rows) - 1; i >= 0; i-- {
		start := end - len(rows[i])
		row := strings.TrimRight(xansi.Strip(rows[i]), "\n\r")
		first, _ := utf8.DecodeRuneInString(row)
		glyph := first == '❯' || first == '>'
		switch {
		case !composerSeen:
			composerSeen = glyph || strings.HasPrefix(row, "│ >") || strings.HasPrefix(row, "│ ❯")
		case turnBelow && glyph:
			return start
		case !turnBelow:
			turnBelow = first == '●' || first == '⏺'
		}
		end = start
	}
	return -1
}
