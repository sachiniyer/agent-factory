package ui

import (
	"fmt"

	"github.com/charmbracelet/lipgloss"
)

// attentionCountSuffix is the "· N need attention" fragment the Sessions
// header and the interactive status bar append when rows carry the attention
// mark (#8449 TP-4) — the TUI's answer to the web's "N sessions need
// attention" rail count (web/src/ui.ts patchNavAttention). One helper so both
// sites print the same words.
func attentionCountSuffix(n int) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf("%s%d need attention", separator, n)
}

// The suffix draws in the same attention role the row's "!" mark and the
// web's count use. On the Sessions header it sits INSIDE the header's own
// span, so the unselected variant keeps a transparent background and the
// selected one repeats the header's SurfaceRaised — nesting a transparent-bg
// style in a painted span would leave the suffix's cells unpainted. The
// status-bar variant needs no background on either bar. applyThemeStyles
// rebuilds all three from the active theme.
var attentionHeaderStyle = lipgloss.NewStyle().Foreground(activeTheme.Attention)
var attentionHeaderSelectedStyle = lipgloss.NewStyle().
	Background(activeTheme.SurfaceRaised).
	Foreground(activeTheme.Attention)
var attentionMenuStyle = lipgloss.NewStyle().Foreground(activeTheme.Attention)
