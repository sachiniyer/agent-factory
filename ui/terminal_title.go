package ui

import (
	"fmt"
	"strings"
)

// The terminal title is the TUI's out-of-band attention signal (#8449 TP-5),
// its answer to the web's favicon, which swaps its colors while any session
// in the project needs the user (web/src/project_color.ts
// applyProjectFavicon). A terminal tab, a window list or a tmux status line
// shows the title while af is out of sight, so "(2) af · repo" is where a
// background TUI says it is waiting. The title is static text: no bell and
// no animation (#1766).

// TerminalTitlePush and TerminalTitlePop save and restore the title the user
// had before af started, using xterm's title stack (XTWINOPS 22;0 and 23;0
// push and pop both the icon and window titles). A terminal without the stack
// ignores both, the same as it ignores the OSC 2 that sets the title.
const (
	TerminalTitlePush = "\x1b[22;0t"
	TerminalTitlePop  = "\x1b[23;0t"
)

// terminalTitleApp is the name the title leads with: the command the user
// typed, as the rail's own chrome calls it.
const terminalTitleApp = "af"

// TerminalTitle is the terminal title for a TUI scoped to project (the rail
// title chip's name; empty when no project is open) with needsYou sessions
// carrying the attention mark: "af · repo", or "(2) af · repo" while any
// session needs the user. needsYou is the count the Sessions header shows.
func TerminalTitle(project string, needsYou int) string {
	title := terminalTitleApp
	if name := sanitizeTitle(project); name != "" {
		title += separator + name
	}
	if needsYou > 0 {
		title = fmt.Sprintf("(%d) %s", needsYou, title)
	}
	return title
}

// sanitizeTitle drops control characters from a project name, so a directory
// name carrying an ESC or a BEL cannot end the OSC 2 early and write the rest
// of itself to the terminal as a sequence.
func sanitizeTitle(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
}

// TerminalTitleTracker remembers the title last written, so the TUI writes the
// title only when it changes, never once per frame.
type TerminalTitleTracker struct {
	last    string
	written bool
}

// Next reports whether title differs from the one last written and records it
// as written when it does.
func (t *TerminalTitleTracker) Next(title string) bool {
	if t.written && t.last == title {
		return false
	}
	t.last, t.written = title, true
	return true
}

// Invalidate forgets the last write, so the next title is written even when
// it is unchanged. A full-screen attach hands the terminal to a nested client
// that may set its own title; af writes its title again when it takes the
// terminal back.
func (t *TerminalTitleTracker) Invalidate() {
	t.last, t.written = "", false
}
