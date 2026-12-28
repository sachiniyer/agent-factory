package ui

import (
	"strings"
	"testing"

	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/store"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// railRowTitles lists the instance rows the rail renders, in order.
func railRowTitles(s *Sidebar) []string {
	s.syncFromStore()
	instances := s.proj.GetInstances()
	var titles []string
	for _, it := range s.visibleItems {
		if isInstanceRow(it) && !it.IsTab {
			titles = append(titles, instances[it.ItemIndex].Title)
		}
	}
	return titles
}

func onlyHide(states ...tree.RailState) map[tree.RailState]bool {
	shown := map[tree.RailState]bool{}
	for _, k := range tree.RailStates() {
		shown[k] = true
	}
	for _, k := range states {
		shown[k] = false
	}
	return shown
}

// newFilterSidebar is a rail with one working row (selected), two idle rows
// and one archived row.
func newFilterSidebar(t *testing.T) *Sidebar {
	t.Helper()
	s := NewSidebar(store.NewProjection())
	busy := archTestInstance(t, "busy", session.Running)
	addTestInstance(s, busy)
	addTestInstance(s, archTestInstance(t, "idle-one", session.Ready))
	addTestInstance(s, archTestInstance(t, "idle-two", session.Ready))
	addTestInstance(s, archTestInstance(t, "put-away", session.Archived))
	s.SelectInstance(busy)
	s.SetSize(60, 40)
	return s
}

// TestRailFilterDefaultHidesNothing pins the default (#8449 TP-2): every state
// shows, the header carries no filter indicator, and the Archived folder is
// where it was.
func TestRailFilterDefaultHidesNothing(t *testing.T) {
	s := newFilterSidebar(t)
	assert.False(t, s.RailFilterActive())
	for _, k := range tree.RailStates() {
		assert.True(t, s.RailStateShown(k), "state %q must show by default", k)
	}
	view := stripANSI(s.View())
	assert.Contains(t, view, "Sessions (3)")
	assert.Contains(t, view, "Archived (1)")
	assert.NotContains(t, view, "filtered")
	assert.NotContains(t, view, "hidden")
}

// TestRailFilterHidesSwitchedOffStatesAndSaysHowMany pins the core promise:
// a switched-off state's rows leave the rail, and the Sessions header names
// the filter and the hidden count.
func TestRailFilterHidesSwitchedOffStatesAndSaysHowMany(t *testing.T) {
	s := newFilterSidebar(t)
	s.SetRailStatesShown(onlyHide(tree.RailStateIdle))

	assert.True(t, s.RailFilterActive())
	assert.Equal(t, []string{"busy"}, railRowTitles(s))
	view := stripANSI(s.View())
	assert.Contains(t, view, "Sessions (1) · filtered · 2 hidden")
	assert.Contains(t, view, "Archived (1)", "the archive is still shown")

	// Switching every state back on restores every row and drops the indicator.
	s.SetRailStatesShown(onlyHide())
	assert.False(t, s.RailFilterActive())
	assert.Equal(t, []string{"busy", "idle-one", "idle-two"}, railRowTitles(s))
	assert.NotContains(t, stripANSI(s.View()), "filtered")
}

// TestRailFilterArchivedOffRemovesTheFolder pins the archive state: switched
// off, the folder header goes with its rows, and the hidden count says so.
func TestRailFilterArchivedOffRemovesTheFolder(t *testing.T) {
	s := newFilterSidebar(t)
	s.SetRailStatesShown(onlyHide(tree.RailStateArchived))

	for _, it := range s.visibleItems {
		assert.False(t, it.Kind == SectionArchived, "no Archived folder row may render")
	}
	view := stripANSI(s.View())
	assert.NotContains(t, view, "Archived (")
	assert.Contains(t, view, "Sessions (3) · filtered · 1 hidden")
}

// TestRailFilterMovesTheCursorOffAHiddenSelection pins the cursor rule: when
// the user's own change hides the selected row, the selection moves to the
// first row still shown rather than staying on a row they asked not to see.
func TestRailFilterMovesTheCursorOffAHiddenSelection(t *testing.T) {
	s := newFilterSidebar(t)
	s.SetRailStatesShown(onlyHide(tree.RailStateWorking))

	sel := s.GetSelectedInstance()
	require.NotNil(t, sel)
	assert.Equal(t, "idle-one", sel.Title)
	assert.Equal(t, []string{"idle-one", "idle-two"}, railRowTitles(s))
}

// TestRailFilterKeepsTheSelectedRowWhenItsStateChanges pins the exemption: a
// row whose state flips into a hidden one while the cursor is on it stays on
// the rail, and goes once the cursor leaves it. Other rows that flip go at
// once — the row state is part of the structure the rail re-derives from.
func TestRailFilterKeepsTheSelectedRowWhenItsStateChanges(t *testing.T) {
	s := newFilterSidebar(t)
	s.SetRailStatesShown(onlyHide(tree.RailStateIdle))
	require.Equal(t, []string{"busy"}, railRowTitles(s))

	busy := s.GetSelectedInstance()
	require.Equal(t, "busy", busy.Title)
	busy.SetStatusForTest(session.Ready)
	assert.Equal(t, []string{"busy"}, railRowTitles(s), "the selected row stays while the cursor is on it")
	assert.Contains(t, stripANSI(s.View()), "· 2 hidden", "the exempt row is not counted as hidden")

	// An unselected row that starts working comes back on its own.
	var idleOne *session.Instance
	for _, inst := range s.proj.GetInstances() {
		if inst.Title == "idle-one" {
			idleOne = inst
		}
	}
	idleOne.SetStatusForTest(session.Running)
	assert.Equal(t, []string{"busy", "idle-one"}, railRowTitles(s))
}

// TestRailFilterIndicatorSurvivesANarrowRail pins "never hide rows without
// saying so": as the rail narrows, the label gives way before the hidden
// count does, and no header line exceeds the rail.
func TestRailFilterIndicatorSurvivesANarrowRail(t *testing.T) {
	s := newFilterSidebar(t)
	s.SetRailStatesShown(onlyHide(tree.RailStateIdle))
	for _, w := range []int{40, 30, 24, 20, 16, 14} {
		s.SetSize(w, 40)
		view := stripANSI(s.View())
		assert.Containsf(t, view, "2 hidden", "width %d: the hidden count must stay on screen", w)
		for _, line := range strings.Split(view, "\n") {
			assert.LessOrEqualf(t, runewidth.StringWidth(line), w, "width %d: no row may exceed the rail", w)
		}
	}
}

// TestRailStateCountsCountHiddenRowsToo pins the overlay's counts: every
// session in each state, shown or not, so a switched-off state still says
// what it holds.
func TestRailStateCountsCountHiddenRowsToo(t *testing.T) {
	s := newFilterSidebar(t)
	s.SetRailStatesShown(onlyHide(tree.RailStateIdle, tree.RailStateArchived))
	counts := s.RailStateCounts()
	assert.Equal(t, 1, counts[tree.RailStateWorking])
	assert.Equal(t, 2, counts[tree.RailStateIdle])
	assert.Equal(t, 1, counts[tree.RailStateArchived])
	assert.Equal(t, 0, counts[tree.RailStateAttention])
}

// TestRailFilterNeverHidesTheAttentionCount pins that a narrowed rail cannot
// swallow a request: the header's attention count reads every live row.
func TestRailFilterNeverHidesTheAttentionCount(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	busy := archTestInstance(t, "busy", session.Running)
	addTestInstance(s, busy)
	addTestInstance(s, attentionUIInstance(t, "asks"))
	s.SelectInstance(busy)
	s.SetSize(80, 40)
	s.SetRailStatesShown(onlyHide(tree.RailStateAttention))

	assert.Equal(t, []string{"busy"}, railRowTitles(s))
	view := stripANSI(s.View())
	assert.Contains(t, view, "· 1 need attention")
	assert.Contains(t, view, "1 hidden")
}

// TestRailFilterIndicatorKeepsTheWordFilteredAtTheDefaultRail pins the
// fallback order at the default rail width: the label's count goes before
// "filtered" does, so the header still names the filter in full.
func TestRailFilterIndicatorKeepsTheWordFilteredAtTheDefaultRail(t *testing.T) {
	s := newFilterSidebar(t)
	s.SetRailStatesShown(onlyHide(tree.RailStateIdle))
	s.SetSize(36, 40)
	view := stripANSI(s.View())
	assert.Contains(t, view, "▼ Sessions · filtered · 2 hidden")
}

// TestRailFilterSearchPickLandsOnAHiddenRow pins the Codex P2 on #8512: a `/`
// search pick reaches SelectInstance, which must land on a row the filter
// hides — selected rows are exempt — rather than leave the old selection.
func TestRailFilterSearchPickLandsOnAHiddenRow(t *testing.T) {
	s := newFilterSidebar(t)
	s.SetRailStatesShown(onlyHide(tree.RailStateIdle))
	require.Equal(t, []string{"busy"}, railRowTitles(s))

	var idleTwo *session.Instance
	for _, inst := range s.proj.GetInstances() {
		if inst.Title == "idle-two" {
			idleTwo = inst
		}
	}
	s.SelectInstance(idleTwo)

	sel := s.GetSelectedInstance()
	require.NotNil(t, sel)
	assert.Equal(t, "idle-two", sel.Title, "the picked row must be selected")
	assert.Same(t, idleTwo, s.proj.GetSelectedInstance())
	assert.Equal(t, []string{"busy", "idle-two"}, railRowTitles(s))
	assert.Contains(t, stripANSI(s.View()), "1 hidden")
}

// TestRailFilterMovesTheCursorToTheFirstDrawnRow pins where the re-homed
// cursor lands under the session tree (#8919): the first row drawn, not the
// first in list order — a child listed before its parent is drawn below it.
func TestRailFilterMovesTheCursorToTheFirstDrawnRow(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	busy := archTestInstance(t, "busy", session.Running)
	kid := archTestInstance(t, "kid", session.Ready)
	boss := archTestInstance(t, "boss", session.Ready)
	kid.ReconcileShownUnder(boss.ID)
	for _, inst := range []*session.Instance{busy, kid, boss} {
		addTestInstance(s, inst)
	}
	s.SelectInstance(busy)
	s.SetSize(60, 40)
	require.Equal(t, []string{"busy", "boss"}, railRowTitles(s), "kid is folded under boss")

	s.SetRailStatesShown(onlyHide(tree.RailStateWorking))

	assert.Equal(t, []string{"boss", "kid"}, railRowTitles(s))
	assert.Equal(t, "boss", s.GetSelectedInstance().Title, "the first drawn row, not kid, the first in list order")
}
