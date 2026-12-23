package overlay

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/muesli/termenv"
)

func press(p *PromptOverlay, keys ...tea.KeyMsg) {
	for _, k := range keys {
		p.HandleKeyPress(k)
	}
}

// #8645: the rename prompt seeds the current name. Without a selection,
// typing a new name appended to it — "docs" + "specs" became "docsspecs".
func TestPromptOverlaySelectAllReplacesTheSeedOnTyping(t *testing.T) {
	p := NewPromptOverlay("Rename tab", "docs")
	typeInto(p.HandleKeyPress, "specs")
	if got := p.Value(); got != "docsspecs" {
		t.Fatalf("control: an unselected seed resumes typing at its end; got %q", got)
	}

	p = NewPromptOverlay("Rename tab", "docs")
	p.SelectAll()
	typeInto(p.HandleKeyPress, "specs")
	if got := p.Value(); got != "specs" {
		t.Fatalf("typing over a selected seed must replace it; got %q", got)
	}
}

func TestPromptOverlaySelectAllDeleteClearsAndArrowsEdit(t *testing.T) {
	p := NewPromptOverlay("Rename tab", "docs")
	p.SelectAll()
	press(p, tea.KeyMsg{Type: tea.KeyBackspace})
	if got := p.Value(); got != "" {
		t.Fatalf("backspace on a selected seed must clear it; got %q", got)
	}

	p = NewPromptOverlay("Rename tab", "docs")
	p.SelectAll()
	press(p, tea.KeyMsg{Type: tea.KeyLeft}, runes("x"))
	if got := p.Value(); got != "docxs" {
		t.Fatalf("an arrow drops the selection and keeps the seed editable; got %q", got)
	}
}

func TestPromptOverlaySelectedSeedRendersReversed(t *testing.T) {
	forceProfile(t, termenv.TrueColor)
	p := NewPromptOverlay("Rename tab", "docs")
	p.SetCompact()
	p.SelectAll()
	p.SetMaxSize(80, 24)
	if out := p.Render(); !strings.Contains(out, "\x1b[7mdocs") {
		t.Fatalf("a selected seed must render as a selection:\n%q", out)
	}
	press(p, tea.KeyMsg{Type: tea.KeyRight})
	if out := p.Render(); strings.Contains(out, "\x1b[7mdocs") {
		t.Fatalf("the selection must clear once a key drops it:\n%q", out)
	}
}
