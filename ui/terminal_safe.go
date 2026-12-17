package ui

import (
	"strings"

	xansi "github.com/charmbracelet/x/ansi"
)

// TerminalSafeText makes untrusted text safe to draw: it removes every escape
// sequence — CSI, OSC (an OSC 8 hyperlink, an OSC 52 clipboard write), DCS,
// APC and the rest — and then every C0 and C1 control character and DEL that
// survives, keeping only newline and tab. The Docs view (#8449 TP-9) runs
// proposal docs through it before rendering: agents write those docs, so a doc
// must not be able to drive the user's terminal.
func TerminalSafeText(s string) string {
	s = xansi.Strip(s)
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f:
			return -1
		}
		return r
	}, s)
}
