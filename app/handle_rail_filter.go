package app

import (
	"fmt"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/overlay"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// railFilterTitle heads the rail status filter overlay (#8449 TP-2).
const railFilterTitle = "Filter sessions"

// railFilterItems are the overlay's rows: each rail state with how many
// sessions are in it, hidden or not, so a switched-off state still says what it
// holds — the web filter menu's per-state counts (web/src/filter.ts kindCounts).
func railFilterItems(counts map[tree.RailState]int) []string {
	states := tree.RailStates()
	items := make([]string, len(states))
	for i, k := range states {
		items[i] = fmt.Sprintf("%s · %d", k.Label(), counts[k])
	}
	return items
}

// showRailFilterOverlay opens the rail status filter: the selection overlay in
// its multi-select mode, one checkbox per rail state, checked when the state's
// rows show. Space toggles, enter applies, esc leaves the filter as it was.
func (m *home) showRailFilterOverlay() (tea.Model, tea.Cmd) {
	states := tree.RailStates()
	checks := make([]bool, len(states))
	for i, k := range states {
		checks[i] = m.sidebar.RailStateShown(k)
	}
	m.selectionOverlay = overlay.NewSelectionOverlay(railFilterTitle, railFilterItems(m.sidebar.RailStateCounts()))
	m.selectionOverlay.SetChecks(checks)
	m.layoutSelectionOverlay()
	m.state = stateFilterRail
	return m, nil
}

// handleStateFilterRail routes keys while the filter overlay is open. Only an
// enter applies the boxes: esc and ctrl+c close it with the filter unchanged.
func (m *home) handleStateFilterRail(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.selectionOverlay == nil {
		m.state = stateDefault
		return m, nil
	}
	if !m.selectionOverlay.HandleKeyPress(msg) {
		return m, nil
	}
	submitted := m.selectionOverlay.IsSubmitted()
	checks := m.selectionOverlay.Checks()
	m.selectionOverlay = nil
	m.state = stateDefault
	m.menu.SetState(ui.StateDefault)
	if !submitted {
		return m, nil
	}
	states := tree.RailStates()
	shown := make(map[tree.RailState]bool, len(states))
	for i, k := range states {
		shown[k] = i < len(checks) && checks[i]
	}
	m.sidebar.SetRailStatesShown(shown)
	return m, m.selectionChanged()
}
