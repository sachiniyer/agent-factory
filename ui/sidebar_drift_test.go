package ui

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/store"
)

// #7551 — every row verb resolves its target through syncFromStore, which
// lazily applies any projection mutation that landed since the last painted
// frame. rebuildVisibleItems keeps the cursor's flat index, so a mutation
// that folds or removes rows ABOVE the cursor's own row — the reconcile's
// toRemove path, a kill completing and dropping its row (handleInstanceKilled),
// an archive re-homing a row into the folder (handleInstanceArchived) —
// silently re-points the index at an earlier row: a neighbor session, a
// section header, or the root separator. The next sidebar read then names a
// row the user never selected ("cursor ended on beta"), and a verb dispatched
// against it lands on the wrong row — or on nothing, when the index lands on
// a header — exactly the play-test's silent key. followCursorRow must re-pin
// the cursor to its own row whenever that row still exists, whichever
// direction the rebuild moved it.

// TestSidebar_CursorKeepsItsRowWhenRowsVanishAbove: the row above the cursor's
// session is removed; the cursor must stay on its own tab row instead of
// drifting onto the next session.
func TestSidebar_CursorKeepsItsRowWhenRowsVanishAbove(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	alpha := archTestInstance(t, "alpha", session.Ready)
	beta := archTestInstance(t, "beta", session.Ready)
	gamma := archTestInstance(t, "gamma", session.Ready)
	for _, inst := range []*session.Instance{alpha, beta, gamma} {
		addAgentShellTabs(inst)
		addTestInstance(s, inst)
	}
	s.SetSize(40, 40)

	s.SelectInstance(beta)
	s.SelectTabRow("beta", 1)
	require.Same(t, beta, s.GetSelectedInstance(), "precondition: cursor on beta's second tab row")

	// One row vanishes above the cursor — the kept flat index then names
	// gamma's row where beta's second tab row sat.
	require.True(t, s.proj.RemoveInstance(alpha))
	require.Same(t, beta, s.GetSelectedInstance(),
		"the cursor must follow its own row, not drift onto gamma (#7551)")
	sel := s.GetSelection()
	require.True(t, sel.IsTab && sel.TabIndex == 1,
		"the cursor must still rest on beta's second tab row, not merely somewhere inside beta")
}

// TestSidebar_CursorKeepsItsRowOffTheArchivedHeader: the same removal, but the
// drifted index lands exactly on the expanded Archived folder's header — the
// shape that resolves no instance at all, so a row verb dies silently.
func TestSidebar_CursorKeepsItsRowOffTheArchivedHeader(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	alpha := archTestInstance(t, "alpha", session.Ready)
	beta := archTestInstance(t, "beta", session.Ready)
	old := archTestInstance(t, "old", session.Archived)
	for _, inst := range []*session.Instance{alpha, beta, old} {
		addAgentShellTabs(inst)
		addTestInstance(s, inst)
	}
	s.SetSize(40, 40)
	s.expandSectionKind(SectionArchived)

	s.SelectInstance(beta)
	s.SelectTabRow("beta", 1)
	require.Same(t, beta, s.GetSelectedInstance(), "precondition: cursor on beta's second tab row")

	// With the Archived folder open, dropping alpha puts the Archived header
	// exactly where the cursor's flat index points — GetSelectedInstance
	// would resolve nil and every row verb would no-op.
	require.True(t, s.proj.RemoveInstance(alpha))
	require.Same(t, beta, s.GetSelectedInstance(),
		"the cursor must follow beta's tab row, not drift onto the Archived header (#7551)")
}

// TestSidebar_CursorKeepsItsInstanceRowWhenRowsVanishAbove: the same removal
// with the cursor on the session's own INSTANCE row — the drift there slid the
// cursor down onto its first tab row (still the same session, but a different
// row than the one the user left it on).
func TestSidebar_CursorKeepsItsInstanceRowWhenRowsVanishAbove(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	alpha := archTestInstance(t, "alpha", session.Ready)
	beta := archTestInstance(t, "beta", session.Ready)
	gamma := archTestInstance(t, "gamma", session.Ready)
	for _, inst := range []*session.Instance{alpha, beta, gamma} {
		addAgentShellTabs(inst)
		addTestInstance(s, inst)
	}
	s.SetSize(40, 40)

	s.SelectInstance(beta)
	require.Same(t, beta, s.GetSelectedInstance(), "precondition: cursor on beta")
	require.False(t, s.GetSelection().IsTab, "precondition: cursor on beta's instance row")

	require.True(t, s.proj.RemoveInstance(alpha))
	sel := s.GetSelection()
	require.False(t, sel.IsHeader, "the cursor must not end up on a header")
	require.False(t, sel.IsTab,
		"the cursor must stay on beta's instance row, not slide onto a tab row (#7551)")
	require.Same(t, beta, s.GetSelectedInstance())
}

// The #7551 drift suite above parks every cursor on a LIVE row. The Archived
// folder's rows are re-sorted newest-CreatedAt-first and shifted by every
// archive/restore/kill that touches the partition, so a cursor parked on an
// archived row drifts under the same flat-index-keeps behavior — yet
// builtCursorRow/rowIdentityAt/followCursorRow only carried identity for live
// SectionInstances rows, so no re-pin ever fired for an archived cursor. A row
// verb (restore `r`, kill `D`) then resolved the drifted archived session, a
// silent wrong-target action. These tests park on an archived row and mutate
// the projection the way the event-loop completion handlers do
// (handleInstanceArchived's SetArchived mirror, handleInstanceKilled's
// RemoveInstance), then assert the cursor re-pins to its own archived session —
// the symmetry the live-row drift fix gave Sessions.

