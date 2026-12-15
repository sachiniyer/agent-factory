package tree

import "strings"

// StatusGlyph is one row of the sessions rail's status-slot legend: the icon
// drawn in that slot and the meaning the help overlay gives it (#8210). The
// meanings follow the state table in docs/design/interface-design.md and the
// icon consts' comments above — sentence case, " · "-joined, no caps.
type StatusGlyph struct {
	// Icon is the glyph as drawn in the status slot, minus its alignment pad;
	// "" for the blank cell a working or in-flight row draws.
	Icon    string
	Meaning string
}

// StatusGlyphs returns the rail's status-slot vocabulary, built from the same
// consts Render draws with, so the help overlay's legend reads the glyphs the
// rail paints rather than a copy that can drift from them (#8210). Order
// follows the state table's: the blank working cell, then the liveness glyphs,
// then the needs-you mark that outranks them all.
// TestStatusGlyphLegendCoversEveryStatusIcon renders every state the slot can
// hold and requires its icon to appear here.
func StatusGlyphs() []StatusGlyph {
	return []StatusGlyph{
		{strings.TrimSpace(blankIcon), "working · no glyph"},
		{strings.TrimSpace(readyIcon), "ready · waiting for input"},
		{strings.TrimSpace(lostIcon), "lost · process vanished · expected back"},
		{strings.TrimSpace(deadIcon), "dead · process exited or kill pending"},
		{strings.TrimSpace(deadIcon), "broken · prompt not delivered"},
		{strings.TrimSpace(archivedIcon), "archived · put away · restartable"},
		{strings.TrimSpace(limitIcon), "usage limit reached"},
		{strings.TrimSpace(AttentionIcon), "needs attention"},
	}
}
