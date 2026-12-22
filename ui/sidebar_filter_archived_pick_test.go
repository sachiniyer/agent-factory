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

// TestRailFilterKeepsBoundRowWhenAllStatesHiddenFromArchivedPin pins the Codex
// P2 review on this PR: with the cursor on a pinned archived row, switching
// off every remaining state — Archived and the bound live row's own — releases
// the pin (pinHidden) but finds no shown row to re-home onto. railExempt then
// suppressed the bound live row during the fall-through rebuild because the
// cursor was still on the archived row, leaving only the Sessions header,
// clamping the cursor onto it, and never reconciling — so the rail showed
// nothing even though a live session stayed bound. The suppression now holds
// only while the pin actually owns the cursor's archived row: once the pin is
// released the binding reclaims its exemption, its row stays on the rail, and
// the cursor lands on it instead of stranding on the header.
func TestRailFilterKeepsBoundRowWhenAllStatesHiddenFromArchivedPin(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	liveInst := archTestInstance(t, "live-one", session.Ready) // Idle
	putAway := archTestInstance(t, "put-away", session.Archived)
	addTestInstance(s, liveInst)
	addTestInstance(s, putAway)
	s.SetSize(40, 40)
	s.SelectInstance(liveInst)
	s.SelectInstance(putAway)
	require.Same(t, putAway, s.GetSelectedInstance(), "precondition: the cursor rests on the archived row")
	require.Contains(t, railRowTitles(s), "put-away")

	// Switch off Archived (releases the pin) AND the bound live row's own Idle:
	// no shown row exists to re-home onto, so the binding must reclaim its
	// exemption once the pin releases and stay on the rail.
	s.SetRailStatesShown(onlyHide(tree.RailStateIdle, tree.RailStateArchived))

	assert.Equal(t, []string{"live-one"}, railRowTitles(s),
		"the bound row stays on the rail once the pin releases")
	assert.Same(t, liveInst, s.GetSelectedInstance(),
		"the cursor re-homes onto the bound row, not the Sessions header")
}

// TestRailFilterKeepsExemptBindingWhenPrecedingRowRemoved pins the Codex P2
// review on this PR: cursorArchivedInstance resolved the cursor's ItemIndex
// against the projection's CURRENT instance list, but that index indexes the
// roster the row list was last built from. With projection order
// [A live, B selected live, C archived], Archived expanded, and B retained by
// its selection exemption after flipping into a hidden state, removing A
// re-indexes the projection so B's stale index resolves to C — cursorArchived
// then returned C, railExempt suppressed B's exemption, the rebuild dropped B,
// and the cursor drifted onto C (which maintainRailPin then pinned), so a row
// verb resolved the archived session the user never selected. Resolving the
// cursor against the built roster names B, leaves the exemption intact, and
// keeps the cursor on B across the removal.
func TestRailFilterKeepsExemptBindingWhenPrecedingRowRemoved(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	base := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	a := archTestInstance(t, "a", session.Ready)
	a.CreatedAt = base
	b := archTestInstance(t, "b", session.Ready)
	b.CreatedAt = base.Add(1 * time.Minute)
	c := archTestInstance(t, "c", session.Archived)
	c.CreatedAt = base.Add(2 * time.Minute)
	addTestInstance(s, a)
	addTestInstance(s, b)
	addTestInstance(s, c)
	s.SetSize(40, 40)
	s.expandSectionKind(SectionArchived)

	s.SelectInstance(b)
	require.Same(t, b, s.GetSelectedInstance(), "precondition: cursor on b")

	// Hide Working, then flip b into it: b stays on the rail only via its
	// selection exemption (the cursor rests on it).
	s.SetRailStatesShown(onlyHide(tree.RailStateWorking))
	b.SetStatusForTest(session.Running)
	require.Contains(t, railRowTitles(s), "b", "precondition: the bound row stays on the rail via its exemption")

	// Removing the PRECEDING session re-indexes the projection; b's stale
	// ItemIndex must not resolve against the mutated list and suppress its
	// exemption. Before the fix it resolved to c, dropped b, and drifted the
	// cursor (and the rail pin) onto c.
	require.True(t, s.proj.RemoveInstance(a))

	require.Same(t, b, s.GetSelectedInstance(),
		"the cursor must stay on b, not drift onto the archived row c")
	assert.Contains(t, railRowTitles(s), "b", "b stays on the rail")
	require.Nil(t, s.railPin, "no archived row was pinned by the drift")
}

