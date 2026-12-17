package ui

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// #8449 TP-5: the title leads with the needs-you count only while it is
// non-zero, and names the project with the house separator.
func TestTerminalTitle(t *testing.T) {
	cases := []struct {
		project  string
		needsYou int
		want     string
	}{
		{"repo", 0, "af · repo"},
		{"repo", 1, "(1) af · repo"},
		{"repo", 2, "(2) af · repo"},
		{"", 0, "af"},
		{"", 3, "(3) af"},
		{"  repo  ", 0, "af · repo"},
		{"repo", -1, "af · repo"},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, TerminalTitle(c.project, c.needsYou), "project %q, %d", c.project, c.needsYou)
	}
}

// A project name cannot end the OSC 2 early: control characters (ESC, BEL,
// C1) are dropped before the name reaches the terminal.
func TestTerminalTitleDropsControlCharacters(t *testing.T) {
	got := TerminalTitle("re\x1b]2;pwned\x07po\u009c", 0)
	assert.Equal(t, "af · re]2;pwnedpo", got)
	assert.NotContains(t, got, "\x1b")
	assert.NotContains(t, got, "\x07")
}

// The tracker writes the first title, then only on a change, and again after
// Invalidate even if the title is the same.
func TestTerminalTitleTrackerWritesOnlyOnChange(t *testing.T) {
	var tr TerminalTitleTracker
	assert.True(t, tr.Next("af · repo"), "the first title is written")
	assert.False(t, tr.Next("af · repo"), "an unchanged title is not rewritten")
	assert.False(t, tr.Next("af · repo"))
	assert.True(t, tr.Next("(1) af · repo"), "a count change is written")
	assert.False(t, tr.Next("(1) af · repo"))
	assert.True(t, tr.Next("af · repo"), "dropping back to zero is written")
	tr.Invalidate()
	assert.True(t, tr.Next("af · repo"), "after Invalidate the same title is written again")
	assert.False(t, tr.Next("af · repo"))
}

// The stack sequences are xterm's XTWINOPS push and pop of both titles.
func TestTerminalTitleStackSequences(t *testing.T) {
	assert.Equal(t, "\x1b[22;0t", TerminalTitlePush)
	assert.Equal(t, "\x1b[23;0t", TerminalTitlePop)
}
