package app

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// noSwapBackend stands in for a hook sandbox row: it cannot swap its agent.
type noSwapBackend struct{ *session.FakeBackend }

func (noSwapBackend) Capabilities() session.Capabilities {
	c := (&session.LocalBackend{}).Capabilities()
	c.Handoff = false
	return c
}

func moveTestHome(t *testing.T, inst *session.Instance) *home {
	t.Helper()
	h := newTestHome(t)
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	return h
}

func hookRowForMove(t *testing.T, moveTo string) *session.Instance {
	t.Helper()
	inst := handoffActionInstance(t, "worker", tmux.ProgramClaude)
	inst.SetBackend(noSwapBackend{session.NewFakeBackend()})
	inst.ReconcileMoveTo(moveTo)
	return inst
}

// #8656 PR 7: a hook row cannot swap its agent, but when the daemon projects a
// move back the hand-off picker opens with that one row; without it, the
// refusal is the one it always was.
func TestHandoffPickerOnAHookRow(t *testing.T) {
	h := moveTestHome(t, hookRowForMove(t, "local"))
	h.handleHandoff()
	require.Equal(t, stateSelectHandoffAgent, h.state)
	require.Equal(t, []string{handoffMoveChoice}, h.handoffChoices)
	require.Contains(t, flatten(h.selectionOverlay.Render()), "Move back to local")

	h = moveTestHome(t, hookRowForMove(t, ""))
	h.handleHandoff()
	require.NotEqual(t, stateSelectHandoffAgent, h.state, "no move projected, no picker")
}

// A local row asks the backend catalog with its accounts; a hook sandbox to
// move to is appended at the end, and the cursor stays where it was.
func TestHandoffPickerAppendsTheMoveToHook(t *testing.T) {
	prev := handoffMoveCatalog
	t.Cleanup(func() { handoffMoveCatalog = prev })
	handoffMoveCatalog = func(string) bool { return true }
	restore := SetAccountListerForTest(func(string, string) (daemon.ListAccountsResponse, error) {
		return daemon.ListAccountsResponse{}, nil
	})
	defer restore()

	h := moveTestHome(t, handoffActionInstance(t, "worker", tmux.ProgramClaude))
	_, cmd := h.handleHandoff()
	before := len(h.handoffChoices)
	h.selectionOverlay.SetSelectedIndex(1)
	h.Update(cmd())
	require.Equal(t, handoffMoveChoice, h.handoffChoices[len(h.handoffChoices)-1])
	require.Len(t, h.handoffChoices, before+1)
	require.Equal(t, 1, h.selectionOverlay.GetSelectedIndex(), "nothing shifts under the cursor")
	require.Contains(t, flatten(h.selectionOverlay.Render()), "Move to a hook sandbox")
}

// The move row opens the confirmation at once, pending until the daemon's
// check answers; refusals close it with the list.
func TestMoveConfirmationWaitsForTheCheck(t *testing.T) {
	inst := hookRowForMove(t, "local")
	h := moveTestHome(t, inst)
	h.handleHandoff()
	_, cmd := h.handleStateSelectHandoffAgent(tea.KeyMsg{Type: tea.KeyEnter})
	require.Equal(t, stateConfirm, h.state)
	require.NotEmpty(t, h.confirmationOverlay.Pending(), "nothing to confirm until the check answers")
	require.NotNil(t, cmd)

	h.handleMoveChecked(moveCheckedMsg{dialog: h.confirmationOverlay, target: captureSessionActionTarget(inst, h.repoID),
		backend: "local", resp: daemon.CheckSessionMoveResponse{Refusals: []string{"its agent is working; move it once it is idle"}}})
	require.Nil(t, h.confirmationOverlay, "a refused move offers no confirm")
}

// A move back with ignored files asks a second, deliberate question: it lists
// them, says they go with the sandbox, and enter does not confirm (cancel has
// the focus). Its 'd' sends the list the user saw.
func TestMoveBackDiscardConfirmation(t *testing.T) {
	inst := hookRowForMove(t, "local")
	h := moveTestHome(t, inst)
	h.handleHandoff()
	h.handleStateSelectHandoffAgent(tea.KeyMsg{Type: tea.KeyEnter})
	target := captureSessionActionTarget(inst, h.repoID)
	h.handleMoveChecked(moveCheckedMsg{dialog: h.confirmationOverlay, target: target, backend: "local",
		resp: daemon.CheckSessionMoveResponse{Refusals: []string{}, Ignored: []string{".env", "node_modules/"}}})

	rendered := flatten(h.confirmationOverlay.Render())
	require.Contains(t, rendered, ".env, node_modules/")
	require.Contains(t, rendered, "deleted with the sandbox")
	require.False(t, h.confirmationOverlay.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}), "enter does not confirm")
	require.True(t, h.confirmationOverlay.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("d")}))
	msg, ok := h.pendingConfirmMsg.(startMoveMsg)
	require.True(t, ok)
	require.Equal(t, "local", msg.request.Backend)
	require.True(t, msg.request.DiscardIgnored)
	require.Equal(t, []string{".env", "node_modules/"}, msg.request.DiscardIgnoredPaths)
}

// With nothing ignored the plain confirmation sends no discard list.
func TestMoveConfirmationWithoutIgnoredFiles(t *testing.T) {
	inst := hookRowForMove(t, "local")
	h := moveTestHome(t, inst)
	h.handleHandoff()
	h.handleStateSelectHandoffAgent(tea.KeyMsg{Type: tea.KeyEnter})
	h.handleMoveChecked(moveCheckedMsg{dialog: h.confirmationOverlay, target: captureSessionActionTarget(inst, h.repoID),
		backend: "local", resp: daemon.CheckSessionMoveResponse{Refusals: []string{}, Ignored: []string{}}})
	require.True(t, h.confirmationOverlay.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}))
	msg := h.pendingConfirmMsg.(startMoveMsg)
	require.False(t, msg.request.DiscardIgnored)
	require.Nil(t, msg.request.DiscardIgnoredPaths)
}
