package app

import (
	"fmt"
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

// openMoveWithCheck opens the move row's confirmation on a hook row and answers
// its check with resp, through the check's own seam.
func openMoveWithCheck(t *testing.T, resp daemon.CheckSessionMoveResponse) *home {
	t.Helper()
	prev := checkSessionMoveThroughDaemon
	t.Cleanup(func() { checkSessionMoveThroughDaemon = prev })
	checkSessionMoveThroughDaemon = func(req daemon.HandoffSessionRequest) (daemon.CheckSessionMoveResponse, error) {
		require.Equal(t, "local", req.Backend)
		require.False(t, req.DiscardIgnored, "the check never discards")
		return resp, nil
	}
	h := moveTestHome(t, hookRowForMove(t, "local"))
	h.handleHandoff()
	_, cmd := h.handleStateSelectHandoffAgent(tea.KeyMsg{Type: tea.KeyEnter})
	require.Equal(t, stateConfirm, h.state)
	require.NotEmpty(t, h.confirmationOverlay.Pending(), "nothing to confirm until the check answers")
	require.NotNil(t, cmd)
	dialog := h.confirmationOverlay
	h.Update(cmd())
	if h.confirmationOverlay != nil {
		require.Same(t, dialog, h.confirmationOverlay, "the answer fills in the same dialog")
	}
	return h
}

// renderWhole renders the dialog large enough that nothing scrolls away.
func renderWhole(h *home) string {
	h.confirmationOverlay.SetWidth(400)
	h.confirmationOverlay.SetMaxSize(400, 400)
	return flatten(h.confirmationOverlay.Render())
}

// Refusals stay in the dialog, whole, with nothing to confirm: a refusal's
// remedy comes last, and a status line would cut it off and clear it.
func TestMoveConfirmationRefused(t *testing.T) {
	long := "the sandbox's ref(s) refs/tags/wip point at a tree or a blob, not a commit, so af cannot tell whether a remote outside the sandbox has it, and this repository has no such ref at the same object; turn it into a commit and push it, or delete the ref in the sandbox"
	h := openMoveWithCheck(t, daemon.CheckSessionMoveResponse{Refusals: []string{"its agent is working; move it once it is idle", long + "\x1b[2J"}})
	require.NotNil(t, h.confirmationOverlay, "the refusals are shown in the dialog")
	require.Equal(t, moveRefusedNote, h.confirmationOverlay.Pending(), "and nothing can be confirmed")
	rendered := renderWhole(h)
	require.Contains(t, rendered, `"worker" cannot move back to local`)
	require.Contains(t, rendered, "- its agent is working; move it once it is idle")
	require.Contains(t, rendered, "or delete the ref in the sandbox", "a long refusal keeps its remedy")
	require.NotContains(t, rendered, "\x1b[2J", "a control sequence does not reach the terminal")
	require.False(t, h.confirmationOverlay.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}), "enter confirms nothing")
	require.False(t, h.confirmationOverlay.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")}))
	require.Nil(t, h.pendingConfirmMsg)
	require.True(t, h.confirmationOverlay.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEsc}), "esc closes it")
	require.Nil(t, h.pendingConfirmMsg, "and moves nothing")
}

// A move back with ignored files asks the deliberate question: it lists them
// and says they go with the sandbox; enter cancels and 'd' sends the list the
// user saw.
func TestMoveBackDiscardConfirmation(t *testing.T) {
	ignored := []string{".env", "node_modules/"}
	h := openMoveWithCheck(t, daemon.CheckSessionMoveResponse{Refusals: []string{}, Ignored: ignored})
	require.Empty(t, h.confirmationOverlay.Pending())
	rendered := flatten(h.confirmationOverlay.Render())
	require.Contains(t, rendered, "deleting its ignored files with the sandbox?", "the title asks the real question")
	require.Contains(t, rendered, ".env, node_modules/")
	require.Contains(t, rendered, "deleted with the sandbox")
	require.NotContains(t, rendered, "--dry-run", "the whole list is shown")
	require.True(t, h.confirmationOverlay.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("d")}))
	msg, ok := h.pendingConfirmMsg.(startMoveMsg)
	require.True(t, ok)
	require.Equal(t, "local", msg.request.Backend)
	require.True(t, msg.request.DiscardIgnored)
	require.Equal(t, ignored, msg.request.DiscardIgnoredPaths)

	h = openMoveWithCheck(t, daemon.CheckSessionMoveResponse{Refusals: []string{}, Ignored: ignored})
	require.True(t, h.confirmationOverlay.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}), "enter cancels")
	require.Nil(t, h.pendingConfirmMsg, "and moves nothing")
}

// Past what the dialog can list, it asks for no consent: it says how many
// there are and names the commands that list them all and that move anyway.
// At the cap, the whole list is shown and confirmed as before.
func TestMoveBackDiscardPastTheCapIsLeftToTheCommand(t *testing.T) {
	names := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("f%d.log", i)
		}
		return out
	}
	h := openMoveWithCheck(t, daemon.CheckSessionMoveResponse{Refusals: []string{}, Ignored: names(session.MoveBackIgnoredCap + 2)})
	require.Equal(t, moveTooManyNote, h.confirmationOverlay.Pending(), "nothing to confirm")
	rendered := renderWhole(h)
	require.Contains(t, rendered, `"worker" has 52 ignored files or folders in the sandbox`)
	require.Contains(t, rendered, "af sessions handoff 'worker' --backend local --dry-run")
	require.Contains(t, rendered, "af sessions handoff 'worker' --backend local --discard-ignored")
	require.NotContains(t, rendered, "f0.log", "no partial list to consent to")
	for _, k := range []string{"d", "y"} {
		require.False(t, h.confirmationOverlay.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}), k)
	}
	require.False(t, h.confirmationOverlay.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}))
	require.Nil(t, h.pendingConfirmMsg, "nothing is sent")

	h = openMoveWithCheck(t, daemon.CheckSessionMoveResponse{Refusals: []string{}, Ignored: names(session.MoveBackIgnoredCap)})
	require.Empty(t, h.confirmationOverlay.Pending())
	require.True(t, h.confirmationOverlay.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("d")}))
	require.Len(t, h.pendingConfirmMsg.(startMoveMsg).request.DiscardIgnoredPaths, session.MoveBackIgnoredCap)
}

// With nothing ignored the plain confirmation sends no discard list.
func TestMoveConfirmationWithoutIgnoredFiles(t *testing.T) {
	h := openMoveWithCheck(t, daemon.CheckSessionMoveResponse{Refusals: []string{}, Ignored: []string{}})
	require.Contains(t, renderWhole(h), "Files outside the repository in the sandbox (its home directory, /tmp) do not move and are deleted with it.")
	require.True(t, h.confirmationOverlay.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}))
	msg := h.pendingConfirmMsg.(startMoveMsg)
	require.False(t, msg.request.DiscardIgnored)
	require.Empty(t, msg.request.DiscardIgnoredPaths)
}
