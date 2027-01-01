package app

import (
	"errors"
	"fmt"

	"github.com/charmbracelet/bubbles/key"
	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/store"
	"github.com/sachiniyer/agent-factory/ui/tree"

	tea "github.com/charmbracelet/bubbletea"
)

// This file hosts the N-pane verbs (#1088, RFC §2.3, replacing the PR-5 A/B
// split): `s` opens the selected tab as a new vertical-split pane to the
// right of the existing panes (or focuses its pane when the tab is already
// open), `S` commits an active #1321 preview alongside the owner pane, and
// `x` hides the focused pane back to the background. Hiding never kills
// anything — the tab keeps running in its tmux session and reopens from the
// tree any time. There is no pinned/primary pane distinction: every pane is
// an explicit (instance, tab) binding in the store's open-pane list.

// openPaneWindow appends a pane bound to (instance, tab) to the store's
// open-pane list and creates its content window. Callers relayout afterwards.
//
// The (instance, tab) → at-most-one-pane invariant is enforced HERE, at the
// single pane-creation chokepoint: opening a tab that already has a pane
// (visible or auto-hidden) returns the existing pane instead of appending a
// duplicate — the open-or-focus contract (#1493), now unconditional so the
// callers that skip the FindOpenPane pre-check (the startup auto-open, the
// started-session auto-open, the restore path) can never split one tab across
// two panes and render it twice (#1557).
func (m *home) openPaneWindow(instance *session.Instance, tab int) *store.OpenPane {
	if existing := m.store.FindOpenPane(instance, tab); existing != nil {
		return existing
	}
	p := m.store.AddOpenPane(instance, tab)
	if p == nil {
		return nil
	}
	tp := ui.NewTabPane(m.newTabPaneSource())
	// The create form's row carries OpCreating while it is only being named;
	// the store tells the off-loop capture which row that is (#7407).
	naming := m.store
	tp.SetNamingCheck(func(inst *session.Instance) bool {
		return inst != nil && naming.Naming() == inst
	})
	// The web/vscode placeholder reads the freshest listener state the health
	// poll landed, so its "where is the web UI" line tracks the real bound
	// address instead of guessing the default (#7811).
	tp.SetWebUIHint(m.currentWebUIHint)
	w := ui.NewTabbedWindow(tp, p)
	// Wire the pane's mouse identity (#1024 R4): its zone ids are keyed by
	// the same region id the focus ring and layout use, stable for the
	// window's life.
	w.SetRegion(layout.PaneRegion(p.ID()))
	w.SetZoneRegistry(m.zones)
	m.paneWindows[p.ID()] = w
	m.paneLostToPrune = false
	return p
}

// focusedOpenPane returns the open pane the focus ring points at, or nil when
// focus is on the tree/automations (or the pane vanished).
func (m *home) focusedOpenPane() *store.OpenPane {
	active := m.ring.Active()
	if !layout.IsPaneRegion(active) {
		return nil
	}
	for _, p := range m.visiblePanes {
		if layout.PaneRegion(p.ID()) == active {
			return p
		}
	}
	return nil
}

// paneSelectionHint names the row under the tree cursor when a visible pane
// is bound elsewhere. Panes are explicit workspace bindings, not
// selection-driven previews; showing the cursor's title in the header makes
// that divergence visible instead of letting the tree highlight and pane
// content appear to disagree (#1289).
//
// The label is "cursor:", so the value must be the sidebar's CURSOR-derived
// selection — nil while the cursor rests on a section header — never the
// store's sticky display binding (#5154 review): pushSelection deliberately
// leaves that binding in place on a header click, and a title still naming it
// would claim a cursor position the tree is not showing. The same holds while
// the Automations or Projects rail has focus (#8569): the cursor is on a task
// or project row there, and the tree's last row is not under it.
func (m *home) paneSelectionHint(p *store.OpenPane) string {
	if p == nil {
		return ""
	}
	if active := m.ring.Active(); active == layout.RegionAutomations || active == layout.RegionProjects {
		return ""
	}
	selected := m.sidebar.GetSelectedInstance()
	if selected == nil {
		return ""
	}
	if selected.IsArchived() || selected.GetInFlightOp() == session.OpRestoring {
		// The sticky binding keeps an archived session marked (▾) so the
		// footer's restore verb can act on it (#4755), but no pane can ever
		// show it. Lost and dead rows are different — tab_pane.go renders
		// their fallback content, so the hint there names a real divergence,
		// not a stale claim. Read the liveness axis (IsArchived, not
		// ShownArchived — the eager re-home flips that predicate false the
		// moment OpRestoring starts) plus the restoring op, so the whole
		// restore window stays suppressed while no pane can serve (#4755
		// review).
		return ""
	}
	if m.paneMatchesSelection(p) {
		return ""
	}
	activeTab := m.store.ActiveTab()
	return paneBindingLabel(paneBinding{instance: selected, tab: activeTab})
}

