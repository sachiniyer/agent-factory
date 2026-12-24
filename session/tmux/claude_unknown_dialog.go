package tmux

import (
	"regexp"
	"strings"

	"github.com/sachiniyer/agent-factory/log"
)

// claudeDialogFooterStarts are how the footer of every Claude Code picker
// begins, in any case: the key that confirms, toggles or moves, then "to".
// Each footer joins its hints with " · " (claudeDialogFooterJoin). /config
// on 2.1.357 begins "↓ to navigate · ↑ to switch tabs" (#8808).
var claudeDialogFooterStarts = []string{"enter to ", "space to ", "tab to ", "↑/↓ to ", "↓ to ", "↑ to "}

// claudeDialogFooterJoin separates a picker footer's hints.
const claudeDialogFooterJoin = " · "

// claudeDialogFooterHint is one hint of a picker footer, lower-cased: a key,
// "to", and what it does in a word or three ("esc to reject all", "ctrl+t to
// disable highlighting"). A status row a composer paints, "? for shortcuts",
// is none.
var claudeDialogFooterHint = regexp.MustCompile(`^[^\s?]+ to [a-z]+( [a-z]+){0,2}$`)

// claudeLiveMenuFooterHint is claudeDialogFooterHint for a working agent's
// menu, which says what a key does in up to five words: /model on 2.1.357
// has "s to use this session only" (#8808).
var claudeLiveMenuFooterHint = regexp.MustCompile(`^[^\s?]+ to [a-z]+( [a-z]+){0,4}$`)

// claudeComposerPromptGlyphs begin a composer's prompt row in each of its
// modes: ❯ or > for a prompt, ! for bash and # for memory.
var claudeComposerPromptGlyphs = []string{"❯", ">", "!", "#"}

// claudeUnknownDialogMaxTitle bounds, in runes, the dialog title a refusal
// names.
const claudeUnknownDialogMaxTitle = 80

// claudeUnknownDialogOf reports a Claude Code dialog that no reader knows, by
// the shape every one of them has (#8801): the pane's last content is a picker
// footer — its hints in claudeDialogFooterStarts' form, joined by " · ", in
// any case — and above it, past blank rows, an option block that holds the ❯
// cursor. A rewording af has not seen keeps that shape, and the create typed
// its prompt and Enter into one: 2.1.353's folder-trust dialog, whose Enter
// chose the preselected "No, exit" and quit the agent.
//
// It holds and never answers: it does not know the options. title is the
// dialog's first row, for the refusal to name.
//
// A working agent leaves this shape only for its own menus, which
// claudeLiveMenuOf reads. Its composer is painted below its
// output, so a dialog it quotes has the composer under it, and the composer
// itself is a prompt row under a frame rule with a status row, not a picker
// footer, below. So the shape is refused when a frame rule sits straight above
// or below the option block or ends the pane, when a ❯ row is painted above
// the option block, and when a frame rule above it has a prompt row straight
// under it: a composer, drawn whole or its draft's opening rule and prompt
// alone, over text that quotes options.
func claudeUnknownDialogOf(screen visibleText) (title string, held bool) {
	return claudePickerDialogOf(screen, false)
}

// claudeLiveMenuOf reports a picker a working Claude Code agent shows in place
// of its input box (#8808): its multiple-choice question, a tool permission
// prompt, /model, /config. It is claudeUnknownDialogOf's shape read three ways
// wider, each measured on a real 2.1.357 capture:
//
//   - Only the rows below the menu's top edge count: the last frame rule, or
//     row of ▔ (/model, /config), above the footer. Above it is the
//     conversation, whose ❯ rows are the user's earlier prompts — "❯ /model"
//     among them — not a draft above the options.
//   - Blocks with no ❯ may sit between the options and the footer: /model's
//     effort row.
//   - A footer hint may run to five words (claudeLiveMenuFooterHint).
//
// The composer is what keeps it from misreading output: a working agent
// draws its input box last whenever no menu is open, so output that quotes
// options and a footer, a draft, and the idle composer all end the pane in
// the composer's rule or status row, never in a picker footer.
func claudeLiveMenuOf(screen visibleText) bool {
	_, held := claudePickerDialogOf(screen, true)
	return held
}

