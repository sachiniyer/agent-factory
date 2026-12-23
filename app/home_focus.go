package app

import (
	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/ui/layout"
)

// syncFocus applies the focus ring's active region to the panes and the
// status-bar hints, and stamps a focused pane most recently focused so the
// §2.6 auto-hide order tracks real attention.
func (m *home) syncFocus() {
	active := m.ring.Active()
	panes := map[string]layout.Pane{
		layout.RegionTree:        m.sidebar,
		layout.RegionAutomations: m.automations,
		layout.RegionProjects:    m.projects,
	}
	for _, p := range m.visiblePanes {
		if w := m.paneWindows[p.ID()]; w != nil {
			panes[layout.PaneRegion(p.ID())] = w
		}
	}
	for id, pane := range panes {
		if id == active {
			pane.Focus()
		} else {
			pane.Blur()
		}
	}
	if p := m.focusedOpenPane(); p != nil {
		m.store.TouchOpenPane(p)
		m.lastFocusedPaneID = p.ID()
	}
	// A fallback relayout (terminal too small) clears m.visiblePanes WITHOUT
	// rebuilding the ring, so the ring can stay Active on a pane region whose
	// pane no longer exists. Reporting that region to the menu would advertise
	// the pane verb set — `s`/Enter/`o`/`x` — for a pane that is not there, and
	// Enter falls through to sidebar selection semantics instead of acting on
	// the focused pane (handlePaneFocusKey bails on a nil focusedOpenPane).
	// That is the same footer-lie class as #2935. Re-home the MENU's focus
	// region to the tree so the footer degrades honestly (the ring itself is
	// untouched — key routing is unaffected, only the hints change), matching
	// the tree footer the user effectively has while no pane can draw.
	menuRegion := active
	if layout.IsPaneRegion(active) && m.focusedOpenPane() == nil {
		menuRegion = layout.RegionTree
	}
	m.menu.SetFocusRegion(menuRegion)
	m.syncSplitPaneHint()
	m.syncScrollHint()
	// ←/→ move focus between VISIBLE panes, and focusAdjacentPane returns early
	// below two of them, so the pair is inert with one pane open. Advertising it
	// there is the same dead-affordance class as #2830/#2864.
	m.menu.SetPaneCycleAvailable(len(m.visiblePanes) > 1)
	m.syncProjectsHint()
}

// syncProjectsHint keeps the Projects footer's row-scoped verbs (Enter switch,
// D delete) in step with whether the section HAS a row. Both act on the cursor,
// and handleProjectsFocus consumes each as a no-op when SelectedProject reports
// false, so an empty section must advertise neither.
//
// Called from syncFocus AND from both project refreshes: rows change on a
// background poll, which is not guaranteed to reach a relayout, and a stale
// gate here would re-advertise a verb that had just gone inert.
func (m *home) syncProjectsHint() {
	m.menu.SetProjectRowsAvailable(m.projects.HasProjects())
	m.syncProjectChipColor()
}

// syncProjectChipColor paints the rail title chip's swatch (#8449 TP-11) from
// the active project's row: the Projects section's rows are the one place the
// registry colour is already joined to the project the rail is scoped to, and
// every install of those rows runs through syncProjectsHint. It matches on
// m.repoRoot rather than the row's Active flag so a project switch can call it
// the moment the scope moves, before the rows are rebuilt. No matching row — a
// registry-mode launch — or a project with no colour clears it.
func (m *home) syncProjectChipColor() {
	color := ""
	for _, row := range m.projects.Projects() {
		if m.repoRoot != "" && row.Root == m.repoRoot {
			color = row.Color
			break
		}
	}
	m.sidebar.SetProjectColor(color)
}

// focusRegion moves focus directly to the given region and re-solves the
// layout so ring visibility and pane rects stay coherent.
func (m *home) focusRegion(region string) {
	m.ring.Focus(region)
	m.relayout()
}

