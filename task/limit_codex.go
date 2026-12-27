package task

import (
	"regexp"
	"strings"
	"unicode/utf8"

	xansi "github.com/charmbracelet/x/ansi"
)

// This file holds the Codex reset-time parser's banner-row bound: the codex
// analogue of joinBannerRows (Claude's continuation-indent rejoin). It is split
// from limit.go to keep that file under the file-length ceiling (#1145); the
// parser itself (codexResetParse) stays in limit.go beside its regexes and the
// shared reset-time helpers, and calls codexBannerMessage to bound its scan.

// codexBannerMessage rejoins the banner's own message rows from a captured
// pane into a single logical line, bounding the reset scan to the banner
// itself. This is the codex analogue of joinBannerRows (Claude's
// continuation-indent rejoin), but the bound is the MESSAGE boundary, not the
// gutter's text column: Codex wraps its banner continuation at column 0
// (verbatim from #4718: "…settings/usage to\npurchase more credits or try
// again at…"), so the lead's text column cannot identify a continuation the
// way Claude's hanging indent does. A row opens a different speaker's turn —
// an agent reply, a user draft, a composer draft that escaped the composer
// glyph — when it leads with a first-person subject pronoun (" I ", never used
// by the banner's own voice); such a row's "try again at 9am" can never supply
// this wall's reset. Terminal punctuation alone does NOT establish the
// boundary — the supported Codex banners in task/limit_test.go are
// multi-sentence ("You've hit your usage limit. Please try again at 6:34
// AM.", "…limit. You can try again at Jul 25th, 2026 5:55 PM."), and a narrow
// pane wrapping one immediately after "You've hit your usage limit." must
// still absorb the wrapped reset phrase. A blank row or the composer/prompt
// row ("›"/"»") ends the message unconditionally. Whatever clock, weekday,
// or date a row beyond that boundary carries is never the banner's.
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
		if len(rows) > 0 && opensNewSpeakerRow(stripped) {
			break // a row that opens a different speaker's turn ends the banner's message
		}
		rows = append(rows, strings.TrimSpace(stripped))
	}
	return strings.Join(rows, " ")
}

// newSpeakerSubject matches a first-person subject pronoun at a word
// boundary — " I " or row-initial "I " followed by a space or contraction
// apostrophe ("I'll", "I've"). The Codex banner voice never uses one: the
// supported banners (You've/Upgrade/Visit/purchase/Please/You can) all address
// the user in the second person or open with an imperative, while every
// post-banner reply the bounded scan must reject ("I will try again…",
// "Sure, I will try again…", "ok, I will try again…") leads with one.
var newSpeakerSubject = regexp.MustCompile(`(?:^|\s)I[\s']`)

// opensNewSpeakerRow reports whether row opens a NEW speaker's turn (an
// agent reply or user draft) rather than continuing the banner's own wrapped
// message. See codexBannerMessage for why the first-person subject pronoun is
// the principled bound instead of terminal punctuation: the supported Codex
// banners span multiple sentences, so ending the message on every ".!?"
// discarded the wrapped continuation's reset phrase.
func opensNewSpeakerRow(row string) bool {
	return newSpeakerSubject.MatchString(row)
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

// codexCurrentMatches drops the banner matches a later codex turn has made
// history (#8887). Codex keeps its transcript on screen, and `codex resume`
// replays it, so an old error cell stays visible above every prompt sent
// after it: a wall the account has since passed, or another account's wall
// after a handoff. Position alone decides which banners are current:
//
//   - The newest submitted prompt is the latest column-0 `›`/`»` row that has
//     one of codex's own turn rows below it (a `•` or `▸` cell, or the
//     "Worked for" line). The bottom-most `›`/`»` row is the composer or a
//     selection list, so nothing at or below it counts as a turn: a draft
//     line that reads "Worked for …" cannot make the composer a submitted
//     prompt and hide the wall above it.
//   - A banner above that prompt is history: codex accepted a prompt after it.
//   - Below it, only an unindented banner row counts: the banner at column 0,
//     or behind one of the error-cell lead markers (bannerLeadMarkers) at
//     column 0. Codex indents the rows of an answer or a tool cell under its
//     gutter, so a banner the agent quotes there is not a wall, and nothing
//     the answer says can hide a cell printed after it.
//
// With no such prompt on screen — the screen shows no later turn, or cannot
// be read that far — the matches are returned unchanged. cellOnly is false
// for a limit_patterns override: the user's own regex decides where it may
// match, so only the history rule applies to it.
func codexCurrentMatches(content string, matches [][]int, cellOnly bool) [][]int {
	prompt := codexNewestSubmittedPrompt(content)
	if prompt < 0 {
		return matches
	}
	kept := matches[:0:0]
	for _, m := range matches {
		if m[0] < prompt {
			continue
		}
		if cellOnly && !codexUnindentedBannerRow(content, m[0]) {
			continue
		}
		kept = append(kept, m)
	}
	return kept
}

// codexNewestSubmittedPrompt returns the byte offset of the newest submitted
// prompt row (see codexCurrentMatches), or -1 when there is none.
func codexNewestSubmittedPrompt(content string) int {
	rows := strings.SplitAfter(content, "\n")
	end := len(content)
	turnBelow, composerSeen := false, false
	for i := len(rows) - 1; i >= 0; i-- {
		start := end - len(rows[i])
		row := strings.TrimRight(xansi.Strip(rows[i]), "\n\r")
		first, _ := utf8.DecodeRuneInString(row)
		glyph := first == '›' || first == '»'
		switch {
		case !composerSeen:
			composerSeen = glyph // the composer: nothing at or below it is a turn
		case turnBelow && glyph:
			return start
		case !turnBelow:
			turnBelow = isCodexTurnRow(row)
		}
		end = start
	}
	return -1
}

// codexUnindentedBannerRow reports whether the banner matched at offset opens
// its row at column 0, alone or behind one lead marker (bannerLeadMarkers).
func codexUnindentedBannerRow(content string, offset int) bool {
	lineStart := strings.LastIndexByte(content[:offset], '\n') + 1
	prefix := xansi.Strip(content[lineStart:offset])
	if strings.HasPrefix(prefix, " ") || strings.HasPrefix(prefix, "\t") {
		return false // indented: inside an answer or a tool cell
	}
	if prefix = strings.TrimRight(prefix, " \t"); prefix == "" {
		return true
	}
	first, size := utf8.DecodeRuneInString(prefix)
	return size == len(prefix) && strings.ContainsRune(bannerLeadMarkers, first)
}

// isCodexTurnRow reports whether row is one of codex's own turn cells: an
// agent message or tool cell (`•`, `▸` at column 0) or the "Worked for"
// line, drawn as "▸ Worked for 1m 38s • 02:32" or "  Worked for 1m 32s —
// 02:01" or "─ Worked for … ─" depending on the codex version.
func isCodexTurnRow(row string) bool {
	if first, _ := utf8.DecodeRuneInString(row); first == '•' || first == '▸' {
		return true
	}
	return strings.HasPrefix(strings.TrimLeft(row, " ─▸"), "Worked for ")
}
