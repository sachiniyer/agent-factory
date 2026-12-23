package app

import (
	"errors"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/proposal"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
)

func proposalRowInstance(t *testing.T, title string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	return inst
}

// proposalSeams records what the picker sent through each daemon seam.
type proposalSeams struct {
	listed   []daemon.ListProposalsRequest
	started  []daemon.StartProposalRequest
	attached []daemon.AttachProposalRequest
	detached []daemon.DetachProposalRequest
}

func stubProposalSeams(t *testing.T, rows []proposal.Summary) *proposalSeams {
	t.Helper()
	s := &proposalSeams{}
	pl, ps, pa, pd := listProposalsThroughDaemon, startProposalThroughDaemon, attachProposalThroughDaemon, detachProposalThroughDaemon
	listProposalsThroughDaemon = func(req daemon.ListProposalsRequest) (daemon.ListProposalsResponse, error) {
		s.listed = append(s.listed, req)
		return daemon.ListProposalsResponse{Proposals: rows}, nil
	}
	startProposalThroughDaemon = func(req daemon.StartProposalRequest) (daemon.StartProposalResponse, error) {
		s.started = append(s.started, req)
		return daemon.StartProposalResponse{Slug: req.Slug, RulesDelivery: "delivered", Tab: "Proposal"}, nil
	}
	attachProposalThroughDaemon = func(req daemon.AttachProposalRequest) (daemon.AttachProposalResponse, error) {
		s.attached = append(s.attached, req)
		return daemon.AttachProposalResponse{Slug: req.Slug, RulesDelivery: "held", RulesError: "the agent is busy"}, nil
	}
	detachProposalThroughDaemon = func(req daemon.DetachProposalRequest) (daemon.DetachProposalResponse, error) {
		s.detached = append(s.detached, req)
		return daemon.DetachProposalResponse{Slug: "auth", Detached: true}, nil
	}
	t.Cleanup(func() {
		listProposalsThroughDaemon, startProposalThroughDaemon, attachProposalThroughDaemon, detachProposalThroughDaemon = pl, ps, pa, pd
	})
	return s
}

// openProposalPicker drives the proposal key through the list fetch to the
// open picker.
func openProposalPicker(t *testing.T, h *home) {
	t.Helper()
	_, cmd := h.handleProposal()
	require.NotNil(t, cmd)
	loaded, ok := cmd().(proposalsLoadedMsg)
	require.True(t, ok)
	_, _ = h.Update(loaded)
	require.Equal(t, stateSelectProposal, h.state)
	require.NotNil(t, h.selectionOverlay)
}

// runProposalCmd runs the verb a submit returned and feeds its outcome back.
func runProposalCmd(t *testing.T, h *home, cmd tea.Cmd) {
	t.Helper()
	require.NotNil(t, cmd)
	acted, ok := cmd().(proposalActedMsg)
	require.True(t, ok)
	_, _ = h.Update(acted)
}

func TestProposalPickerAttachesBySessionAndBriefsTheAgent(t *testing.T) {
	h := newTestHome(t)
	// An unsized test home squeezes every overlay row to "…".
	resizeHome(h, 160, 48)
	inst := proposalRowInstance(t, "worker")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	seams := stubProposalSeams(t, []proposal.Summary{{Slug: "auth", Docs: []string{"goals"}}})

	openProposalPicker(t, h)
	require.Equal(t, []daemon.ListProposalsRequest{{SessionID: inst.ID}}, seams.listed,
		"the list is addressed by session, as the web's is")
	require.Contains(t, h.selectionOverlay.Render(), "New proposal…")
	require.Contains(t, h.selectionOverlay.Render(), "auth · 1 doc")

	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyDown})
	_, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.Equal(t, stateDefault, h.state)
	require.Nil(t, h.selectionOverlay)
	runProposalCmd(t, h, cmd)
	require.Equal(t, []daemon.AttachProposalRequest{{SessionID: inst.ID, Slug: "auth", DeliverRules: true}}, seams.attached)
	require.Equal(t, "Attached · 'worker' on proposal auth — the working rules are still owed to the agent: the agent is busy",
		statusNoticeText(h), "a briefing short of delivered is named, never implied")
}

// TestProposalNameEmptySubmitIsALoudRefusal is #8570: Enter on the field's
// "auth-rework" example swapped one muted status line for another, which read
// as nothing happening. The example stays an example — the web refuses an
// empty name too — but the refusal renders as an error.
func TestProposalNameEmptySubmitIsALoudRefusal(t *testing.T) {
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })
	h := newTestHome(t)
	resizeHome(h, 160, 48)
	h.store.AddInstance(proposalRowInstance(t, "worker"))
	h.sidebar.SetSelectedInstance(0)
	seams := stubProposalSeams(t, nil)

	openProposalPicker(t, h)
	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.Equal(t, stateNameProposal, h.state)
	_, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEnter})

	require.Nil(t, cmd)
	require.Equal(t, stateNameProposal, h.state, "an empty name keeps the field open")
	require.Empty(t, seams.started, "the example placeholder is never submitted")
	errLine := lipgloss.NewStyle().Foreground(ui.CurrentTheme().Dead).Bold(true).Render("Name the proposal.")
	require.Contains(t, h.promptOverlay.Render(), errLine, "the refusal renders as an error, not a muted hint")
}

