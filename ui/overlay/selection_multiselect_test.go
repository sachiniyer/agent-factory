package overlay

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/layout/zones"
)

func newMultiSelect() *SelectionOverlay {
	s := NewSelectionOverlay("Filter sessions", []string{"Needs attention · 2", "Idle · 1", "Archived · 4"})
	s.SetChecks([]bool{true, true, false})
	s.SetMaxSize(80, 30)
	return s
}

// TestSelectionOverlayMultiSelectTogglesWithSpace pins the checkbox mode the
// rail filter rides (#8449 TP-2): space flips the cursor's row and keeps the
// overlay open, enter submits the whole set, and the boxes render as the
// [x]/[ ] the config pane's host list already uses.
func TestSelectionOverlayMultiSelectTogglesWithSpace(t *testing.T) {
	s := newMultiSelect()
	require.True(t, s.IsMultiSelect())

	out := renderedText(s.Render())
	assert.Contains(t, out, "[x] Needs attention · 2")
	assert.Contains(t, out, "[ ] Archived · 4")
	assert.Contains(t, out, "space toggle · enter apply · esc cancel")

	assert.False(t, s.HandleKeyPress(tea.KeyMsg{Type: tea.KeySpace}), "space must not close the overlay")
	assert.Equal(t, []bool{false, true, false}, s.Checks())

	s.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})
	s.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})
	s.HandleKeyPress(tea.KeyMsg{Type: tea.KeySpace})
	assert.Equal(t, []bool{false, true, true}, s.Checks())

	require.True(t, s.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}))
	assert.True(t, s.IsSubmitted())
}

// TestSelectionOverlayChecksIsACopy pins that a caller cannot reach into the
// overlay's state through the slice it reads back.
func TestSelectionOverlayChecksIsACopy(t *testing.T) {
	s := newMultiSelect()
	got := s.Checks()
	got[0] = false
	assert.True(t, s.Checks()[0])
}

// TestSelectionOverlaySingleChoiceIgnoresSpace pins that the ordinary picker
// is unchanged: no boxes, no toggle, Checks nil.
func TestSelectionOverlaySingleChoiceIgnoresSpace(t *testing.T) {
	s := NewSelectionOverlay("Select program", []string{"claude", "codex"})
	s.SetMaxSize(80, 30)
	assert.False(t, s.IsMultiSelect())
	assert.False(t, s.HandleKeyPress(tea.KeyMsg{Type: tea.KeySpace}))
	assert.Nil(t, s.Checks())
	assert.NotContains(t, renderedText(s.Render()), "[ ]")
	s.Toggle(0)
	assert.Nil(t, s.Checks(), "Toggle is a no-op on a single-choice picker")
}

// TestSelectionOverlayMultiSelectZonesFollowTheBoxes pins the click targets:
// each row still registers its zone with its checkbox drawn in front of it,
// checked or not, so a click can toggle any row.
func TestSelectionOverlayMultiSelectZonesFollowTheBoxes(t *testing.T) {
	s := newMultiSelect()
	reg := zones.NewRegistry()
	s.RegisterZones(reg, layout.Point{})
	for i := 0; i < 3; i++ {
		_, ok := reg.Find(zones.OverlaySelectRow(i))
		assert.True(t, ok, "row %d must register a click zone", i)
	}
}
