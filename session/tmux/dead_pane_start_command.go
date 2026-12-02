package tmux

import "strings"

// unquotePaneStartCommand undoes the VIS quoting tmux applies when it records
// pane_start_command. tmux's args_escape renders a command containing any of
// its double-quote chars (' ', '#', '\”, ';', '$', '{', '}', '%') as a
// double-quoted word and runs its bytes through utf8_stravis with
// VIS_OCTAL|VIS_CSTYLE|VIS_TAB|VIS_NL|VIS_DQ, so a literal newline is the two
// bytes \n, a tab \t, a CR \r, another control byte \NNN, and \, " — and,
// under VIS_DQ, a $ that precedes a letter, '_' or '{' — are backslash-escaped.
// af's wrapper always carries a space, so af's own recorded launch is always
// this double-quoted shape, and the launch marker and program tail must be
// matched against the bytes af wrote (its real control bytes restored). This
// inverts that encoding; a recording tmux did not double-quote passes through
// unchanged.
func unquotePaneStartCommand(s string) string {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) - 2)
	for i := 1; i < len(s)-1; {
		c := s[i]
		if c != '\\' || i == len(s)-2 {
			// A literal byte, or a trailing backslash with nothing
			// left to escape: tmux escapes a real backslash as \\,
			// so a lone trailing backslash is a malformed recording.
			b.WriteByte(c)
			i++
			continue
		}
		switch next := s[i+1]; next {
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'v':
			b.WriteByte('\v')
		case '"', '\\', '$':
			b.WriteByte(next)
		case '0', '1', '2', '3', '4', '5', '6', '7':
			// VIS_OCTAL renders a control byte as exactly three octal
			// digits; VIS_CSTYLE renders NUL as \0, padded to \000
			// when the byte that follows is itself an octal digit, so
			// a three-digit read here consumes only the NUL. Read up
			// to three digits — exactly the count tmux emits.
			val := int(next - '0')
			j := i + 2
			for ; j < i+4 && j < len(s)-1; j++ {
				d := s[j]
				if d < '0' || d > '7' {
					break
				}
				val = val<<3 | int(d-'0')
			}
			b.WriteByte(byte(val))
			i = j
			continue
		default:
			// An escape tmux never emits under these flags. Keep the
			// byte after the backslash, matching the pass-through for
			// an unrecognised sequence.
			b.WriteByte(next)
		}
		i += 2
	}
	return b.String()
}