// claudePickerDialogOf is claudeUnknownDialogOf, and with live
// claudeLiveMenuOf.
func claudePickerDialogOf(screen visibleText, live bool) (title string, held bool) {
	lines := screen.lines()
	last := len(lines) - 1
	for last >= 0 && strings.TrimSpace(lines[last]) == "" {
		last--
	}
	if last < 0 || claudeTrustFrameRule(lines[last]) {
		return "", false
	}
	// The footer: the rows ending the pane, down from a blank or a ❯ row.
	footer := last
	for footer > 0 {
		row := claudeTrustRowOf(lines[footer-1])
		if row.blank || row.selected || claudeTrustFrameRule(lines[footer-1]) {
			break
		}
		footer--
	}
	labels := make([]string, 0, last-footer+1)
	for i := footer; i <= last; i++ {
		row := claudeTrustRowOf(lines[i])
		if row.selected {
			return "", false
		}
		labels = append(labels, row.label)
	}
	hint := claudeDialogFooterHint
	if live {
		hint = claudeLiveMenuFooterHint
	}
	if !claudePickerFooterText(strings.Join(labels, " "), hint, live) {
		return "", false
	}
	// lo is the first row the dialog can own: the pane's top, or, for a live
	// menu, the row under the last frame rule above the footer.
	lo := 0
	if live {
		for i := footer - 1; i >= 0; i-- {
			if claudeLiveMenuTopEdge(lines[i]) {
				lo = i + 1
				break
			}
		}
	}
	// Past blank rows, the option block: an unbroken run that holds the ❯.
	// A live menu may have blocks with no ❯ between it and the footer.
	end := footer - 1
	start, cursorRow := end, -1
	for {
		for end >= lo && strings.TrimSpace(lines[end]) == "" {
			end--
		}
		if end < lo || claudeTrustFrameRule(lines[end]) {
			return "", false
		}
		cursor := false
		for start = end; start >= lo; start-- {
			if strings.TrimSpace(lines[start]) == "" || claudeTrustFrameRule(lines[start]) {
				break
			}
			if claudeTrustRowOf(lines[start]).selected {
				cursor, cursorRow = true, start
			}
		}
		if cursor {
			break
		}
		if !live {
			return "", false
		}
		end = start
	}
	if !live && start >= 0 && claudeTrustFrameRule(lines[start]) {
		return "", false
	}
	// A live menu replaces the input box, so it is painted under the
	// conversation with a heading above its ❯ row: "Ask · …", "Select
	// model", "Bash command", a question, /config's tabs. Options under a
	// composer are quoted ones (#7399, #7453, #7454): a rule closing a
	// composer is the menu's rule, a composer's prompt row is the first row
	// under it (its closing rule overwritten), or the options start straight
	// under it, as under a composer whose top is cut off.
	if live && (claudeComposerClosedBy(lines, lo-1) || !claudeMenuHeadingBetween(lines, lo, cursorRow)) {
		return "", false
	}
	for i := lo; i <= start; i++ {
		// A ❯ row above the options is a draft over quoted ones while af
		// launches the agent. Under a live menu's top edge it is the menu's
		// own: /memory paints its auto-memory toggle with ❯ above the
		// highlighted row. A draft there fails the heading rule above.
		if !live && claudeTrustRowOf(lines[i]).selected {
			return "", false
		}
		if i > lo && claudeTrustFrameRule(lines[i-1]) && claudeComposerPromptRow(lines[i]) {
			return "", false
		}
	}
	// The title: the first content row from the dialog's top rule, or from
	// the top of the pane, down. start is the row above the option block.
	block := start + 1
	top := block
	for top > lo && !claudeTrustFrameRule(lines[top-1]) {
		top--
	}
	for i := top; i <= block; i++ {
		if row := claudeTrustRowOf(lines[i]); !row.blank {
			title = row.label
			break
		}
	}
	if runes := []rune(title); len(runes) > claudeUnknownDialogMaxTitle {
		title = string(runes[:claudeUnknownDialogMaxTitle]) + "…"
	}
	return title, true
}