func TestProposalPickerStartsANamedProposal(t *testing.T) {
	h := newTestHome(t)
	// An unsized test home squeezes every overlay row to "…".
	resizeHome(h, 160, 48)
	inst := proposalRowInstance(t, "worker")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	seams := stubProposalSeams(t, nil)

	openProposalPicker(t, h)
	_, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.Nil(t, cmd)
	require.Equal(t, stateNameProposal, h.state, "New proposal… asks for a name")
	require.NotNil(t, h.promptOverlay)

	// A name the daemon would refuse keeps the field open and says why.
	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("Bad Name")})
	_, cmd = h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.Nil(t, cmd)
	require.Equal(t, stateNameProposal, h.state)
	require.Contains(t, h.promptOverlay.Render(), "lowercase letters, digits and dashes")
	require.Empty(t, seams.started)

	h.promptOverlay = nil
	h.state = stateDefault
	openProposalPicker(t, h)
	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("cache-v2")})
	_, cmd = h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.Equal(t, stateDefault, h.state)
	runProposalCmd(t, h, cmd)
	require.Equal(t, []daemon.StartProposalRequest{{SessionID: inst.ID, Slug: "cache-v2", DeliverRules: true}}, seams.started)
	require.Equal(t, "Proposal started · 'worker' on proposal cache-v2", statusNoticeText(h))
}

func TestProposalPickerDetachesAnAttachedSession(t *testing.T) {
	h := newTestHome(t)
	// An unsized test home squeezes every overlay row to "…".
	resizeHome(h, 160, 48)
	inst := proposalRowInstance(t, "worker")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	seams := stubProposalSeams(t, []proposal.Summary{{Slug: "auth", AttachedSessions: []string{"worker"}}})

	openProposalPicker(t, h)
	require.Contains(t, h.selectionOverlay.Render(), "Detach from “auth”")

	// The attached proposal's own row changes nothing.
	for range 2 {
		_, _ = h.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	_, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.NotNil(t, cmd)
	require.Empty(t, seams.attached)
	require.Equal(t, stateDefault, h.state)

	openProposalPicker(t, h)
	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyDown})
	_, cmd = h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	runProposalCmd(t, h, cmd)
	require.Equal(t, []daemon.DetachProposalRequest{{SessionID: inst.ID}}, seams.detached)
	require.Equal(t, "Detached 'worker' from proposal auth", statusNoticeText(h))
}

func TestProposalPickerEscSendsNothing(t *testing.T) {
	h := newTestHome(t)
	// An unsized test home squeezes every overlay row to "…".
	resizeHome(h, 160, 48)
	h.store.AddInstance(proposalRowInstance(t, "worker"))
	h.sidebar.SetSelectedInstance(0)
	seams := stubProposalSeams(t, []proposal.Summary{{Slug: "auth"}})

	openProposalPicker(t, h)
	_, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEsc})
	require.Nil(t, cmd)
	require.Equal(t, stateDefault, h.state)
	require.Empty(t, seams.attached)
	require.Empty(t, seams.started)
	require.Empty(t, seams.detached)
}

func TestProposalRefusalIsReported(t *testing.T) {
	h := newTestHome(t)
	// An unsized test home squeezes every overlay row to "…".
	resizeHome(h, 160, 48)
	h.store.AddInstance(proposalRowInstance(t, "worker"))
	h.sidebar.SetSelectedInstance(0)
	stubProposalSeams(t, []proposal.Summary{{Slug: "auth"}})
	attachProposalThroughDaemon = func(daemon.AttachProposalRequest) (daemon.AttachProposalResponse, error) {
		return daemon.AttachProposalResponse{}, errors.New("session \"worker\" runs off-box")
	}

	openProposalPicker(t, h)
	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyDown})
	_, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	runProposalCmd(t, h, cmd)
	require.Contains(t, statusNoticeText(h), "failed attaching to proposal auth for 'worker': session \"worker\" runs off-box")
}

func TestProposalLoadDroppedAfterTheCursorMoved(t *testing.T) {
	h := newTestHome(t)
	// An unsized test home squeezes every overlay row to "…".
	resizeHome(h, 160, 48)
	h.store.AddInstance(proposalRowInstance(t, "worker"))
	h.sidebar.SetSelectedInstance(0)
	stubProposalSeams(t, nil)

	_, cmd := h.handleProposal()
	loaded := cmd().(proposalsLoadedMsg)
	h.state = stateHelp
	_, _ = h.Update(loaded)
	require.Equal(t, stateHelp, h.state, "a load that lands under another overlay opens nothing")
	require.Nil(t, h.selectionOverlay)
}
