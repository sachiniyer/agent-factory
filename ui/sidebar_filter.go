package ui

import (
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// The rail status filter (#8449 TP-2) — the TUI's answer to the web's rail
// filter (web/src/filter.ts). It is a pure display filter over the projection:
// a hidden row is still in the store, in search, in the attention count, and in
// every snapshot; only its rail row is left out. The authoritative rail and the
// server-side `session.list.filters` bound are untouched.
//
// Unlike the web, the default shows every state, archived included: the TUI
// already folds the archive away in its collapsed folder, so the filter's
// default changes nothing a user sees today. Whenever any state is off, the
// Sessions header says so with "filtered · N hidden" — a row is never hidden
// without the rail saying how many.
//
// The choice lives on the Sidebar for the life of the TUI, beside the folder
// state (SidebarSection.Expanded) it sits next to.

// railFilter is the set of rail states the user switched off. The zero value
// hides nothing, so a new Sidebar starts unfiltered and a state added to
// tree.RailStates later is shown until the user turns it off.
type railFilter struct {
	hidden map[tree.RailState]bool
}

func (f railFilter) active() bool {
	for _, off := range f.hidden {
		if off {
			return true
		}
	}
	return false
}

func (f railFilter) hides(k tree.RailState) bool { return f.hidden[k] }

// key is the filter's structure-signature form: the hidden states in display
// order, so the same set always prints the same string.
func (f railFilter) key() string {
	var parts []string
	for _, k := range tree.RailStates() {
		if f.hidden[k] {
			parts = append(parts, string(k))
		}
	}
	return strings.Join(parts, ",")
}

// RailStateShown reports whether rows in state k show on the rail.
func (s *Sidebar) RailStateShown(k tree.RailState) bool { return !s.filter.hides(k) }

// RailFilterActive reports whether any state is switched off.
func (s *Sidebar) RailFilterActive() bool { return s.filter.active() }

// RailStateCounts counts every session in each rail state, hidden or not — the
// filter overlay's per-state counts, so a switched-off state still says how
// many rows it holds. The naming draft is not a session yet and is not counted.
func (s *Sidebar) RailStateCounts() map[tree.RailState]int {
	counts := make(map[tree.RailState]int, len(tree.RailStates()))
	draft := s.proj.Naming()
	for _, inst := range s.proj.GetInstances() {
		if inst == nil || inst == draft {
			continue
		}
		counts[s.railStateOf(inst)]++
	}
	return counts
}

// railStateOf is the filter's classification of one row. A row in the Archived
// folder is archived whatever else it carries, so the folder and the filter
// always agree on which rows are the archive; the rest go through the
// classifier the status glyph mirrors.
func (s *Sidebar) railStateOf(inst *session.Instance) tree.RailState {
	if inst.ShownArchived() {
		return tree.RailStateArchived
	}
	return tree.RailStateOf(inst)
}

// SetRailStatesShown replaces the filter: shown[k] false switches state k off.
// A state shown leaves out is shown. When the change hides the row the cursor
// is on, the cursor moves to the first row still shown, so the selection never
// stays on a row the user just asked not to see; with no row left it stays put,
// and the selected row stays on the rail (see railExempt).
func (s *Sidebar) SetRailStatesShown(shown map[tree.RailState]bool) {
	s.syncFromStore()
	hidden := map[tree.RailState]bool{}
	for _, k := range tree.RailStates() {
		if v, ok := shown[k]; ok && !v {
			hidden[k] = true
		}
	}

	// The cursor can rest on an archived row only while the rail pin holds it
	// there: pushSelection never records an archived row as the store binding
	// (it writes only live SectionInstances rows), so the store-binding re-home
	// check below cannot see it. When the user's change switches that state
	// from shown to hidden, the pin would strand the now-hidden row — and its
	// folder — on the rail instead of re-homing the cursor to a shown session.
	// Release the pin on that transition only; a state that was already hidden
	// (a search-picked archived row the cursor still rests on) keeps its pin
	// across a change to a different state.
	var pinHidden bool
	if s.railPin != nil {
		st := s.railStateOf(s.railPin)
		pinHidden = !s.filter.hides(st) && hidden[st]
	}
	s.filter = railFilter{hidden: hidden}
	if pinHidden {
		s.railPin = nil
	}

	// Re-home the cursor based on the row it actually rests on, not the store
	// binding. When the cursor rests on a search-picked archived row the rail pin
	// holds, pushSelection never bound that row (it writes only live
	// SectionInstances rows), so the store binding still names the prior live row
	// — a row the user's change may have just switched off. Firing the re-home on
	// that stale binding would yank the cursor off the pinned archived row (which
	// the change did not touch) and clear the pin via maintainRailPin, dropping
	// the row the user deliberately searched for. Only pinHidden — the pin's own
	// state going away — legitimately re-homes an archived cursor; the
	// store-binding arm runs only when the cursor is on a live row, where the
	// binding equals the cursor's row. railExempt reconciles the stale binding
	// separately so its now-hidden row leaves the rail without moving the cursor.
	cursorArchived := s.cursorArchivedInstance()
	sel := s.proj.GetSelectedInstance()
	if (cursorArchived == nil && sel != nil && s.filter.hides(s.railStateOf(sel))) || pinHidden {
		// Re-home the cursor before the rebuild: the row it rests on is going
		// (an exempt selection the change hid, or a released archived pin), so
		// move it to the first shown row before the flatter list clamps the
		// stale index onto the wrong row.
		instances := s.proj.GetInstances()
		live, archived, _ := s.railPartition(instances, nil)
		target := -1
		switch {
		case len(live) > 0:
			target = live[0]
		case len(archived) > 0:
			target = archived[0]
		}
		if target >= 0 {
			s.proj.SetSelectedInstance(instances[target])
			s.treeCollapsed = nil
			s.rebuildVisibleItems()
			s.selectInstanceRowAt(target)
			s.afterCursorMove()
			return
		}
	}
	s.rebuildPreservingCursor()
	s.afterCursorMove()
}

// selectInstanceRowAt puts the cursor on projection row idx's instance row, in
// whichever section it renders, opening the Archived folder for an archived
// one so the cursor never lands on a folded row.
func (s *Sidebar) selectInstanceRowAt(idx int) {
	instances := s.proj.GetInstances()
	if idx >= 0 && idx < len(instances) && instances[idx].ShownArchived() {
		s.expandSectionKind(SectionArchived)
	}
	for j, item := range s.visibleItems {
		if isInstanceRow(item) && !item.IsTab && item.ItemIndex == idx {
			s.selectedIdx = j
			return
		}
	}
}

// railExempt is the row the filter never hides: the naming draft the create flow
// is typing into, the row SetSelectedInstance is in the middle of selecting
// (railPin), or the store's selected session when the cursor rests on a live
// row. Hiding the selected row would pull the cursor off a row whose state
// merely changed under it (an agent finishing its turn while Working is
// switched off), and leave a search pick or a new session with nowhere to land.
// SetRailStatesShown moves the selection off a row the user's own change hides,
// so the exemption only ever holds a row the user went to.
//
// The store binding is the cursor's row except when the cursor rests on a
// pinned archived row: pushSelection never binds an archived row, so the
// binding still names the prior live row, which a filter change may have just
// switched off. Exempting that stale binding would keep its now-hidden row on
// the rail (with the header reporting "filtered · 0 hidden") even though the
// cursor is on a different row the change did not touch. The pin holds the
// cursor's archived row; the binding keeps the workspace panes on the prior
// live row — neither needs the binding's row on the rail, so the binding is not
// exempt while the cursor is on a pinned archived row.
func (s *Sidebar) railExempt(inst *session.Instance) bool {
	if inst == nil {
		return false
	}
	if inst == s.proj.Naming() || inst == s.railPin {
		return true
	}
	// The suppression holds only while the pin actually owns the cursor's
	// archived row. SetRailStatesShown releases the pin (pinHidden) before
	// re-homing, but the cursor is still on the archived row during that
	// transition's rebuild; checking the pin keeps the binding exempt then so
	// it reclaims its row (and the cursor lands on it) rather than stranding
	// the rail on a bare header once every state is switched off.
	cur := s.cursorArchivedInstance()
	if cur != nil && cur == s.railPin {
		return false
	}
	return inst == s.proj.GetSelectedInstance()
}

// cursorArchivedInstance is the archived session under the cursor, or nil when
// the cursor does not rest on an archived row. pushSelection never records an
// archived row as the store binding (it writes only live SectionInstances
// rows), so railExempt's store-binding check cannot keep a hidden archived row
// the cursor landed on — the rail pin does.
//
// The cursor's SidebarItem.ItemIndex indexes the roster the row list was last
// built from (rowInstances), so the instance is resolved through that same
// roster rather than the projection's current list: a projection mutation
// since the build (a preceding session removed, a same-title swap) re-indexes
// the live list, and reading the current projection would re-point the stale
// index at whatever instance now occupies it — an archived row a live cursor
// never rested on — spuriously suppressing the bound row's exemption and
// drifting the cursor onto that archived row. builtCursorRow carries the same
// identity for the rebuild-preservation path; this does the same for the
// exemption decision.
func (s *Sidebar) cursorArchivedInstance() *session.Instance {
	sel := s.rawSelection()
	if !isInstanceRow(sel) {
		return nil
	}
	if sel.ItemIndex < 0 || sel.ItemIndex >= len(s.rowInstances) {
		return nil
	}
	inst := s.rowInstances[sel.ItemIndex]
	if !inst.ShownArchived() {
		return nil
	}
	return inst
}

// maintainRailPin keeps railPin pointed at the archived row the cursor rests
// on (or nil when the cursor is off archived rows). It runs at the end of every
// cursor-settling step (afterCursorMove), so SetSelectedInstance no longer has
// to clear the pin itself: a LIVE target pushSelection just bound stays exempt
// via the store binding, but an ARCHIVED target — which the store binding never
// holds — would lose its only exemption the moment SetSelectedInstance returned,
// so the very next sync (fired inside the pick handler before it returns) would
// drop the row and drift the cursor onto a neighboring live row that
// afterCursorMove's pushSelection then committed as the store's display
// selection. Keeping the pin until the cursor deliberately leaves the row holds
// the landed archived row on the rail, matching the live-row promise
// TestRailFilterSearchPickLandsOnAHiddenRow pins.
//
// The pin is reassigned, not just cleared: a cursor move between two archived
// rows transfers the exemption to the new row and drops the old one, so an
// archived folder never holds an unselected, unexempt row open. A live row the
// pin briefly held (SetSelectedInstance pins the target before pushSelection
// binds it) is exempt via the store binding once pushSelection runs, so clearing
// its pin never moved a row and the re-derivation is skipped for it.
func (s *Sidebar) maintainRailPin() {
	want := s.cursorArchivedInstance()
	if want == s.railPin {
		return
	}
	prev := s.railPin
	s.railPin = want
	if !s.filter.active() {
		return
	}
	// A live row the pin held is exempt via the store binding now that
	// pushSelection ran, so clearing its pin never moved a row — only an
	// archived row (which the store binding never holds) needs re-derivation.
	if prev != nil && !prev.ShownArchived() {
		return
	}
	s.rebuildPreservingCursor()
}

// transferPinToAssertedArchived moves railPin onto a pending SelectInstance
// assertion's archived target before rebuildVisibleItems runs in syncFromStore.
// syncFromStore rebuilds before moveCursorToInstance consumes the assertion,
// and railExempt resolves the cursor against the pre-rebuild roster
// (cursorArchivedInstance), so while the cursor already pins an archived row
// the suppression would otherwise drop the asserted replacement's exemption —
// leaving it with no visible row for the cursor to follow and drifting onto a
// neighbor (a snapshot's same-title swap of the pinned row, asserted through
// store.SelectInstance). Mirroring SetSelectedInstance's pin, transfer the pin
// to the asserted archived replacement so the replacement is exempt while the
// assertion is consumed.
func (s *Sidebar) transferPinToAssertedArchived() {
	if s.proj.SelectionSeq() == s.seenSelSeq {
		return
	}
	tgt := s.proj.GetSelectedInstance()
	if tgt == nil || !tgt.ShownArchived() || s.railPin == nil || tgt == s.railPin {
		return
	}
	s.railPin = tgt
}

// settleHeaderClickExemption folds the exemption change a header click triggers
// into the seen signature before ToggleSection's nested sync runs it. Leaving a
// pinned archived row for the header re-exempts the stale store binding (the
// cursor no longer rests on the pin), so the next sync's rebuild inserts that
// row above the header, shifts the header's flat index, and — followCursorRow
// skips headers — leaves the cursor on the inserted row, making ToggleSection
// read an instance row and return without toggling. Settle by rebuilding with
// the cursor on the header and recording the signature WITHOUT clearing the
// pin (afterCursorMove would): the pin still holds the cursor's archived row,
// so its folder — and the header the user clicked — stay on the rail while the
// nested sync becomes a no-op and toggles the header the cursor rests on.
func (s *Sidebar) settleHeaderClickExemption() {
	if !s.filter.active() || s.railPin == nil {
		return
	}
	s.rebuildPreservingCursor()
	s.seenSig = s.structureSig()
	s.seenSelSeq = s.proj.SelectionSeq()
}

// railPartition is partitionByArchived with the status filter applied: the
// rows each section renders, and how many the filter left out. exempt, when
// set, decides which rows the filter may not hide (nil: none).
func (s *Sidebar) railPartition(instances []*session.Instance, exempt func(*session.Instance) bool) (live, archived []int, hidden int) {
	allLive, allArchived := partitionByArchived(instances)
	if !s.filter.active() {
		return allLive, allArchived, 0
	}
	keep := func(idx int) bool {
		inst := instances[idx]
		if inst == nil || (exempt != nil && exempt(inst)) {
			return true
		}
		return !s.filter.hides(s.railStateOf(inst))
	}
	for _, idx := range allLive {
		if keep(idx) {
			live = append(live, idx)
		} else {
			hidden++
		}
	}
	for _, idx := range allArchived {
		if keep(idx) {
			archived = append(archived, idx)
		} else {
			hidden++
		}
	}
	return live, archived, hidden
}

// shownPartition is the partition the rail renders: the filter applied, the
// selected row and the naming draft exempt.
func (s *Sidebar) shownPartition() (live, archived []int, hidden int) {
	return s.railPartition(s.proj.GetInstances(), s.railExempt)
}

// railFilterSig folds the filter into the structure signature: the switched-off
// states, plus the rows they hide right now. A row's state changes in place
// without a projection version bump (a turn ends, a limit lands), and that can
// move it in or out of the filter, so the shown set itself is the input.
func (s *Sidebar) railFilterSig() string {
	if !s.filter.active() {
		return ""
	}
	live, archived, _ := s.shownPartition()
	return fmt.Sprintf("%s|%v|%v", s.filter.key(), live, archived)
}

// railFilterSuffixes are the Sessions header's filter indicators, widest
// first; renderHeader draws the first that fits so the hidden count survives a
// narrow rail. Empty while no state is switched off.
func railFilterSuffixes(active bool, hidden int) []string {
	if !active {
		return nil
	}
	return []string{
		fmt.Sprintf("%sfiltered%s%d hidden", separator, separator, hidden),
		fmt.Sprintf("%s%d hidden", separator, hidden),
	}
}