func (m *home) paneMatchesSelection(p *store.OpenPane) bool {
	if p == nil {
		return false
	}
	selected := m.store.GetSelectedInstance()
	return selected != nil && p.Instance() == selected && p.Tab() == m.store.ActiveTab()
}

// handleOpenPane dispatches the `s` key: open the tree selection's (instance,
// active tab) as a new pane — rightmost — or focus its pane when that tab is
// already open (§2.3). The verb reads the selection regardless of which
// region has focus, so `s` works identically from a tree row and from a
// focused pane. Opening one more pane than fits auto-hides the
// least-recently-focused pane (§2.6) — never an error.
func (m *home) handleOpenPane() (tea.Model, tea.Cmd) {
	selected := m.store.GetSelectedInstance()
	if selected == nil {
		return m, m.handleNotice(m.tabRosterRefusal("open a pane"))
	}
	// An archived binding can never hold a pane — pruneDeadPanes reaps it on
	// sight — so an unguarded `s` opened a pane that vanished in the same
	// update with nothing said (#7700). Lost/dead rows are different: their
	// fallback content DOES render, so `s` works there (#5260).
	if selected.IsArchived() {
		return m, m.handleNotice(fmt.Errorf("cannot open a pane on archived session %q; restore it first (af sessions restore)", selected.Title))
	}
	if selected.HasInFlightOp() {
		return m, m.handleNotice(fencedRowNotice(selected))
	}
	return m.openOrFocusPane(selected, m.store.ActiveTab())
}

// openOrFocusPane opens (instance, tab) as a new focused pane, or focuses the
// pane already bound to it. The new/refocused pane is stamped most recently
// focused, so the §2.6 fitting keeps it visible even at capacity.
func (m *home) openOrFocusPane(instance *session.Instance, tab int) (tea.Model, tea.Cmd) {
	m.cancelPanePreview(false)
	p := m.store.FindOpenPane(instance, tab)
	if p == nil {
		p = m.openPaneWindow(instance, tab)
		if p == nil {
			return m, nil
		}
	}
	m.focusOpenPane(p)
	selectionCmd := m.selectionChanged()
	// Consume AFTER selectionChanged so this catch-all drains an auto-hide
	// status produced by ANY relayout in this open-or-focus operation — the
	// focusOpenPane above or a preview relayout inside selectionChanged (#1685).
	statusCmd := m.consumePaneAutoHideStatus()
	return m, tea.Batch(selectionCmd, statusCmd)
}

// focusOpenPane stamps an existing pane as recently focused, makes it visible
// if pane-count fitting had hidden it, and moves the focus ring onto it. Its
// relayout can auto-hide a previously visible pane (§2.6 fitting), which sets a
// pending auto-hide status; callers MUST run consumePaneAutoHideStatus()
// afterwards to start that notice's 3s auto-clear timer (#1685). openOrFocusPane
// does so via its trailing consume; the mouse/preview path does so in
// updatePanePreview.
func (m *home) focusOpenPane(p *store.OpenPane) {
	if p == nil {
		return
	}
	m.store.TouchOpenPane(p)
	m.relayout()
	m.focusRegion(layout.PaneRegion(p.ID()))
}

// handleSplitPane dispatches the `S` key: commit the active preview alongside
// its owner pane. The owner returns to its original committed binding, then
// the preview target is opened as a new pane or, if already open, focused.
// With no preview there is nothing to keep, and the key says so rather than
// doing nothing where the user cannot tell whether it acted (#4957).
func (m *home) handleSplitPane() (tea.Model, tea.Cmd) {
	if m.panePreviewTxn == nil {
		return m, m.handleNotice(m.splitPaneUnavailableNotice())
	}
	return m, m.commitPanePreviewAlongside()
}

