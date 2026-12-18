package ui

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/store"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// findInstanceByTitle returns the projection instance titled title, or fails.
func findInstanceByTitle(s *Sidebar, t *testing.T, title string) *session.Instance {
	t.Helper()
	for _, inst := range s.proj.GetInstances() {
		if inst.Title == title {
			return inst
		}
	}
	require.Failf(t, "fixture missing instance", "no instance titled %q", title)
	return nil
}

// TestRailFilterSearchPickLandsOnHiddenArchivedRow mirrors
// TestRailFilterSearchPickLandsOnAHiddenRow for an archived target: with the
// rail filter's Archived state switched off, a `/` search pick of an archived
// session must land on its row and stay there. pushSelection never records an
// archived row as the store binding (it writes only live SectionInstances
// rows), so the picked row's filter exemption cannot come from the store — it
// must survive on its own until the cursor leaves it. Before the fix the rail
// pin lapsed the moment SetSelectedInstance returned, the very next sync
// (fired inside the pick handler) dropped the row, and the cursor drifted onto
// a neighboring live session that pushSelection then committed as the store's
// display selection.
func TestRailFilterSearchPickLandsOnHiddenArchivedRow(t *testing.T) {
	s := newFilterSidebar(t)
	s.SetRailStatesShown(onlyHide(tree.RailStateArchived))
	require.Equal(t, []string{"busy", "idle-one", "idle-two"}, railRowTitles(s),
		"precondition: Archived off hides the archived row")

	putAway := findInstanceByTitle(s, t, "put-away")
	busy := findInstanceByTitle(s, t, "busy")
	require.Same(t, busy, s.proj.GetSelectedInstance(),
		"precondition: the store binding names the prior live selection")

	s.SelectInstance(putAway)

	// The cursor-derived selection must be the picked archived session — the
	// bug drifted it onto a live neighbor.
	sel := s.GetSelectedInstance()
	require.NotNil(t, sel)
	assert.Equal(t, "put-away", sel.Title, "the picked archived row must stay selected")
	assert.Same(t, putAway, sel)

	// The row must stay on the rail through the sync the pick handler itself
	// fires, rather than evaporate and re-clamp the cursor elsewhere.
	assert.Contains(t, railRowTitles(s), "put-away",
		"the picked archived row must stay on the rail")

	// The store binding never holds an archived row (pushSelection writes only
	// live rows) — but it must NOT be hijacked onto a neighboring live session:
	// it keeps the prior live selection it held before the pick.
	assert.Same(t, busy, s.proj.GetSelectedInstance(),
		"the store binding keeps the prior live row, not a drifted neighbor")
}

// TestArchivedSearchPickPersistsWithoutFilter is the control: with no state
// filtered off, the same archived pick keeps the cursor on the archived row
// across the sync the pick handler fires. (The store binding still keeps the
// prior live session — the documented divergence an archived row never pushes
// itself into the store binding — so that is NOT asserted here.)
func TestArchivedSearchPickPersistsWithoutFilter(t *testing.T) {
	s := newFilterSidebar(t)
	require.False(t, s.RailFilterActive(), "precondition: no state is hidden")

	putAway := findInstanceByTitle(s, t, "put-away")
	s.SelectInstance(putAway)

	sel := s.GetSelectedInstance()
	require.NotNil(t, sel)
	assert.Equal(t, "put-away", sel.Title, "the picked archived row must be selected")
	assert.Same(t, putAway, sel)
	assert.Contains(t, railRowTitles(s), "put-away", "the archived row stays on the rail")
}

// TestRailFilterArchivedPickRowVerbTarget pins the restore end of the bug: with
// the cursor on the picked archived row, a selection-scoped row verb — the
// footer's restore hint plus Enter/`o` (#2489), which read
// Sidebar.GetSelectedInstance/RowVerbTarget — must resolve exactly the session
// the user searched for. Before the fix the cursor drifted onto an unrelated
// live session, so the verb would have attached/restored the wrong one.
func TestRailFilterArchivedPickRowVerbTarget(t *testing.T) {
	s := newFilterSidebar(t)
	s.SetRailStatesShown(onlyHide(tree.RailStateArchived))

	putAway := findInstanceByTitle(s, t, "put-away")
	s.SelectInstance(putAway)
	require.Same(t, putAway, s.GetSelectedInstance(), "precondition: the pick landed and stayed")

	assert.Same(t, putAway, s.RowVerbTarget(),
		"a selection-scoped verb must resolve the picked archived row, not a drifted live one")
}

