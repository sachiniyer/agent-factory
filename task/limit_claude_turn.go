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
//
//   - The bottom-most `❯`/`>` row (or the older boxed `│ >` row) is the
//     composer or a menu, so nothing at or below it counts as a turn: a draft
//     cannot make the composer a submitted prompt and hide the wall above it.
//
//   - A message above that prompt is history: the account served a turn
//     after it. Everything below it stays, whatever it is: claude prints its
//     own refusal indented under `⎿`, so no row rule can tell it from a quote,
//     and a miss is the expensive error.
//
//   - Claude also continues by itself once the reset passes, with no new
//     prompt row (#8880). A refused turn ends at its message, so a column-0
//     `●`/`⏺` cell below a message is a turn served after it, and the message
//     is history — unless the `⚠` footer Claude shows while it waits for the
//     reset is still on screen: then the wall stands, whatever cell is drawn.
//
// With neither on screen — no turn drawn yet, or a capture that does not
// reach that far — the matches are returned unchanged.
func claudeCurrentMatches(content string, matches [][]int) [][]int {
	matches = matchesFrom(matches, claudeNewestSubmittedPrompt(content))
	for _, m := range matches {
		lineStart := strings.LastIndexByte(content[:m[0]], '\n') + 1
		if strings.ContainsRune(xansi.Strip(content[lineStart:m[0]]), '⚠') {
			return matches // Claude is still waiting on this wall
		}
	}
	return matchesFrom(matches, claudeNewestTurnCell(content))
}

// matchesFrom keeps the matches at or below byte offset from; a negative
// offset keeps them all.
func matchesFrom(matches [][]int, from int) [][]int {
	if from < 0 {
		return matches
	}
	kept := matches[:0:0]
	for _, m := range matches {
		if m[0] >= from {
			kept = append(kept, m)
		}
	}
	return kept
}

// claudeNewestTurnCell returns the byte offset of the newest row above the
// composer that opens with claude's turn cell (`●`/`⏺` at column 0), or -1
// when there is none or no composer is captured. The composer is found as
// claudeNewestSubmittedPrompt finds it, so a `●` typed into a draft is never
// a turn.
func claudeNewestTurnCell(content string) int {
	end := len(content)
	rows := strings.SplitAfter(content, "\n")
	composerSeen := false
	for i := len(rows) - 1; i >= 0; i-- {
		start := end - len(rows[i])
		row := xansi.Strip(rows[i])
		first, _ := utf8.DecodeRuneInString(row)
		if !composerSeen {
			composerSeen = first == '❯' || first == '>' || strings.HasPrefix(row, "│ >") || strings.HasPrefix(row, "│ ❯")
		} else if first == '●' || first == '⏺' {
			return start
		}
		end = start
	}
	return -1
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
