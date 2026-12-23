package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/store"
)

// This file pins the pane-preview dismissal leak where a focus move (Tab /
// Shift+Tab via cycleFocus, or LEFT/RIGHT via focusAdjacentPane) dismisses a
// live preview but keys the suppression only on the OUTGOING owner's binding
// (suppressActivePanePreview → txn.original). After focus lands on a different
// pane, the next idle preview tick uses the destination pane as the preview
// owner, so isPanePreviewSuppressed compares the suppressed original against
// the DESTINATION pane's binding and fails — re-creating the just-dismissed
// preview on the pane the user moved to. The fix re-keys the suppression on the
// destination pane's binding after the focus move, the same shape hidePane
// already uses (suppressPanePreviewForSelection(focusedAfter)).

// twoPanePreviewOn sets up a two-pane workspace (pane1=alpha, pane2=beta),
// focuses start, and selects gamma so a live preview of gamma is owned by start.
// It returns the home, both panes, and the gamma instance.
func twoPanePreviewOn(t *testing.T, startIsPane1 bool) (*home, *store.OpenPane, *store.OpenPane, *session.Instance) {
	t.Helper()
	h := paneTestHome(t)

	// pane1 = alpha (paneTestHome leaves the selection on alpha, index 0).
	pressKey(t, h, "s")
	pane1 := h.store.OpenPanes()[0]
	// pane2 = beta.
	h.sidebar.SetSelectedInstance(1)
	_ = h.selectionChanged()
	pressKey(t, h, "s")
	pane2 := h.store.OpenPanes()[1]
	require.Equal(t, 2, h.store.NumOpenPanes(), "precondition: two panes are open")
	require.Equal(t, []string{"alpha", "beta"}, visibleTitles(h),
		"precondition: panes are laid out left-to-right so forward Tab/RIGHT moves pane1→pane2")

	gamma := h.store.GetInstanceByTitle("gamma")
	start := pane1
	if !startIsPane1 {
		start = pane2
	}
	// Focus the start pane, then select gamma so a live preview of gamma is
	// owned by it (gamma is not open in any pane).
	h.focusRegion(layout.PaneRegion(start.ID()))
	h.sidebar.SetSelectedInstance(2)
	_ = h.selectionChanged()
	require.NotNil(t, h.panePreviewTxn, "precondition: a live preview of gamma exists")
	require.Equal(t, start.ID(), h.panePreviewTxn.ownerPaneID, "precondition: the preview is owned by the start pane")
	require.Same(t, gamma, h.panePreviewTxn.target.instance, "precondition: the preview target is gamma")
	return h, pane1, pane2, gamma
}

// TestPreviewDismiss_TabToSecondPane_RearmsOnDestinationPane is the headline
// repro: with two panes, dismissing a live preview via forward Tab and then
// running one idle preview tick must NOT re-create the dismissed preview on the
// destination pane.
func TestPreviewDismiss_TabToSecondPane_RearmsOnDestinationPane(t *testing.T) {
	h, pane1, pane2, _ := twoPanePreviewOn(t, true)

	// Forward Tab dismisses the preview and steps the ring from pane1 to pane2.
	_ = h.cycleFocus(false)
	require.Nil(t, h.panePreviewTxn, "forward Tab dismissed the live preview")
	require.Equal(t, layout.PaneRegion(pane2.ID()), h.ring.Active(),
		"forward Tab stepped the ring from pane1 to pane2")

	// One idle preview tick fires — the dismissed preview must NOT be re-created
	// on pane2 (the destination pane).
	fireIdlePreviewTick(h)
	assert.Nil(t, h.panePreviewTxn,
		"the dismissed preview must not re-appear on the destination pane after one idle tick")
	assert.Same(t, pane1, h.store.OpenPanes()[0], "pane1's binding is untouched (no wrong-target commit)")
	assert.Same(t, pane2, h.store.OpenPanes()[1], "pane2's binding is untouched (no wrong-target commit)")
}

