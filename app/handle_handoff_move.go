package app

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/printsafety"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/overlay"
)

// The hand-off picker's backend move (#8656). A hook row's move back comes from
// the daemon's projection (InstanceData.MoveTo); a local row's move to a hook
// sandbox from the backend catalog the new-session form already loads, asked
// when the picker opens. Either way the row is appended at the end, so nothing
// shifts under the cursor, and the move's own check runs when the
// confirmation opens.

// handoffMoveChoice marks the move row in handoffChoices.
const handoffMoveChoice = "\x00move"

// The discard confirmation's keys: a deliberate 'd' deletes, and enter — the
// reflex — cancels, as esc does.
const (
	moveDiscardConfirmKey = "d"
	moveDiscardCancelKey  = "enter"
)

// moveCopy is each direction's wording: the picker row, where it goes, where
// the session then runs, and what the move does.
var moveCopy = map[string]struct{ row, where, runs, detail string }{
	"local": {"Move back to local", "back to local", "locally",
		"It takes a few minutes. af stops the idle agent in the sandbox, brings its work and conversation here and verifies them, then starts the agent in a local worktree on the same branch and deletes the sandbox. A failure leaves the session in the sandbox."},
	"hook": {"Move to a hook sandbox", "to a hook sandbox", "in a hook sandbox",
		"It takes minutes. af stops the idle agent, provisions the sandbox, copies the branch, the uncommitted work and the conversation there and verifies them, then starts the agent there. The local worktree is kept, moved aside. A failure leaves the session here."},
}

// offerHandoffMove appends the move row to the open hand-off picker, once.
func (m *home) offerHandoffMove(backend string) {
	if backend == "" || m.selectionOverlay == nil || m.state != stateSelectHandoffAgent || m.handoffMove != "" {
		return
	}
	m.handoffMove = backend
	m.handoffChoices = append(m.handoffChoices, handoffMoveChoice)
	m.selectionOverlay.Append(moveCopy[backend].row)
}

// handoffMoveCatalog reports whether the backend catalog the new-session form
// loads offers a hook sandbox a local session of the project at repoPath can
// move to. A failed read offers nothing. A var so tests answer without a daemon.
var handoffMoveCatalog = func(repoPath string) bool {
	resp, err := listBackendsThroughDaemon(repoPath)
	if err != nil {
		return false
	}
	for _, b := range resp.Backends {
		if b.MoveTarget && b.Status == daemon.BackendAvailable {
			return true
		}
	}
	return false
}

// checkSessionMoveThroughDaemon is the check's seam: a read, so withDaemonHTTP.
var checkSessionMoveThroughDaemon = func(req daemon.HandoffSessionRequest) (daemon.CheckSessionMoveResponse, error) {
	var resp daemon.CheckSessionMoveResponse
	err := withDaemonHTTP(func(c *apiclient.Client) error {
		var e error
		resp, e = c.CheckSessionMove(req)
		return e
	})
	return resp, err
}

type moveCheckedMsg struct {
	dialog  *overlay.ConfirmationOverlay
	target  handoffPickerTarget
	backend string
	discard *[]string // the dialog's action sends what the check fills in here
	resp    daemon.CheckSessionMoveResponse
	err     error
}

// openMoveConfirm opens the move's confirmation at once, pending until the
// daemon's check answers, so the dialog never sits on an unconfirmable copy;
// the answer then fills in this same dialog.
func (m *home) openMoveConfirm(target handoffPickerTarget, backend string) tea.Cmd {
	selected := m.resolveSessionActionTarget(target)
	if selected == nil {
		return nil
	}
	discard := new([]string)
	cmd := m.confirmActionWithDetail(fmt.Sprintf("Move %q %s?", selected.Title, moveCopy[backend].where), moveCopy[backend].detail, func() tea.Msg {
		// Confirmation is a retained-intent boundary: the row it named must still be there.
		if m.resolveSessionActionTarget(target) == nil {
			return nil
		}
		return startMoveMsg{request: target.moveRequest(backend, *discard)}
	})
	dialog := m.confirmationOverlay
	dialog.SetPending("Checking whether it can move…")
	check, req := checkSessionMoveThroughDaemon, target.moveRequest(backend, nil)
	checkCmd := func() tea.Msg {
		resp, err := check(req)
		return moveCheckedMsg{dialog: dialog, target: target, backend: backend, discard: discard, resp: resp, err: err}
	}
	if cmd == nil {
		return checkCmd
	}
	return tea.Batch(cmd, checkCmd)
}

