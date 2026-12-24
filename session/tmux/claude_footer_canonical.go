package tmux

import "strings"

// claudeFooterSpellings pairs each footer Claude Code 2.1.341 and later paint
// with the footer the launch-dialog readers know from the builds before it
// (#8801): the folder-trust dialog's and the bypass acceptance's, the
// MCP-server dialog's, and the multi-server picker's. Each pair has the same
// characters but for letter case and "reject" for "cancel", rune for rune, so
// a pane rewritten from one to the other keeps every row's width and every
// break a narrow pane put into it.
var claudeFooterSpellings = []struct{ painted, known string }{
	{"enter to confirm · esc to cancel", claudeFolderTrustFooter},
	{"enter to confirm · esc to reject", claudeMCPServerFooter},
	{"space to select · esc to reject all", claudeMCPServersFooter},
}

// claudeFooterMinRead is the least of a footer, its spaces removed, read as
// one: "enterto", where every spelling has its first two words.
const claudeFooterMinRead = len("enterto")

// claudeTrustingRowStart is the row 2.1.353 and later paint under the
// folder-trust dialog's footer on a short pane: "Trusting: <path>", or on a
// narrow one cut to "Trus…roj".
const claudeTrustingRowStart = "Trusting:"

// claudeFootersCanonical returns screen with a footer Claude Code paints at
// the bottom of the pane in a newer spelling rewritten to the spelling the
// readers know, and nothing else changed, so each reader reads a 2.1.341+
// dialog exactly as it reads the dialog it was built and tested against.
// The footer is read from the pane's last rows, with every space and break
// removed, as the readers read a footer a narrow pane wrapped:
//
//   - whole, or begun mid-paint (a proper prefix that begins a row), at the
//     bottom of the pane;
//   - or, when nothing above it is painted at all, its end: the pane too
//     short for anything but the footer's last words.
//
// A footer row carries no ❯ and no frame rule, so the rows read stop at
// either; a row left empty where a narrow pane wrapped at a space is skipped,
// as the squashed readers skip it. A "Trusting: <path>" row straight under a footer read that way is
// read as blank: 2.1.353 and later paint it there on a short pane, and every
// reader takes the footer for the dialog's last row.
//
// Only footers are rewritten. A pane whose last rows are not one is returned
// as it is, and so is one that rewrites to the old spelling, which is already
// what the readers know.
func claudeFootersCanonical(screen visibleText) visibleText {
	lines := screen.lines()
	last := len(lines) - 1
	for last >= 0 && strings.TrimSpace(lines[last]) == "" {
		last--
	}
	if last < 0 {
		return screen
	}
	if out, ok := claudeFooterRewritten(lines, last); ok {
		return visibleText(strings.Join(out, "\n"))
	}
	if last > 0 && claudeTrustingRow(lines[last]) {
		if out, ok := claudeFooterRewritten(lines, last-1); ok {
			out[last] = ""
			return visibleText(strings.Join(out, "\n"))
		}
	}
	return screen
}

// claudeTrustingRow reports whether line is the "Trusting: <path>" row, whole
// or cut short with an ellipsis.
func claudeTrustingRow(line string) bool {
	row := claudeTrustRowOf(line)
	if row.blank || row.selected {
		return false
	}
	if strings.HasPrefix(row.label, claudeTrustingRowStart+" ") {
		return true
	}
	head, _, cut := strings.Cut(row.label, "…")
	return cut && len(head) >= len("Trus") && strings.HasPrefix(claudeTrustingRowStart, head)
}

// claudeFooterRewritten rewrites the footer that ends on row last, when the
// rows ending there spell one of claudeFooterSpellings' painted footers as
// claudeFootersCanonical reads them. ok is false, and lines untouched, when
// they spell none.
func claudeFooterRewritten(lines []string, last int) (out []string, ok bool) {
	if row := claudeTrustRowOf(lines[last]); row.blank || row.selected {
		return nil, false
	}
	for _, spelling := range claudeFooterSpellings {
		painted := []rune(claudeSquash(spelling.painted))
		from, offset := -1, 0
		text := []rune{}
		for r := last; r >= 0; r-- {
			row := claudeTrustRowOf(lines[r])
			if row.selected || claudeTrustFrameRule(lines[r]) {
				break
			}
			if row.blank {
				// A row a narrow pane left empty at a wrapped space.
				continue
			}
			text = append([]rune(claudeSquash(row.label)), text...)
			if len(text) > len(painted) {
				break
			}
			switch {
			case len(text) < claudeFooterMinRead:
				// Too little to be told from any other text: a row of one
				// or two letters begins "enter" or "space" as readily.
			case string(painted[:len(text)]) == string(text):
				// The footer whole, or begun: it starts on row r.
				from, offset = r, 0
			case claudeNothingAbove(lines, r) && string(painted[len(painted)-len(text):]) == string(text):
				// The end of the footer, at the top of a pane too short for
				// the rest of it.
				from, offset = r, len(painted)-len(text)
			}
		}
		if from < 0 {
			continue
		}
		if out, ok := claudeFooterRespelled(lines, from, last, painted, []rune(claudeSquash(spelling.known)), offset); ok {
			return out, true
		}
	}
	return nil, false
}

// claudeNothingAbove reports whether every line above row r is empty.
func claudeNothingAbove(lines []string, r int) bool {
	for i := 0; i < r; i++ {
		if strings.TrimSpace(lines[i]) != "" {
			return false
		}
	}
	return true
}

// claudeFooterRespelled returns lines with rows from through last respelled:
// each of their non-space runes, which spell painted from offset on, replaced
// by the rune known has there. Spaces, and so every row's width, stay.
func claudeFooterRespelled(lines []string, from, last int, painted, known []rune, offset int) ([]string, bool) {
	if len(painted) != len(known) {
		return nil, false
	}
	out := append([]string(nil), lines...)
	k := offset
	for i := from; i <= last; i++ {
		runes := []rune(out[i])
		for j, r := range runes {
			if r == ' ' || r == '\t' {
				continue
			}
			if k >= len(painted) || r != painted[k] {
				return nil, false
			}
			runes[j] = known[k]
			k++
		}
		out[i] = string(runes)
	}
	return out, true
}

// claudeTrustingUnderFooterEnd reports a pane too small for anything of the
// folder-trust dialog but its footer's last word or two and the "Trusting:"
// row 2.1.353 and later paint under it: the pane's content is the end of the
// footer, at least its last word, then that row. Fewer words than the footer
// readers take (claudeLaunchDialogFooterTailMinWords) are evidence here only
// because the row under them is the dialog's own.
func claudeTrustingUnderFooterEnd(screen visibleText) bool {
	lines := screen.lines()
	last := len(lines) - 1
	for last >= 0 && strings.TrimSpace(lines[last]) == "" {
		last--
	}
	if last < 1 || !claudeTrustingRow(lines[last]) {
		return false
	}
	text := ""
	for i := 0; i < last; i++ {
		row := claudeTrustRowOf(lines[i])
		if row.selected || claudeTrustFrameRule(lines[i]) {
			return false
		}
		text += claudeSquash(row.label)
	}
	if len(text) < len("cancel") {
		return false
	}
	for _, spelling := range claudeFooterSpellings[:1] {
		for _, footer := range []string{spelling.painted, spelling.known} {
			if strings.HasSuffix(claudeSquash(footer), text) {
				return true
			}
		}
	}
	return false
}