// TestRailFilterArchivedPickDropsWhenCursorLeaves pins the leaving half of the
// fix's exemption lifecycle: once the cursor deliberately leaves the picked
// archived row, the row loses its filter exemption and leaves the rail — the
// pin does not strand a hidden row open after the cursor has gone. (A live row
// the cursor moves to is exempt via the store binding, so the picked archived
// row is the only one that must leave.)
func TestRailFilterArchivedPickDropsWhenCursorLeaves(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	liveInst := archTestInstance(t, "live-one", session.Ready)
	addAgentShellTabs(liveInst)
	putAway := archTestInstance(t, "put-away", session.Archived)
	addTestInstance(s, liveInst)
	addTestInstance(s, putAway)
	s.SetSize(40, 40)
	s.SelectInstance(liveInst)
	s.SetRailStatesShown(onlyHide(tree.RailStateArchived))
	require.Equal(t, []string{"live-one"}, railRowTitles(s), "precondition: Archived off hides the archived row")

	s.SelectInstance(putAway)
	require.Same(t, putAway, s.GetSelectedInstance(), "the pick landed on the archived row")
	require.Contains(t, railRowTitles(s), "put-away", "the picked row stays on the rail while the cursor is on it")

	// Navigate back up into the live instance's tab stops.
	s.Up()
	sel := s.GetSelection()
	require.Equal(t, SectionInstances, sel.Kind, "the cursor returned to a live tab")
	require.True(t, sel.IsTab)
	assert.NotContains(t, railRowTitles(s), "put-away",
		"leaving the picked archived row must drop it from the rail")
	assert.Same(t, liveInst, s.GetSelectedInstance())
}

// TestRailFilterArchivedPickReassignsToAnotherPick pins the re-pin transfer: a
// second search pick onto a different hidden archived row moves the exemption
// to the new row and drops the old one, so the archived folder never holds an
// unselected, unexempt row open.
func TestRailFilterArchivedPickReassignsToAnotherPick(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	base := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	one := archTestInstance(t, "put-away-one", session.Archived)
	one.CreatedAt = base.Add(2 * time.Minute) // newer -> renders first in the folder
	two := archTestInstance(t, "put-away-two", session.Archived)
	two.CreatedAt = base.Add(1 * time.Minute)
	addTestInstance(s, one)
	addTestInstance(s, two)
	s.SetSize(40, 40)
	s.SetRailStatesShown(onlyHide(tree.RailStateArchived))

	s.SelectInstance(one)
	require.Same(t, one, s.GetSelectedInstance())
	assert.Contains(t, railRowTitles(s), "put-away-one")

	s.SelectInstance(two)
	assert.Same(t, two, s.GetSelectedInstance(), "the second pick lands and stays")
	assert.Contains(t, railRowTitles(s), "put-away-two", "the newly picked row stays on the rail")
	assert.NotContains(t, railRowTitles(s), "put-away-one",
		"the prior archived pick drops once the cursor leaves it for another")
}

// TestRailFilterDropsArchivedPinWhenStateHidden pins the filter-change half of
// the pin's exemption lifecycle: with the cursor resting on an archived row the
// rail pin is holding, switching that state off in the filter overlay must
// release the pin and re-home the cursor to a shown session — not strand the
// now-hidden row (and its folder) on the rail. pushSelection never records an
// archived row as the store binding (it writes only live SectionInstances
// rows), so SetRailStatesShown's store-binding re-home check alone never fires
// for the cursor's archived row; without releasing the pin, railExempt keeps
// the hidden row and rebuildPreservingCursor strands the cursor on it.
func TestRailFilterDropsArchivedPinWhenStateHidden(t *testing.T) {
	s := newFilterSidebar(t)
	require.False(t, s.RailFilterActive(), "precondition: no state is hidden")

	putAway := findInstanceByTitle(s, t, "put-away")
	busy := findInstanceByTitle(s, t, "busy")
	s.SelectInstance(putAway)
	require.Same(t, putAway, s.GetSelectedInstance(), "the cursor rests on the archived row")
	require.Contains(t, railRowTitles(s), "put-away")

	s.SetRailStatesShown(onlyHide(tree.RailStateArchived))

	assert.NotContains(t, railRowTitles(s), "put-away",
		"hiding Archived must drop the cursor's pinned archived row")
	assert.Equal(t, []string{"busy", "idle-one", "idle-two"}, railRowTitles(s),
		"only the live rows stay on the rail")
	sel := s.GetSelectedInstance()
	require.NotNil(t, sel)
	assert.Same(t, busy, sel, "the cursor re-homes to the first shown session")
}

// TestRailFilterKeepsArchivedPinAcrossUnrelatedStateChange pins the scope of the
// release: a search pick that landed on a hidden archived row keeps its pin when
// the user switches a DIFFERENT state off, so the row the cursor rests on
// survives a change the user did not aim at it. Only switching off the pin's own
// state releases it (the test above).
func TestRailFilterKeepsArchivedPinAcrossUnrelatedStateChange(t *testing.T) {
	s := newFilterSidebar(t)
	s.SetRailStatesShown(onlyHide(tree.RailStateArchived))
	require.Equal(t, []string{"busy", "idle-one", "idle-two"}, railRowTitles(s),
		"precondition: Archived off hides the archived row")

	putAway := findInstanceByTitle(s, t, "put-away")
	s.SelectInstance(putAway)
	require.Same(t, putAway, s.GetSelectedInstance(), "the pick landed on the hidden archived row")
	require.Contains(t, railRowTitles(s), "put-away", "the pinned row stays on the rail")

	// Switching a different state off must not release the archived pin.
	s.SetRailStatesShown(onlyHide(tree.RailStateArchived, tree.RailStateIdle))

	assert.Contains(t, railRowTitles(s), "put-away",
		"the pinned archived row survives a change to a different state")
	assert.Same(t, putAway, s.GetSelectedInstance(), "the cursor stays on the pinned row")
}

