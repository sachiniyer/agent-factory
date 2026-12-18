package task

import (
	"strings"
	"unicode/utf8"

	xansi "github.com/charmbracelet/x/ansi"
)

// This file holds the Codex reset-time parser's banner-row bound: the codex
// analogue of joinBannerRows (Claude's continuation-indent rejoin). It is split
// from limit.go to keep that file under the file-length ceiling (#1145); the
// parser itself (parseCodexReset) stays in limit.go beside its regexes and the
// shared reset-time helpers, and calls codexBannerMessage to bound its scan.

// codexBannerMessage rejoins the banner's own message rows from a captured
// pane into a single logical line, bounding the reset scan to the banner
// itself. This is the codex analogue of joinBannerRows (Claude's
// continuation-indent rejoin), but the bound is the MESSAGE boundary, not the
// gutter's text column: Codex wraps its banner continuation at column 0
// (verbatim from #4718: "…settings/usage to\npurchase more credits or try
// again at…"), so the lead's text column cannot identify a continuation the
// way Claude's hanging indent does. A row continues the banner's message only
// while the prior row did NOT close the message with terminal punctuation
// (".!?") — Codex's real wrapped continuations (#4718) follow a row that ended
// mid-sentence ("…usage to"), and a row that opens a fresh sentence after the
// banner's message ended is a different speaker's row (agent reply, user
// draft) whose "try again at 9am" can never supply this wall's reset. A
// blank row or the composer/prompt row ("›"/"»") ends the message
// unconditionally. Whatever clock, weekday, or date a row beyond that boundary
// carries is never the banner's.
func codexBannerMessage(rowLead, content string) string {
	// rowLead is the banner's first-row lead ("■ ", possibly styled). Codex
	// wraps its continuation at column 0, so the lead's text column does not
	// bound continuations here; it is intentionally unused (kept in the
	// signature to mirror parseClaudeReset's rowLead contract).
	_ = rowLead
	var rows []string
	rest := content
	for rest != "" {
		var line string
		line, rest = cutLine(rest)
		stripped := strings.TrimRight(xansi.Strip(line), " \t\r")
		if stripped == "" {
			break // a blank row ends the banner's message
		}
		if isCodexComposerRow(stripped) {
			break // the composer/prompt row ends the banner's message
		}
		if len(rows) > 0 && endsSentence(rows[len(rows)-1]) {
			break // the prior row closed the banner's message; this is a new speaker's row
		}
		rows = append(rows, strings.TrimSpace(stripped))
	}
	return strings.Join(rows, " ")
}

// endsSentence reports whether row closes a sentence with terminal
// punctuation. A continuation row that follows a sentence-closing row is a
// different speaker's row, not the banner's wrapped continuation.
func endsSentence(row string) bool {
	if row == "" {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(row)
	return r == '.' || r == '!' || r == '?'
}

// isCodexComposerRow reports whether a banner-capture row opens with Codex's
// composer/prompt glyph: "›" (U+203A) or, under the Ultra reasoning tier, "»"
// (U+00BB) — both drawn at the START of the composer row (#5383). A banner
// row never opens with either, so the composer row is a hard stop on the
// banner's message even when no blank row precedes it.
func isCodexComposerRow(stripped string) bool {
	s := strings.TrimLeft(stripped, " \t\r")
	if s == "" {
		return false
	}
	first, _ := utf8.DecodeRuneInString(s)
	return first == '›' || first == '»'
}
