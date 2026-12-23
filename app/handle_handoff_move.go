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

// moveDiscardConfirmKey is the discard confirmation's deliberate key: with it,
// enter does not confirm, so cancel has the focus.
const moveDiscardConfirmKey = "d"

func handoffMoveLabel(backend string) string {
	if backend == "local" {
		return "Move back to local"
	}
	return "Move to a hook sandbox"
}

// offerHandoffMove appends the move row to the open hand-off picker, once.
func (m *home) offerHandoffMove(backend string) {
	if backend == "" || m.selectionOverlay == nil || m.state != stateSelectHandoffAgent || m.handoffMove != "" {
		return
	}
	m.handoffMove = backend
	m.handoffChoices = append(m.handoffChoices, handoffMoveChoice)
	m.selectionOverlay.Append(handoffMoveLabel(backend))
}

// handoffMoveCatalogMsg is the backend catalog's answer for a local row: hook
// is a backend its sessions can move to.
type handoffMoveCatalogMsg struct {
	target handoffPickerTarget
	hook   bool
}

// loadHandoffMoveCatalog asks the catalog whether the project offers a hook
// sandbox a local session can move to. A failed read offers nothing.
func (m *home) loadHandoffMoveCatalog(repoPath string) tea.Cmd {
	target, fetch := m.handoffTarget, listBackendsThroughDaemon
	return func() tea.Msg {
		resp, err := fetch(repoPath)
		hook := false
		for _, b := range resp.Backends {
			hook = hook || (err == nil && b.MoveTarget && b.Status == daemon.BackendAvailable)
		}
		return handoffMoveCatalogMsg{target: target, hook: hook}
	}
}

func (m *home) handleHandoffMoveCatalog(msg handoffMoveCatalogMsg) (tea.Model, tea.Cmd) {
	if msg.hook && m.handoffTarget == msg.target {
		m.offerHandoffMove("hook")
	}
	return m, nil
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
	resp    daemon.CheckSessionMoveResponse
	err     error
}

func moveWhere(backend string) string {
	if backend == "local" {
		return "back to local"
	}
	return "to a hook sandbox"
}

func moveConfirmDetail(backend string) string {
	if backend == "local" {
		return "It takes a few minutes. af stops the idle agent in the sandbox, brings its work and conversation here and verifies them, then starts the agent in a local worktree on the same branch and deletes the sandbox. A failure leaves the session in the sandbox."
	}
	return "It takes minutes. af stops the idle agent, provisions the sandbox, copies the branch, the uncommitted work and the conversation there and verifies them, then starts the agent there. The local worktree is kept, moved aside. A failure leaves the session here."
}

// openMoveConfirm opens the move's confirmation at once, pending until the
// daemon's check answers, so the dialog never sits on an unconfirmable copy.
func (m *home) openMoveConfirm(target handoffPickerTarget, backend string) tea.Cmd {
	selected := m.resolveSessionActionTarget(target)
	if selected == nil {
		return nil
	}
	cmd := m.confirmActionWithDetail(fmt.Sprintf("Move %q %s?", selected.Title, moveWhere(backend)), moveConfirmDetail(backend), nil)
	dialog := m.confirmationOverlay
	dialog.SetPending("Checking whether it can move…")
	check, req := checkSessionMoveThroughDaemon, target.moveRequest(backend, nil)
	return tea.Batch(cmd, func() tea.Msg {
		resp, err := check(req)
		return moveCheckedMsg{dialog: dialog, target: target, backend: backend, resp: resp, err: err}
	})
}

