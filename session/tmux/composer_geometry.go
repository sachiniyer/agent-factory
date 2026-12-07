package tmux

import (
	"strings"
	"unicode"
	"unicode/utf8"

	xansi "github.com/charmbracelet/x/ansi"
)

// The composer block's pane-grid vocabulary: how a captured pane reads as
// grid rows, which rows open with an agent's composer prompt glyph, where
// the live composer block sits, and the row/column measures the delivery
// proofs compose. Everything here is a pure function of the pane itself —
// nothing below knows a deliveryProbe or which evidence a delivery bound.

// claudeComposerGlyph opens Claude Code's composer input row — the same glyph
// it draws for picker selection (claudeTrustSelectionGlyph) and for the
// transcript echo of a submitted prompt.
const claudeComposerGlyph = "❯"

// paneGridRows splits a captured pane into its grid rows, preserving trailing
// blank rows so tmux's 0-based cursor_y still names the same index.
func paneGridRows(pane string) []string {
	return strings.Split(strings.TrimSuffix(pane, "\n"), "\n")
}

// lastComposerGlyphRow is the index of the pane's LAST prompt-glyph row — the
// live composer block's first row. A submitted prompt's echo carries the glyph
// too, but the composer repaints a fresh glyph row beneath it, so the last one
// is the live input's.
func lastComposerGlyphRow(rows []string) int {
	last := -1
	for i, r := range rows {
		if isComposerGlyphRow(normalizeDelivery(r)) {
			last = i
		}
	}
	return last
}

// isComposerGlyphRow reports whether a normalized row opens with a composer
// prompt glyph — Claude's ❯, Codex's ›, Devin's ❭ (task/runner.go), or the
// plain > some composers draw.
func isComposerGlyphRow(norm string) bool {
	return strings.HasPrefix(norm, claudeComposerGlyph) ||
		strings.HasPrefix(norm, "›") || strings.HasPrefix(norm, "❭") ||
		strings.HasPrefix(norm, ">")
}

// busyComposerHints are the hints an agent draws inside its EMPTY input row
// while it takes input mid-turn, normalized and keyed by that agent's composer
// glyph. capture-pane -p carries no attributes, so a dim hint reads exactly
// like typed text. Without this table, a busy agent's emptied composer read as
// a repaint holding foreign content. That was the withheld-remedy warning on
// 252 of the 537 deliveries production logged in #7023.
//
// An entry matches only the whole row, and only under its own glyph. A row
// that adds, drops or changes a character is content, and so are the same
// words under another agent's glyph. Idle hints are left out, both Devin's
// ("Ask Devin to build features…") and Codex's, which it draws idle and busy
// alike. An idle hint is also what a composer that dropped the prompt would
// show (#4200), so it stays unattributable.
//
// This is not composer_draft.go's composerPlaceholders. That table answers
// "does the composer hold a draft that blocks an account handoff", and for
// that question a queued message is still input the agent has not run.
var busyComposerHints = map[string][]string{
	// Claude Code, a message queued behind a running turn.
	claudeComposerGlyph: {normalizeDelivery("Press up to edit queued messages")},
	// Devin mid-turn.
	"❭": {normalizeDelivery("Guide Devin while it works")},
}

// anchorGlyph reports the composer glyph leading a row — one of the prompt
// glyphs isComposerGlyphRow accepts — or "" when the row leads with anything
// else, so footer grammars scope to the agent that owns them.
func anchorGlyph(row string) string {
	r, _ := utf8.DecodeRuneInString(normalizeDelivery(row))
	switch r {
	case '❯', '›', '❭', '>':
		return string(r)
	}
	return ""
}

// composerGlyph reports the composer glyph leading a row over the recheck's
// wider glyph set — anchorGlyph plus Codex's Ultra-tier "»". boundEvidence's
// positional-binding exclusion compares the baseline and boundary composer
// glyphs to tell a copy that sat in the baseline's own live composer apart from
// the #8131 scrolled-off echo: an older "›" echo above a "»" composer is a
// different composer whose copy this paste must have rendered, while a
// baseline "»" composer holding an identical strand under a boundary "»"
// composer is the same composer the C-u could not clear.
func composerGlyph(row string) string {
	r, _ := utf8.DecodeRuneInString(normalizeDelivery(row))
	switch r {
	case '❯', '›', '❭', '>', '»':
		return string(r)
	}
	return ""
}

// bareComposerGlyphRow reports whether a row is an empty composer prompt: the
// bare glyph a composer repaints after a submit, or that glyph with the
// agent's own mid-turn hint (busyComposerHints), and nothing else. A user's
// ">quote" row is not bare, because it carries content. Codex's Ultra-tier
// "»" is not in the set: the recheck's wider stagedComposerGlyphRow
// recognizes it as the live composer's prompt, but a bare "»" row alone is
// not proof of an empty composer.
func bareComposerGlyphRow(row string) bool {
	norm := normalizeDelivery(row)
	for _, glyph := range []string{"›", claudeComposerGlyph, "❭"} {
		rest, ok := strings.CutPrefix(norm, glyph)
		if !ok {
			continue
		}
		if rest == "" {
			return true
		}
		for _, hint := range busyComposerHints[glyph] {
			if rest == hint {
				return true
			}
		}
		return false
	}
	return false
}

