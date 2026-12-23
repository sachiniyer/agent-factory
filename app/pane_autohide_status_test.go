package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
)

// TestPane_OpenHiddenThenResizeWideNoDupNoStaleStatus is the #1557 regression:
// open every instance's pane while too narrow to fit them all (earlier panes
// auto-hide), then resize wide enough for all of them. The workspace must show
// exactly one pane per instance — no duplicate for a revealed pane — and the
// "N hidden: terminal too narrow" guidance must clear once the panes fit again,
// never linger contradicting the now-visible panes.
func TestPane_OpenHiddenThenResizeWideNoDupNoStaleStatus(t *testing.T) {
	h := paneTestHome(t)
	resizeHome(h, layout.MultiPaneMinWidth-1, 24) // one pane fits

	for i := 0; i < 3; i++ {
		h.sidebar.SetSelectedInstance(i)
		_ = h.selectionChanged()
		pressKey(t, h, "s")
	}
	require.Equal(t, 3, h.store.NumOpenPanes(), "each instance opens exactly one pane")
	require.Equal(t, 1, len(h.visiblePanes), "only one pane fits at the narrow width")
	require.NotEmpty(t, h.errBox.FullError(), "an auto-hide status is shown while panes are hidden")

	// Grow wide enough to fit all three panes.
	resizeHome(h, 200, 50)

	assert.Equal(t, 3, h.store.NumOpenPanes(), "no duplicate pane is created on reveal")
	assert.Equal(t, []string{"alpha", "beta", "gamma"}, visibleTitles(h),
		"every instance is shown by exactly one pane, in order")
	assert.Equal(t, "", h.errBox.FullError(),
		"the narrow-width guidance clears once the panes fit again")
}

// openPanesForBothAndReturnHidden opens alpha's and beta's panes at a width
// where only one fits, then returns (visible instance, hidden instance) for the
// resulting split — which pane wins visibility is a store detail the callers
// don't care about, only that exactly one is hidden.
func openPanesForBothAndReturnHidden(t *testing.T, h *home) (visible, hidden *session.Instance) {
	t.Helper()
	alpha := h.store.GetInstanceByTitle("alpha")
	beta := h.store.GetInstanceByTitle("beta")
	require.NotNil(t, alpha)
	require.NotNil(t, beta)
	_, _ = h.openOrFocusPane(alpha, 0)
	_, _ = h.openOrFocusPane(beta, 0)
	require.Equal(t, 2, h.store.NumOpenPanes())
	require.Equal(t, 1, len(h.visiblePanes), "only one pane fits at the narrow width")
	visible = h.visiblePanes[0].Instance()
	hidden = alpha
	if visible == alpha {
		hidden = beta
	}
	return visible, hidden
}

// TestPane_AutoHideViaPreviewFocusStartsClearTimer is the #1685 regression:
// landing on an already-open-but-hidden pane through the mouse/preview path
// (selectionChanged → updatePanePreview → focusOpenPane) auto-hides the visible
// pane via relayout. That notice must start its 3s auto-clear timer just like
// the resize and open-or-focus paths do — the bug left updatePanePreview's
// focusOpenPane relayout setting the status but never consuming it, so the
// "N hidden" guidance lingered forever. updatePanePreview now consumes it and
// returns the clear-timer cmd, which selectionChanged batches to the event loop.
func TestPane_AutoHideViaPreviewFocusStartsClearTimer(t *testing.T) {
	h := paneTestHome(t)
	resizeHome(h, layout.MultiPaneMinWidth-1, 24) // only one pane fits

	_, hidden := openPanesForBothAndReturnHidden(t, h)

	// Reset any notice state the open path left behind so the assertion isolates
	// the preview-focus relayout.
	h.errBox.Clear()
	h.pendingPaneAutoHideStatus = ""
	h.paneAutoHideNoticeID = 0

	// Drive the mouse/preview path directly: landing on the hidden instance
	// focuses its pane, re-hiding the visible one and showing the auto-hide
	// notice — which must be consumed so the timer runs.
	cmd := h.updatePanePreview(hidden, 0, false, false)

	require.NotEmpty(t, h.errBox.FullError(), "the auto-hide notice is shown on re-hide")
	assert.Equal(t, "", h.pendingPaneAutoHideStatus,
		"the preview-focus path consumes the pending status instead of leaving it dangling (#1685)")
	require.NotNil(t, cmd,
		"updatePanePreview returns the clear-timer cmd so the notice auto-clears after 3s (#1685)")
}

