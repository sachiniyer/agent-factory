package tmux

import (
	"regexp"
	"strings"

	"github.com/sachiniyer/agent-factory/log"
)

// claudeDialogFooterStarts are how the footer of every Claude Code picker
// begins, in any case: the key that confirms or toggles, then "to". Each
// footer joins its hints with " · " (claudeDialogFooterJoin).
var claudeDialogFooterStarts = []string{"enter to ", "space to ", "tab to ", "↑/↓ to "}

// claudeDialogFooterJoin separates a picker footer's hints.
const claudeDialogFooterJoin = " · "

// claudeDialogFooterHint is one hint of a picker footer, lower-cased: a key,
// "to", and what it does in a word or three ("esc to reject all", "ctrl+t to
// disable highlighting"). A status row a composer paints, "? for shortcuts",
// is none.
var claudeDialogFooterHint = regexp.MustCompile(`^[^\s?]+ to [a-z]+( [a-z]+){0,2}$`)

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
// A working agent never leaves this shape. Its composer is painted below its
// output, so a dialog it quotes has the composer under it, and the composer
// itself is a prompt row under a frame rule with a status row, not a picker
// footer, below. So the shape is refused when a frame rule sits straight above
// or below the option block or ends the pane, when a ❯ row is painted above
// the option block, and when a frame rule above it has a prompt row straight
// under it: a composer, drawn whole or its draft's opening rule and prompt
// alone, over text that quotes options.
func claudeUnknownDialogOf(screen visibleText) (title string, held bool) {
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
	if !claudeDialogFooterText(strings.Join(labels, " ")) {
		return "", false
	}
	// Past blank rows, the option block: an unbroken run that holds the ❯.
	end := footer - 1
	for end >= 0 && strings.TrimSpace(lines[end]) == "" {
		end--
	}
	if end < 0 || claudeTrustFrameRule(lines[end]) {
		return "", false
	}
	start, cursor := end, false
	for ; start >= 0; start-- {
		if strings.TrimSpace(lines[start]) == "" || claudeTrustFrameRule(lines[start]) {
			break
		}
		cursor = cursor || claudeTrustRowOf(lines[start]).selected
	}
	if !cursor || (start >= 0 && claudeTrustFrameRule(lines[start])) {
		return "", false
	}
	for i := 0; i <= start; i++ {
		if claudeTrustRowOf(lines[i]).selected {
			return "", false
		}
		if i > 0 && claudeTrustFrameRule(lines[i-1]) && claudeComposerPromptRow(lines[i]) {
			return "", false
		}
	}
	// The title: the first content row from the dialog's top rule, or from
	// the top of the pane, down. start is the row above the option block.
	block := start + 1
	top := block
	for top > 0 && !claudeTrustFrameRule(lines[top-1]) {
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

// claudeDialogFooterText reports whether text, a footer's rows joined by
// single spaces, reads as a picker footer: it begins with one of
// claudeDialogFooterStarts and joins hints with " · ", in any case.
func claudeDialogFooterText(text string) bool {
	lower := strings.ToLower(strings.Join(strings.Fields(text), " "))
	hints := strings.Split(lower, claudeDialogFooterJoin)
	if len(hints) < 2 {
		return false
	}
	for _, hint := range hints {
		if !claudeDialogFooterHint.MatchString(hint) {
			return false
		}
	}
	for _, start := range claudeDialogFooterStarts {
		if strings.HasPrefix(lower, start) {
			return true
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
