package app

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
)

// moveRowInstances adds sessions in one project: lead, worker (drawn under
// lead) and solo.
func moveRowInstances(t *testing.T, h *home) (lead, worker, solo *session.Instance) {
	t.Helper()
	dir := t.TempDir()
	mk := func(title string) *session.Instance {
		inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: dir, Program: "test"})
		require.NoError(t, err)
		inst.SetBackend(session.NewFakeBackend())
		inst.SetStartedForTest(true)
		inst.SetStatusForTest(session.Running)
		h.store.AddInstance(inst)
		return inst
	}
	lead, worker, solo = mk("lead"), mk("worker"), mk("solo")
	worker.ReconcileShownUnder(lead.ID)
	return lead, worker, solo
}

func stubReparent(t *testing.T, resp daemon.ReparentSessionResponse, err error) *[]daemon.ReparentSessionRequest {
	t.Helper()
	var sent []daemon.ReparentSessionRequest
	prev := reparentThroughDaemon
	reparentThroughDaemon = func(req daemon.ReparentSessionRequest) (daemon.ReparentSessionResponse, error) {
		sent = append(sent, req)
		return resp, err
	}
	t.Cleanup(func() { reparentThroughDaemon = prev })
	return &sent
}

func selectByTitle(t *testing.T, h *home, title string) {
	t.Helper()
	for i, inst := range h.store.GetInstances() {
		if inst.Title == title {
			h.sidebar.SetSelectedInstance(i)
			return
		}
	}
	t.Fatalf("no session %q", title)
}

// "Move under…" offers the top layer and the project's other sessions, sends
// the stable id of the session picked, and the row takes its new place.
func TestMoveUnderSendsTheParentIDAndPlacesTheRow(t *testing.T) {
	h := newTestHome(t)
	resizeHome(h, 160, 48)
	lead, worker, solo := moveRowInstances(t, h)
	sent := stubReparent(t, daemon.ReparentSessionResponse{Instance: session.InstanceData{ID: worker.ID, ShownUnder: solo.ID}}, nil)
	selectByTitle(t, h, "worker")

	_, _ = h.handleMoveUnder()
	require.Equal(t, stateMoveUnder, h.state)
	view := h.selectionOverlay.Render()
	require.Contains(t, view, "Move worker under…")
	require.Contains(t, view, "Top layer")
	require.Contains(t, view, "lead")
	require.Contains(t, view, "solo")
	require.Equal(t, []*session.Instance{lead, solo}, h.moveUnderChoices, "itself is not a choice")

	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyDown})
	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyDown})
	_, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.Equal(t, stateDefault, h.state)
	require.NotNil(t, cmd)
	moved, ok := cmd().(movedUnderMsg)
	require.True(t, ok)
	_, _ = h.Update(moved)

	require.Equal(t, []daemon.ReparentSessionRequest{{ID: worker.ID, Title: "worker", ParentID: solo.ID}}, *sent)
	require.Equal(t, solo.ID, worker.ShownUnder(), "the row moves ahead of the confirming event")
	require.Equal(t, "Moved 'worker' under 'solo'", statusNoticeText(h))
}

// "Top layer" sends top; a refusal shows the daemon's text as it is.
func TestMoveUnderTopLayerAndRefusalText(t *testing.T) {
	h := newTestHome(t)
	resizeHome(h, 160, 48)
	_, worker, _ := moveRowInstances(t, h)
	const refusal = "reparent target names no session in this project: \"lead\" — no session answers to it here."
	sent := stubReparent(t, daemon.ReparentSessionResponse{}, errors.New(refusal))
	selectByTitle(t, h, "worker")

	_, _ = h.handleMoveUnder()
	_, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	moved, ok := cmd().(movedUnderMsg)
	require.True(t, ok)
	_, _ = h.Update(moved)

	require.Equal(t, []daemon.ReparentSessionRequest{{ID: worker.ID, Title: "worker", Top: true}}, *sent)
	require.Equal(t, refusal, statusNoticeText(h), "the daemon's refusal is shown as it is")
	require.NotEmpty(t, worker.ShownUnder(), "a refused move leaves the row where it was")
}

