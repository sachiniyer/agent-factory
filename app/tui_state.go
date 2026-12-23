package app

import (
	"fmt"
	"reflect"
	"sort"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/store"
)

const tuiFocusRegionPane = "pane"

// restoreTUIViewStateOnLaunch restores client-side pane/selection/focus state
// after the daemon snapshot has populated the projection. It never fails the
// launch; unreadable state files fall back to the ordinary cold-start path.
//
// When the cold-start snapshot fetch hard-failed (snapshotUnavailable is set by
// coldStartFromSnapshot), the store is empty: applying the saved panes now would
// resolve zero of them, seed lastTUIViewState from that degraded empty capture,
// leave the auto-open latch open, and let the first successful snapshot poll
// overwrite the saved multi-pane layout. So the saved state is stashed on
// pendingTUIRestoreState and re-applied by applyPendingTUIRestore once the
// snapshot recovers — see the field's comment. The persist/flush gates key off
// pendingTUIRestoreState so no capture is written to disk while it is set.
func (m *home) restoreTUIViewStateOnLaunch() int {
	// Registry mode has no active repository and therefore no repo-scoped view
	// state. An empty repo ID is the mode's sentinel, not a malformed persisted
	// key, so do not send it through the config validator and manufacture a
	// warning on every supported outside-a-repo launch.
	if m.repoID == "" {
		m.rememberTUIViewState()
		return 0
	}
	state, ok := config.LoadTUIRepoViewState(m.repoID)
	restored := 0
	if ok {
		if m.snapshotUnavailable {
			// The cold-start snapshot failed, so the store is empty and the
			// saved panes cannot resolve yet. Defer the restore (and the
			// persistence baseline seeding) until the first successful
			// snapshot reconcile populates instances. Seeding the baseline
			// from the empty-store capture now would make the very next
			// non-skipped message overwrite the saved layout.
			m.pendingTUIRestoreState = &state
			return 0
		}
		restored = m.applyTUIViewState(state)
		if restored > 0 {
			m.initialPaneOpened = true
		}
	}
	m.rememberTUIViewState()
	return restored
}

// applyPendingTUIRestore re-applies the persisted TUI view state stashed at
// launch when the cold-start snapshot failed, once a successful snapshot
// reconcile has populated the store with the instances the saved panes
// reference. It clears pendingTUIRestoreState (re-arming the persist/flush
// gates), sets the launch auto-open latch when panes actually resolved, and
// seeds the persistence baseline from the now-populated capture so the first
// post-recovery persist compares against the restored layout rather than a
// degraded one. Returns whether it applied a non-empty restore.
func (m *home) applyPendingTUIRestore() bool {
	if m.pendingTUIRestoreState == nil {
		return false
	}
	state := *m.pendingTUIRestoreState
	m.pendingTUIRestoreState = nil
	restored := m.applyTUIViewState(state)
	if restored > 0 {
		m.initialPaneOpened = true
	}
	m.rememberTUIViewState()
	return restored > 0
}

func (m *home) applyTUIViewState(state config.TUIRepoViewState) int {
	if state.Focus != nil {
		focusCopy := *state.Focus
		m.pendingTUIViewFocus = &focusCopy
	}
	restored := m.restoreTUIViewPanes(state.OpenPanes)
	m.restoreTUISelection(state)
	// A persisted selection that resolved to an archived row (or to nothing)
	// leaves the store with no display selection, yet a live pane may have been
	// restored above — an incoherent mix where the sidebar highlights nothing (or
	// a stale archived row) while the workspace renders a live session, with
	// keyboard nav stuck (#1559). Reconcile now, before the relayout, so launch
	// selects the live session whose pane is actually shown.
	m.reconcileRestoredSelectionWithWorkspace()
	// Then the other direction: the workspace must show the session under the
	// restored cursor (#7293). This runs before the relayout below, which is
	// where a project switch applies the restored focus.
	m.showRestoredCursorInWorkspace()
	// The relayout below runs at term (0,0) → fallback → visiblePanes=nil, so
	// capture the restored panes as the baseline the first real relayout uses to
	// surface an auto-hide status for a pane the terminal can't fit (#1535).
	if restored > 0 {
		m.restoredPaneBaseline = append([]*store.OpenPane(nil), m.store.OpenPanes()...)
	}
	m.relayout()
	return restored
}