// blankComposerRow is a row holding nothing but whitespace and the vertical
// edges of a composer box — an empty line INSIDE the input, as opposed to a
// horizontal border, which also normalizes to "" but marks the composer's edge.
func blankComposerRow(raw string) bool {
	return strings.TrimFunc(raw, func(r rune) bool {
		return unicode.IsSpace(r) || r == '│' || r == '┃' || r == '|'
	}) == ""
}

// composerRuleRow reports whether raw is a full-width "─" rule — the edge the
// ruled composers (Claude, Devin, and Codex's ruled lane) draw at column 0.
// An indented row of box-drawing glyphs is content, not an edge (#7850 R3).
func composerRuleRow(raw string) bool {
	for _, r := range raw {
		if r != '─' {
			return false
		}
	}
	return raw != ""
}

// composerBoxTopRow reports whether raw is a ╭───╮ top edge — the ╭ corner
// plus only "─" through ╮, the shape Claude's composer box opens with. A
// titled box ("╭─ Bash ─╮") is a tool or dialog box, not the composer.
func composerBoxTopRow(raw string) bool {
	rs := []rune(raw)
	if len(rs) < 2 || rs[0] != '╭' || rs[len(rs)-1] != '╮' {
		return false
	}
	for _, r := range rs[1 : len(rs)-1] {
		if r != '─' {
			return false
		}
	}
	return true
}

// stillChipFirstRow reports why the anchor is not provably the composer
// block's first row, or "" when it is. The proof reads the RAW anchor row:
// the agent's own first-row prompt must sit at its own first-row column —
// continuation rows are indented, and Codex and Claude draw the first-row
// glyph at column 0 — and the composer's top edge must bound the span above
// it: the agent's rule, the box edge, or Codex's transcript gap. Any other
// row in that span — glyph-led, plain text, or a blank inside the draft —
// puts the anchor inside a draft whose head the region never reads, and the
// remedy Enter would submit that draft with our prompt (#7850 R1).
func stillChipFirstRow(rows []string, anchor int) string {
	raw := rows[anchor]
	switch glyph := anchorGlyph(raw); glyph {
	case "›":
		// Codex's unruled composer: the "›" at column 0 is always the block's
		// first row — continuations indent or wrap with no glyph — so the
		// transcript gap (a blank row), a top rule, or the pane's own top
		// bounds the span.
		if !strings.HasPrefix(raw, glyph) {
			break
		}
		if anchor == 0 || blankComposerRow(rows[anchor-1]) || composerRuleRow(rows[anchor-1]) {
			return ""
		}
		return "a row sits between the anchor and the composer's top edge — Codex's transcript gap — so the anchor is not provably the composer block's first row"
	case claudeComposerGlyph, "❭":
		// The ruled composers: their first row sits directly under the
		// agent's own top rule. A "❯" anywhere else is a dialog option or an
		// echo, and a glyph at row 0 has lost its rule to the scroll — both
		// unprovable.
		if strings.HasPrefix(raw, glyph) && anchor > 0 && composerRuleRow(rows[anchor-1]) {
			return ""
		}
		return "the anchor is not the agent's first-row prompt directly under its top rule, so the composer block's first row is not provable"
	case ">":
		// Claude's │-boxed composer prompts "│ > " — the ">" at its
		// first-row column. The box's own top edge must bound the span,
		// which may hold the box's blank pad rows. Every other ">" — the
		// continuation indent, a bare prompt with no known agent — is
		// unprovable.
		if !strings.HasPrefix(raw, "│ > ") {
			break
		}
		for r := anchor - 1; r >= 0; r-- {
			if composerBoxTopRow(rows[r]) {
				return ""
			}
			if !blankComposerRow(rows[r]) {
				break
			}
		}
		return "the │-boxed anchor's span above is not bounded by the box's own top edge, so the composer block's first row is not provable"
	}
	return "the anchor's prompt glyph is not the agent's own first-row prompt at its first-row column, so the composer block's first row is not provable"
}

// composerRegion returns the live composer's grid rows: the glyph-anchored row
// plus the rows below it, stopping at a horizontal border or at the first
// content row that follows a blank gap — the shape of an agent's footer/status
// line ("esc to interrupt" sits a blank row below the composer on real Codex).
// Interior blank rows stay inside the region: a composer whose Enter was
// absorbed as a newline holds exactly those.
func composerRegion(rows []string, anchor int) []string {
	end := len(rows)
	sawBlank := false
	for j := anchor + 1; j < len(rows); j++ {
		norm := normalizeDelivery(rows[j])
		if norm == "" {
			if !blankComposerRow(rows[j]) {
				end = j
				break
			}
			sawBlank = true
			continue
		}
		if sawBlank {
			end = j
			break
		}
	}
	return rows[anchor:end]
}