// TestPane_AutoHideViaPreviewCommitToOpenTabStartsClearTimer is the #2639
// regression: a preview target can become open in another pane before Enter
// commits it. commitPanePreviewReplace then focuses that already-open pane,
// whose relayout hides the preview owner at narrow widths. The notice must be
// consumed and its clear timer returned just like every other focus relayout.
func TestPane_AutoHideViaPreviewCommitToOpenTabStartsClearTimer(t *testing.T) {
	h := paneTestHome(t)
	resizeHome(h, layout.MultiPaneMinWidth-1, 24) // only one pane fits

	visible, hidden := openPanesForBothAndReturnHidden(t, h)
	owner := h.store.FindOpenPane(visible, 0)
	target := h.store.FindOpenPane(hidden, 0)
	require.NotNil(t, owner)
	require.NotNil(t, target)
	require.NotSame(t, owner, target)

	w := h.paneWindows[owner.ID()]
	require.NotNil(t, w)
	original := paneBinding{instance: visible, tab: 0}
	preview := paneBinding{instance: hidden, tab: 0}
	seq := w.SetPreview(preview.instance, preview.tab, paneBindingLabel(original))
	h.panePreviewTxn = &panePreviewTxn{
		ownerPaneID: owner.ID(),
		original:    original,
		target:      preview,
		seq:         seq,
	}

	// Reset the notice left by setup so only the commit relayout is measured.
	h.errBox.Clear()
	h.pendingPaneAutoHideStatus = ""
	h.paneAutoHideNoticeID = 0

	committed, cmd := h.commitPanePreviewReplace()

	require.Same(t, target, committed, "the preview commits to the pane that already owns the target tab")
	require.NotEmpty(t, h.errBox.FullError(), "the commit relayout reports the newly hidden preview owner")
	assert.Equal(t, "", h.pendingPaneAutoHideStatus,
		"the preview-commit path consumes the pending status instead of leaving it forever (#2639)")
	require.NotNil(t, cmd,
		"preview commit returns the clear-timer cmd so the notice auto-clears after 3s (#2639)")
}

// TestPane_OpenFocusRefreshProducedStatusStillClears guards the Greptile edge on
// PR #1771: a status produced by the SUBSEQUENT selectionChanged refresh during
// an open-or-focus must still be drained + timed. Here focusOpenPane on the
// already-visible pane hides nothing, but the refresh reads the sidebar cursor
// (parked on the hidden instance), re-focuses that pane, and auto-hides the
// visible one — producing the status LATE. openOrFocusPane's consume runs AFTER
// selectionChanged precisely so that late status never lingers with no timer.
func TestPane_OpenFocusRefreshProducedStatusStillClears(t *testing.T) {
	h := paneTestHome(t)
	resizeHome(h, layout.MultiPaneMinWidth-1, 24) // only one pane fits

	visible, hidden := openPanesForBothAndReturnHidden(t, h)

	// Park the sidebar cursor on the hidden instance so the refresh inside the
	// next openOrFocusPane re-focuses it (and auto-hides the visible pane).
	hiddenIdx := 0
	for i, inst := range h.store.GetInstances() {
		if inst == hidden {
			hiddenIdx = i
		}
	}
	h.sidebar.SetSelectedInstance(hiddenIdx)

	h.errBox.Clear()
	h.pendingPaneAutoHideStatus = ""
	h.paneAutoHideNoticeID = 0

	// Open/focus the currently-visible instance. Its own focusOpenPane hides
	// nothing; the auto-hide status is produced by the refresh that follows.
	_, cmd := h.openOrFocusPane(visible, 0)

	require.NotEmpty(t, h.errBox.FullError(), "the refresh-produced auto-hide notice is shown")
	assert.Equal(t, "", h.pendingPaneAutoHideStatus,
		"a status produced by the refresh during open/focus is still drained (#1685)")
	require.NotNil(t, cmd,
		"openOrFocusPane returns a clear-timer cmd so the late notice auto-clears (#1685)")
}