// TestRailFilterReconcilesExemptionsAfterFollowingShiftedArchivedRow pins the
// Codex P2 review on this PR: with the cursor resting on a pinned archived row
// C and a stale store binding holding a live row B whose own state is switched
// off (kept off the rail only by railExempt's pinned-cursor suppression),
// removing a PRECEDING live session re-indexes the projection so the first
// rebuild drifts the cursor's stale flat index onto a DIFFERENT archived row D.
// followCursorRow then rebuilds (expandSectionKind) while the cursor still
// rests on D — cursorArchivedInstance no longer equals the pin, so the hidden
// binding B regains its exemption and reappears. Once followCursorRow restores
// the cursor onto C, maintainRailPin early-returns (the pin is already there)
// and afterCursorMove records the signature without rebuilding, leaving B on
// the rail even though the header counts it as hidden. The new post-pick
// rebuild covers the SetSelectedInstance path; this exercises the
// projection-mutation path through syncFromStore. The fix reconciles the
// exemptions after the cursor settles there as well.
func TestRailFilterReconcilesExemptionsAfterFollowingShiftedArchivedRow(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	base := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	a := archTestInstance(t, "a", session.Ready)
	a.CreatedAt = base
	b := archTestInstance(t, "b", session.Ready)
	b.CreatedAt = base.Add(1 * time.Minute)
	c := archTestInstance(t, "c", session.Archived)
	c.CreatedAt = base.Add(3 * time.Minute) // newer -> renders first in the archived folder
	d := archTestInstance(t, "d", session.Archived)
	d.CreatedAt = base.Add(2 * time.Minute)
	addTestInstance(s, a)
	addTestInstance(s, b)
	addTestInstance(s, c)
	addTestInstance(s, d)
	s.SetSize(60, 40)
	s.expandSectionKind(SectionArchived)

	// The store binding names b; switch Working off, then flip b into it. b
	// stays on the rail only via its selection exemption while the cursor
	// rests on it.
	s.SelectInstance(b)
	s.SetRailStatesShown(onlyHide(tree.RailStateWorking))
	b.SetStatusForTest(session.Running)
	require.Contains(t, railRowTitles(s), "b",
		"precondition: the bound row stays on the rail via its exemption after flipping into the hidden Working state")

	// Move the cursor onto the archived row c: once it rests on a pinned
	// archived row, railExempt suppresses the stale binding, so b leaves the
	// rail while the store binding keeps it for the workspace panes.
	s.SelectInstance(c)
	require.Same(t, c, s.GetSelectedInstance(), "the cursor rests on the pinned archived row")
	require.Contains(t, railRowTitles(s), "c", "the pinned archived row stays on the rail")
	require.NotContains(t, railRowTitles(s), "b",
		"precondition: the stale hidden binding's row is off the rail once the cursor is on the pinned archived row")
	require.Same(t, b, s.proj.GetSelectedInstance(),
		"precondition: the store binding keeps the prior live row for the workspace panes")

	// Removing the PRECEDING session re-indexes the projection: the rebuild
	// drifts the cursor's stale flat index onto the neighboring archived row d,
	// and followCursorRow rebuilds while the cursor is briefly on d (not the
	// pin), which re-exempts the stale binding unless the exemptions are
	// reconciled after the cursor settles back on c.
	require.True(t, s.proj.RemoveInstance(a))

	require.Same(t, c, s.GetSelectedInstance(),
		"the cursor stays on the pinned archived row after the removal")
	assert.Contains(t, railRowTitles(s), "c", "the pinned archived row stays on the rail")
	assert.NotContains(t, railRowTitles(s), "b",
		"the stale hidden binding's row must not reappear on the rail after the cursor settles back on the pinned archived row")
	assert.Same(t, b, s.proj.GetSelectedInstance(),
		"the store binding keeps the prior live row for the workspace panes")
}