// TestPreviewDismiss_ShiftTabToSecondPane_RearmsOnDestinationPane is the reverse
// variant: with the preview on pane2, Shift+Tab moves focus to pane1 and the
// dismissed preview must not re-appear there.
func TestPreviewDismiss_ShiftTabToSecondPane_RearmsOnDestinationPane(t *testing.T) {
	h, pane1, pane2, _ := twoPanePreviewOn(t, false)

	_ = h.cycleFocus(true)
	require.Nil(t, h.panePreviewTxn, "Shift+Tab dismissed the live preview")
	require.Equal(t, layout.PaneRegion(pane1.ID()), h.ring.Active(),
		"Shift+Tab stepped the ring from pane2 back to pane1")

	fireIdlePreviewTick(h)
	assert.Nil(t, h.panePreviewTxn,
		"the dismissed preview must not re-appear on the destination pane (pane1) after one idle tick")
	assert.Same(t, pane2, h.store.OpenPanes()[1], "pane2's binding is untouched (no wrong-target commit)")
}

// TestPreviewDismiss_ArrowNextToSecondPane_RearmsOnDestinationPane covers the
// LEFT/RIGHT focusAdjacentPane dismissal path, which had the same defect and
// zero test coverage. RIGHT (next) from pane1 lands on pane2.
func TestPreviewDismiss_ArrowNextToSecondPane_RearmsOnDestinationPane(t *testing.T) {
	h, pane1, pane2, _ := twoPanePreviewOn(t, true)

	_ = h.focusAdjacentPane(1)
	require.Nil(t, h.panePreviewTxn, "RIGHT dismissed the live preview")
	require.Equal(t, layout.PaneRegion(pane2.ID()), h.ring.Active(),
		"RIGHT moved focus from pane1 to pane2")

	fireIdlePreviewTick(h)
	assert.Nil(t, h.panePreviewTxn,
		"the dismissed preview must not re-appear on the destination pane after one idle tick")
	assert.Same(t, pane1, h.store.OpenPanes()[0], "pane1's binding is untouched (no wrong-target commit)")
}

// TestPreviewDismiss_ArrowPrevToSecondPane_RearmsOnDestinationPane is the LEFT
// variant: with the preview on pane2, LEFT (prev) moves focus to pane1.
func TestPreviewDismiss_ArrowPrevToSecondPane_RearmsOnDestinationPane(t *testing.T) {
	h, pane1, pane2, _ := twoPanePreviewOn(t, false)

	_ = h.focusAdjacentPane(-1)
	require.Nil(t, h.panePreviewTxn, "LEFT dismissed the live preview")
	require.Equal(t, layout.PaneRegion(pane1.ID()), h.ring.Active(),
		"LEFT moved focus from pane2 back to pane1")

	fireIdlePreviewTick(h)
	assert.Nil(t, h.panePreviewTxn,
		"the dismissed preview must not re-appear on the destination pane after one idle tick")
	assert.Same(t, pane2, h.store.OpenPanes()[1], "pane2's binding is untouched (no wrong-target commit)")
}

// TestPreviewDismiss_TabLandsOnTree_TickDoesNotRearm is the single-pane control:
// when Tab wraps to the tree (the owner pane does not change), the outgoing
// owner's suppression still holds and the idle tick does not re-create the
// preview. This isolates the leak to pane→pane traversal and guards the
// single-pane dismissal the existing tests already cover.
func TestPreviewDismiss_TabLandsOnTree_TickDoesNotRearm(t *testing.T) {
	h := paneTestHome(t)
	beta := h.store.GetInstanceByTitle("beta")

	pressKey(t, h, "s") // pane1 = alpha, the only pane
	pane1 := h.store.OpenPanes()[0]
	h.sidebar.SetSelectedInstance(1) // beta
	_ = h.selectionChanged()
	require.NotNil(t, h.panePreviewTxn, "precondition: a live preview of beta exists on pane1")
	require.Equal(t, pane1.ID(), h.panePreviewTxn.ownerPaneID)
	require.Same(t, beta, h.panePreviewTxn.target.instance, "precondition: the preview target is beta")

	// Shift+Tab dismisses the preview and wraps the ring to the tree.
	_ = h.cycleFocus(true)
	require.Nil(t, h.panePreviewTxn, "Shift+Tab dismissed the preview")
	require.Equal(t, layout.RegionTree, h.ring.Active(),
		"Shift+Tab from a single pane wraps to the tree")

	// The idle tick must NOT re-create the dismissed preview on pane1 (the
	// owner pane, which the suppression still keys correctly when focus did not
	// move to a different pane).
	fireIdlePreviewTick(h)
	assert.Nil(t, h.panePreviewTxn,
		"the dismissed preview must not re-appear on the owner pane after one idle tick (single-pane case)")
}