// TestPane_AutoHideStatusNamesDisplacedTab is the #1997 regression, at the exact
// size the play-test found it (80x24, where only one pane fits). Two panes are
// open on the SAME instance — `alpha · Agent` and `alpha · Terminal` — so the
// instance title alone names BOTH of them and cannot say which one went away.
// Naming only the instance made the toast read "alpha hidden" while
// `alpha · Terminal` was visibly on screen: the UI contradicting what the user
// can see. Since #930 a pane is identified by instance AND tab, so the toast
// must name the displaced TAB.
//
// The assertion is on the RENDERED status line — the clipped text the user
// actually reads — because FullError() is the un-truncated string we passed in
// and never shows what the 80-column bar does to it (#1973).
//
// BOTH displacement directions are driven, and that is the point rather than
// symmetry for its own sake: with only the agent-displaced case, an
// implementation that hard-coded "Agent" — or read the wrong pane's tab and hit
// slot 0 by luck — passes while still being unable to name what it evicted. The
// terminal-displaced case is what forces the label to come from the displaced
// pane. (Verified by mutation: naming tab 0 unconditionally survives the first
// case and fails the second.)
func TestPane_AutoHideStatusNamesDisplacedTab(t *testing.T) {
	for _, tc := range []struct {
		name              string
		openOrder         []int // tabs opened, in order; the LAST one stays visible
		wantVisibleTab    int
		wantHiddenNamedAs string
	}{
		{
			// The issue's own repro: docs · Agent open, `t` opens docs · Terminal.
			name:              "terminal displaces agent",
			openOrder:         []int{0, 1},
			wantVisibleTab:    1,
			wantHiddenNamedAs: "alpha · Agent hidden",
		},
		{
			// The reverse: the displaced pane is NOT slot 0, so a toast that
			// cannot really name what it evicted has nothing to fall back on.
			name:              "agent displaces terminal",
			openOrder:         []int{1, 0},
			wantVisibleTab:    0,
			wantHiddenNamedAs: "alpha · › Terminal hidden",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := paneTestHome(t)
			resizeHome(h, 80, 24) // the play-test size: below MultiPaneMinWidth, one pane fits

			alpha := h.store.GetInstanceByTitle("alpha")
			require.NotNil(t, alpha)

			// Two panes on the SAME instance: the second displaces the first.
			for _, tab := range tc.openOrder {
				_, _ = h.openOrFocusPane(alpha, tab)
			}

			require.Equal(t, 2, h.store.NumOpenPanes(), "both of alpha's tabs are open as panes")
			require.Equal(t, 1, len(h.visiblePanes), "only one pane fits at 80 columns")
			require.Equal(t, tc.wantVisibleTab, h.visiblePanes[0].Tab(),
				"the last-opened pane is the visible one, so the other is the displaced one")

			rendered := h.errBox.String()
			assert.Contains(t, rendered, tc.wantHiddenNamedAs,
				"the toast names the tab that was actually displaced (#1997)")
			assert.Contains(t, rendered, "resize",
				"naming the tab must not push the recovery hint off the 80-column bar (#1973)")
			assert.Contains(t, rendered, "`"+keys.GlobalKeyBindings[keys.KeyOpenPane].Help().Key+"`",
				"nor the key half of it (#2580)")
		})
	}
}

// TestPane_AutoHideStatusDisambiguatesDuplicateTerminalTabs covers the status
// half of #2150. The pane header and the narrow-layout notice are two views of
// the same pane identity; neither may collapse two default Terminal tabs back
// to the same label after the tree has already exposed their jump slots.
func TestPane_AutoHideStatusDisambiguatesDuplicateTerminalTabs(t *testing.T) {
	h := paneTestHome(t)
	resizeHome(h, 80, 24)

	alpha := h.store.GetInstanceByTitle("alpha")
	require.NotNil(t, alpha)
	alpha.AddTabForTest("shell-2", session.TabKindShell)

	_, _ = h.openOrFocusPane(alpha, 1)
	_, _ = h.openOrFocusPane(alpha, 2)

	require.Equal(t, 2, h.store.NumOpenPanes())
	require.Len(t, h.visiblePanes, 1)
	require.Equal(t, 2, h.visiblePanes[0].Tab(), "slot 3 remains visible")
	rendered := h.errBox.String()
	assert.Contains(t, rendered, "alpha · 2 › Terminal hidden",
		"the notice identifies the displaced slot-2 terminal")
	assert.NotContains(t, rendered, "alpha · › Terminal hidden",
		"a generic Terminal label cannot identify the displaced pane")
}

// TestPane_AutoHideStatusUnnamableTabMakesNoClaim covers the other half of the
// #1997 contract: when the pane's tab cannot be named, the toast says a pane is
// hidden rather than naming the wrong one. An instance whose tabs have not
// materialized yet has no real tab list to read, and tree.TabLabels answers
// with the placeholder "Agent" slot — so naming the tab from it would present a
// guess as a fact. The toast must decline to name instead.
func TestPane_AutoHideStatusUnnamableTabMakesNoClaim(t *testing.T) {
	h := paneTestHome(t)
	resizeHome(h, 80, 24)

	// An instance with no materialized tabs: nothing can say what its tab 0 is.
	blank := instanceWithFakeBackend(t, "blank")
	h.store.AddInstance(blank)
	require.Empty(t, blank.GetTabs(), "the fixture instance has no materialized tabs")

	alpha := h.store.GetInstanceByTitle("alpha")
	require.NotNil(t, alpha)
	_, _ = h.openOrFocusPane(blank, 0)
	_, _ = h.openOrFocusPane(alpha, 0)

	rendered := h.errBox.String()
	assert.Contains(t, rendered, "a pane is hidden",
		"an unnamable pane is reported without a name (#1997)")
	assert.NotContains(t, rendered, "blank · Agent",
		"the placeholder tab slot must never be presented as the displaced tab's real name")
}

