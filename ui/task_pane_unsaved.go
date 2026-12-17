package ui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"

	"github.com/sachiniyer/agent-factory/task"
)

// This file marks the tasks overlay's drafts (#8535). The overlay saves on
// close: a toggle (x) or an edit form's Enter writes into the pane's row and
// marks it dirty, and saveContentPaneState flushes the dirty rows when the
// overlay closes. Until then a draft rendered exactly like durable state, so
// a toggled row read as saved while `af tasks get` and the rail still showed
// the old value. Every surface of the overlay that shows a draft row says so
// with a static word, never an animation: the list row, and the edit form's
// title and footer. The rail outside the overlay reads the store, which only
// ever holds what the daemon returned, so it never shows a draft.

const (
	// taskUnsavedLabel marks a row whose edit the close-time save will send.
	taskUnsavedLabel = "unsaved"
	// taskUnconfirmedLabel marks a held edit whose save could not be
	// confirmed (#4824). The close-time save skips it, so "unsaved" would
	// promise a save that is not coming; the notice that raised it says why.
	taskUnconfirmedLabel = "unconfirmed"
)

// draftLabel names the draft state of t, or "" when the row shows durable
// state. A row is a draft only while it is dirty AND differs from the copy
// the pane loaded: a toggle pressed twice is dirty but has nothing to send,
// and ConsumeDirty drops it, so it reads as saved. A failed save restores the
// row as dirty (RestoreFailedEdit), so the label stays beside the save error
// until a later save lands; a successful save advances the baseline
// (AcknowledgeSavedEdit) and the label clears.
func (s *TaskPane) draftLabel(t task.Task) string {
	if !s.dirtyIDs[t.ID] || s.unedited(t) {
		return ""
	}
	if s.unconfirmedIDs[t.ID] {
		return taskUnconfirmedLabel
	}
	return taskUnsavedLabel
}

// withDraftLabel appends t's draft label to text as a " · " fragment.
func (s *TaskPane) withDraftLabel(text string, t task.Task) string {
	if label := s.draftLabel(t); label != "" {
		return text + " · " + label
	}
	return text
}

// listRowHeader joins a list row's fragments and appends its draft label. The
// row is clipped to the pane width, so the label's room is reserved first: the
// name and next-run text are truncated instead, and a long name can never push
// the marker off the row. The 2 cells are the selection marker's indent.
func (s *TaskPane) listRowHeader(parts []string, t task.Task) string {
	header := strings.Join(parts, "  ")
	label := s.draftLabel(t)
	if label == "" {
		return header
	}
	suffix := " · " + label
	if budget := s.width - 2 - lipgloss.Width(suffix); s.width > 0 && lipgloss.Width(header) > budget {
		header = xansi.Truncate(header, max(budget, 0), "…")
	}
	return header + suffix
}

// selectedDraftLabel is draftLabel for the row the edit form is bound to.
func (s *TaskPane) selectedDraftLabel() string {
	if s.creating || !s.selectedTaskInRange() {
		return ""
	}
	return s.draftLabel(s.tasks[s.selectedIdx])
}

// withDraftTiers prefixes every footer tier with the selected row's draft
// label. It goes on the edit form's action row, the one footer row the windowed
// form pins, so the marker stays visible when the title has scrolled away. It
// leads rather than trails because fitLine clips the tail. The fallbacks are
// shorter rows, also prefixed, for a width at which no full tier fits with the
// marker; the marker-only row is the last resort.
func (s *TaskPane) withDraftTiers(tiers []string, fallbacks ...string) []string {
	label := s.selectedDraftLabel()
	if label == "" {
		return tiers
	}
	out := make([]string, 0, len(tiers)+len(fallbacks)+1)
	for _, tier := range append(append([]string(nil), tiers...), fallbacks...) {
		out = append(out, label+" · "+tier)
	}
	return append(out, label)
}
