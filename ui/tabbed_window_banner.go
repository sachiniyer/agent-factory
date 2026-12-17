package ui

// The selected session's standing warnings lead its pane in full (#8449
// TP-6): a banner between the pane header and its content, over the live
// terminal and the capture alike, as the web's banner sits above its
// terminal. The banner is part of the pane's geometry rather than painted
// over it — the content gets exactly the rows that are left — so the live
// terminal is sized to what shows and a click maps to the cell under it.

// contentSize is innerSize less the warning banner: the area the capture or
// the live terminal renders into.
func (w *TabbedWindow) contentSize() (width, height int) {
	width, height = w.innerSize()
	return width, max(0, height-w.bannerRows)
}

// applyContentSize sizes the capture pane and any live terminal to
// contentSize. A zero area means the pane is auto-hidden (§2.6): don't push a
// degenerate winsize at the live attachment — the root model closes it on its
// next sync, and shrinking the tmux session to ~1x1 in the meantime would
// visibly disrupt the session for no reason.
func (w *TabbedWindow) applyContentSize() {
	width, height := w.contentSize()
	w.tab.SetSize(width, height)
	if w.live != nil && width > 0 && height > 0 {
		w.live.Resize(width, height)
	}
}

// syncWarningBanner returns this frame's banner rows for the session the pane
// shows (the preview target while previewing). Warnings come and go between
// layouts, so when the banner's height moved since the content was last
// sized, it re-sizes the content beneath it. Event-loop only, like Resize.
func (w *TabbedWindow) syncWarningBanner() []string {
	iw, ih := w.innerSize()
	rows := warningBanner(w.effectiveInstance(), iw, ih, w.answerKeyAdvertised())
	if len(rows) != w.bannerRows {
		w.bannerRows = len(rows)
		w.applyContentSize()
	}
	return rows
}