// splitPaneUnavailableNotice explains a dead `S`. The common case is a
// selection whose tab already has a pane — there is no preview because the
// tab is showing for real — so that case names it; every other way to reach
// here has no preview either, and says only that.
func (m *home) splitPaneUnavailableNotice() error {
	if selected := m.store.GetSelectedInstance(); selected != nil &&
		m.store.FindOpenPane(selected, m.store.ActiveTab()) != nil {
		return errors.New("The pane is already open")
	}
	return errors.New("No preview to keep")
}

// handleHidePane dispatches the `x` key: hide the FOCUSED pane back to the
// background (§2.3). The pane leaves the workspace and the remaining panes
// re-divide the width; the tab keeps running — nothing is killed (killing
// tabs stays `w`, killing instances stays `D`). With no focused pane the
// key answers rather than reading as a dead key (#7700).
func (m *home) handleHidePane() (tea.Model, tea.Cmd) {
	p := m.focusedOpenPane()
	if p == nil {
		return m, m.handleNotice(errors.New("x hides a focused pane — focus one first"))
	}
	m.hidePane(p)
	return m, m.selectionChanged()
}

// hidePane removes a pane from the workspace and lands focus on the pane
// that takes its slot (the same position, or the new last pane), falling
// back to the tree when it was the only one.
func (m *home) hidePane(p *store.OpenPane) {
	pos := -1
	for i, vis := range m.visiblePanes {
		if vis == p {
			pos = i
			break
		}
	}
	m.closePaneWindow(p)
	m.relayout()
	var focusedAfter *store.OpenPane
	if pos >= 0 && len(m.visiblePanes) > 0 {
		if pos >= len(m.visiblePanes) {
			pos = len(m.visiblePanes) - 1
		}
		focusedAfter = m.visiblePanes[pos]
		m.ring.Focus(layout.PaneRegion(focusedAfter.ID()))
	} else {
		m.ring.Focus(layout.RegionTree)
	}
	m.suppressPanePreviewForSelection(focusedAfter, false)
	m.syncFocus()
}

// handlePaneFocusKey owns pane-local navigation shortcuts in nav mode. The
// default LEFT/RIGHT bindings intentionally overlap the tree's collapse/expand
// arrows; this handler runs only when the focus ring is on a workspace pane,
// so sidebar focus keeps the sidebar behavior and interactive mode forwards
// arrows to the agent before this path can run.
func (m *home) handlePaneFocusKey(msg tea.KeyMsg) (tea.Model, tea.Cmd, bool) {
	if m.focusedOpenPane() == nil {
		return m, nil, false
	}
	if paneFocusReservedKey(msg) {
		return m, nil, false
	}
	switch {
	case key.Matches(msg, keys.GlobalKeyBindings[keys.KeyPanePrev]):
		return m, m.focusAdjacentPane(-1), true
	case key.Matches(msg, keys.GlobalKeyBindings[keys.KeyPaneNext]):
		return m, m.focusAdjacentPane(1), true
	default:
		return m, nil, false
	}
}

func paneFocusReservedKey(msg tea.KeyMsg) bool {
	switch msg.String() {
	case "ctrl+c", "enter", "tab", "shift+tab", "esc", "ctrl+]":
		return true
	}
	if len(msg.Runes) == 1 {
		return msg.Runes[0] >= '1' && msg.Runes[0] <= '9'
	}
	return false
}

