package tmux

import (
	"strings"
	"unicode/utf8"
)

// Claude Code draws two kinds of ghost text into its EMPTY composer, both in
// the dim (faint, SGR 2) attribute: the rotated `Try "…"` hint of a fresh
// session, and the prompt suggestion it offers after a turn ends — a guess
// at the user's next message (`❯ \e[2mkill the background sleep\e[0m`,
// captured from Claude Code 2.1.358 in #8821). Once the ANSI is stripped
// either one reads exactly like typed text, so ComposerDraftPresent called
// an idle session's composer a draft for as long as the suggestion stayed
// up — which, on a session nobody touches, is indefinitely. The mail pump
// held its nudge on that for 48 minutes.
//
// Typed text is never dim. Typing replaces the suggestion outright rather
// than completing it inline (the captures show `❯ ki`, not `❯ ki` plus a dim
// tail), and clearing the input brings it back. So, under Claude's glyph,
// dim text in the composer region is the agent's own ghost text, and the
// region is judged with it removed: a composer holding only ghost text is
// empty, and anything typed is still there to be called a draft.
//
// The glyph itself must not be dim. A renderer that dims a whole screen —
// behind a dialog, say — dims a real draft along with it, and that frame
// keeps the old reading.

// composerGhostCleared returns rows with the dim text removed from the
// composer region anchored at anchor, when the capture shows Claude's glyph
// drawn un-dimmed. In any other case it returns rows unchanged. raw is the
// capture rows came from, escapes intact.
func composerGhostCleared(raw string, rows []string, anchor int) []string {
	if !strings.HasPrefix(normalizeDelivery(rows[anchor]), claudeComposerGlyph) {
		return rows
	}
	undimmed := paneGridRows(withoutDimText(raw))
	if len(undimmed) != len(rows) {
		return rows // the two readings disagree on the grid: keep the old one
	}
	if !strings.HasPrefix(normalizeDelivery(undimmed[anchor]), claudeComposerGlyph) {
		return rows // the glyph is dim too: the whole frame is dimmed
	}
	region := composerRegion(rows, anchor)
	out := append([]string(nil), rows...)
	for i := anchor; i < anchor+len(region); i++ {
		out[i] = undimmed[i]
	}
	return out
}

// withoutDimText renders a capture to plain text with every rune drawn in
// the dim attribute replaced by a space, so rows and columns line up with
// the stripped capture. Escapes are dropped: SGR is applied to the dim
// state, any other CSI is skipped, and an OSC (a hyperlink) is skipped to
// its terminator.
func withoutDimText(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	dim := false
	for i := 0; i < len(raw); {
		if raw[i] == 0x1b && i+1 < len(raw) {
			switch raw[i+1] {
			case '[':
				loc := ansiCSISequence.FindStringIndex(raw[i:])
				if loc == nil || loc[0] != 0 {
					i += 2
					continue
				}
				seq := raw[i : i+loc[1]]
				if strings.HasSuffix(seq, "m") {
					dim = sgrSetsDim(seq[2:len(seq)-1], dim)
				}
				i += loc[1]
				continue
			case ']':
				i = skipOSC(raw, i+2)
				continue
			default:
				i += 2
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(raw[i:])
		switch {
		case r == '\n':
			b.WriteByte('\n')
		case dim:
			b.WriteByte(' ')
		default:
			b.WriteString(raw[i : i+size])
		}
		i += size
	}
	return b.String()
}

// skipOSC returns the index just past the OSC body starting at i: its BEL or
// ST (ESC \) terminator, or the end of a line when it has none.
func skipOSC(raw string, i int) int {
	for ; i < len(raw); i++ {
		switch raw[i] {
		case 0x07:
			return i + 1
		case '\n':
			return i
		case 0x1b:
			if i+1 < len(raw) && raw[i+1] == '\\' {
				return i + 2
			}
		}
	}
	return i
}

// sgrSetsDim applies one SGR parameter list to current and returns the
// resulting dim state. "2" sets it only as a standalone attribute — a "2"
// inside a 38/48/58 extended-color payload is skipped with that payload, the
// trap sgrSetsReverse documents. "0", "22" (normal intensity) and an empty
// list clear it.
func sgrSetsDim(params string, current bool) bool {
	dim := current
	tokens := strings.Split(params, ";")
	for i := 0; i < len(tokens); i++ {
		switch tokens[i] {
		case "38", "48", "58":
			if i+1 < len(tokens) {
				switch tokens[i+1] {
				case "5":
					i += 2 // 5;<palette-index>
				case "2":
					i += 4 // 2;<R>;<G>;<B>
				}
			}
		case "", "0", "22":
			dim = false
		case "2":
			dim = true
		}
	}
	return dim
}
