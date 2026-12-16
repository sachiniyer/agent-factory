package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/layout"
)

// TestPaneFocusFooterHonestOnColdStart pins the footer-lie class fixed here:
// on cold start the auto-opened pane never selects a sidebar row (#1099), so
// the store's selected instance is nil and `s` (handleOpenPane) refuses "No
// session under the cursor" — yet, before the fix, the pane-focus footer
// advertised `s open pane` anyway. Per the #2935 honesty doctrine the bar must
// not advertise a key that cannot fire from the state it is shown in. Enter/o/x
// act on the focused pane's OWN binding and stay advertised; only the
// selection-bound `s` is gated. This is the app-level twin of the menu-level
// TestMenuPaneFocusOpenPaneGatesOnSelection and reproduces the bug report's
// end-to-end cold-start scene.
func TestPaneFocusFooterHonestOnColdStart(t *testing.T) {
	h := newTestHome(t)
	// One restored instance; the cursor rests on the Instances header at
	// launch, so nothing is selected — exactly the cold-start shape pinned by
	// TestColdStartFromSnapshot_LaunchSelectionParity (#1024 PR 2).
	inst := instanceWithFakeBackend(t, "alpha")
	h.store.AddInstance(inst)
	require.Nil(t, h.store.GetSelectedInstance(), "cold start binds nothing to the workspace")

	// Auto-open the first pane WITHOUT touching the selection. newTestHome
	// latches the startup auto-open off for determinism (creation_test.go), so
	// re-arm it here — this test IS the cold-start auto-open path. The auto-open
	// opens the pane from firstAutoOpenCandidate(nil) and never calls
	// SetSelectedInstance (#1099 play-test).
	h.initialPaneOpened = false
	h.maybeAutoOpenInitialPane(nil)
	resizeHome(h, 200, 40)
	require.Equal(t, 1, h.store.NumOpenPanes(), "the cold-start pane auto-opened")
	require.Nil(t, h.store.GetSelectedInstance(), "auto-open must not select a sidebar row")

	// One Tab onto the auto-opened pane: the focus ring lands on the pane region.
	pressTab(t, h, false)
	require.True(t, layout.IsPaneRegion(h.ring.Active()), "Tab must land on the focused pane")

	// The honest fix: `s` resolves the SELECTION (not the focused pane), and the
	// selection is nil here, so `s` is NOT advertised — even though a pane is
	// focused and rendered on screen.
	h.menu.SetSize(200, 1)
	out := h.menu.String()
	assert.NotContains(t, out, "open pane",
		"a focused pane with no selection must not advertise `s` — handleOpenPane refuses it")
	for _, keep := range []string{"interact", "attach", "hide pane"} {
		assert.Contains(t, out, keep, "the focused pane's own verbs (Enter/o/x) must stay advertised")
	}

	// Confirm the footer's honesty against the actual handler: with no selection
	// `s` refuses "No session under the cursor" — the very reason it is hidden.
	pressKey(t, h, "s")
	text, _ := h.errBox.RetainedNotice()
	require.Contains(t, text, "No session under the cursor",
		"`s` with no selection must refuse, matching a footer that does not advertise it")
}

