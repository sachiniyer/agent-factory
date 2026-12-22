package ui

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/store"
)

// #7229 / b7a573e0 — SyncCursorToActiveTab resolves the parent of the
// cursor's tab row through the instance list the rows were BUILT from
// (rowInstances), not the projection's current list. A same-title
// kill+recreate swap (ReplaceInstance) re-sorts the projection in the
// middle of one reconcile pass, between the last sidebar rebuild and the
// in-place update's SyncCursorToActiveTab call. The stale ItemIndex then
// resolves a re-sorted neighbor, the tab-row search misses (tab rows only
// render for the selected instance), the fallback pins the cursor on that
// neighbor's instance row, and pushSelection commits it as the store's
// display binding — the workspace selection silently moves to a session
// the user never touched.
//
// This mirrors the daemon reconcile's in-place update window exactly:
// the sidebar is read once at the top of the pass (SelectInstance +
// SelectTabRow rebuild), a same-title swap re-sorts the projection with
// no sidebar read in between (proj.ReplaceInstance, which calls
// sortInstances), and then the in-place update of a different row calls
// SyncCursorToActiveTab directly — no syncFromStore, so rowInstances is
// still the pre-swap snapshot.

// TestSidebar_SyncCursorToActiveTabStaysOnActingInstanceAfterReorder
// drives the real Sidebar/store.Projection through the window: rows
// [x, inst, c] oldest-first; inst is selected with the cursor on its
// second tab row (ItemIndex == 1); with no sidebar read in between,
// ReplaceInstance swaps x for x2 (a newer CreatedAt) which re-sorts the
// projection to [inst, c, x2]; inst then drops a tab, SetActiveTab(0),
// and SyncCursorToActiveTab runs — the daemon's in-place update
// sequence. The cursor must stay within inst's subtree and the display
// binding must stay on inst.
func TestSidebar_SyncCursorToActiveTabStaysOnActingInstanceAfterReorder(t *testing.T) {
	base := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	mk := func(title string, ageMin int) *session.Instance {
		inst := archTestInstance(t, title, session.Ready)
		inst.CreatedAt = base.Add(time.Duration(ageMin) * time.Minute)
		return inst
	}

	s := NewSidebar(store.NewProjection())
	// Projection order is oldest-first by CreatedAt: [x, inst, c].
	x := mk("x", 0)
	inst := mk("inst", 1)
	c := mk("c", 2)
	for _, in := range []*session.Instance{x, inst, c} {
		addAgentShellTabs(in)
		addTestInstance(s, in)
	}
	s.SetSize(40, 40)

	// Select inst and park the cursor on its second tab row. The sidebar
	// rebuilds against [x, inst, c], so the cursor's ItemIndex is 1 and
	// rowInstances is the pre-swap snapshot.
	s.SelectInstance(inst)
	s.SelectTabRow("inst", 1)
	require.Same(t, inst, s.GetSelectedInstance(),
		"precondition: cursor on inst's second tab row")
	preSel := s.GetSelection()
	require.True(t, preSel.IsTab && preSel.TabIndex == 1 && preSel.ItemIndex == 1,
		"precondition: cursor on inst's tab row slot 1 at projection index 1")

	// The reconcile's same-title swap on a DIFFERENT, earlier row: swap x
	// for a same-title replacement carrying a newer CreatedAt, which
	// re-sorts the projection to [inst, c, x2]. Crucially this touches NO
	// sidebar method — rowInstances stays the pre-swap list.
	x2 := archTestInstance(t, x.Title, session.Ready)
	x2.CreatedAt = base.Add(30 * time.Minute)
	addAgentShellTabs(x2)
	require.True(t, s.proj.ReplaceInstance(x, x2),
		"precondition: same-title swap re-sorts the projection")
	// Sanity: the projection is now [inst, c, x2] (oldest-first), and the
	// stale ItemIndex 1 now names c, not inst — the bug's premise.
	proj := s.proj.GetInstances()
	require.Equal(t, []*session.Instance{inst, c, x2}, proj,
		"precondition: re-sort moved inst to index 0; stale ItemIndex 1 now names c")

	// The in-place update of the acting instance: inst drops a tab and the
	// active tab moves to slot 0, then the daemon's remapActiveTabForTabs
	// calls SyncCursorToActiveTab directly (no syncFromStore, no rebuild).
	s.proj.SetActiveTab(0)
	s.SyncCursorToActiveTab()

	// The display binding must stay on the acting instance. Without the
	// fix, the stale ItemIndex resolves the re-sorted neighbor c, the
	// tab-row search misses (c's tab rows do not render), and the
	// fallback commits c as the selected instance.
	require.Same(t, inst, s.proj.GetSelectedInstance(),
		"the display binding must stay on the acting instance after the reorder")
	require.NotSame(t, c, s.proj.GetSelectedInstance(),
		"the cursor must not be re-pinned onto the re-sorted neighbor c")

	// The cursor must rest within inst's subtree: either inst's active
	// tab row (slot 0, the one the in-place update just asserted) or its
	// instance row — never a row of c or x2.
	sel := s.GetSelection()
	require.Equal(t, SectionInstances, sel.Kind,
		"the cursor stays in the Instances section")
	require.False(t, sel.IsHeader)
	require.Same(t, inst, s.GetSelectedInstance(),
		"the cursor resolves the acting instance, not a neighbor")
	if sel.IsTab {
		require.Equal(t, 0, sel.TabIndex,
			"the cursor rests on inst's active tab row (slot 0) after the remap")
	}
}

