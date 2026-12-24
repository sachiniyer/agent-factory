package overlay

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sachiniyer/agent-factory/ui/layout"

	"github.com/sachiniyer/agent-factory/ui"
)

// SelectionOverlay represents a selection list overlay for choosing from items
type SelectionOverlay struct {
	items       []string
	selectedIdx int
	title       string
	submitted   bool
	canceled    bool
	width       int
	maxWidth    int
	maxHeight   int
	// checks makes the overlay a multi-select (#8449 TP-2): one flag per item,
	// space toggles the cursor's row and enter applies the set. nil is the
	// ordinary single-choice picker, where enter submits the cursor's row.
	checks []bool
}

// NewSelectionOverlay creates a new selection overlay with the given title and items
func NewSelectionOverlay(title string, items []string) *SelectionOverlay {
	return &SelectionOverlay{
		items:       items,
		selectedIdx: 0,
		title:       title,
		width:       50,
	}
}

// Append adds an item at the end, leaving the cursor where it is.
func (s *SelectionOverlay) Append(item string) {
	s.items = append(s.items, item)
	if s.checks != nil {
		s.checks = append(s.checks, false)
	}
}

// Len reports how many items the overlay lists.
func (s *SelectionOverlay) Len() int { return len(s.items) }

// HandleKeyPress processes a key press and updates the state.
// Returns true if the overlay should close.
func (s *SelectionOverlay) HandleKeyPress(msg tea.KeyMsg) bool {
	switch msg.String() {
	case "up", "k":
		if s.selectedIdx > 0 {
			s.selectedIdx--
		}
	case "down", "j":
		if s.selectedIdx < len(s.items)-1 {
			s.selectedIdx++
		}
	case " ", "space":
		s.Toggle(s.selectedIdx)
	case "enter":
		s.submitted = true
		return true
	case "esc", "ctrl+c":
		s.canceled = true
		return true
	}
	return false
}

// SetChecks turns the overlay into a multi-select with one checkbox per item,
// initialised from checked (missing entries start unchecked). The caller reads
// the result back with Checks after a submit.
func (s *SelectionOverlay) SetChecks(checked []bool) {
	s.checks = make([]bool, len(s.items))
	copy(s.checks, checked)
}

// IsMultiSelect reports whether SetChecks made this a checkbox list.
func (s *SelectionOverlay) IsMultiSelect() bool { return s.checks != nil }

// Checks returns a copy of the checkbox states, nil for a single-choice picker.
func (s *SelectionOverlay) Checks() []bool {
	if s.checks == nil {
		return nil
	}
	return append([]bool(nil), s.checks...)
}

// Toggle flips item idx's checkbox and moves the cursor onto it — the space
// key's action, and a click's on a multi-select row. A no-op on a
// single-choice picker or an out-of-range index.
func (s *SelectionOverlay) Toggle(idx int) {
	if s.checks == nil || idx < 0 || idx >= len(s.checks) {
		return
	}
	s.selectedIdx = idx
	s.checks[idx] = !s.checks[idx]
}

// itemText is row i as drawn, minus the cursor marker: the item, behind its
// checkbox on a multi-select. The renderer and the click zones share it so a
// checked row still matches its own zone.
func (s *SelectionOverlay) itemText(i int) string {
	if s.checks == nil {
		return s.items[i]
	}
	if s.checks[i] {
		return "[x] " + s.items[i]
	}
	return "[ ] " + s.items[i]
}

// GetSelectedIndex returns the index of the selected item
func (s *SelectionOverlay) GetSelectedIndex() int {
	return s.selectedIdx
}

// IsSubmitted returns true if the user confirmed a selection
func (s *SelectionOverlay) IsSubmitted() bool {
	return s.submitted
}

// SetSelectedIndex sets the initially selected item index
func (s *SelectionOverlay) SetSelectedIndex(idx int) {
	if idx >= 0 && idx < len(s.items) {
		s.selectedIdx = idx
	}
}