// focusAdjacentPane moves pane focus left/right in visible workspace order.
// Edges clamp: pressing previous on the leftmost pane or next on the rightmost
// pane is consumed but leaves focus where it is.
func (m *home) focusAdjacentPane(delta int) tea.Cmd {
	var refresh tea.Cmd
	dismissedPreview := m.panePreviewTxn != nil
	if dismissedPreview {
		m.suppressActivePanePreview()
		m.cancelPanePreview(true)
		refresh, _ = m.panesRefresh(m.attached.Load())
	}
	if delta == 0 || len(m.visiblePanes) < 2 {
		return refresh
	}
	current := m.focusedOpenPane()
	if current == nil {
		return refresh
	}
	pos := -1
	for i, p := range m.visiblePanes {
		if p == current {
			pos = i
			break
		}
	}
	if pos < 0 {
		return refresh
	}
	next := pos + delta
	if next < 0 {
		next = 0
	}
	if next >= len(m.visiblePanes) {
		next = len(m.visiblePanes) - 1
	}
	if next == pos {
		return refresh
	}
	m.focusRegion(layout.PaneRegion(m.visiblePanes[next].ID()))
	if dismissedPreview {
		// suppressActivePanePreview above keyed a durable suppression on the
		// outgoing owner, which the idle tick on the destination pane would not
		// match; replace it with a tickOnly one for the same target (see
		// panePreviewSuppression.tickOnly). The early returns above leave focus
		// on the outgoing owner, where that suppression still holds.
		m.suppressPanePreviewForSelection(m.focusedOpenPane(), true)
	}
	return refresh
}

// closePaneWindow removes a pane from the open list and drops its window and
// throttle state — the one primitive every pane-closing path (hide verb,
// tab-kill rebind, snapshot reconcile, dead-instance prune) goes through.
// Callers relayout afterwards.
func (m *home) closePaneWindow(p *store.OpenPane) {
	if m.panePreviewTxn != nil && m.panePreviewTxn.ownerPaneID == p.ID() {
		m.cancelPanePreview(false)
	}
	// Release the pane's live attachment before its window goes away — its (pane,
	// window) binding is about to dangle (#1089).
	m.closeLiveTermPaneFor(p.ID())
	// If the user was typing INTO that pane, the mode's premise just left with it:
	// drop to nav now rather than a tick later.
	m.enforceInteractiveInvariant()
	m.store.CloseOpenPane(p)
	delete(m.paneWindows, p.ID())
	delete(m.lastPaneCapture, p.ID())
	delete(m.paneJumpIntent, p.ID())
}

// pruneDeadPanes closes panes whose backing session can no longer render: the
// instance left the projection (killed here, or removed by an external kill the
// snapshot reconcile mirrored), OR the instance was archived (#1028). An
// archived session's tmux and worktree are torn down, so an open pane bound to
// it dangles on a dead session — the archived-row "no live panes" contract. The
// instance stays PRESENT in the projection when archived (it moves to the
// Archived folder), so the containment check alone would skip it; the status
// check closes it. Keying on status here (not just the finalize handler) covers
// EVERY archive path — the TUI `a` verb and a CLI `af sessions archive` mirrored
// by the reconcile — since panesRefresh runs this on selection changes and
// reconciles. Reports whether anything closed; callers relayout on true.
//
// A prune that empties the workspace sets paneLostToPrune (#8981). The user
// did not hide those panes — a kill or archive, often from the CLI or the web,
// took them — and the tree's preview can only borrow an open pane, so without
// one the cursor's new row, and every j/k after it, rendered "No panes". The
// next selectionChanged (the same one j/k runs) opens the cursor's row through
// maybeAutoOpenInitialPane.
func (m *home) pruneDeadPanes() bool {
	pruned := false
	for _, p := range append([]*store.OpenPane(nil), m.store.OpenPanes()...) {
		if !m.paneCanRender(p.Instance()) {
			m.closePaneWindow(p)
			pruned = true
		}
	}
	if pruned && m.store.NumOpenPanes() == 0 {
		m.paneLostToPrune = true
	}
	return pruned
}

// paneCanRender reports whether a pane bound to inst survives pruneDeadPanes:
// the instance is still in the projection and not archived.
func (m *home) paneCanRender(inst *session.Instance) bool {
	return m.store.ContainsInstance(inst) && (inst == nil || inst.GetLiveness() != session.LiveArchived)
}

// tabSlotKey is a tab's identity captured for one reconcile slot: its stable id
// (#1738) plus its display name. The id is authoritative — an open pane follows
// its OWN tab across a rename, reorder, or close+recreate that reuses the freed
// name (#1886/#1905). The name is only the fallback key for a legacy id-less row
// (a pre-#1738 persisted tab, or an AttachShellTab tab before the daemon's
// snapshot backfills its id).
type tabSlotKey struct {
	id   string
	name string
}