// TestRailFilterKeepsArchivedPinWhenStaleBindingStateHidden pins the gap the
// sibling test above sidesteps: the store binding still names the prior LIVE row
// (pushSelection never binds an archived row), so the re-home condition must
// decide on the row the cursor rests on, not the stale store binding. When the
// user switches off the state that stale live binding carries — a DIFFERENT
// state than the pinned archived row's own — the pin must still hold, the
// cursor must stay on the picked archived row, and the stale binding's row must
// leave the rail (it is no longer the cursor's row, so railExempt must not keep
// it) without dragging the cursor with it. Before the fix the stale store
// binding fired the re-home, which moved the cursor off the archived row and
// cleared the pin via maintainRailPin, dropping the picked row from the rail —
// the selection hijack #8549 documented.
func TestRailFilterKeepsArchivedPinWhenStaleBindingStateHidden(t *testing.T) {
	s := newFilterSidebar(t)
	s.SetRailStatesShown(onlyHide(tree.RailStateArchived))
	require.Equal(t, []string{"busy", "idle-one", "idle-two"}, railRowTitles(s),
		"precondition: Archived off hides the archived row")

	putAway := findInstanceByTitle(s, t, "put-away")
	busy := findInstanceByTitle(s, t, "busy")
	require.Same(t, busy, s.proj.GetSelectedInstance(),
		"precondition: the store binding names the prior live selection (Running/Working)")

	s.SelectInstance(putAway)
	require.Same(t, putAway, s.GetSelectedInstance(), "the pick landed on the hidden archived row")
	require.Contains(t, railRowTitles(s), "put-away", "the pinned row stays on the rail")

	// Switch the stale store binding's OWN state off — the same state busy
	// carries — not the pin's Archived. The pin must survive.
	s.SetRailStatesShown(onlyHide(tree.RailStateArchived, tree.RailStateWorking))

	assert.Contains(t, railRowTitles(s), "put-away",
		"the pinned archived row survives a change to the stale binding's state")
	assert.Same(t, putAway, s.GetSelectedInstance(), "the cursor stays on the pinned row")
	assert.NotContains(t, railRowTitles(s), "busy",
		"the stale store binding's row leaves the rail once its state is switched off")
	assert.Same(t, busy, s.proj.GetSelectedInstance(),
		"the store binding keeps the prior live row for the workspace panes")
}

// TestRailFilterArchivedPickDropsStaleHiddenLiveBinding pins the Codex P2 review
// on this PR: when the store binding names a live row whose own state flipped
// into a filtered-out state while the cursor rested on it (kept on the rail by
// its selection exemption), a search pick of an archived row must drop that
// stale live binding from the rail. SetSelectedInstance rebuilds before moving
// the cursor, so that first rebuild still exempts the binding; once the cursor
// settles on the archived target the binding loses its exemption, but
// maintainRailPin early-returns (the pin is already at the target) and
// afterCursorMove records the new signature without rebuilding — leaving the
// stale live row on the rail even though the header counts it as hidden. The
// fix rebuilds after the cursor transition changes the binding's exemption,
// before the signature is recorded.
func TestRailFilterArchivedPickDropsStaleHiddenLiveBinding(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	liveInst := archTestInstance(t, "live-one", session.Ready)
	putAway := archTestInstance(t, "put-away", session.Archived)
	addTestInstance(s, liveInst)
	addTestInstance(s, putAway)
	s.SetSize(40, 40)
	s.SelectInstance(liveInst)

	// Switch the binding's own state off: the cursor rests on it, so it stays
	// on the rail via its selection exemption even after flipping into the
	// hidden Working state.
	s.SetRailStatesShown(onlyHide(tree.RailStateWorking, tree.RailStateArchived))
	liveInst.SetStatusForTest(session.Running)
	require.Equal(t, []string{"live-one"}, railRowTitles(s),
		"precondition: the live row stays on the rail via its exemption after flipping into the hidden Working state")

	// A search pick of the archived row must drop the stale live binding: the
	// cursor no longer rests on it, so railExempt no longer keeps it.
	s.SelectInstance(putAway)

	assert.Same(t, putAway, s.GetSelectedInstance(), "the pick landed on the archived row")
	assert.Contains(t, railRowTitles(s), "put-away", "the picked archived row stays on the rail")
	assert.NotContains(t, railRowTitles(s), "live-one",
		"the stale live binding's row leaves the rail once the cursor moves off it")
	assert.Same(t, liveInst, s.proj.GetSelectedInstance(),
		"the store binding keeps the prior live row for the workspace panes")
}