// idleComposerPlaceholders are the ghost texts an agent draws inside an EMPTY
// input while it is not working a turn — normalized and keyed by the agent's
// composer glyph, the same discipline busyComposerHints keeps. They are
// exactly what a composer that dropped the prompt also shows (#4200), so a
// placeholder alone can never be positive delivery evidence — it only names
// the staged reading what it saw. Codex draws "Ask Codex to do anything"
// idle and busy alike, under both of its prompt glyphs. Claude rotates its
// `Try "…"` suggestions, so it is handled by shape below rather than listed.
var idleComposerPlaceholders = map[string][]string{
	"›": {normalizeDelivery("Ask Codex to do anything")},
	"»": {normalizeDelivery("Ask Codex to do anything")},
	"❭": {normalizeDelivery("Ask Devin to build features, fix bugs, or work on your code")},
}

// idleComposerPlaceholderRow reports whether a NORMALIZED composer row is the
// agent's glyph plus exactly its own idle placeholder — no more, no less,
// like busyComposerHints. The same text under another agent's glyph is
// content, and so is one added or dropped character.
func idleComposerPlaceholderRow(norm string) bool {
	for glyph, placeholders := range idleComposerPlaceholders {
		rest, ok := strings.CutPrefix(norm, glyph)
		if !ok {
			continue
		}
		for _, placeholder := range placeholders {
			if rest == placeholder {
				return true
			}
		}
		return false
	}
	// Claude's `Try "…"` hint rotates, so only the shape is provable — and
	// only under Claude's own glyph (composer_draft.go's shaped rule).
	if rest, ok := strings.CutPrefix(norm, claudeComposerGlyph); ok {
		return strings.HasPrefix(rest, `Try"`)
	}
	return false
}

// firstContentCol is the column of a row's first character that can be
// composer content — anything but whitespace, box drawing, or a prompt glyph —
// or -1 when the row is pure decoration.
func firstContentCol(row string) int {
	col := 0
	for _, r := range row {
		if unicode.IsSpace(r) || (r >= 0x2500 && r <= 0x259F) ||
			r == '❯' || r == '›' || r == '>' || r == '|' {
			col++
			continue
		}
		return col
	}
	return -1
}

// contentEndCol is the column just past a row's last drawn character — where
// an app parks the cursor at the end of what it rendered. Trailing whitespace
// and the box's right edge are not content.
func contentEndCol(row string) int {
	end := -1
	col := 0
	for _, r := range row {
		if !unicode.IsSpace(r) && !(r >= 0x2500 && r <= 0x259F) {
			end = col + 1
		}
		col++
	}
	return end
}

// exactFillRow reports whether row is the one shape that can park a
// cursor-moved cursor one column inside its content end in an undisturbed
// draft — a row whose rendered content fills the pane exactly (#7901). width
// is tmux's own #{pane_width}, answered in the same display-message as the
// cursor; an absent, unparseable or non-positive width is "width unknown" and
// can never prove the fill. The fill is proven in the cell measure cursor_x
// counts in — xansi.StringWidth — AND the row's rune-indexed content end must
// land at the width too: on a row holding a wide rune (CJK, emoji) the two
// can never coincide, so a cursor one column inside such a row's end is a
// navigated position, not the park, and keeps the withhold.
func exactFillRow(row string, end, width int) bool {
	return end == width && xansi.StringWidth(row) == width
}

// chipStartsOnAnchorRow reports whether the chip's text begins on the
// composer's anchor (glyph) row and each later non-blank region row continues
// it — the precondition for accepting a wrapped chip's tail-row cursor. The
// anchor's content after its single prompt glyph must be a non-empty prefix of
// the chip, and every later non-blank row must keep the cumulative joined
// content a prefix of the chip. A bare-glyph anchor row (a lone ›, >, ❭ or ❯
// with nothing after it) is a hard newline in a user's draft: its glyph is
// stripped as the leading prompt glyph by the region-equality check, so the
// region still matches the chip even though the chip starts on a later row —
// exactly the shape the wrapped-tail acceptance must not fire on. A blank row
// is tolerated only AFTER the chip is fully matched (the absorbed-Enter
// continuation row); a blank row interleaved between the chip's wrapped rows
// is an interior break in the chip and must fail the proof, or a changed
// composer could pass a wrapped tail that is not the undisturbed draft.
func chipStartsOnAnchorRow(region []string, chipText string) bool {
	if len(region) == 0 {
		return false
	}
	acc := normalizeDelivery(region[0])
	if r, size := utf8.DecodeRuneInString(acc); r == '❯' || r == '›' || r == '❭' || r == '>' {
		acc = acc[size:]
	}
	if acc == "" || !strings.HasPrefix(chipText, acc) {
		return false
	}
	for j := 1; j < len(region); j++ {
		if blankComposerRow(region[j]) {
			if acc == chipText {
				continue
			}
			return false
		}
		acc += normalizeDelivery(region[j])
		if !strings.HasPrefix(chipText, acc) {
			return false
		}
	}
	return true
}