// tabIdentityDomain selects what "the same tab" means for one pane reconcile.
// The two callers genuinely differ, and using the wrong one is a visible bug in
// either direction.
type tabIdentityDomain int

const (
	// sameSessionTabs: the instance is the SAME session whose tab set changed
	// (the `w` kill, or a snapshot poll reconciling an out-of-band change). Tab
	// ids are stable across that, so the id is the identity: a pane follows its
	// own tab through a rename/reorder and closes when that id is truly gone —
	// never rebinding onto a different tab that reused the name (#1886/#1905).
	sameSessionTabs tabIdentityDomain = iota
	// replacedSessionTabs: a same-title kill/recreate swapped in an ENTIRELY NEW
	// session (swapInstanceFromSnapshot). Its tabs are freshly minted, so every id
	// differs by construction and id-keying would close every pane. The user's
	// panes should keep showing the equivalent slot of the replacement
	// (agent→agent, shell→shell), which is exactly what the NAME expresses here —
	// the pre-existing same-title pane-preservation behavior (#1088).
	replacedSessionTabs
)

// paneTabKeys captures an instance's tab-slot identities before a tab-set
// change, for reconcilePanesForTabs. The stable id is what the pane rebind
// keys on; the name rides along only as the legacy fallback.
func paneTabKeys(instance *session.Instance) []tabSlotKey {
	tabs := instance.GetTabs()
	keys := make([]tabSlotKey, len(tabs))
	for i, tab := range tabs {
		id := tab.ID
		// The agent tab is the one slot whose id is NOT its identity. It is a
		// positional singleton — always index 0, never added, dropped, or recreated
		// — so "which tab is this" is answered by the slot itself, and its id is
		// mutable addressing that the snapshot reconcile CORRECTS in place when a
		// locally-minted id diverges from the daemon's (see ReconcileTabsFromData).
		// Keyed by id, that heal would read as "the tab vanished" and close the agent
		// pane — swapping a blank pane for a disappearing one. Keyed by name, the pane
		// stays bound to its slot and liveBindCandidate re-dials it on the new id.
		if tab.Kind == session.TabKindAgent {
			id = ""
		}
		keys[i] = tabSlotKey{id: id, name: tab.Name}
	}
	return keys
}

// sameTabSlotKeys reports whether two slot→identity captures describe the same
// roster. The snapshot path re-binds panes on this rather than on the reconcile's
// "did anything visible change" flag: an id swap under a reused name is invisible
// by that measure but is exactly the change a pane must follow (#1886).
func sameTabSlotKeys(a, b []tabSlotKey) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// tabSlotResolver answers "where did this tab go?" for one tab-set change: it
// maps a slot key captured BEFORE the change to that tab's index in the roster
// AFTER it. Every binding into the roster that has to survive the change goes
// through it — the open panes and the tree's own selection — so the two can
// never disagree about what "the same tab" means, which is the whole failure
// mode: a reorder that moves one and not the other leaves the user's selection
// on a different tab than the pane they are looking at.
type tabSlotResolver struct {
	idxByID   map[string]int
	idxByName map[string]int
	domain    tabIdentityDomain
}

func newTabSlotResolver(instance *session.Instance, domain tabIdentityDomain) tabSlotResolver {
	tabs := instance.GetTabs()
	r := tabSlotResolver{
		idxByID:   make(map[string]int, len(tabs)),
		idxByName: make(map[string]int, len(tabs)),
		domain:    domain,
	}
	for i, tab := range tabs {
		if tab.ID != "" {
			r.idxByID[tab.ID] = i
		}
		r.idxByName[tab.Name] = i
	}
	return r
}

// resolve returns the key's index in the current roster, or false when that tab
// is really gone. The name is the key exactly where the id is not an identity —
// a replaced session (every id freshly minted) or an id-less key (the agent
// slot, a legacy pre-#1738 row, an AttachShellTab tab before its backfill) —
// which is the same rule paneTabKeys and tabIdentityDomain already encode.
func (r tabSlotResolver) resolve(key tabSlotKey) (int, bool) {
	if r.domain == replacedSessionTabs || key.id == "" {
		idx, ok := r.idxByName[key.name]
		return idx, ok
	}
	idx, ok := r.idxByID[key.id]
	return idx, ok
}

