package app

import (
	"fmt"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/overlay"
)

// "Move under…" from the TUI (#8899): M moves the selected live session, with
// everything below it, under another session of its project or to the top
// layer — the web's move control over the same POST /v1/ReparentSession. The
// daemon refuses a move it cannot make (a loop, a session gone meanwhile),
// and its text is shown as it is.

// moveUnderTopLayer is the picker's first row.
const moveUnderTopLayer = "Top layer"

// reparentThroughDaemon moves a session. A mutation, never re-sent once the
// daemon may have received it. A package var so the app tests can stub it.
var reparentThroughDaemon = func(req daemon.ReparentSessionRequest) (daemon.ReparentSessionResponse, error) {
	var resp daemon.ReparentSessionResponse
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		r, e := c.ReparentSession(req)
		resp = r
		return e
	})
	return resp, err
}

// movedUnderMsg reports a move. under is the new parent's title, "" for the
// top layer.
type movedUnderMsg struct {
	target sessionActionTarget
	under  string
	row    session.InstanceData
	err    error
}

// handleMoveUnder is the M key: it opens the picker over the targets for the
// selected live session. Like p, it acts only while the session rail or a
// pane has focus.
func (m *home) handleMoveUnder() (tea.Model, tea.Cmd) {
	if active := m.ring.Active(); active != layout.RegionTree && !layout.IsPaneRegion(active) {
		return m, nil
	}
	selected := m.sidebar.RowVerbTarget()
	if selected == nil {
		return m, m.noRowTargetNotice()
	}
	if selected.IsTearingDown() {
		return m, m.handleNotice(fmt.Errorf("session '%s' is being deleted", selected.Title))
	}
	if selected.ShownArchived() {
		return m, m.handleNotice(fmt.Errorf("cannot move archived session '%s'; restore it first (af sessions restore)", selected.Title))
	}
	if selected.ID == "" {
		return m, m.handleNotice(fmt.Errorf("session '%s' predates stable session ids and cannot be moved", selected.Title))
	}
	targets := m.sidebar.MoveUnderTargets(selected)
	items := make([]string, 0, len(targets)+1)
	items = append(items, moveUnderTopLayer)
	for _, t := range targets {
		items = append(items, t.Title)
	}
	m.selectionOverlay = overlay.NewSelectionOverlay("Move "+selected.Title+" under…", items)
	m.layoutSelectionOverlay()
	m.moveUnderTarget = captureSessionActionTarget(selected, m.repoID)
	m.moveUnderChoices = targets
	m.state = stateMoveUnder
	return m, nil
}

func (m *home) closeMoveUnder() {
	m.selectionOverlay = nil
	m.moveUnderChoices = nil
	m.state = stateDefault
}

// handleStateMoveUnder submits or cancels the picker.
func (m *home) handleStateMoveUnder(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.selectionOverlay == nil {
		m.closeMoveUnder()
		return m, nil
	}
	if !m.selectionOverlay.HandleKeyPress(msg) {
		return m, nil
	}
	submitted := m.selectionOverlay.IsSubmitted()
	idx := m.selectionOverlay.GetSelectedIndex()
	choices, target := m.moveUnderChoices, m.moveUnderTarget
	m.closeMoveUnder()
	if !submitted || idx < 0 || idx > len(choices) {
		return m, nil
	}
	parentID, under := "", ""
	if idx > 0 {
		parentID, under = choices[idx-1].ID, choices[idx-1].Title
	}
	req := daemon.ReparentSessionRequest{ID: target.id, Title: target.title, ParentID: parentID, Top: idx == 0}
	move := reparentThroughDaemon
	return m, func() tea.Msg {
		resp, err := move(req)
		return movedUnderMsg{target: target, under: under, row: resp.Instance, err: err}
	}
}

// handleMovedUnder reports the move. A refusal shows the daemon's text as it
// is; the moved row takes its new place at once, ahead of the event that
// confirms it.
func (m *home) handleMovedUnder(msg movedUnderMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil && !apiclient.IsMutationCommitted(msg.err) {
		if mutationOutcomeUnknown(msg.err) {
			return m, m.handleError(mutationOutcomeError(
				fmt.Sprintf("moving '%s'", msg.target.title), "the session list", msg.err))
		}
		return m, m.handleError(msg.err)
	}
	// A committed reply that lost its row says nothing about where the row
	// is: leave it for the confirming event rather than draw it at the top.
	if msg.target.repoID == m.repoID && msg.row.ID != "" {
		for _, inst := range m.store.GetInstances() {
			if inst != nil && inst.ID == msg.target.id {
				inst.ReconcileShownUnder(msg.row.ShownUnder)
			}
		}
	}
	where := "the top layer"
	if msg.under != "" {
		where = "'" + msg.under + "'"
	}
	text := fmt.Sprintf("Moved '%s' under %s", msg.target.title, where)
	if msg.err != nil {
		return m, m.handleNotice(fmt.Errorf("%s, with warning: %w", text, msg.err))
	}
	return m, m.showTransientMessage(text)
}