// TestSidebar_SyncCursorToActiveTabFollowsReorderedInstanceToNewIndex
// complements the reorder-repin test: when the swap re-sorts the acting
// instance itself to a NEW projection index, the rebuilt tab-row search
// must still find it by pointer identity and land the cursor on its
// active tab row at the new position. The fix resolves the parent through
// rowInstances (the pre-swap list), so the pointer is the acting instance
// regardless of where the sort moved it.
func TestSidebar_SyncCursorToActiveTabFollowsReorderedInstanceToNewIndex(t *testing.T) {
	base := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	mk := func(title string, ageMin int) *session.Instance {
		inst := archTestInstance(t, title, session.Ready)
		inst.CreatedAt = base.Add(time.Duration(ageMin) * time.Minute)
		return inst
	}

	s := NewSidebar(store.NewProjection())
	// [x, inst, c] oldest-first; inst at index 1.
	x := mk("x", 0)
	inst := mk("inst", 1)
	c := mk("c", 2)
	for _, in := range []*session.Instance{x, inst, c} {
		addAgentShellTabs(in)
		addTestInstance(s, in)
	}
	s.SetSize(40, 40)

	s.SelectInstance(inst)
	s.SelectTabRow("inst", 1)
	require.Same(t, inst, s.GetSelectedInstance(),
		"precondition: cursor on inst's second tab row")

	// Swap c (a row BELOW the acting instance) for a same-title
	// replacement with an OLDER CreatedAt, which re-sorts the projection
	// to [c2, x, inst]. The acting instance inst moves from index 1 to
	// index 2 — the stale ItemIndex now names x, not inst.
	c2 := archTestInstance(t, c.Title, session.Ready)
	c2.CreatedAt = base.Add(-10 * time.Minute)
	addAgentShellTabs(c2)
	require.True(t, s.proj.ReplaceInstance(c, c2))
	require.Equal(t, []*session.Instance{c2, x, inst}, s.proj.GetInstances(),
		"precondition: re-sort moved inst to index 2; stale ItemIndex 1 now names x")

	s.proj.SetActiveTab(0)
	s.SyncCursorToActiveTab()

	require.Same(t, inst, s.proj.GetSelectedInstance(),
		"the display binding must stay on the acting instance after it moved index")
	require.NotSame(t, x, s.proj.GetSelectedInstance(),
		"the cursor must not be re-pinned onto the re-sorted neighbor x")
	sel := s.GetSelection()
	require.Equal(t, SectionInstances, sel.Kind)
	require.False(t, sel.IsHeader)
	require.Same(t, inst, s.GetSelectedInstance())
	if sel.IsTab {
		require.Equal(t, 0, sel.TabIndex,
			"the cursor rests on inst's active tab row at its new projection index")
	}
}

// TestSidebar_SyncCursorToActiveTabHappyPathNoReorder is the no-regression
// guard: when the projection is unchanged between the last rebuild and the
// call (the common case — bare tab jump/cycle, no concurrent swap), the
// fix's move of the parent capture from GetInstances() to rowInstances
// must not change the behavior. The cursor must still land on the acting
// instance's active tab row.
func TestSidebar_SyncCursorToActiveTabHappyPathNoReorder(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	a := archTestInstance(t, "a", session.Ready)
	b := archTestInstance(t, "b", session.Ready)
	c := archTestInstance(t, "c", session.Ready)
	for _, inst := range []*session.Instance{a, b, c} {
		addAgentShellTabs(inst)
		addTestInstance(s, inst)
	}
	s.SetSize(40, 40)

	s.SelectInstance(b)
	s.SelectTabRow("b", 0)
	require.Same(t, b, s.GetSelectedInstance(),
		"precondition: cursor on b's first tab row")

	// A bare tab jump: the active tab moves to slot 1 with no projection
	// mutation, then SyncCursorToActiveTab re-pins the cursor. The two
	// lists agree (no reorder), so the cursor must follow the active tab.
	s.proj.SetActiveTab(1)
	s.SyncCursorToActiveTab()

	require.Same(t, b, s.proj.GetSelectedInstance(),
		"the display binding stays on the acting instance")
	sel := s.GetSelection()
	require.True(t, sel.IsTab && sel.TabIndex == 1,
		"the cursor follows the active tab to slot 1")
	require.Equal(t, SectionInstances, sel.Kind)
}