// TestRailFilterReplacedPinnedArchivedRowStaysExempt pins the Codex P2 review on
// this PR: when a snapshot's same-title swap replaces the archived row the
// cursor already pins (the replacement asserted through store.SelectInstance —
// the swapInstanceFromSnapshot contract, see app/sync.go), syncFromStore rebuilds
// before moveCursorToInstance consumes the assertion. railExempt resolves the
// cursor against the pre-rebuild roster, so the cursor's stale archived row
// still equals railPin and the suppression drops the replacement's exemption —
// it then has no visible row for the cursor to follow and drifts onto a
// neighbor. Transfer the pin to the asserted replacement first (mirroring
// SetSelectedInstance's pin) so the replacement is exempt while the assertion is
// consumed.
func TestRailFilterReplacedPinnedArchivedRowStaysExempt(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	base := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	live := archTestInstance(t, "live", session.Ready)
	live.CreatedAt = base
	orig := archTestInstance(t, "pick", session.Archived)
	orig.CreatedAt = base.Add(1 * time.Minute)
	addTestInstance(s, live)
	addTestInstance(s, orig)
	s.SetSize(40, 40)
	s.SetRailStatesShown(onlyHide(tree.RailStateArchived)) // Archived off: orig is a hidden archived pick
	s.SelectInstance(orig)
	require.Same(t, orig, s.GetSelectedInstance(), "precondition: the pinned archived row is the cursor's row")
	require.Contains(t, railRowTitles(s), "pick", "precondition: the pinned archived row stays on the rail")

	// A same-title snapshot swap of the pinned archived row in place (same
	// CreatedAt so the sort keeps its index), asserted through SelectInstance —
	// the swapInstanceFromSnapshot contract.
	repl := archTestInstance(t, "pick", session.Archived)
	repl.CreatedAt = base.Add(1 * time.Minute)
	require.True(t, s.proj.ReplaceInstance(orig, repl))
	s.proj.SelectInstance(repl)

	// The cursor follows the asserted replacement, not a drifted neighbor.
	require.Same(t, repl, s.GetSelectedInstance(),
		"the replacement keeps its exemption and the cursor follows it, not a drifted neighbor")
	assert.Contains(t, railRowTitles(s), "pick", "the replacement's row stays on the rail")
}