// claudePickerFooterText reports whether text, a footer's rows joined by
// single spaces, reads as a picker footer: it joins hints with " · ", each
// matched by hint, in any case, and begins with one of
// claudeDialogFooterStarts. A live menu's footer may begin anywhere if one of
// its hints is "esc to …" (claudeLiveMenuEscHint): under about 60 columns
// Claude Code drops a footer's first hint (/model: "s to use this session
// only · enter to save · esc to cancel"), and /resume's begins "ctrl+a to".
func claudePickerFooterText(text string, hint *regexp.Regexp, live bool) bool {
	lower := strings.ToLower(strings.Join(strings.Fields(text), " "))
	hints := strings.Split(lower, claudeDialogFooterJoin)
	if len(hints) < 2 {
		return false
	}
	for _, h := range hints {
		if !hint.MatchString(h) {
			return false
		}
	}
	for _, start := range claudeDialogFooterStarts {
		if strings.HasPrefix(lower, start) {
			return true
		}
	}
	if live {
		for _, h := range hints {
			if strings.HasPrefix(h, claudeLiveMenuEscHint) {
				return true
			}
		}
	}
	return false
}

// claudeLiveMenuEscHint begins the hint every live menu captured has, in
// some form: "esc to cancel", "esc to close", "esc to go back".
const claudeLiveMenuEscHint = "esc to "

// claudeLiveMenuTopEdge reports whether line is the top edge Claude Code
// paints over a live menu: a frame rule, or, over /model and /config on
// 2.1.357, a row of ▔.
func claudeLiveMenuTopEdge(line string) bool {
	if claudeTrustFrameRule(line) {
		return true
	}
	line = strings.TrimSpace(line)
	return line != "" && strings.Trim(line, "▔") == ""
}

// claudeComposerClosedBy reports whether the frame rule at row closes a
// composer: past pad rows above it, a prompt row (claudeComposerPromptRow),
// and past pad rows above that, the composer's opening rule. A pad row is
// blank once a box's side edges are trimmed. A row before the pane is none.
func claudeComposerClosedBy(lines []string, row int) bool {
	pad := func(line string) bool {
		return !claudeTrustFrameRule(line) &&
			strings.TrimSpace(strings.Trim(strings.TrimSpace(line), claudeTrustBoxDrawing)) == ""
	}
	if row < 0 {
		return false
	}
	i := row - 1
	for i >= 0 && pad(lines[i]) {
		i--
	}
	if i < 0 || !claudeComposerPromptRow(lines[i]) {
		return false
	}
	for i--; i >= 0 && pad(lines[i]); i-- {
	}
	return i >= 0 && claudeTrustFrameRule(lines[i])
}

// claudeMenuHeadingBetween reports whether lines[from:to] begin, past blank
// rows, with a row that is no composer prompt: the heading a live menu
// paints above its ❯ row.
func claudeMenuHeadingBetween(lines []string, from, to int) bool {
	for i := from; i < to; i++ {
		if strings.TrimSpace(lines[i]) != "" {
			return !claudeComposerPromptRow(lines[i])
		}
	}
	return false
}

// claudeComposerPromptRow reports whether line begins with a composer's
// prompt glyph, followed by a space of any kind or nothing.
func claudeComposerPromptRow(line string) bool {
	line = strings.TrimSpace(strings.Trim(strings.TrimSpace(line), claudeTrustBoxDrawing))
	for _, glyph := range claudeComposerPromptGlyphs {
		if rest, ok := strings.CutPrefix(line, glyph); ok {
			if rest == "" {
				return true
			}
			r := []rune(rest)[0]
			if r == ' ' || r == '\u00a0' {
				return true
			}
		}
	}
	return false
}

// refuseClaudeUnknownDialog says once why af holds a dialog no reader knows.
func (t *TmuxSession) refuseClaudeUnknownDialog(title string) {
	if t.claudeTrust.refusalLogged {
		return
	}
	t.claudeTrust.refusalLogged = true
	log.ErrorLog.Printf(
		"holding session %q: Claude Code shows a dialog af does not know (%q), with a picker footer under its options; af sends it no key and types no prompt into it — answer it in the session",
		t.sanitizedName, title)
}