// TestPane_OpenPaneWindowIsIdempotent proves the (instance, tab) →
// at-most-one-pane invariant is enforced at the openPaneWindow chokepoint, so
// the callers that skip the FindOpenPane pre-check (auto-open, restore) cannot
// split one tab across two panes (#1557).
func TestPane_OpenPaneWindowIsIdempotent(t *testing.T) {
	h := paneTestHome(t)
	alpha := h.store.GetInstanceByTitle("alpha")

	first := h.openPaneWindow(alpha, 0)
	require.NotNil(t, first)
	second := h.openPaneWindow(alpha, 0)
	require.Same(t, first, second, "re-opening the same (instance, tab) returns the existing pane")
	assert.Equal(t, 1, h.store.NumOpenPanes(), "no duplicate pane is appended")
}

// TestPane_AutoHideStatusKeepsTheRecoveryHintAtEightyColumns is #2580 item 3.
// The bar truncates from the RIGHT, so the auto-hide notice's LAST fragment is
// the one that dies — and that fragment is the `s` key, the cheaper of the two
// remedies (no resize needed, and the only one a user cannot discover by
// fiddling). #1973 bought room for it by dropping a word; #1997 then spent that
// room making the subject a full pane identity (`alpha · Agent` rather than
// `alpha`), pushing the hint back off the end at the default terminal size.
//
// The assertion is on the RENDERED bar, not the composed string: the composed
// string always held the hint, which is exactly why this regressed unnoticed.
// `clear-cmd` is the issue's own repro name — nine characters, not a long one.
func TestPane_AutoHideStatusKeepsTheRecoveryHintAtEightyColumns(t *testing.T) {
	for _, title := range []string{"alpha", "clear-cmd"} {
		t.Run(title, func(t *testing.T) {
			h := newTestHome(t)
			inst := instanceWithFakeBackend(t, title)
			inst.AddTabForTest("agent", session.TabKindAgent)
			inst.AddTabForTest("shell", session.TabKindShell)
			h.store.AddInstance(inst)
			h.sidebar.SetSelectedInstance(0)
			_ = h.selectionChanged()
			resizeHome(h, 80, 24)

			_, _ = h.openOrFocusPane(inst, 0)
			_, _ = h.openOrFocusPane(inst, 1)
			require.Equal(t, 1, len(h.visiblePanes), "precondition: only one pane fits at 80 columns")

			rendered := h.errBox.String()
			openPaneKey := keys.GlobalKeyBindings[keys.KeyOpenPane].Help().Key
			require.NotEmpty(t, openPaneKey)

			assert.Contains(t, rendered, title+" · Agent hidden",
				"the subject still names the pane that was actually displaced (#1997)")
			assert.Contains(t, rendered, "resize", "the resize remedy survives")
			assert.Contains(t, rendered, "`"+openPaneKey+"`",
				"the key that reopens the pane without a resize must survive the 80-column bar")
			assert.NotContains(t, rendered, "\u2026",
				"a notice that fits needs no ellipsis, and a dangling `or…` reads as a fault")
			assert.NotContains(t, rendered, "E details",
				"the bar only advertises the details key for a notice it had to clip")
		})
	}
}

// TestPane_PreviewBorrowNamesTheCoveredPane is #8595: with two committed panes
// on screen, selecting a third session previews it in the focused pane, which
// covers that pane's committed binding. The auto-hide notice names the covered
// pane, as it does for a pane the layout drops, and clears when the preview
// gives the pane back.
func TestPane_PreviewBorrowNamesTheCoveredPane(t *testing.T) {
	h := paneTestHome(t)
	for i := 0; i < 2; i++ {
		h.sidebar.SetSelectedInstance(i)
		_ = h.selectionChanged()
		pressKey(t, h, "s")
	}
	require.Equal(t, []string{"alpha", "beta"}, visibleTitles(h), "precondition: both panes fit")
	require.Equal(t, "", h.errBox.FullError(), "precondition: no notice while every pane is on screen")

	h.sidebar.SetSelectedInstance(2)
	_ = h.selectionChanged()
	require.NotNil(t, h.panePreviewTxn, "precondition: gamma previews in a committed pane")
	owner := h.openPaneByID(h.panePreviewTxn.ownerPaneID)
	require.NotNil(t, owner)
	label, ok := paneStatusLabel(owner)
	require.True(t, ok)
	assert.Equal(t, label+" hidden — behind a preview; esc returns it", h.errBox.FullError(),
		"the notice names the committed pane the preview covers")

	h.cancelPanePreview(true)
	assert.Equal(t, "", h.errBox.FullError(), "the notice clears once the pane is back")
}