// TestPreviewDismiss_NoPreviewTabDoesNotSuppressFuturePreview guards the fix's
// scope: a Tab that dismissed NO preview must not record a suppression, so a
// genuine later preview on the destination pane is still created (the normal
// browsing behavior — the tree cursor names a target the focused pane diverges
// from). Over-suppressing here would make Tab navigation silently deaden the
// destination pane.
func TestPreviewDismiss_NoPreviewTabDoesNotSuppressFuturePreview(t *testing.T) {
	h := paneTestHome(t)
	alpha := h.store.GetInstanceByTitle("alpha")
	beta := h.store.GetInstanceByTitle("beta")
	gamma := h.store.GetInstanceByTitle("gamma")

	pressKey(t, h, "s") // pane1 = alpha
	pane1 := h.store.OpenPanes()[0]
	h.sidebar.SetSelectedInstance(1) // beta
	_ = h.selectionChanged()
	pressKey(t, h, "s") // pane2 = beta
	pane2 := h.store.OpenPanes()[1]

	// Restore the selection to alpha (which pane1 already shows) so there is no
	// live preview, then focus pane1 and Tab to pane2.
	h.sidebar.SetSelectedInstance(0) // alpha
	_ = h.selectionChanged()
	// selectionChanged focused pane1 (alpha is already open there), so reassert
	// focus on pane1 before the Tab.
	h.focusRegion(layout.PaneRegion(pane1.ID()))
	require.Nil(t, h.panePreviewTxn, "precondition: no live preview (pane1 shows the selection)")
	require.Nil(t, h.panePreviewSuppression, "precondition: no suppression recorded")

	_ = h.cycleFocus(false)
	require.Equal(t, layout.PaneRegion(pane2.ID()), h.ring.Active(),
		"Tab moved focus from pane1 to pane2")
	require.Nil(t, h.panePreviewSuppression,
		"a Tab that dismissed no preview must not record a suppression")

	// A subsequent divergent selection creates a real preview on pane2 — not
	// suppressed by the no-preview Tab.
	h.sidebar.SetSelectedInstance(2) // gamma
	_ = h.selectionChanged()
	require.NotNil(t, h.panePreviewTxn,
		"a genuine new preview is created on the focused pane after a no-preview Tab")
	require.Equal(t, pane2.ID(), h.panePreviewTxn.ownerPaneID)
	require.Same(t, gamma, h.panePreviewTxn.target.instance)

	// Sanity: alpha and beta bindings are unchanged.
	assert.Same(t, alpha, pane1.Instance())
	assert.Same(t, beta, pane2.Instance())
}

// TestPreviewDismiss_TabToSecondPane_EnterDoesNotCommitWrongTarget proves the
// end-to-end impact the fix exists to prevent: after Tabbing to pane2 with the
// preview dismissed and held off across the idle tick, the commit path
// (commitPanePreviewReplace, which handleEnter invokes on a previewing pane)
// must NOT rebind pane2 onto the dismissed session. With the leak, the
// re-created preview would be committed, rebinding pane2 onto gamma — the
// wrong-target commit class pane_preview.go exists to prevent.
func TestPreviewDismiss_TabToSecondPane_EnterDoesNotCommitWrongTarget(t *testing.T) {
	h, pane1, pane2, gamma := twoPanePreviewOn(t, true)
	beta := h.store.GetInstanceByTitle("beta")
	alpha := h.store.GetInstanceByTitle("alpha")

	_ = h.cycleFocus(false)
	require.Nil(t, h.panePreviewTxn, "Tab dismissed the preview")
	require.Equal(t, layout.PaneRegion(pane2.ID()), h.ring.Active())

	// The idle tick fires; with the fix the preview is not re-created on pane2.
	fireIdlePreviewTick(h)
	require.Nil(t, h.panePreviewTxn,
		"no re-created preview on pane2 for Enter to commit")

	// commitPanePreviewReplace is the exact path handleEnter takes on a
	// previewing pane; with no txn it must be a no-op.
	committed, _ := h.commitPanePreviewReplace()
	assert.Nil(t, committed, "no wrong-target commit: pane2 is not rebound onto gamma")

	// pane2 keeps its beta binding, not the dismissed gamma target.
	assert.Same(t, beta, pane2.Instance(), "pane2 keeps its beta binding (no wrong-target commit)")
	assert.Same(t, alpha, pane1.Instance(), "pane1 keeps its alpha binding")
	_ = gamma
}