// archivedDriftSidebar builds the shared fixture: one live session (oldest
// CreatedAt) plus three archived sessions arch-new/mid/old (newest-first under
// the expanded Archived folder), with the cursor parked on arch-mid.
func archivedDriftSidebar(t *testing.T) (s *Sidebar, live, archNew, archMid, archOld *session.Instance) {
	t.Helper()
	base := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	mk := func(title string, status session.Status, ageMin int) *session.Instance {
		inst := archTestInstance(t, title, status)
		inst.CreatedAt = base.Add(time.Duration(ageMin) * time.Minute)
		return inst
	}
	s = NewSidebar(store.NewProjection())
	live = mk("live", session.Ready, 0)
	archOld = mk("arch-old", session.Archived, 1)
	archMid = mk("arch-mid", session.Archived, 2)
	archNew = mk("arch-new", session.Archived, 3)
	for _, inst := range []*session.Instance{live, archOld, archMid, archNew} {
		addTestInstance(s, inst)
	}
	s.SetSize(40, 40)
	// Expand the Archived folder — partitionByArchived renders the archived
	// rows newest-first: arch-new, arch-mid, arch-old.
	s.expandSectionKind(SectionArchived)
	parked := false
	for i, it := range s.visibleItems {
		if it.Kind == SectionArchived && !it.IsHeader &&
			s.proj.GetInstances()[it.ItemIndex] == archMid {
			s.selectedIdx = i
			parked = true
			break
		}
	}
	require.True(t, parked, "precondition: cursor parked on arch-mid")
	require.Same(t, archMid, s.GetSelectedInstance(),
		"precondition: the cursor resolves arch-mid before the mutation")
	return s, live, archNew, archMid, archOld
}

// TestSidebar_ArchivedCursorKeepsItsRowWhenLiveArchived: archiving the only
// live session (handleInstanceArchived's SetArchived mirror) inserts its row
// into the Archived partition; live is the oldest CreatedAt, so it sorts to the
// folder's bottom, and the vanished live row above shifts the parked flat index
// down onto arch-old. followCursorRow must re-pin to arch-mid by pointer, so a
// restore press acts on the session the user selected.
func TestSidebar_ArchivedCursorKeepsItsRowWhenLiveArchived(t *testing.T) {
	s, live, _, archMid, archOld := archivedDriftSidebar(t)

	// Without the re-pin the kept flat index lands on arch-old (the row that
	// now occupies arch-mid's old position), so restore would resurrect the
	// wrong session.
	live.SetArchived()
	require.Same(t, archMid, s.GetSelectedInstance(),
		"the cursor must re-pin to arch-mid, not drift onto arch-old (#7551 archived twin)")
	require.NotSame(t, archOld, s.GetSelectedInstance(),
		"restore must never target the neighbor the drift moved under the cursor")
	sel := s.GetSelection()
	require.Equal(t, SectionArchived, sel.Kind, "the cursor stays on the archived row")
	require.False(t, sel.IsHeader)
	require.Same(t, archMid, s.RowVerbTarget(),
		"a row verb (restore `r`) must act on the parked archived session, not its neighbor")
}

// TestSidebar_ArchivedCursorKeepsItsRowWhenArchivedRowRemoved: a kill
// completing (handleInstanceKilled's RemoveInstance) on the archived row ABOVE
// the cursor removes arch-new and shifts the folder up; the parked flat index
// then names arch-old. The cursor must re-pin to arch-mid.
func TestSidebar_ArchivedCursorKeepsItsRowWhenArchivedRowRemoved(t *testing.T) {
	s, _, archNew, archMid, archOld := archivedDriftSidebar(t)

	require.True(t, s.proj.RemoveInstance(archNew))
	require.Same(t, archMid, s.GetSelectedInstance(),
		"the cursor must re-pin to arch-mid after the row above it is removed")
	require.NotSame(t, archOld, s.GetSelectedInstance(),
		"the drift onto arch-old must not survive the rebuild")
	sel := s.GetSelection()
	require.Equal(t, SectionArchived, sel.Kind)
	require.False(t, sel.IsHeader)
	require.Same(t, archMid, s.RowVerbTarget(),
		"a row verb must act on the parked archived session after a kill shifts the folder")
}

// TestSidebar_ArchivedCursorFollowsRowIntoLiveOnRestore: the inverse direction —
// the parked archived session is restored (OpRestoring re-homes its row back
// into the live Instances section via ShownArchived). followCursorRow's
// instance-row fallback must carry the cursor onto the now-live row rather than
// stranding it on an archived neighbor.
func TestSidebar_ArchivedCursorFollowsRowIntoLiveOnRestore(t *testing.T) {
	s, _, _, archMid, _ := archivedDriftSidebar(t)

	// OpRestoring re-homes arch-mid into the live section immediately (ShownArchived
	// returns false while the op is in flight), the way handleRestore raises the
	// optimistic op (#1210).
	archMid.SetInFlightOpForTest(session.OpRestoring)
	require.Same(t, archMid, s.GetSelectedInstance(),
		"the cursor must follow its restored row back into the live section")
	sel := s.GetSelection()
	require.Equal(t, SectionInstances, sel.Kind,
		"a restoring row re-homes into the live Sessions section (#1210)")
	require.False(t, sel.IsHeader)
	require.Same(t, archMid, s.RowVerbTarget())
}