// remapActiveTabForTabs carries the TREE's selection across a tab-set change
// — the selection twin of reconcilePanesForTabs, keyed by the same identity
// through the same resolver.
//
// A selection is an IDENTITY ("the tab I am looking at"), not a position, and
// nothing else in the TUI enforces that: ClampActiveTab and clampSelectionTab
// only keep the index IN RANGE, which a permutation never violates, so a reorder
// on another client silently re-points store.ActiveTab at whatever tab slid into
// the ordinal (#1906's class, reaching the tree through the door #1813's reorder
// opened). Re-resolving the pre-change key is what makes the selection move WITH
// its tab instead.
//
// And when the selection's own tab is really gone — the `w` close, or an
// out-of-band delete arriving through the snapshot reconcile — the answer is
// the nearest remaining sibling: the tab that slid into the vacated slot, else
// the new last tab. The selection must stay INSIDE the session: the sidebar's
// flat-index clamp would otherwise land the cursor on whatever row now occupies
// its stale slot — the FOLLOWING session's instance row when the deleted tab
// was the last child — and pushSelection commits that as the display
// selection (#5298).
//
// The caller re-pins a tab-row cursor (SyncCursorToActiveTab) as soon as this
// returns true, BEFORE any sidebar-reading work in the same mutation — the
// pane reconcile's relayout resolves the footer's row-verb target through a
// sidebar sync, and a rebuild running ahead of the re-pin commits the drifted
// row first. The one caller that must NOT sync is the same-title session swap:
// ReplaceInstanceByTitle can re-sort the projection, so the flattened indices
// are stale until the reconcile's final SelectInstance assertion rebuilds them.
//
// Only the STORE's selected instance has an active tab to carry (the same
// question handleCloseTab answers with treeIsSelected).
func (m *home) remapActiveTabForTabs(instance *session.Instance, oldKeys []tabSlotKey, domain tabIdentityDomain) bool {
	if instance == nil || instance != m.store.GetSelectedInstance() {
		return false
	}
	slot := m.store.ActiveTab()
	if slot < 0 || slot >= len(oldKeys) {
		return false
	}
	idx, ok := newTabSlotResolver(instance, domain).resolve(oldKeys[slot])
	switch {
	case ok && idx == slot:
		// The selection's own tab survived unmoved; nothing to re-point.
		return false
	case !ok:
		// The selected tab itself is gone. Land on the sibling now occupying
		// the vacated slot, else the new last tab — index arithmetic alone
		// cannot name the right session-relative row, and the flat-list clamp
		// answers with a DIFFERENT session (#5298).
		idx = slot
		if n := len(tree.TabLabels(instance)); idx >= n {
			idx = n - 1 // TabLabels never returns empty (placeholder slot)
		}
	}
	m.store.SetActiveTab(idx)
	m.clampSelectionTab()
	return true
}

// reconcilePanesForTabs re-binds the instance's open panes after its tab set
// changed — the SHARED close/rebind semantics of the TUI `w` kill and the
// daemon snapshot reconcile (#960: tabs can change with no local action, so
// both paths must apply the same rules). oldKeys is the slot→identity list
// captured BEFORE the change.
//
// The rebind keys on the STABLE TAB ID, never the name (#1886/#1905): the name
// is documented as reused on close+recreate and mutated by a rename, so a
// name-keyed remap silently hijacks a pane onto a DIFFERENT tab that inherited
// the freed name, or closes a pane whose tab was merely renamed. Keyed by id, an
// open pane follows its own tab wherever it moved — a rename keeps the pane (the
// id is unchanged), a reorder re-binds it to the new slot, and a genuine
// close/close+recreate closes it (its id is truly gone). A legacy id-less slot
// (empty id) falls back to the name key so pre-#1738 rows still reconcile.
//
// domain selects whether the id or the name is the identity — see
// tabIdentityDomain; a same-title session swap must use replacedSessionTabs or
// every pane closes.
//
// Slots beyond the old real-tab list (the default-padded label slots of a young
// instance) are left alone — ClampActiveTab keeps them in range. Reports whether
// any pane closed or re-bound; callers relayout on true so the focus ring and
// the §2.6 pane-count fitting stay consistent.
func (m *home) reconcilePanesForTabs(instance *session.Instance, oldKeys []tabSlotKey, domain tabIdentityDomain) bool {
	res := newTabSlotResolver(instance, domain)
	changed := false
	for _, p := range append([]*store.OpenPane(nil), m.store.OpenPanes()...) {
		if p.Instance() != instance {
			continue
		}
		slot := p.Tab()
		if slot < 0 || slot >= len(oldKeys) {
			continue
		}
		idx, ok := res.resolve(oldKeys[slot])
		switch {
		case !ok:
			m.closePaneWindow(p)
			changed = true
		case idx != slot:
			if m.panePreviewTxn != nil && m.panePreviewTxn.ownerPaneID == p.ID() {
				m.cancelPanePreview(false)
			}
			p.SetTab(idx)
			changed = true
		}
	}
	return changed
}