// TestPreviewDismiss_ThereAndBack_StaysDismissed is the round trip the single
// suppression slot lost: Tab A→B re-keys it to B, so Shift-Tab B→A used to let
// the next tick repaint the dismissed preview on A, where Enter committed it.
func TestPreviewDismiss_ThereAndBack_StaysDismissed(t *testing.T) {
	h, pane1, pane2, _ := twoPanePreviewOn(t, true)
	alpha := h.store.GetInstanceByTitle("alpha")
	beta := h.store.GetInstanceByTitle("beta")

	_ = h.cycleFocus(false)
	fireIdlePreviewTick(h)
	require.Equal(t, layout.PaneRegion(pane2.ID()), h.ring.Active())
	require.Nil(t, h.panePreviewTxn, "Tab A→B: no preview on B")

	_ = h.cycleFocus(true)
	fireIdlePreviewTick(h)
	require.Equal(t, layout.PaneRegion(pane1.ID()), h.ring.Active())
	assert.Nil(t, h.panePreviewTxn, "Shift-Tab B→A: the dismissed preview must not come back on A")

	committed, _ := h.commitPanePreviewReplace()
	assert.Nil(t, committed, "Enter on A has no preview to commit")
	assert.Same(t, alpha, pane1.Instance())
	assert.Same(t, beta, pane2.Instance())
}

// TestPreviewDismiss_ThreePanes_StaysDismissedAcrossTheRing walks a dismissed
// preview A→B→C and back C→B→A with a tick at every stop, by Tab and by arrow.
func TestPreviewDismiss_ThreePanes_StaysDismissedAcrossTheRing(t *testing.T) {
	for _, tc := range []struct {
		name string
		move func(h *home, back bool)
	}{
		{"tab", func(h *home, back bool) { _ = h.cycleFocus(back) }},
		{"arrow", func(h *home, back bool) {
			d := 1
			if back {
				d = -1
			}
			_ = h.focusAdjacentPane(d)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := paneTestHome(t)
			delta := instanceWithFakeBackend(t, "delta")
			delta.AddTabForTest("agent", session.TabKindAgent)
			h.store.AddInstance(delta)

			var panes []*store.OpenPane
			for i := 0; i < 3; i++ {
				h.sidebar.SetSelectedInstance(i)
				_ = h.selectionChanged()
				pressKey(t, h, "s")
				panes = append(panes, h.store.OpenPanes()[i])
			}
			require.Equal(t, []string{"alpha", "beta", "gamma"}, visibleTitles(h))
			bound := []*session.Instance{panes[0].Instance(), panes[1].Instance(), panes[2].Instance()}

			h.focusRegion(layout.PaneRegion(panes[0].ID()))
			h.sidebar.SetSelectedInstance(3)
			_ = h.selectionChanged()
			require.NotNil(t, h.panePreviewTxn, "precondition: delta previews on A")
			require.Same(t, delta, h.panePreviewTxn.target.instance)

			for _, step := range []struct {
				back bool
				at   int
			}{{false, 1}, {false, 2}, {true, 1}, {true, 0}} {
				tc.move(h, step.back)
				fireIdlePreviewTick(h)
				require.Equal(t, layout.PaneRegion(panes[step.at].ID()), h.ring.Active())
				require.Nil(t, h.panePreviewTxn, "the dismissed preview stays off pane %d", step.at)
			}
			for i, p := range panes {
				assert.Same(t, bound[i], p.Instance(), "pane %d keeps its binding", i)
			}
		})
	}
}
