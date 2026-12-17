package app

import (
	"errors"

	tea "github.com/charmbracelet/bubbletea"
)

// inPlaceOnHint and inPlaceOffHint are what the bar says when the naming form's
// checkout toggle (#8449) flips: what the session will work in, in the form's
// own words, so the choice reads without the help overlay.
const (
	inPlaceOnHint  = "Work in the project checkout · no worktree, on its current branch"
	inPlaceOffHint = "Work in a new worktree and branch"
)

// setPendingInPlace is the one writer of the naming form's checkout toggle, so
// the bar's "project checkout ✓" hint can never disagree with what Enter sends.
func (m *home) setPendingInPlace(on bool) {
	m.pendingInPlace = on
	m.menu.SetNamingInPlace(on)
}

// toggleInPlace flips the checkout toggle — the TUI half of
// `af sessions create --here` — and says what the session will now work in.
// Every refusal (an off-box backend, a branch another live session holds)
// belongs to the daemon and reaches the form verbatim on submit.
func (m *home) toggleInPlace() tea.Cmd {
	m.setPendingInPlace(!m.pendingInPlace)
	hint := inPlaceOffHint
	if m.pendingInPlace {
		hint = inPlaceOnHint
	}
	return m.clearTransientMessageAfterDelay(m.setTransientHint(errors.New(hint)))
}