// focusTreeForNav returns the focus ring to the tree when a tree-navigation
// key (Up/Down, section jumps, collapse/expand) is pressed while a pane holds
// focus. Those keys move the SIDEBAR cursor regardless of which region the ring
// points at, so leaving the ring on a stale pane desyncs the two: the
// full-screen attach verb `o` (handleAttach) reads the focus ring first and
// would keep attaching the previously-focused pane's instance instead of the
// just-selected one — the same wrong-target class as the #1233 Enter bug. Enter
// is context-dependent now: a focused pane owns Enter, while tree focus resolves
// the current selection. After Ctrl-] leaves interactive mode the ring stays on
// instance A's pane, so without this a user who navigates to instance B and
// presses `o` or Enter would target A. Re-homing the ring on the tree makes
// those verbs resolve the current selection fresh. No-op unless a pane is
// focused, so it never churns the tree/automations ring or the live attachment
// (which persists on its still-visible pane).
func (m *home) focusTreeForNav() {
	if layout.IsPaneRegion(m.ring.Active()) {
		m.focusRegion(layout.RegionTree)
	}
}

// enterPane enters interactive mode on a SPECIFIC pane — the keyboard
// focused-pane Enter, the implicit unbound-letter switch, and the mouse
// click-to-interact target (§2.5). Tree-focus Enter still resolves through the
// sidebar selection; callers that already have a pane binding enter that pane
// directly. Remote/non-embeddable panes fall back to the full-screen attach of
// the pane's tab, mirroring handleEnter's remote branch — EXCEPT for a typing
// trigger: a rune is pane input, not an attach verb, and a pane that cannot
// embed has nothing to type into, so it is consumed in place (#4722). Guard
// errors surface the same way. A non-nil replayKey is the keystroke that
// triggered the entry; it reaches the pane only if it is a plain printable
// character (isSwitchTypingKey) — the letter switch passes its rune so the
// first keystroke types itself (#1576 kept under #4722 Option 3), while Enter
// and the click pass nil (a mode switch and no keystroke at all).
func (m *home) enterPane(p *store.OpenPane, replayKey *tea.KeyMsg) (tea.Model, tea.Cmd) {
	if p == nil {
		return m, nil
	}
	// Ignore the whole verb while a full-screen attach is starting or live, the
	// same fence handleEnter applies one step earlier at the key handler (#1530).
	// The mouse needs it stated HERE because a click routes straight to enterPane
	// without passing through handleEnter: during the ~20ms beginAttachTransition
	// window (stateDefault, attachTransitioning true) a click would otherwise reach
	// the preview commit below and REBIND the pane, even though the activation that
	// follows is refused — so the user detaches to find the pane showing a different
	// session than the one they attached from.
	if m.attachTransitioning || m.attached.Load() {
		return m, nil
	}
	// Entering a pane that owns a transient #1321 preview commits the preview
	// first, so the pane's binding becomes the target the user can SEE before any
	// keystroke forwards into it. handleEnter does this for keyboard Enter; doing
	// it here at the shared chokepoint covers the mouse click-to-interact path,
	// which reached activation with the preview still live — where the reconcile
	// refuses to bind a previewing pane, so an ordinary local ready pane dropped
	// to the `o` fallback (#1819). Idempotent: handleEnter's commit clears the txn,
	// so this sees nothing to do.
	var commitCmd tea.Cmd
	if m.paneIsPreviewing(p) {
		committed, cmd := m.commitPanePreviewReplace()
		if committed == nil {
			return m, cmd
		}
		commitCmd, p = cmd, committed
	}
	if instErr := interactiveGuard(p.Instance()); instErr != nil {
		return m, tea.Batch(commitCmd, m.handleGuardResult(instErr))
	}
	if p.Instance() == nil {
		return m, commitCmd
	}
	if p.Instance().IsCreating() {
		return m, tea.Batch(commitCmd, m.handleNotice(inFlightOpNotice(p.Instance())))
	}
	// A web tab has no PTY, so it can neither embed nor attach — it is only
	// viewable in the web UI. The tree Enter path guards this before dispatching;
	// mirror it here so the pane paths agree. Load-bearing for the commit above: a
	// body click on a previewed web tab rebinds the pane to it, and without this the
	// unstreamable tab would fall through to a full-screen attach instead of the
	// "view it in the web UI" message.
	// A Docs tab opens the read-only Docs view (#8449 TP-9) on Enter or a
	// click; a typed rune is pane input with nowhere to go, so it opens nothing.
	if _, isDocs := docsTabSlug(p.Instance(), p.Tab()); isDocs && replayKey != nil && isSwitchTypingKey(*replayKey) {
		return m, commitCmd
	}
	if docsCmd, ok := m.openDocsViewIfDocsTab(p.Instance(), p.Tab()); ok {
		return m, tea.Batch(commitCmd, docsCmd)
	}
	if webErr := webTabAttachGuard(p.Instance(), p.Tab()); webErr != nil {
		return m, tea.Batch(commitCmd, m.handleNotice(webErr))
	}
	if liveSessionName(p.Instance(), p.Tab()) == "" {
		// Not embeddable (remote, or a tab with no PTY): Enter and the click
		// fall back to this pane's full-screen attach — they are interact
		// verbs. A typed rune is pane INPUT, not a verb: for a pane that
		// cannot embed there is nothing to type into, so the switch consumes
		// it in place rather than surprising the user with a full-screen
		// attach on a stray keystroke (#4722).
		if replayKey != nil && isSwitchTypingKey(*replayKey) {
			return m, commitCmd
		}
		mod, attachCmd := m.handleEnterPane(p)
		return mod, tea.Batch(commitCmd, attachCmd)
	}
	mod, interactCmd := m.requestInteractive(p, replayKey)
	return mod, tea.Batch(commitCmd, interactCmd)
}

