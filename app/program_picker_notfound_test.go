package app

import (
	"slices"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// stubProgramNotFound makes every agent but the installed ones not found, and
// forces the create local or not.
func stubProgramNotFound(t *testing.T, local bool, installed ...string) {
	t.Helper()
	prevFound, prevRequired := programNotFound, localPrereqsRequired
	programNotFound = func(_ *config.Config, agent, _ string) bool { return !slices.Contains(installed, agent) }
	localPrereqsRequired = func(session.InstanceOptions, string) (bool, error) { return local, nil }
	t.Cleanup(func() { programNotFound, localPrereqsRequired = prevFound, prevRequired })
}

// TestProgramPickerMarksAgentsNotFound pins #6427: with only codex installed the
// picker says which agents are missing, and every row stays selectable.
func TestProgramPickerMarksAgentsNotFound(t *testing.T) {
	stubProgramNotFound(t, true, tmux.ProgramCodex)
	h := activeProjectHome(t)
	resizeHome(h, 100, 30)
	_, _ = h.startNewInstance()
	require.Equal(t, stateNew, h.state)

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyTab})
	require.Equal(t, stateSelectProgram, h.state)
	view := h.selectionOverlay.Render()
	assert.Contains(t, view, "claude (not on PATH)")
	assert.Contains(t, view, "devin (not on PATH)")
	assert.NotContains(t, view, "codex (not on PATH)")

	// The row values are still the bare names: picking a marked agent picks it.
	h.selectionOverlay.SetSelectedIndex(slices.Index(h.programPickerChoices, tmux.ProgramClaude))
	_, _ = h.handleStateSelectProgram(tea.KeyMsg{Type: tea.KeyEnter})
	assert.Equal(t, tmux.ProgramClaude, h.pendingProgram)
}

// TestProgramPickerDoesNotMarkOffBoxCreates: a create whose agent runs on another
// host is not judged by this host's PATH.
func TestProgramPickerDoesNotMarkOffBoxCreates(t *testing.T) {
	stubProgramNotFound(t, false)
	h := activeProjectHome(t)
	resizeHome(h, 100, 30)
	_, _ = h.startNewInstance()

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyTab})
	require.Equal(t, stateSelectProgram, h.state)
	assert.NotContains(t, h.selectionOverlay.Render(), "not on PATH")
}
