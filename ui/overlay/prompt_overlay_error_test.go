package overlay

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/sachiniyer/agent-factory/ui"
)

// #8570: Enter on the new-proposal field's empty value swapped one muted line
// for another ("Name the proposal."), which read as nothing happening. A
// refused submit renders in the error colour, as the web modal's error line
// does; an ordinary status stays muted.
func TestPromptOverlaySetErrorRendersAsARefusal(t *testing.T) {
	forceProfile(t, termenv.TrueColor)
	theme := ui.CurrentTheme()
	errLine := lipgloss.NewStyle().Foreground(theme.Dead).Bold(true).Render("Name the proposal.")
	mutedLine := lipgloss.NewStyle().Foreground(theme.InkMuted).Render("Name the proposal.")

	p := NewPromptOverlay("New proposal · alpha", "")
	p.SetCompact()
	p.SetMaxSize(80, 24)
	p.SetStatus("Name the proposal.")
	if out := p.Render(); !strings.Contains(out, mutedLine) {
		t.Fatalf("control: SetStatus renders muted:\n%q", out)
	}

	p.SetError("Name the proposal.")
	out := p.Render()
	if !strings.Contains(out, errLine) || strings.Contains(out, mutedLine) {
		t.Fatalf("SetError must render the refusal in the error style:\n%q", out)
	}

	p.SetStatus("Creates the proposal.")
	if out := p.Render(); strings.Contains(out, lipgloss.NewStyle().Foreground(theme.Dead).Bold(true).Render("Creates the proposal.")) {
		t.Fatalf("a later SetStatus must drop the error style:\n%q", out)
	}
}