// handleMoveChecked turns the check into the real confirmation, the discard
// confirmation, or the list of refusals.
func (m *home) handleMoveChecked(msg moveCheckedMsg) (tea.Model, tea.Cmd) {
	if m.state != stateConfirm || m.confirmationOverlay != msg.dialog {
		return m, nil
	}
	m.state, m.confirmationOverlay = stateDefault, nil
	selected := m.resolveSessionActionTarget(msg.target)
	if selected == nil {
		return m, nil
	}
	title, where := selected.Title, moveWhere(msg.backend)
	switch {
	case msg.err != nil:
		return m, m.handleError(fmt.Errorf("could not check whether '%s' can move %s: %w", title, where, msg.err))
	case len(msg.resp.Refusals) > 0:
		lines := make([]string, len(msg.resp.Refusals))
		for i, r := range msg.resp.Refusals {
			lines[i] = printsafety.Field(r)
		}
		return m, m.handleError(fmt.Errorf("'%s' cannot move %s:\n- %s", title, where, strings.Join(lines, "\n- ")))
	}
	ignored := msg.resp.Ignored
	action := func() tea.Msg {
		if m.resolveSessionActionTarget(msg.target) == nil {
			return nil
		}
		return startMoveMsg{request: msg.target.moveRequest(msg.backend, ignored), target: msg.target}
	}
	if len(ignored) == 0 {
		return m, m.confirmActionWithDetail(fmt.Sprintf("Move %q %s?", title, where), moveConfirmDetail(msg.backend), action)
	}
	message := fmt.Sprintf("Move %q back to local, deleting its ignored files with the sandbox?", title)
	detail := fmt.Sprintf("These files git ignores in the sandbox do not move; they are deleted with the sandbox: %s. Copy out any you need first. ", session.MoveSafeList(ignored)) + moveConfirmDetail(msg.backend)
	cmd := m.confirmActionWithDetail(message, detail, action)
	m.confirmationOverlay.SetConfirmKey(moveDiscardConfirmKey)
	return m, cmd
}

type startMoveMsg struct {
	request daemon.HandoffSessionRequest
	target  handoffPickerTarget
}

type moveDoneMsg struct {
	title, backend string
	resp           daemon.HandoffSessionResponse
	err            error
}

// moveCmd runs the move off the event loop; it takes minutes.
func (m *home) moveCmd(req daemon.HandoffSessionRequest) tea.Cmd {
	move := handoffSessionThroughDaemon
	return tea.Batch(m.showTransientMessage(fmt.Sprintf("Moving '%s' %s… this takes minutes", req.Title, moveWhere(req.Backend))),
		func() tea.Msg {
			resp, err := move(req)
			return moveDoneMsg{title: req.Title, backend: req.Backend, resp: resp, err: err}
		})
}

func (m *home) handleMoveDone(msg moveDoneMsg) (tea.Model, tea.Cmd) {
	where := "locally"
	if msg.backend != "local" {
		where = "in a hook sandbox"
	}
	switch {
	case msg.err != nil && apiclient.IsMutationCommitted(msg.err) && msg.resp.Workspace == "":
		return m, m.handleError(fmt.Errorf("the move of '%s' is held: no agent runs until its sandbox is confirmed gone; the daemon keeps retrying, and kill still works: %w", msg.title, msg.err))
	case msg.err != nil && apiclient.IsMutationCommitted(msg.err):
		return m, m.showTransientMessage(fmt.Sprintf("'%s' now runs %s, with warning: %v", msg.title, where, msg.err))
	case msg.err != nil && mutationOutcomeUnknown(msg.err):
		return m, m.handleError(mutationOutcomeError(fmt.Sprintf("moving '%s' %s", msg.title, moveWhere(msg.backend)), "where the session runs", msg.err))
	case msg.err != nil:
		return m, m.handleError(fmt.Errorf("moving '%s' %s failed; it runs where it was: %w", msg.title, moveWhere(msg.backend), msg.err))
	}
	text := fmt.Sprintf("'%s' now runs %s", msg.title, where)
	if why := msg.resp.Conversation.CarryFailure; why != "" {
		text += " · its conversation did not resume: " + printsafety.Field(why)
	}
	return m, m.showTransientMessage(text)
}
