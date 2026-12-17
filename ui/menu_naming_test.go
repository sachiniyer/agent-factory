package ui

import (
	"strings"
	"testing"
)

// TestMenuNamingInPlaceSwapsItsHint pins the checkout toggle's hint (#8449):
// off by default, "✓" once on, and the swap never leaks into the shared options
// slice the next naming form starts from.
func TestMenuNamingInPlaceSwapsItsHint(t *testing.T) {
	m := NewMenu()
	m.SetState(StateNewInstance)
	m.SetSize(200, 1)
	out := m.String()
	if !strings.Contains(out, "project checkout") || strings.Contains(out, "project checkout ✓") {
		t.Fatalf("the form must advertise the toggle, off by default:\n%s", out)
	}

	m.SetNamingInPlace(true)
	if out := m.String(); !strings.Contains(out, "ctrl+t project checkout ✓") {
		t.Fatalf("footer must confirm the session will run in the project checkout:\n%s", out)
	}
	// Every optional field marked at once: no swap may drop another.
	m.SetNamingHasPrompt(true)
	m.SetNamingBackend(true)
	m.SetNamingAccount(true)
	out = m.String()
	for _, want := range []string{"project checkout ✓", "account ✓", "backend ✓", "initial prompt ✓"} {
		if !strings.Contains(out, want) {
			t.Fatalf("every field hint must survive together, missing %q:\n%s", want, out)
		}
	}

	fresh := NewMenu()
	fresh.SetState(StateNewInstance)
	fresh.SetSize(200, 1)
	if out := fresh.String(); strings.Contains(out, "project checkout ✓") {
		t.Fatalf("the toggle swap leaked into the shared options slice:\n%s", out)
	}
}

// TestMenuNamingInPlaceShedsFirst: the newest optional hint sheds before the
// account hint, so an 80-column bar still ends with the way out of the form.
func TestMenuNamingInPlaceShedsFirst(t *testing.T) {
	m := NewMenu()
	m.SetState(StateNewInstance)
	m.SetSize(80, 1)
	out := m.String()
	if strings.Contains(out, "project checkout") {
		t.Fatalf("the checkout hint must shed first at 80 columns:\n%s", out)
	}
	if !strings.Contains(out, "cancel") {
		t.Fatalf("esc cancel must survive at 80 columns:\n%s", out)
	}
}