// SetWidth sets the width of the selection overlay
func (s *SelectionOverlay) SetWidth(width int) {
	s.width = width
}

// SetMaxSize sets the maximum outer size the rendered selection overlay may occupy.
func (s *SelectionOverlay) SetMaxSize(width, height int) {
	s.maxWidth = width
	s.maxHeight = height
}

func selectionOverlayStyle() lipgloss.Style {
	return ui.DialogStyle()
}

func (s *SelectionOverlay) windowForTextHeight(textHeight int) (start, end int, showAbove, showBelow, compact bool) {
	compact = textHeight > 0 && textHeight <= 8
	availableItems := len(s.items)
	if textHeight > 0 {
		base := 4
		if compact {
			base = 2
		}
		availableItems = textHeight - base
		if availableItems < 1 {
			availableItems = 1
		}
	}
	start, end, showAbove, showBelow = budgetedSelectionWindow(s.selectedIdx, len(s.items), availableItems, 0)
	return start, end, showAbove, showBelow, compact
}

// Render renders the selection overlay
func (s *SelectionOverlay) Render() string {
	t := ui.CurrentTheme()
	titleStyle := ui.DialogTitleStyle()
	selectedStyle := lipgloss.NewStyle().Bold(true).Background(t.SurfaceRaised).Foreground(t.Ink)
	normalStyle := lipgloss.NewStyle().Foreground(t.Ink)
	overflowStyle := lipgloss.NewStyle().Foreground(t.InkMuted)

	style := selectionOverlayStyle()
	fit := fitOverlayContent(s.width, 0, s.maxWidth, s.maxHeight, style)
	if fit.W <= 0 {
		fit.W = s.width
	}
	if fit.W <= 0 {
		fit.W = 1
	}
	textRect := overlayTextRect(fit, style)
	start, end, showAbove, showBelow, compact := s.windowForTextHeight(textRect.H)

	lines := []string{truncateOverlayLine(titleStyle.Render(s.title), textRect.W)}
	if !compact {
		lines = append(lines, "")
	}

	if showAbove {
		lines = append(lines, truncateOverlayLine(overflowStyle.Render("  … more above"), textRect.W))
	}
	for i := start; i < end; i++ {
		item := s.itemText(i)
		if i == s.selectedIdx {
			lines = append(lines, truncateOverlayLine(ui.SelectionMarker("▸ ")+selectedStyle.Render(item), textRect.W))
		} else {
			lines = append(lines, truncateOverlayLine(normalStyle.Render("  "+item), textRect.W))
		}
	}
	if showBelow {
		lines = append(lines, truncateOverlayLine(overflowStyle.Render("  … more below"), textRect.W))
	}

	if !compact {
		lines = append(lines, "")
	}
	// Keep the escape hatch at the right edge by choosing a whole hint that fits,
	// never by truncating a longer one. At narrow widths navigation detail drops
	// first, then navigation itself; `esc cancel` is the load-bearing last item.
	hint := "esc cancel"
	candidates := []string{
		"↑/↓ select · enter confirm · esc cancel",
		"↑/↓ nav · enter · esc cancel",
		"enter · esc cancel",
	}
	if s.checks != nil {
		candidates = []string{
			"↑/↓ select · space toggle · enter apply · esc cancel",
			"space toggle · enter apply · esc cancel",
			"space · enter · esc cancel",
		}
	}
	if compact {
		candidates = candidates[1:]
	}
	for _, candidate := range candidates {
		if layout.Cells(candidate) <= textRect.W {
			hint = candidate
			break
		}
	}
	lines = append(lines, truncateOverlayLine(ui.ActionHint(hint), textRect.W))

	style = style.Width(fit.W)
	if fit.H > 0 && len(lines) >= textRect.H {
		style = style.Height(fit.H)
	}
	return ui.RenderDialog(style, strings.Join(lines, "\n"))
}
