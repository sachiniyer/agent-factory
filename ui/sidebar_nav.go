package ui

import (
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// syncFromStore re-derives the flattened row list when the projection (or the
// tree-structural inputs, see structureSig) changed since the last derivation,
// then re-pins the cursor. The cursor rules preserve the pre-store mutation
// behavior exactly:
//   - by default the cursor keeps its flat index, clamped by the rebuild —
//     the same drift-then-clamp the old mutation-time rebuild applied (a
//     removal can legitimately drift the cursor, e.g. onto a header while
//     naming an instance — the #717 reality the cancel path defends against);
//   - a pending SelectInstance assertion (the reconcile's #969 re-pin, the
//     search overlay, an explicit re-select) moves the cursor onto the
//     asserted instance's row — restoring the tab sub-selection when the
//     cursor was on one of its tab rows (lastCursor*); a dangling or nil
//     assertion leaves the clamped cursor as-is, matching the old "selected
//     title gone → sidebar clamp behavior" rule;
//   - except when the cursor's own session is still present but its row moved
//     out from under the index: archived into the Archived folder, or its tab
//     rows folded by an in-flight op. The cursor follows it (followCursorRow,
//     #7229).
//
// Afterwards the cursor's row (if it rests on an instance or tab row) is
// pushed back into the store so the display binding, the active tab, and the
// cursor can never disagree at a read boundary.
func (s *Sidebar) syncFromStore() {
	if s.structureSig() == s.seenSig && s.proj.SelectionSeq() == s.seenSelSeq {
		return
	}
	s.transferPinToAssertedArchived()
	prev := s.builtCursorRow()
	s.rebuildVisibleItems()
	// treeCollapsed is the user's fold of the BOUND live row's tab subtree.
	// Archiving re-homes that row into the flat Archived folder, where the
	// override no longer folds anything — it only suppresses the ▾ marker the
	// header fallback keys on, leaving an adoptable row that looks unselected
	// (#4755 review). Clear the dead override on the transition; the
	// session-identity check also drops it across a #765 same-title swap (a new
	// ID) but not across a same-session pointer replacement (#5651), which
	// re-points the override at the replacement instead.
	if s.treeCollapsed != nil {
		if sel := s.proj.GetSelectedInstance(); sel == nil ||
			!sameSession(sel, s.treeCollapsed) || sel.ShownArchived() {
			s.treeCollapsed = nil
			s.rebuildVisibleItems()
		} else if sel != s.treeCollapsed {
			s.treeCollapsed = sel
			s.rebuildVisibleItems()
		}
	}
	s.followCursorRow(prev)
	if s.proj.SelectionSeq() != s.seenSelSeq {
		if inst := s.proj.GetSelectedInstance(); inst != nil {
			s.moveCursorToInstance(inst)
		}
	}
	// Reconcile railExempt after followCursorRow settles, mirroring SetSelectedInstance's archived-target rebuild below (a projection shift briefly re-exempts the stale binding while the cursor drifts through the wrong archived row).
	if s.filter.active() && s.cursorArchivedInstance() != nil {
		s.rebuildPreservingCursor()
	}
	s.afterCursorMove()
}

// afterCursorMove pushes the cursor's selection into the store and folds the
// resulting signature/selection movement into the seen markers (safe on the
// single-threaded event loop; nothing else can write between).
func (s *Sidebar) afterCursorMove() {
	s.pushSelection()
	s.maintainRailPin()
	s.seenSig = s.structureSig()
	s.seenSelSeq = s.proj.SelectionSeq()
}

// moveCursorToInstance places the cursor on the row of target, if it is in
// the projection and its row is visible. When the cursor last rested on one of
// target's tab rows, the same tab identity is preferred so the #969 re-pin
// keeps the tab dimension across a reorder; a vanished tab falls back to the
// instance row. No-op otherwise.
func (s *Sidebar) moveCursorToInstance(target *session.Instance) {
	instIdx := -1
	for i, inst := range s.proj.GetInstances() {
		if inst == target {
			instIdx = i
			break
		}
	}
	if instIdx < 0 {
		return
	}
	wantTab := -1
	if s.proj.SameRow(s.lastCursorInst, target) {
		tabs := target.GetTabs()
		// A replacement is any same-title swap to a different instance identity:
		// a kill/recreate mints an entirely new session whose tab ids all differ
		// by construction, so the cursor must follow the equivalent tab by NAME,
		// exactly as the pane reconcile does for replacedSessionTabs (see
		// app/handle_panes.go) — otherwise the tree selection and the panes
		// disagree about which tab is "the same tab". The stable instance ID is
		// that identity: a legacy pre-#1195 row carries ID "", so a legacy→new
		// swap ("" → a real id) is a replacement too (#2498). The differing-ID
		// test already excludes "both empty", so a re-selected legacy row
		// (unchanged "" == "") is correctly NOT a replacement and keeps the
		// same-session tab-ID rule below, where a vanished id means a vanished tab.
		replacedSession := s.lastCursorInstanceID != target.ID
		switch {
		case replacedSession:
			// A same-title kill/recreate mints fresh tab IDs. Preserve the
			// equivalent replacement tab by name, matching the pane reconcile.
			for i, tab := range tabs {
				if tab.Name == s.lastCursorTabName {
					wantTab = i
					break
				}
			}
		case s.lastCursorTabID != "":
			// Within one session, an ID that vanished means the tab vanished. Do
			// not hijack the cursor onto a different tab that reused its name.
			for i, tab := range tabs {
				if tab.ID == s.lastCursorTabID {
					wantTab = i
					break
				}
			}
		case s.lastCursorTabName != "":
			// Agent and legacy/id-less rows still have unique names. Prefer that
			// identity across a reorder, then retain the historical ordinal
			// fallback.
			for i, tab := range tabs {
				if tab.Name == s.lastCursorTabName {
					wantTab = i
					break
				}
			}
			if wantTab < 0 {
				wantTab = s.lastCursorTab
			}
		default:
			wantTab = s.lastCursorTab
		}
	}
	instRow := -1
	for j, item := range s.visibleItems {
		if !isInstanceRow(item) || item.ItemIndex != instIdx {
			continue
		}
		if item.IsTab {
			if item.TabIndex == wantTab {
				s.selectedIdx = j
				return
			}
			continue
		}
		instRow = j
	}
	if instRow >= 0 {
		s.selectedIdx = instRow
	}
}

// pushSelection records the cursor's instance (when it rests on an instance or
// tab row) as the store's display binding, and — the tab dimension — a tab
// row's slot as the store's active tab, which is what makes tree tab selection
// drive the content pane's tabbed window. Header rows deliberately do NOT
// clear the binding: the workspace panes keep displaying the last selected
// instance while the cursor tours headers, exactly as the pre-store
// TabbedWindow kept its instance pointer.
//
// When the binding moves to a DIFFERENT instance the explicit collapse
// override resets and the row list is re-derived in place (the new selection
// auto-expands, the old one folds), preserving the cursor by row identity —
// the fold can shift flat indices, but never which row the user is on.
func (s *Sidebar) pushSelection() {
	sel := s.rawSelection()
	if sel.Kind != SectionInstances || sel.IsHeader {
		return
	}
	instances := s.proj.GetInstances()
	if sel.ItemIndex < 0 || sel.ItemIndex >= len(instances) {
		return
	}
	inst := instances[sel.ItemIndex]
	prev := s.proj.GetSelectedInstance()
	s.proj.SetSelectedInstance(inst)
	s.lastCursorInstanceID = inst.ID
	if sel.IsTab {
		s.proj.SetActiveTab(sel.TabIndex)
		s.lastCursorTab = sel.TabIndex
		tabs := inst.GetTabs()
		if sel.TabIndex >= 0 && sel.TabIndex < len(tabs) {
			tab := tabs[sel.TabIndex]
			s.lastCursorTabID = tab.ID
			if tab.Kind == session.TabKindAgent {
				// The daemon may heal the locally minted agent ID in place. Its
				// unique fixed name is the stable identity in that domain.
				s.lastCursorTabID = ""
			}
			s.lastCursorTabName = tab.Name
		} else {
			s.lastCursorTabID = ""
			s.lastCursorTabName = ""
		}
	} else {
		s.lastCursorTab = -1
		s.lastCursorTabID = ""
		s.lastCursorTabName = ""
	}
	s.lastCursorInst = inst
	if prev != inst {
		s.treeCollapsed = nil
		s.rebuildPreservingCursor()
	}
}

// rowIdentity is the rebuild-stable identity of a visible row: instances are
// keyed by pointer, tab rows by pointer + slot. Every caller re-derives the rows
// of an unchanged instance list (a fold, a section toggle, a selection move), so
// the pointer is exact — a title could only add a wrong match: an earlier row
// carrying the same title, such as the session the naming row's draft spells
// (#7060).
type rowIdentity struct {
	kind   SidebarSectionKind
	header bool
	inst   *session.Instance
	isTab  bool
	tab    int
}

func (s *Sidebar) rowIdentityAt(item SidebarItem) rowIdentity {
	id := rowIdentity{kind: item.Kind, header: item.IsHeader, isTab: item.IsTab, tab: item.TabIndex}
	// Archived rows are instance rows too (isInstanceRow), so they resolve the
	// same projection pointer identity — without it the cursor parked on an
	// archived row has no re-pin and drifts onto a neighbor when the folder
	// re-sorts (#7551's twin for the Archived folder).
	if isInstanceRow(item) {
		instances := s.proj.GetInstances()
		if item.ItemIndex >= 0 && item.ItemIndex < len(instances) {
			id.inst = instances[item.ItemIndex]
		}
	}
	return id
}

// rebuildPreservingCursor re-derives the row list and keeps the cursor on the
// same logical row (by rowIdentity) when it still exists; otherwise the
// rebuild's index clamp applies. Archived rows carry the same pointer identity
// as live rows, so they are matched by it too — matching by kind alone would
// re-pin onto the folder's first archived row whenever the list shifted.
func (s *Sidebar) rebuildPreservingCursor() {
	id := s.rowIdentityAt(s.rawSelection())
	s.rebuildVisibleItems()
	instances := s.proj.GetInstances()
	for j, item := range s.visibleItems {
		if item.Kind != id.kind || item.IsHeader != id.header || item.IsTab != id.isTab {
			continue
		}
		if item.IsHeader {
			s.selectedIdx = j
			return
		}
		if item.Kind == SectionInstances || item.Kind == SectionArchived {
			if item.ItemIndex < 0 || item.ItemIndex >= len(instances) ||
				instances[item.ItemIndex] != id.inst {
				continue
			}
			if item.IsTab && item.TabIndex != id.tab {
				continue
			}
		}
		s.selectedIdx = j
		return
	}
}

// rebuildVisibleItems rebuilds the flat list of visible items based on
// expand/collapse state: section headers, then — for the expanded Instances
// section — the tree rows (instances with tab children for expanded ones).
func (s *Sidebar) rebuildVisibleItems() {
	instances := s.proj.GetInstances()

	// Partition projection indices into live and archived (#1028), preserving
	// order. ItemIndex stays a projection index in both sections so every
	// downstream resolve (GetSelectedInstance, render) indexes GetInstances()
	// uniformly. The status filter (#8449 TP-2) leaves its hidden rows out of
	// both sections here, the one place the row list is derived.
	live, archived, _ := s.shownPartition()

	var items []SidebarItem
	for _, sec := range s.sections {
		// The Archived folder only appears once it holds something: no empty
		// "Archived (0)" header cluttering the rail.
		if sec.Kind == SectionArchived && len(archived) == 0 {
			continue
		}
		items = append(items, SidebarItem{Kind: sec.Kind, IsHeader: true})
		if !sec.Expanded {
			continue
		}
		switch sec.Kind {
		case SectionInstances:
			rows := tree.Flatten(len(live),
				func(i int) bool { return s.instanceExpanded(instances[live[i]]) },
				func(i int) int { return len(tree.TabLabels(instances[live[i]])) })
			for _, r := range rows {
				idx := live[r.InstanceIndex]
				item := SidebarItem{Kind: SectionInstances, ItemIndex: idx}
				if r.IsTab() {
					item.IsTab = true
					item.TabIndex = r.TabIndex
				}
				items = append(items, item)
			}
		case SectionArchived:
			// Flat rows — archived sessions have no live tabs.
			for _, idx := range archived {
				items = append(items, SidebarItem{Kind: SectionArchived, ItemIndex: idx})
			}
		}
	}
	s.visibleItems = items
	s.rowInstances = append(s.rowInstances[:0], instances...)
	// Clamp selectedIdx
	if s.selectedIdx >= len(s.visibleItems) {
		s.selectedIdx = len(s.visibleItems) - 1
	}
	if s.selectedIdx < 0 {
		s.selectedIdx = 0
	}
	// The fitted window describes the OLD list now — mark it stale so the
	// next reader (RowVerbTarget via ensureRenderedWindow, or String()'s own
	// fit) recomputes it against THIS list rather than consulting bounds that
	// no longer line up with these indices (#4755 review).
	s.hasRendered = false
}

// rawSelection returns the currently selected item without syncing against
// the store — for internal use where visibleItems is already current (or
// deliberately pre-sync, as in syncFromStore).
func (s *Sidebar) rawSelection() SidebarItem {
	if len(s.visibleItems) == 0 {
		return SidebarItem{Kind: SectionInstances, IsHeader: true}
	}
	return s.visibleItems[s.selectedIdx]
}

// GetSelection returns the currently selected sidebar item.
func (s *Sidebar) GetSelection() SidebarItem {
	s.syncFromStore()
	return s.rawSelection()
}

type sidebarTabStop struct {
	itemIndex int
	tabIndex  int
}

type sidebarNavStop struct {
	isTab      bool
	tab        sidebarTabStop
	visibleIdx int
}

// liveTabStops returns the logical vertical-nav stops for the live Instances
// tree. Instance title rows remain visible structural rows, but j/k/up/down
// stop only on tab rows; archived rows are a separate flat section and keep
// their existing selection behavior.
func (s *Sidebar) liveTabStops() []sidebarTabStop {
	instances := s.proj.GetInstances()
	live, _, _ := s.shownPartition()
	stops := make([]sidebarTabStop, 0, len(live))
	for _, idx := range live {
		inst := instances[idx]
		if !tree.Expandable(inst) {
			continue
		}
		for tab := range tree.TabLabels(inst) {
			stops = append(stops, sidebarTabStop{itemIndex: idx, tabIndex: tab})
		}
	}
	return stops
}

func (s *Sidebar) verticalNavStops() []sidebarNavStop {
	tabStops := s.liveTabStops()
	stops := make([]sidebarNavStop, 0, len(tabStops))
	for _, stop := range tabStops {
		stops = append(stops, sidebarNavStop{isTab: true, tab: stop})
	}
	for i, item := range s.visibleItems {
		if isSelectableNonTabNavStop(item) {
			stops = append(stops, sidebarNavStop{visibleIdx: i})
		}
	}
	return stops
}

func isSelectableNonTabNavStop(item SidebarItem) bool {
	return !item.IsHeader && !item.IsTab && item.Kind == SectionArchived
}

func indexOfNavStop(stops []sidebarNavStop, selectedIdx int, sel SidebarItem) int {
	for i, stop := range stops {
		if stop.isTab {
			if sel.Kind == SectionInstances && sel.IsTab &&
				stop.tab.itemIndex == sel.ItemIndex && stop.tab.tabIndex == sel.TabIndex {
				return i
			}
			continue
		}
		if stop.visibleIdx == selectedIdx && isSelectableNonTabNavStop(sel) {
			return i
		}
	}
	return -1
}

func firstNavStopAtOrAfterInstance(stops []sidebarNavStop, itemIndex int) int {
	for i, stop := range stops {
		if !stop.isTab || stop.tab.itemIndex >= itemIndex {
			return i
		}
	}
	return -1
}

func lastTabStopBeforeInstance(stops []sidebarNavStop, itemIndex int) int {
	last := -1
	for i, stop := range stops {
		if !stop.isTab {
			break
		}
		if stop.tab.itemIndex < itemIndex {
			last = i
		}
	}
	return last
}

func (s *Sidebar) selectTabStop(stop sidebarTabStop) bool {
	instances := s.proj.GetInstances()
	if stop.itemIndex < 0 || stop.itemIndex >= len(instances) {
		return false
	}
	inst := instances[stop.itemIndex]
	if !tree.Expandable(inst) {
		return false
	}
	labels := tree.TabLabels(inst)
	if stop.tabIndex < 0 || stop.tabIndex >= len(labels) {
		return false
	}

	s.proj.SetSelectedInstance(inst)
	s.proj.SetActiveTab(stop.tabIndex)
	// The folded-instance-Down case is handled in tryMoveVerticalNavStop, which
	// moves the cursor to the next instance row instead of targeting this
	// instance's hidden tabs, so selectTabStop is reached for the same instance
	// only on a normal dive into its (expanded) tabs. From a header or archived
	// cursor the target tab must be revealed and selected normally. In both
	// cases clearing the explicit-collapse override is the right thing.
	s.treeCollapsed = nil
	for i, sec := range s.sections {
		if sec.Kind == SectionInstances {
			s.sections[i].Expanded = true
			break
		}
	}
	s.rebuildVisibleItems()
	for j, item := range s.visibleItems {
		if item.Kind == SectionInstances && !item.IsHeader && item.IsTab &&
			item.ItemIndex == stop.itemIndex && item.TabIndex == stop.tabIndex {
			s.selectedIdx = j
			return true
		}
	}
	return false
}

func (s *Sidebar) selectNavStop(stop sidebarNavStop) bool {
	if stop.isTab {
		return s.selectTabStop(stop.tab)
	}
	if stop.visibleIdx < 0 || stop.visibleIdx >= len(s.visibleItems) {
		return false
	}
	if !isSelectableNonTabNavStop(s.visibleItems[stop.visibleIdx]) {
		return false
	}
	s.selectedIdx = stop.visibleIdx
	return true
}

func (s *Sidebar) tryMoveVerticalNavStop(dir int) bool {
	stops := s.verticalNavStops()
	if len(stops) == 0 {
		return false
	}

	sel := s.rawSelection()
	if sel.IsHeader {
		switch sel.Kind {
		case SectionInstances:
			if dir > 0 {
				return s.selectNavStop(stops[0])
			}
			return false
		case SectionArchived:
			if dir < 0 {
				for i := len(stops) - 1; i >= 0; i-- {
					if stops[i].isTab {
						return s.selectNavStop(stops[i])
					}
				}
			} else {
				for _, stop := range stops {
					if !stop.isTab && stop.visibleIdx > s.selectedIdx {
						return s.selectNavStop(stop)
					}
				}
			}
		}
		return false
	}

	target := -1
	if cur := indexOfNavStop(stops, s.selectedIdx, sel); cur >= 0 {
		target = cur + dir
	} else if sel.Kind == SectionInstances && !sel.IsTab {
		if dir > 0 {
			instances := s.proj.GetInstances()
			if s.treeCollapsed != nil && sel.ItemIndex >= 0 && sel.ItemIndex < len(instances) &&
				sameSession(s.treeCollapsed, instances[sel.ItemIndex]) {
				if s.moveCursorToNextInstanceRow() {
					return true
				}
				// Last live instance, folded: a Down must not target this
				// instance's hidden tabs (that would re-expand the fold, #4770).
				// Fall through to the next stop strictly past this instance —
				// the Archived rows moveVerticalNavStop's #1518 reveal fallback
				// exposes below it — so the tail lands on the first archived
				// session instead of trapping on the folded row. Until that
				// fallback runs there is no such stop, so target stays -1 and the
				// fallback reveals it.
				target = firstNavStopAtOrAfterInstance(stops, sel.ItemIndex+1)
			} else {
				target = firstNavStopAtOrAfterInstance(stops, sel.ItemIndex)
			}
		} else {
			target = lastTabStopBeforeInstance(stops, sel.ItemIndex)
		}
	}

	if target < 0 || target >= len(stops) {
		return false
	}
	return s.selectNavStop(stops[target])
}

func (s *Sidebar) moveVerticalNavStop(dir int) {
	before := s.rawSelection()
	if s.tryMoveVerticalNavStop(dir) {
		// Symmetric to the auto-open at the live tail (#1518): when Up carries the
		// cursor out of an archived row back into the live instances, fold the
		// Archived section again so it collapses as the user leaves it.
		if dir < 0 && before.Kind == SectionArchived && s.rawSelection().Kind == SectionInstances {
			s.collapseArchivedSectionForNav()
		}
		return
	}
	// Archived rows are selectable stops only after the Archived section renders
	// them. At the live-list tail, Down should reveal that folder and retry.
	if dir <= 0 || !s.downNavCanRevealArchived() || !s.expandArchivedSectionForNav() {
		return
	}
	_ = s.tryMoveVerticalNavStop(dir)
}

func (s *Sidebar) downNavCanRevealArchived() bool {
	return s.rawSelection().Kind == SectionInstances
}

// collapseArchivedSectionForNav folds the Archived section back up — the mirror
// of expandArchivedSectionForNav — after Up navigation carries the cursor out of
// an archived row and back into the live instances (#1518 symmetry). The cursor
// already rests on the live tab stop; rebuildPreservingCursor keeps it pinned
// there as the trailing archived rows disappear.
func (s *Sidebar) collapseArchivedSectionForNav() {
	for i, sec := range s.sections {
		if sec.Kind != SectionArchived {
			continue
		}
		if !sec.Expanded {
			return
		}
		s.sections[i].Expanded = false
		s.rebuildPreservingCursor()
		return
	}
}

func (s *Sidebar) expandArchivedSectionForNav() bool {
	_, archived, _ := s.shownPartition()
	if len(archived) == 0 {
		return false
	}
	for i, sec := range s.sections {
		if sec.Kind != SectionArchived {
			continue
		}
		if sec.Expanded {
			return false
		}
		s.sections[i].Expanded = true
		s.rebuildVisibleItems()
		return true
	}
	return false
}

// Down moves the cursor down through live tab stops, skipping instance titles.
func (s *Sidebar) Down() {
	s.syncFromStore()
	s.moveVerticalNavStop(1)
	s.afterCursorMove()
}

// Up moves the cursor up through live tab stops, skipping instance titles.
func (s *Sidebar) Up() {
	s.syncFromStore()
	s.moveVerticalNavStop(-1)
	s.afterCursorMove()
}

// moveCursorToInstanceRow places the cursor on the instance row (not a tab
// child) of the instance at instIdx, if visible.
func (s *Sidebar) moveCursorToInstanceRow(instIdx int) {
	for j, item := range s.visibleItems {
		if item.Kind == SectionInstances && !item.IsHeader && !item.IsTab && item.ItemIndex == instIdx {
			s.selectedIdx = j
			return
		}
	}
}

// moveCursorToNextInstanceRow advances the cursor to the next live instance
// row below the current cursor, if one is visible in the Instances section,
// and reports whether the cursor moved. It returns false when the cursor
// already rests on the last instance row (there is nothing below it to move
// to within the section). Used by Down off an explicitly folded instance to
// move past it instead of diving into its hidden tabs.
//
// The row predicate mirrors the one normal vertical nav (liveTabStops) uses
// to decide what is a stop: in-flight
// (non-expandable) instance rows are skipped so a folded-Down does not
// retarget selection onto a transient session that normal j/k navigation
// never stops on. When no next expandable instance row is visible, this
// returns false so the caller's reveal-Archived fallback (or a no-op) takes
// over instead of trapping the cursor on a non-target row.
func (s *Sidebar) moveCursorToNextInstanceRow() bool {
	instances := s.proj.GetInstances()
	for j := s.selectedIdx + 1; j < len(s.visibleItems); j++ {
		item := s.visibleItems[j]
		if item.Kind != SectionInstances || item.IsHeader || item.IsTab {
			continue
		}
		if item.ItemIndex >= 0 && item.ItemIndex < len(instances) && !tree.Expandable(instances[item.ItemIndex]) {
			continue
		}
		s.selectedIdx = j
		return true
	}
	return false
}

// GetSelectedInstance returns the instance under the cursor — including when
// the cursor rests on one of its tab rows — or nil when the cursor rests on a
// section header. Note this is the cursor-derived selection; the store's
// GetSelectedInstance is the sticky display selection the workspace panes
// render.
func (s *Sidebar) GetSelectedInstance() *session.Instance {
	s.syncFromStore()
	sel := s.rawSelection()
	// An archived row (#1028) is a real instance row too, so it resolves here —
	// this is what lets the restore action, including the Enter/`o` restore of a
	// resting row (#2489), read the selected archived session.
	if !isInstanceRow(sel) {
		return nil
	}
	instances := s.proj.GetInstances()
	if sel.ItemIndex < 0 || sel.ItemIndex >= len(instances) {
		return nil
	}
	return instances[sel.ItemIndex]
}

// RowVerbTarget resolves the instance a selection-scoped row verb — the
// footer's instance hints plus `r`/`D`/`c` dispatch — should act on (#4755).
// The cursor's own row wins whenever it rests on an instance row. When the
// cursor rests on a section header, the answer is the store's sticky display
// binding — but only while all of these hold: the binding is a resting row
// (resting LIVENESS, not the LifecycleAction verb — a fenced resting row such
// as startup-unknown still owns its marked row, and each handler gates its
// own capability); the cursor's header owns the section the bound row renders
// in (an Archived row under the Archived folder, a lost/dead or mid-restore
// row under Sessions — a foreign header carries no row's verbs); and the row
// is inside the rendered window — the ▾ marker exists only there, so a row in
// a collapsed folder or scrolled past the fitted viewport resolves to nothing.
// A live binding is never adopted — section headers carry folder verbs only,
// and the panes legitimately keep displaying that live selection.
func (s *Sidebar) RowVerbTarget() *session.Instance {
	if inst := s.GetSelectedInstance(); inst != nil {
		return inst
	}
	sel := s.rawSelection()
	if !sel.IsHeader {
		return nil
	}
	bound := s.proj.GetSelectedInstance()
	if bound == nil || !bound.IsResting() {
		return nil
	}
	// The bound row must carry its ▾ marker for a header to borrow it: a
	// leftover tab-collapse override (a live row folded, then lost/archived)
	// renders ▸ instead — verbs must not land on a row that reads unselected
	// (#4755 review). A mid-op row has no arrow at all and is refused the
	// same way.
	if !s.instanceExpanded(bound) {
		return nil
	}
	wantSection := SectionInstances
	if bound.ShownArchived() {
		wantSection = SectionArchived
	}
	if sel.Kind != wantSection {
		return nil
	}
	// The fitted window is only valid for the list it was computed on;
	// rebuildVisibleItems invalidates it and this refit answers against the
	// list as it will actually render — a rebuild that just revealed or hid
	// the bound row gets the right verdict in the same update (#4755 review).
	s.ensureRenderedWindow()
	for i, inst := range s.proj.GetInstances() {
		if inst != bound {
			continue
		}
		for j, item := range s.visibleItems {
			if isInstanceRow(item) && !item.IsTab && item.ItemIndex == i {
				// The ▾ marker renders only inside the fitted window
				// (sidebar_render.go). A bound row beyond it — deeper than
				// the viewport in a long expanded folder — is on no frame's
				// screen, so it may not take row verbs.
				if j < s.renderedStart || j >= s.renderedEnd {
					return nil
				}
				return bound
			}
		}
		return nil
	}
	return nil
}

// SetSelectedInstance sets the cursor to point at the given instance index.
// The section holding the target (Instances, or the Archived folder for an
// archived session, #1028) is expanded first so the target row is always
// reachable.
func (s *Sidebar) SetSelectedInstance(idx int) {
	s.syncFromStore()
	instances := s.proj.GetInstances()
	if idx < 0 || idx >= len(instances) {
		return
	}
	// A target the status filter hides (#8449 TP-2) — a search pick, a restore
	// selection — is exempt from the moment it is asked for: the rebuilds below
	// run while the store still selects the old row, so without the pin the
	// target's row would not exist for the cursor to land on. pushSelection
	// makes a LIVE target the store's selection, whose own exemption takes over;
	// an ARCHIVED target never reaches the store binding (pushSelection writes
	// only live SectionInstances rows), so its exemption must outlive this call.
	// afterCursorMove's maintainRailPin hands the pin off: it keeps it pointed at
	// the archived row the cursor rests on, and clears it once the cursor leaves,
	// so a hidden archived pick stays on the rail across the syncs the pick
	// handler itself fires instead of evaporating and drifting the cursor onto a
	// neighboring live row.
	s.railPin = instances[idx]
	// Expand whichever section holds the target so its row is part of visibleItems;
	// otherwise the search below would silently no-op (#1210: ShownArchived match).
	if instances[idx].ShownArchived() {
		s.expandSectionKind(SectionArchived)
	} else {
		s.ExpandInstancesSection()
	}
	// Find the visible instance row (either section) for this projection index.
	for i, item := range s.visibleItems {
		if isInstanceRow(item) && !item.IsTab && item.ItemIndex == idx {
			s.selectedIdx = i
			break
		}
	}
	// The expandSectionKind rebuild above ran while the cursor still rested
	// on the prior row, so railExempt still exempted the stale store binding
	// (cursorArchivedInstance was nil then). Settling on an ARCHIVED target
	// flips that binding's exemption, but maintainRailPin early-returns (the
	// pin is already at the target) and afterCursorMove records the signature
	// without rebuilding — leaving the stale live row on the rail. Rebuild
	// before the signature is recorded so the rail reflects railExempt.
	if instances[idx].ShownArchived() && s.filter.active() {
		s.rebuildPreservingCursor()
	}
	s.afterCursorMove()
}

// expandSectionKind expands the given section and rebuilds. Shared by
// SetSelectedInstance's Instances/Archived branches.
func (s *Sidebar) expandSectionKind(kind SidebarSectionKind) {
	for i, sec := range s.sections {
		if sec.Kind == kind {
			s.sections[i].Expanded = true
			break
		}
	}
	s.rebuildVisibleItems()
}

// SelectInstance finds and selects the given instance.
func (s *Sidebar) SelectInstance(target *session.Instance) {
	s.syncFromStore()
	for i, inst := range s.proj.GetInstances() {
		if inst == target {
			s.SetSelectedInstance(i)
			return
		}
	}
}

// SyncCursorToActiveTab moves the cursor onto the selected instance's
// active-tab row after a tab jump/cycle/create/close changed the active tab —
// but only when the cursor was already resting on one of its tab rows, so
// tab-key muscle memory with the cursor on the instance row behaves exactly as
// before the tree (the cursor stays put; the tree's "*" marker moves).
//
// The intended target MUST be captured before the row list is rebuilt: when
// the tab-slot count changed (t create / w close), the structure rebuild fires
// and its blind index clamp drifts the stale tab-row flat index. Two failures
// follow if that drift is allowed to reach the store: pushSelection re-asserts
// the drifted row's tab index, clobbering the active tab the caller just set
// (t didn't select the new tab and a following w silently closed the wrong tab
// — PR #1081 play-test); and, when a TRAILING instance sits just below, closing
// the last tab shrinks the list so the drift lands on that neighbor's row —
// pushSelection then commits it as the display selection, folding the acting
// instance's subtree so the re-pin can no longer find its tab rows (#1084).
//
// Both are avoided by rebuilding here — while the store still selects the
// acting instance, so its subtree stays expanded — and re-pinning the cursor
// by the captured instance BEFORE any selection is pushed, rather than routing
// through syncFromStore and trying to undo the drift afterward. Bare tab jumps/cycles
// don't change the structure, so the rebuild is a no-op for them; both paths go
// through the same capture-first flow. Any pending #969 SelectInstance
// assertion has already been consumed by the GetSelectedInstance sync at the
// top of the tab handler, so bypassing syncFromStore here drops nothing.
func (s *Sidebar) SyncCursorToActiveTab() {
	want := s.proj.ActiveTab()
	pre := s.rawSelection()
	if pre.Kind != SectionInstances || pre.IsHeader || !pre.IsTab {
		return
	}
	// pre.ItemIndex indexes the list the rows were BUILT from (rowInstances),
	// not the projection's current list: a same-title swap's sortInstances can
	// re-order the projection between the last rebuild and this call (within
	// one reconcile pass), so resolving the parent against GetInstances() would
	// pin the cursor on a re-sorted neighbor (#7229). Resolve it through the
	// build-time snapshot instead, mirroring builtCursorRow.
	if pre.ItemIndex < 0 || pre.ItemIndex >= len(s.rowInstances) {
		return
	}
	// Key the parent instance by pointer: the rebuild below re-derives the row
	// list of the instance list, and flat/instance indices are only stable
	// across it by identity. A title could match another row that carries it
	// (#7060).
	parent := s.rowInstances[pre.ItemIndex]
	s.rebuildVisibleItems()
	instances := s.proj.GetInstances()
	found := false
	for j, item := range s.visibleItems {
		if item.Kind == SectionInstances && !item.IsHeader && item.IsTab &&
			item.ItemIndex >= 0 && item.ItemIndex < len(instances) &&
			instances[item.ItemIndex] == parent && item.TabIndex == want {
			s.selectedIdx = j
			found = true
			break
		}
	}
	if found {
		// Re-assert the captured target: the rebuild's clamp may have moved the
		// cursor, and afterCursorMove's pushSelection reads it back.
		s.proj.SetActiveTab(want)
	} else {
		// The wanted tab row is gone (e.g. a concurrent reconcile shrank the tab
		// set). Fall back to the acting instance's own row so the cursor stays
		// within its subtree instead of drifting onto a neighbor; if the
		// instance itself vanished, no row matches and the clamp position wins.
		for j, item := range s.visibleItems {
			if item.Kind == SectionInstances && !item.IsHeader && !item.IsTab &&
				item.ItemIndex >= 0 && item.ItemIndex < len(instances) &&
				instances[item.ItemIndex] == parent {
				s.selectedIdx = j
				break
			}
		}
	}
	s.afterCursorMove()
}

// ClickHeader moves the cursor onto the Instances section header and toggles
// its expansion — the click equivalent of Enter on the header row.
func (s *Sidebar) ClickHeader() {
	s.syncFromStore()
	for i, item := range s.visibleItems {
		if item.IsHeader {
			s.selectedIdx = i
			break
		}
	}
	s.ToggleSection()
}

// ClickHeaderKind moves the cursor onto the header of the given section kind and
// toggles that section (#1028) — the click equivalent of Enter on that header.
// Unlike ClickHeader (which targets the first/Instances header), this lets a
// click on the Archived folder header toggle the Archived folder specifically.
func (s *Sidebar) ClickHeaderKind(kind SidebarSectionKind) {
	s.syncFromStore()
	for i, item := range s.visibleItems {
		if item.IsHeader && item.Kind == kind {
			s.selectedIdx = i
			break
		}
	}
	s.settleHeaderClickExemption()
	s.ToggleSection()
}

// SelectTabRow moves the cursor onto tab slot idx of the instance titled
// title — the click action for a tree tab row, which (via pushSelection)
// retargets the workspace onto that tab. Tab rows only render for the
// expanded instance, so a click that races a structure change and finds no
// such row no-ops rather than guessing.
func (s *Sidebar) SelectTabRow(title string, idx int) {
	s.syncFromStore()
	target := s.proj.GetInstanceByTitle(title)
	instances := s.proj.GetInstances()
	for j, item := range s.visibleItems {
		if item.Kind == SectionInstances && !item.IsHeader && item.IsTab &&
			item.ItemIndex >= 0 && item.ItemIndex < len(instances) &&
			target != nil && instances[item.ItemIndex] == target && item.TabIndex == idx {
			s.selectedIdx = j
			s.afterCursorMove()
			return
		}
	}
}

// ToggleInstanceTree is the click action for an instance row's ▸/▾ arrow: the
// cursor lands on the clicked row (a click always selects), and the arrow
// meaning follows the tree's expansion policy — selecting a different
// instance auto-expands it (that IS the ▸ action), while the already-selected
// instance toggles its explicit h/← collapse override.
func (s *Sidebar) ToggleInstanceTree(title string) {
	s.syncFromStore()
	target := s.proj.GetInstanceByTitle(title)
	instances := s.proj.GetInstances()
	instIdx := -1
	for i, inst := range instances {
		if inst == target {
			instIdx = i
			break
		}
	}
	if instIdx < 0 {
		return
	}
	wasSelected := s.proj.SameRow(s.proj.GetSelectedInstance(), target)
	wasExpanded := s.instanceExpanded(instances[instIdx])
	s.SetSelectedInstance(instIdx)
	if !wasSelected {
		return
	}
	if wasExpanded {
		s.treeCollapsed = instances[instIdx]
	} else {
		s.treeCollapsed = nil
	}
	s.rebuildVisibleItems()
	s.moveCursorToInstanceRow(instIdx)
	s.afterCursorMove()
}