// TestPaneFocusFooterDegradesToTreeWhenNoPaneDrawn pins the stale-focus half of
// the fix in syncFocus. The fallback relayout (terminal too small) clears
// m.visiblePanes WITHOUT rebuilding the focus ring, so the ring can stay Active
// on a pane region whose pane no longer exists. Before the fix the footer kept
// advertising the pane verb set (`s`/`x`/pane-Enter) for a pane that is not on
// screen, and Enter fell through to sidebar selection semantics — the #2935
// footer-lie class. syncFocus now re-homes the MENU's focus region to the tree
// (the ring itself is untouched, so key routing is unchanged) so the footer
// degrades honestly while no pane can draw.
func TestPaneFocusFooterDegradesToTreeWhenNoPaneDrawn(t *testing.T) {
	h := newTestHome(t)
	inst := instanceWithFakeBackend(t, "alpha")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	_ = h.selectionChanged()
	resizeHome(h, 200, 40)
	h.menu.SetSize(200, 1)

	// Open + focus alpha's pane via `s` from the tree (the dispatch path).
	pressKey(t, h, "s")
	require.True(t, layout.IsPaneRegion(h.ring.Active()), "the opened pane takes focus")
	require.NotEmpty(t, h.visiblePanes, "a pane is drawn")
	require.Contains(t, h.menu.String(), "hide pane",
		"a drawn focused pane advertises the pane verb set")

	// Reproduce the fallback branch's effect on visiblePanes (home_layout.go
	// sets m.visiblePanes = nil on Fallback without rebuilding the ring).
	h.visiblePanes = nil
	h.syncFocus()
	require.True(t, layout.IsPaneRegion(h.ring.Active()),
		"the ring itself is untouched — only the menu's report is redirected")

	// `hide pane` is pane-focus-only, so its absence proves the menu fell back
	// to the tree footer; the global escape hatches survive either way.
	out := h.menu.String()
	assert.NotContains(t, out, "hide pane",
		"with no pane drawn the footer must not advertise the pane-only `x` verb")
	assert.Contains(t, out, "help", "the tree/global hints survive the degrade")
	assert.Contains(t, out, "quit")
}

// TestPaneFocusFooterKeepsOpenPaneWhenCursorRestsOnHeader is the regression the
// review on this PR named. `s` resolves the store's selected instance
// (handleOpenPane), not the tree's row-scoped target — so after selecting a
// live session and moving the sidebar cursor onto a section header, the gate
// must still advertise `s` from the pane-focus footer: RowVerbTarget (and so
// m.instance) returns nil for a live binding on a header, but the store RETAINS
// the selection and `s` still opens or focuses it. The earlier gate read
// m.instance, hiding a working affordance after ordinary navigation; this pins
// that the gate now follows the store selection instead.
func TestPaneFocusFooterKeepsOpenPaneWhenCursorRestsOnHeader(t *testing.T) {
	h := newTestHome(t)
	inst := instanceWithFakeBackend(t, "alpha")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	require.Same(t, inst, h.store.GetSelectedInstance(),
		"precondition: the store's display selection is the live instance")
	_ = h.selectionChanged()
	resizeHome(h, 200, 40)
	h.menu.SetSize(200, 1)

	// Open + focus alpha's pane via `s` from the tree (the dispatch path), so
	// the focus ring — and the menu's focus region — lands on the pane.
	pressKey(t, h, "s")
	require.True(t, layout.IsPaneRegion(h.ring.Active()), "the opened pane takes focus")
	require.NotEmpty(t, h.visiblePanes, "a pane is drawn")
	require.Contains(t, h.menu.String(), "hide pane",
		"a drawn focused pane advertises the pane verb set")

	// Tour the sidebar onto the Instances header — exactly the ordinary
	// navigation the review flagged. A live binding is deliberately NOT adopted
	// onto a header (TestSidebar_RowVerbTarget_LiveBindingNotAdopted), so the
	// tree's row target is nil while the store keeps the live session `s`
	// resolves. selectionChanged re-syncs the menu off that divergence.
	h.sidebar.ClickHeaderKind(ui.SectionInstances)
	require.Nil(t, h.sidebar.RowVerbTarget(),
		"RowVerbTarget must be nil for a live binding on a header — the divergence")
	require.Same(t, inst, h.store.GetSelectedInstance(),
		"the store keeps the live selection `s` resolves while the cursor tours a header")
	_ = h.selectionChanged()

	// The honest fix: the pane-focus footer advertises `s` because the store's
	// selection is live — even though m.instance is nil on the header — and
	// Enter/o/x stay advertised on the focused pane's own binding.
	out := h.menu.String()
	assert.Contains(t, out, "open pane",
		"a focused pane with a live STORE selection must advertise `s` even while the cursor rests on a header")
	for _, keep := range []string{"interact", "attach", "hide pane"} {
		assert.Contains(t, out, keep, "the focused pane's own verbs (Enter/o/x) must stay advertised")
	}
}
