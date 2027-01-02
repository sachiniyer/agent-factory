package task

import (
	"regexp"
	"strings"

	xansi "github.com/charmbracelet/x/ansi"
)

// The row anchor of the built-in limit matchers (#4721), split from limit.go
// to keep that file under the file-length ceiling (#1145).

// bannerLeadMarkers are the glyphs an agent draws in front of its own error or
// result line: Codex's error cell ("■ You’ve hit your usage limit…", captured
// verbatim in #4718) and Claude Code's result gutter ("⎿  Claude usage limit
// reached…"). Anything else before the text means it is inside something else —
// a bullet or paragraph of the agent's reply, a quotation, a diff line, a numbered
// listing, a table cell — and is not the provider speaking.
const bannerLeadMarkers = "■⎿⚠✗✘✖×"

// bannerLeadSpace is the blank a lead may hold around its marker. Claude Code
// draws its result gutter as "⎿" and a NO-BREAK space (U+00A0) before the
// text, so the plain-space set alone missed every such banner (#8880).
const bannerLeadSpace = " \t\r\u00a0"

// anchoredMatches keeps the matches that open their screen row, once ANSI styling
// is stripped from what precedes them (#4721). The detectors used to search the
// whole capture, so a healthy session that merely DISPLAYED the banner's words —
// an agent quoting it, a fixture or a diff that contains it, a summary of work on
// this very feature — and then went idle was parked as limit-blocked, and with
// failover on would have been moved to another account. A capture where the text
// appears but never opens a row is therefore unknown, not a limit: the caller
// treats it as an ordinary idle pane.
//
// The residual: a tool result that prints a file whose own line begins with the
// banner still opens a row. That cannot be told from the real thing by position
// alone, and the cost of the stricter alternative (requiring the provider's colour
// or theme) is the silent miss of #4718, so it is left to a future signal.
func anchoredMatches(content string, matches [][]int, lead *regexp.Regexp) [][]int {
	kept := matches[:0:0]
	for _, m := range matches {
		lineStart := strings.LastIndexByte(content[:m[0]], '\n') + 1
		prefix := xansi.Strip(content[lineStart:m[0]])
		if lead != nil {
			if lead.MatchString(prefix) {
				kept = append(kept, m)
			}
		} else if strings.Trim(prefix, bannerLeadSpace+bannerLeadMarkers) == "" {
			kept = append(kept, m)
		}
	}
	return kept
}