func (m *home) restoreTUIViewPanes(saved []config.TUIStateOpenPane) int {
	type restoredPane struct {
		saved config.TUIStateOpenPane
		pane  *store.OpenPane
	}
	var restored []restoredPane
	seen := make(map[string]bool, len(saved))
	savedFocusPaneKey := ""
	if m.pendingTUIViewFocus != nil && m.pendingTUIViewFocus.Region == tuiFocusRegionPane {
		savedFocusPaneKey = m.pendingTUIViewFocus.PaneKey
	}
	for _, paneState := range saved {
		inst := m.resolveTUIStateInstance(paneState.InstanceID, paneState.Title)
		if inst == nil || inst.GetLiveness() == session.LiveArchived {
			continue
		}
		tab, ok := tabIndexByIdentity(inst, paneState.TabID, paneState.TabName)
		if !ok {
			continue
		}
		key := paneState.Key
		if key == "" {
			key = tuiPaneKey(paneState.InstanceID, paneState.Title, paneState.TabName)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		pane := m.store.FindOpenPane(inst, tab)
		if pane == nil {
			pane = m.openPaneWindow(inst, tab)
			// A new window is blank until its first capture lands, which takes
			// seconds for a long scrollback (#8596). Say so instead. A pane
			// that was already open keeps the content it has in memory.
			if pane != nil && m.paneWindows[pane.ID()] != nil {
				m.paneWindows[pane.ID()].InvalidateContent(inst, tab, "Reconnecting…")
			}
		}
		if pane == nil {
			continue
		}
		// Pane keys intentionally stay name-based for persisted-state backward
		// compatibility. If ID-first restore followed a renamed tab, translate
		// the pending focus from its saved key to that pane's current name key so
		// the first sized relayout can still restore keyboard focus.
		if savedFocusPaneKey != "" && savedFocusPaneKey == key {
			m.pendingTUIViewFocus.PaneKey = tuiPaneKeyForOpenPane(pane)
		}
		restored = append(restored, restoredPane{saved: paneState, pane: pane})
	}
	sort.SliceStable(restored, func(i, j int) bool {
		return restored[i].saved.FocusRank < restored[j].saved.FocusRank
	})
	for _, item := range restored {
		m.store.TouchOpenPane(item.pane)
	}
	return len(restored)
}

func (m *home) restoreTUISelection(state config.TUIRepoViewState) {
	if state.Selected == nil {
		return
	}
	inst := m.resolveTUIStateInstance(state.Selected.InstanceID, state.Selected.Title)
	if inst == nil || inst.GetLiveness() == session.LiveArchived {
		return
	}
	tabID := state.Selected.TabID
	tabName := state.Selected.TabName
	if state.ActiveTab != nil && sameTUIStateInstance(*state.Selected, *state.ActiveTab) {
		tabID = state.ActiveTab.TabID
		tabName = state.ActiveTab.TabName
	}
	tab := tabIndexOrDefault(inst, tabID, tabName)
	m.sidebar.SelectInstance(inst)
	m.store.SetActiveTab(tab)
	m.menu.SetInstance(inst)
	// The pane-focus `s` hint follows the store's selection (what handleOpenPane
	// resolves), not the row-target the restore just set; after SelectInstance's
	// pushSelection the store holds inst, so feed it here too.
	m.menu.SetOpenPaneTarget(m.store.GetSelectedInstance())
	m.sidebar.SelectTabRow(inst.Title, tab)
}

// reconcileRestoredSelectionWithWorkspace keeps the restored sidebar selection
// coherent with the panes brought back on launch (#1559). restoreTUISelection
// deliberately refuses to bind an archived (or vanished) persisted selection, so
// the store can be left with no live display selection while restoreTUIViewPanes
// still put a live pane on screen. That mismatch is the #1559 bug: the workspace
// shows a live session but the sidebar highlights nothing (or an archived row),
// and Down from the archived tail row has nowhere to go so keyboard nav stalls.
// When the store has no live selection but a live pane is displayed, select that
// live session — preferring the pane the restored focus points at, else the
// most-recently-focused open pane — so the selected row and the shown pane always
// refer to the same instance and the tree is immediately navigable.
func (m *home) reconcileRestoredSelectionWithWorkspace() {
	if sel := m.store.GetSelectedInstance(); sel != nil && !sel.ShownArchived() {
		return // a live selection was restored — already coherent
	}
	pane := m.restoredFocusPane()
	if pane == nil {
		pane = m.mostRecentlyFocusedOpenPane()
	}
	if pane == nil {
		return // no pane on screen — leave the ordinary cold-start selection
	}
	inst := pane.Instance()
	if inst == nil || inst.ShownArchived() {
		return
	}
	tab := pane.Tab()
	m.sidebar.SelectInstance(inst)
	m.store.SetActiveTab(tab)
	m.menu.SetInstance(inst)
	// See restoreTUISelection: feed the store's selected instance so the
	// pane-focus `s` hint matches what handleOpenPane resolves post-restore.
	m.menu.SetOpenPaneTarget(m.store.GetSelectedInstance())
	m.sidebar.SelectTabRow(inst.Title, tab)
}

// showRestoredCursorInWorkspace makes the restored workspace show the session
// under the restored tree cursor (#7293). The cursor is what the user chose
// last, so the display follows it, never the other way round.
//
// Live navigation keeps the two together. The cursor's tab either has a pane of
// its own, which landing on it brings forward, or the last-focused pane
// previews it. A restore brings back the panes, the cursor and the focus as
// separate records, and two of their combinations come back split:
//
//   - The cursor's tab has its own pane, but the fitting kept the panes focused
//     more recently and hid it. A background tick never brings a hidden pane
//     forward, so nothing showed the cursor's session until a keypress.
//   - The cursor's tab has no pane, and the saved focus is a pane bound
//     elsewhere. Esc or Tab over a preview leaves exactly that. The preview
//     tick then painted the cursor's session over the FOCUSED pane, and the
//     first Tab to reach the tree dismissed it as the user's own choice and
//     suppressed it. The pane was left on its own binding beside `— cursor:`.
//
// The first is fixed by bringing the cursor's pane forward. The second restores
// focus to the tree, where the cursor is, and keeps the saved pane as the one
// the preview paints over. The cursor itself is never moved here. Its fallbacks
// (archived or vanished selection, #1559) ran in restoreTUISelection and
// reconcileRestoredSelectionWithWorkspace, which leave a coherent pair.
func (m *home) showRestoredCursorInWorkspace() {
	sel := m.sidebar.GetSelection()
	if sel.Kind != ui.SectionInstances || sel.IsHeader {
		return
	}
	inst := m.sidebar.GetSelectedInstance()
	if inst == nil || inst.ShownArchived() {
		return
	}
	tab, tabSpecific := m.selectionPaneTab(sel)
	if own := m.store.FindOpenPane(inst, tab); own != nil {
		// The restored focus pane needs no stamp: the quit saved it as the most
		// recently focused, and focusing it stamps it again.
		if own != m.restoredFocusPane() {
			m.store.TouchOpenPane(own)
		}
		return
	}
	focus := m.pendingTUIViewFocus
	if focus == nil || focus.Region != tuiFocusRegionPane {
		return
	}
	pane := m.openPaneByKey(focus.PaneKey)
	if pane == nil {
		return // applyPendingTUIViewFocus already falls back to the tree
	}
	if bindingShowsTarget(paneBinding{instance: pane.Instance(), tab: pane.Tab()},
		paneBinding{instance: inst, tab: tab}, tabSpecific) {
		return
	}
	m.pendingTUIViewFocus = &config.TUIStateFocus{Region: layout.RegionTree}
	m.lastFocusedPaneID = pane.ID()
}

// restoredFocusPane resolves the open pane the persisted focus (loaded into
// pendingTUIViewFocus by applyTUIViewState) points at, or nil when the focus is
// not on a pane / the pane was not restored. Used to pick which live session the
// launch selection should follow when the persisted selection can't be honored.
func (m *home) restoredFocusPane() *store.OpenPane {
	if m.pendingTUIViewFocus == nil || m.pendingTUIViewFocus.Region != tuiFocusRegionPane {
		return nil
	}
	return m.openPaneByKey(m.pendingTUIViewFocus.PaneKey)
}

// mostRecentlyFocusedOpenPane returns the open pane with the highest focus-
// recency stamp — the pane most likely to be the one the user was last looking
// at, and the best proxy for "the shown workspace" when no explicit focus pane
// survives the restore.
func (m *home) mostRecentlyFocusedOpenPane() *store.OpenPane {
	var best *store.OpenPane
	for _, p := range m.store.OpenPanes() {
		if best == nil || p.LastFocus() > best.LastFocus() {
			best = p
		}
	}
	return best
}

func (m *home) applyPendingTUIViewFocus() {
	if m.pendingTUIViewFocus == nil {
		return
	}
	focus := m.pendingTUIViewFocus
	m.pendingTUIViewFocus = nil
	switch focus.Region {
	case layout.RegionTree:
		m.ring.Focus(layout.RegionTree)
	case layout.RegionAutomations:
		if !m.ring.Focus(layout.RegionAutomations) {
			m.ring.Focus(layout.RegionTree)
		}
	case tuiFocusRegionPane:
		if p := m.openPaneByKey(focus.PaneKey); p != nil {
			if m.ring.Focus(layout.PaneRegion(p.ID())) {
				return
			}
		}
		m.ring.Focus(layout.RegionTree)
	default:
		m.ring.Focus(layout.RegionTree)
	}
}

func (m *home) captureTUIViewState() config.TUIRepoViewState {
	var openPanes []config.TUIStateOpenPane
	for _, p := range m.store.OpenPanes() {
		inst := p.Instance()
		if inst == nil || !m.store.ContainsInstance(inst) {
			continue
		}
		tabID, tabName, ok := tabIdentityAt(inst, p.Tab())
		if !ok {
			continue
		}
		openPanes = append(openPanes, config.TUIStateOpenPane{
			Key:        tuiPaneKeyForInstance(inst, tabName),
			InstanceID: inst.ID,
			Title:      inst.Title,
			TabID:      tabID,
			TabName:    tabName,
			FocusRank:  p.LastFocus(),
		})
	}
	state := config.TUIRepoViewState{
		Selected:  m.captureTUISelectedTarget(),
		ActiveTab: m.captureTUISelectedTarget(),
		Focus:     m.captureTUIFocus(),
		OpenPanes: openPanes,
	}
	return state
}

func (m *home) captureTUISelectedTarget() *config.TUIStateTarget {
	inst := m.store.GetSelectedInstance()
	// The row being named is not a session yet, and its title is a draft: saved,
	// it would restore after a relaunch onto whichever session owns that title
	// (#7060). There is nothing to restore it to.
	if inst == nil || !m.store.ContainsInstance(inst) || inst == m.store.Naming() {
		return nil
	}
	tabID, tabName, _ := tabIdentityAt(inst, m.store.ActiveTab())
	return &config.TUIStateTarget{
		InstanceID: inst.ID,
		Title:      inst.Title,
		TabID:      tabID,
		TabName:    tabName,
	}
}

func (m *home) captureTUIFocus() *config.TUIStateFocus {
	active := m.ring.Active()
	if layout.IsPaneRegion(active) {
		if p := m.focusedOpenPane(); p != nil {
			return &config.TUIStateFocus{
				Region:  tuiFocusRegionPane,
				PaneKey: tuiPaneKeyForOpenPane(p),
			}
		}
		return &config.TUIStateFocus{Region: layout.RegionTree}
	}
	if active == "" {
		return nil
	}
	return &config.TUIStateFocus{Region: active}
}

func (m *home) persistTUIViewStateIfChanged() {
	// While a launch-time restore is deferred past a failed cold start, the
	// store may be empty or only partially populated, so the captured state is
	// a degraded view that must not overwrite the saved layout on disk. The
	// gate is "cold start failed with saved state on disk" (pendingTUIRestoreState
	// is set only when a saved state was loaded), not the capture's shape: a
	// populate-with-tabs path can capture a single auto-opened pane that a
	// shape-only gate would happily persist over a multi-pane saved layout.
	if m.pendingTUIRestoreState != nil {
		return
	}
	next := normalizeTUIViewState(m.captureTUIViewState())
	if m.hasLastTUIViewState && reflect.DeepEqual(m.lastTUIViewState, next) {
		return
	}
	if err := m.writeTUIViewState(next); err != nil {
		log.WarningLog.Printf("failed to save TUI state: %v", err)
		// Remember the attempted state so a preview tick does not retry the
		// same failing write forever. A later structural change, or quit flush,
		// will try again.
		m.lastTUIViewState = next
		m.hasLastTUIViewState = true
		return
	}
	m.lastTUIViewState = next
	m.hasLastTUIViewState = true
}

func (m *home) persistTUIViewStateAfter(msg tea.Msg) {
	if !shouldPersistTUIViewStateAfter(msg) {
		return
	}
	m.persistTUIViewStateIfChanged()
}

func shouldPersistTUIViewStateAfter(msg tea.Msg) bool {
	switch msg.(type) {
	case previewTickMsg, panesRefreshedMsg, panePreviewStaleExpiredMsg,
		repaintAfterDetachMsg, keyupMsg, hideErrMsg:
		return false
	default:
		return true
	}
}

func (m *home) flushTUIViewStateBestEffort() {
	// Refuse to overwrite the saved layout with a degraded capture while a
	// launch-time restore is deferred past a failed cold start: quitting during
	// the outage would otherwise wipe the saved multi-pane layout to an empty
	// capture. The saved file on disk is the authority until the snapshot
	// recovers and applyPendingTUIRestore re-applied it.
	if m.pendingTUIRestoreState != nil {
		return
	}
	next := normalizeTUIViewState(m.captureTUIViewState())
	if err := m.writeTUIViewState(next); err != nil {
		log.WarningLog.Printf("failed to flush TUI state on quit: %v", err)
		return
	}
	m.lastTUIViewState = next
	m.hasLastTUIViewState = true
}

func (m *home) rememberTUIViewState() {
	m.lastTUIViewState = normalizeTUIViewState(m.captureTUIViewState())
	m.hasLastTUIViewState = true
}

func (m *home) writeTUIViewState(state config.TUIRepoViewState) error {
	if m.repoID == "" {
		return nil
	}
	state.UpdatedAt = time.Now().UTC()
	return config.SaveTUIRepoViewState(m.repoID, state)
}

func normalizeTUIViewState(state config.TUIRepoViewState) config.TUIRepoViewState {
	state.UpdatedAt = time.Time{}
	return state
}

func (m *home) resolveTUIStateInstance(instanceID, title string) *session.Instance {
	if instanceID != "" {
		for _, inst := range m.store.GetInstances() {
			if inst.ID == instanceID {
				return inst
			}
		}
	}
	if title != "" {
		return m.store.GetInstanceByTitle(title)
	}
	return nil
}

func (m *home) openPaneByKey(key string) *store.OpenPane {
	if key == "" {
		return nil
	}
	for _, p := range m.store.OpenPanes() {
		if tuiPaneKeyForOpenPane(p) == key {
			return p
		}
	}
	return nil
}

func tabNameAt(inst *session.Instance, idx int) (string, bool) {
	_, name, ok := tabIdentityAt(inst, idx)
	return name, ok
}

func tabIdentityAt(inst *session.Instance, idx int) (string, string, bool) {
	tabs := inst.GetTabs()
	if idx < 0 || idx >= len(tabs) {
		return "", "", false
	}
	return tabs[idx].ID, tabs[idx].Name, true
}

func tabIndexByIdentity(inst *session.Instance, id, name string) (int, bool) {
	tabs := inst.GetTabs()
	if id != "" {
		for i, tab := range tabs {
			if tab.ID == id {
				return i, true
			}
		}
	}
	for i, tab := range tabs {
		if tab.Name == name {
			return i, true
		}
	}
	return 0, false
}

func tabIndexOrDefault(inst *session.Instance, id, name string) int {
	if idx, ok := tabIndexByIdentity(inst, id, name); ok {
		return idx
	}
	return 0
}

func tuiPaneKeyForOpenPane(p *store.OpenPane) string {
	if p == nil || p.Instance() == nil {
		return ""
	}
	tabName, ok := tabNameAt(p.Instance(), p.Tab())
	if !ok {
		return ""
	}
	return tuiPaneKeyForInstance(p.Instance(), tabName)
}

func tuiPaneKeyForInstance(inst *session.Instance, tabName string) string {
	if inst == nil {
		return ""
	}
	return tuiPaneKey(inst.ID, inst.Title, tabName)
}

func tuiPaneKey(instanceID, title, tabName string) string {
	if title != "" {
		return fmt.Sprintf("title:%s:tab:%s", title, tabName)
	}
	return fmt.Sprintf("id:%s:tab:%s", instanceID, tabName)
}

func sameTUIStateInstance(a, b config.TUIStateTarget) bool {
	if a.InstanceID != "" && b.InstanceID != "" {
		return a.InstanceID == b.InstanceID
	}
	return a.Title != "" && a.Title == b.Title
}