// Esc closes the picker and moves nothing.
func TestMoveUnderEscMovesNothing(t *testing.T) {
	h := newTestHome(t)
	resizeHome(h, 160, 48)
	moveRowInstances(t, h)
	sent := stubReparent(t, daemon.ReparentSessionResponse{}, nil)
	selectByTitle(t, h, "worker")

	_, _ = h.handleMoveUnder()
	_, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEsc})
	require.Equal(t, stateDefault, h.state)
	require.Nil(t, cmd)
	require.Empty(t, *sent)
}

// z with the session list focused folds and unfolds the selected session's
// tree row; the sessions below a folded row are not drawn (#8899).
func TestFoldKeyOnTheSessionList(t *testing.T) {
	h := newTestHome(t)
	resizeHome(h, 160, 48)
	moveRowInstances(t, h)
	selectByTitle(t, h, "lead")
	h.focusRegion(layout.RegionTree)
	require.NotContains(t, h.sidebar.String(), "worker", "folded by default")

	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("z")})
	require.Contains(t, h.sidebar.String(), "worker", "z unfolds")
	require.Equal(t, "lead", h.sidebar.GetSelectedInstance().Title, "the selection stays on the toggled row")

	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("z")})
	require.NotContains(t, h.sidebar.String(), "worker", "z folds again")
}

// committedNoRow is a committed outcome whose reply carried no row.
type committedNoRow struct{}

func (committedNoRow) Error() string           { return "moved, but the reply was lost" }
func (committedNoRow) MutationCommitted() bool { return true }

// A committed move whose reply lost the row leaves the row where it is for
// the confirming event, rather than drawing it at the top (#8909 review nit).
func TestMoveUnderCommittedWithoutRowKeepsThePlace(t *testing.T) {
	h := newTestHome(t)
	resizeHome(h, 160, 48)
	lead, worker, _ := moveRowInstances(t, h)
	stubReparent(t, daemon.ReparentSessionResponse{}, committedNoRow{})
	selectByTitle(t, h, "worker")

	_, _ = h.handleMoveUnder()
	_, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	moved, ok := cmd().(movedUnderMsg)
	require.True(t, ok)
	_, _ = h.Update(moved)
	require.Equal(t, lead.ID, worker.ShownUnder(), "no row in the reply, no local move")
}

// The drawn frame changes in the same Update as a fold or a move — no later
// event, tick or snapshot is needed (#8909: Codex found the web's version
// redrawing only on the next event). h.View() is what Bubble Tea draws after
// each Update; nothing else is fed in between.
func TestFoldAndMoveRedrawInTheSameUpdate(t *testing.T) {
	h := newTestHome(t)
	resizeHome(h, 160, 48)
	_, worker, solo := moveRowInstances(t, h)
	selectByTitle(t, h, "lead")
	h.focusRegion(layout.RegionTree)

	require.NotContains(t, xansi.Strip(h.View()), "worker", "folded under lead before z")
	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("z")})
	require.Contains(t, xansi.Strip(h.View()), "worker", "the frame after z shows the unfolded child")
	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("z")})
	require.NotContains(t, xansi.Strip(h.View()), "worker", "the frame after the second z hides it again")

	// A move: worker, selected, is drawn under lead and so above solo. The
	// frame drawn right after the move's reply has it under solo.
	selectByTitle(t, h, "worker")
	before := xansi.Strip(h.View())
	require.Less(t, strings.Index(before, "worker"), strings.Index(before, "solo"))
	_, _ = h.Update(movedUnderMsg{target: captureSessionActionTarget(worker, h.repoID), under: "solo",
		row: session.InstanceData{ID: worker.ID, ShownUnder: solo.ID}})
	after := xansi.Strip(h.View())
	require.Greater(t, strings.Index(after, "worker"), strings.Index(after, "solo"), "the frame after the reply draws worker under solo:\n%s", after)
}
