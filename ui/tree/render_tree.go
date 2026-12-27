package tree

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// TreeMark is where a session row sits in the session tree (#8899), set on
// the renderer before each Render. The zero value — a top-layer row with
// nothing below it — renders exactly as a row did before the tree.
type TreeMark struct {
	Depth         int
	Below         int
	Open          bool
	BelowNeedsYou bool
}

// treeIndentStep is the indent per tree level, in cells.
const treeIndentStep = 2

// SetTreeMark sets the tree position the next Render draws.
func (r *InstanceRenderer) SetTreeMark(m TreeMark) { r.treeMark = m }

// treeIndent is the indent for a row at depth.
func treeIndent(depth int) string { return strings.Repeat(" ", treeIndentStep*depth) }

// foldedAffix is what a folded row with sessions below it shows before its
// status glyph: how many sessions are below, and the needs-you mark — held
// still — when one of them needs the person. Empty otherwise.
func (m TreeMark) foldedAffix() string {
	if m.Below == 0 || m.Open {
		return ""
	}
	out := " " + lipgloss.NewStyle().Foreground(deletingTitleColor).Render(fmt.Sprintf("+%d", m.Below))
	if m.BelowNeedsYou {
		out += " " + needsYouMark(strings.TrimSpace(AttentionIcon))
	}
	return out
}

// foldedWidth is foldedAffix's width in cells.
func (m TreeMark) foldedWidth() int {
	if m.Below == 0 || m.Open {
		return 0
	}
	w := 1 + len(fmt.Sprintf("+%d", m.Below))
	if m.BelowNeedsYou {
		w += 1 + len(strings.TrimSpace(AttentionIcon))
	}
	return w
}