// handleEnterPane attaches the focused pane's (instance, tab) full-screen:
// the Enter half of "attach the FOCUSED pane". It mirrors the tree path in
// handleEnter guard for guard — Loading/Deleting fences, the #935 dead-tmux
// error, the #716 capture-at-keypress discipline (binding + tab captured
// before the help overlay defers the attach), and the #889 remote-ness
// routing — but reads the pane's binding instead of the tree selection.
func (m *home) handleEnterPane(p *store.OpenPane) (tea.Model, tea.Cmd) {
	instance := p.Instance()
	if instance == nil {
		return m, nil
	}
	if instance.IsCreating() {
		return m, m.handleNotice(inFlightOpNotice(instance))
	}
	if err := interactiveGuard(instance); err != nil {
		return m, m.handleGuardResult(err)
	}
	// Fence attach off a browser-only tab HERE too. The tree-selection paths guard
	// on the SELECTED tab, but a web/vscode tab already open as a focused pane
	// reaches attach through here instead — and this pane's tab, not the selection,
	// is what gets attached. Without this, Enter/`o` on such a pane dials a PTY
	// stream for a tab that has none and surfaces the low-level attach failure
	// rather than the message telling the user where to actually view it.
	if cmd, ok := m.openDocsViewIfDocsTab(instance, p.Tab()); ok {
		return m, cmd
	}
	if err := webTabAttachGuard(instance, p.Tab()); err != nil {
		return m, m.handleNotice(err)
	}
	return m.attachInstanceTab(instance, p.Tab(), "handleEnter-pane", "handleEnter-pane-terminal")
}