// handleMoveChecked fills the pending dialog in with the check's answer: the
// plain move, the discard question, or — closing it — the list of refusals.
func (m *home) handleMoveChecked(msg moveCheckedMsg) (tea.Model, tea.Cmd) {
	if m.state != stateConfirm || m.confirmationOverlay != msg.dialog {
		return m, nil
	}
	selected := m.resolveSessionActionTarget(msg.target)
	where := moveCopy[msg.backend].where
	switch {
	case selected == nil:
		m.state, m.confirmationOverlay = stateDefault, nil
		return m, nil
	case msg.err != nil:
		m.state, m.confirmationOverlay = stateDefault, nil
		return m, m.handleError(fmt.Errorf("could not check whether '%s' can move %s: %w", selected.Title, where, msg.err))
	case len(msg.resp.Refusals) > 0:
		m.state, m.confirmationOverlay = stateDefault, nil
		lines := make([]string, len(msg.resp.Refusals))
		for i, r := range msg.resp.Refusals {
			lines[i] = printsafety.Field(r)
		}
		return m, m.handleError(fmt.Errorf("'%s' cannot move %s:\n- %s", selected.Title, where, strings.Join(lines, "\n- ")))
	}
	dialog := msg.dialog
	if ignored := msg.resp.Ignored; len(ignored) > 0 {
		*msg.discard = ignored
		detail := fmt.Sprintf("These files git ignores in the sandbox do not move; they are deleted with the sandbox: %s. ", session.MoveSafeList(ignored))
		if len(ignored) > moveListCap {
			detail += fmt.Sprintf("For the full list: af sessions handoff %s --backend local --dry-run. ", selected.Title)
		}
		dialog.SetMessage(fmt.Sprintf("Move %q back to local, deleting its ignored files with the sandbox?", selected.Title))
		dialog.SetDetail(detail + "Copy out any you need first. " + moveCopy[msg.backend].detail)
		dialog.SetConfirmKey(moveDiscardConfirmKey)
		dialog.CancelKey = moveDiscardCancelKey
	}
	dialog.SetPending("")
	m.layoutConfirmationOverlay()
	return m, nil
}

// moveListCap is how many entries session.MoveSafeList shows before "and N more".
const moveListCap = 50

type startMoveMsg struct {
	request daemon.HandoffSessionRequest
}

type moveDoneMsg struct {
	title, backend string
	resp           daemon.HandoffSessionResponse
	err            error
}

// moveCmd runs the move off the event loop; it takes minutes.
func (m *home) moveCmd(req daemon.HandoffSessionRequest) tea.Cmd {
	move := handoffSessionThroughDaemon
	return tea.Batch(m.showTransientMessage(fmt.Sprintf("Moving '%s' %s… this takes minutes", req.Title, moveCopy[req.Backend].where)),
		func() tea.Msg {
			resp, err := move(req)
			return moveDoneMsg{title: req.Title, backend: req.Backend, resp: resp, err: err}
		})
}

func (m *home) handleMoveDone(msg moveDoneMsg) (tea.Model, tea.Cmd) {
	where, to := moveCopy[msg.backend].runs, moveCopy[msg.backend].where
	switch {
	case msg.err != nil && apiclient.IsMutationCommitted(msg.err) && msg.resp.Workspace == "":
		return m, m.handleError(fmt.Errorf("the move of '%s' is held: no agent runs until its sandbox is confirmed gone; the daemon keeps retrying, and kill still works: %w", msg.title, msg.err))
	case msg.err != nil && apiclient.IsMutationCommitted(msg.err):
		return m, m.showTransientMessage(fmt.Sprintf("'%s' now runs %s, with warning: %v", msg.title, where, msg.err))
	case msg.err != nil && mutationOutcomeUnknown(msg.err):
		return m, m.handleError(mutationOutcomeError(fmt.Sprintf("moving '%s' %s", msg.title, to), "where the session runs", msg.err))
	case msg.err != nil:
		return m, m.handleError(fmt.Errorf("moving '%s' %s failed; it runs where it was: %w", msg.title, to, msg.err))
	}
	text := fmt.Sprintf("'%s' now runs %s", msg.title, where)
	if why := msg.resp.Conversation.CarryFailure; why != "" {
		text += " · its conversation did not resume: " + printsafety.Field(why)
	}
	return m, m.showTransientMessage(text)
}