// TestRailFilterArchivedHeaderClickTogglesFolder pins the Codex P2 review on this
// PR: with the cursor on a pinned archived row and the stale store binding
// filtered out (kept off the rail by railExempt's pinned-cursor suppression),
// clicking the Archived header moves the cursor onto the header and then calls
// ToggleSection. Its syncFromStore sees the changed filter signature — the
// cursor no longer rests on the pin, so railExempt re-exempts the stale binding
// and its row re-inserts above the header, shifting the header's flat index —
// but followCursorRow skips headers, so the cursor is left on the inserted row
// and ToggleSection reads an instance row and returns without toggling,
// selecting that row instead. Settle the exemption change while preserving the
// header (and the pin that keeps the folder populated) before the nested sync,
// so the click toggles the folder.
func TestRailFilterArchivedHeaderClickTogglesFolder(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	live := archTestInstance(t, "live", session.Ready)
	stale := archTestInstance(t, "stale", session.Ready) // the bound live row, flipped into the hidden Working state
	pick := archTestInstance(t, "pick", session.Archived)
	addTestInstance(s, live)
	addTestInstance(s, stale)
	addTestInstance(s, pick)
	s.SetSize(40, 40)

	s.SelectInstance(stale) // cursor + store binding on the live row that will be hidden
	s.SetRailStatesShown(onlyHide(tree.RailStateWorking, tree.RailStateArchived))
	stale.SetStatusForTest(session.Running) // Working off: stale stays only via its selection exemption
	s.SelectInstance(pick)                  // cursor on the pinned archived row; railPin=pick
	require.Same(t, pick, s.GetSelectedInstance(), "precondition: the cursor rests on the pinned archived row")
	require.Contains(t, railRowTitles(s), "pick")
	require.NotContains(t, railRowTitles(s), "stale",
		"precondition: the stale binding is suppressed while the cursor is on the pin")
	require.True(t, s.sections[1].Expanded, "precondition: the Archived folder is expanded for the pinned row")

	// Clicking the Archived header toggles the folder rather than drifting
	// onto the re-exempted stale binding and selecting it without toggling.
	s.ClickHeaderKind(SectionArchived)

	assert.False(t, s.sections[1].Expanded,
		"clicking the Archived header toggles the folder, not a stale live row")
}

// TestRailFilterArchivedHeaderKeyboardCollapseTogglesFolder pins the Codex P2
// review on this PR: with the cursor on a pinned archived row and the stale
// store binding's state filtered out (kept off the rail by railExempt's
// pinned-cursor suppression), pressing h/← (CollapseSection) moves the cursor
// onto the Archived header and collapses the folder. Moving off the pin
// re-exempts the stale binding, so rebuildVisibleItems re-inserts its row
// above the header, shifting the header's flat index; the rebuild retains the
// old index, leaving the cursor on the re-inserted live row, and
// afterCursorMove commits that row as the selection — so the keypress selects
// the stale binding instead of leaving the cursor on the collapsed Archived
// header. Unlike the repaired ClickHeaderKind path, the keyboard path in
// sidebar_section.go never preserves the header across this exemption-changing
// rebuild. Settle the exemption change while preserving the header (and the pin
// that keeps the folder populated) before the collapse rebuild, mirroring
// ClickHeaderKind.
func TestRailFilterArchivedHeaderKeyboardCollapseTogglesFolder(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	live := archTestInstance(t, "live", session.Ready)
	stale := archTestInstance(t, "stale", session.Ready) // the bound live row, flipped into the hidden Working state
	pick := archTestInstance(t, "pick", session.Archived)
	addTestInstance(s, live)
	addTestInstance(s, stale)
	addTestInstance(s, pick)
	s.SetSize(40, 40)

	s.SelectInstance(stale) // cursor + store binding on the live row that will be hidden
	s.SetRailStatesShown(onlyHide(tree.RailStateWorking))
	stale.SetStatusForTest(session.Running) // Working off: stale stays only via its selection exemption
	s.SelectInstance(pick)                  // cursor on the pinned archived row; railPin=pick
	require.Same(t, pick, s.GetSelectedInstance(), "precondition: the cursor rests on the pinned archived row")
	require.Contains(t, railRowTitles(s), "pick")
	require.NotContains(t, railRowTitles(s), "stale",
		"precondition: the stale binding is suppressed while the cursor is on the pin")
	require.True(t, s.sections[1].Expanded, "precondition: the Archived folder is expanded for the pinned row")

	// h/← collapses the Archived folder and leaves the cursor on its header
	// rather than drifting onto the re-exempted stale binding and selecting it.
	s.CollapseSection()

	assert.False(t, s.sections[1].Expanded,
		"collapsing the Archived folder folds it, not a stale live row")
	sel := s.rawSelection()
	assert.True(t, sel.IsHeader && sel.Kind == SectionArchived,
		"the cursor rests on the collapsed Archived header, not the re-exempted stale binding")
}