// cycleFocus advances the focus ring (Tab / Shift-Tab). Task edits are made
// only inside the tasks overlay, which saves on close (handleStateTasks) —
// the in-rail automations section is read-only, so no save is needed here.
func (m *home) cycleFocus(back bool) tea.Cmd {
	// A live pane preview is transient chrome, not a focus stop. Tab / Shift-Tab
	// must DISMISS it and still advance the ring one step — never swallow the
	// keystroke (#1705). Earlier this early-returned after cancelling the
	// preview, so with a preview live (which the idle tick creates whenever the
	// tree cursor names a tab the owner pane isn't bound to) reverse traversal
	// out of a pane was impossible: the ring never moved.
	//
	// The step anchors on ring.Active() — cancelPanePreview(false), NOT
	// cancelPanePreview(true) — so a Tab pressed from the tree while a
	// background preview happens to be owned by some pane still steps from the
	// tree, not from that pane.
	var refresh tea.Cmd
	dismissedPreview := m.panePreviewTxn != nil
	if dismissedPreview {
		m.suppressActivePanePreview()
		m.cancelPanePreview(false)
		refresh, _ = m.panesRefresh(m.attached.Load())
	}
	if back {
		m.ring.Prev()
	} else {
		m.ring.Next()
	}
	m.relayout()
	if dismissedPreview {
		// The dismissal above keyed suppression on the OUTGOING owner's
		// binding (txn.original). syncFocus just stamped the destination as
		// lastFocusedPaneID, so the next idle preview tick uses it as the
		// preview owner and the original-identity check would fail —
		// re-creating the just-dismissed preview on the pane the user Tabbed
		// to. Re-key on the destination pane's binding for the same target,
		// the same shape hidePane uses
		// (suppressPanePreviewForSelection(focusedAfter)). A tickOnly
		// suppression gates only the background preview tick: a user-driven
		// re-selection of the same target must still create a fresh preview
		// (the browsing behavior), which a hidePane-style durable suppression
		// would wrongly block. A Tab that lands on the tree or a section
		// leaves focusedOpenPane nil, so this is a no-op there and the
		// outgoing-owner suppression still holds.
		m.suppressPanePreviewForSelection(m.focusedOpenPane(), true)
	}
	return refresh
}

// focusAdjacentSection moves focus to the next / previous SECTION region — the
// non-pane focus-ring stops: the instances tree, the automations rail, and the
// projects rail. Workspace panes are skipped (Tab steps through those, 1-9 jump
// to tabs). This is what the `]` / `[` "next / prev section" bindings drive
// (#1706): automations and projects became their own Tab-focusable rail
// sections (#1470 / #1588 / #1590) rather than sidebar section headers, so the
// old header-walking JumpNextSection could never reach them — from an instance
// row `]` was a silent no-op. Stepping the real focus ring makes `]` land on
// Automations (dropping the instance-only `D kill` from the footer) exactly as
// the binding advertises, and `[` walks back.
func (m *home) focusAdjacentSection(back bool) tea.Cmd {
	// Mirror cycleFocus: a live preview is transient chrome and must be
	// dismissed without swallowing the keystroke (#1705 class).
	var refresh tea.Cmd
	if m.panePreviewTxn != nil {
		m.suppressActivePanePreview()
		m.cancelPanePreview(false)
		refresh, _ = m.panesRefresh(m.attached.Load())
	}
	// Step the ring, skipping workspace panes, until it rests on a section
	// region. The tree is always a visible non-pane stop, so this always
	// terminates; bound the loop by the ring size as a backstop.
	for i := 0; i < len(m.visiblePanes)+3; i++ {
		var id string
		if back {
			id = m.ring.Prev()
		} else {
			id = m.ring.Next()
		}
		if id == "" || !layout.IsPaneRegion(id) {
			break
		}
	}
	m.relayout()
	return refresh
}
