package ui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/task"
	"github.com/sachiniyer/agent-factory/ui/layout"
)

// The tasks overlay saves on close, so a toggled or edited row is a draft
// until saveContentPaneState flushes it. #8535: the draft rendered exactly like
// durable state. These tests pin the marker on every overlay surface that
// shows a draft, and its lifecycle across the flush.

func unsavedTestTasks() []task.Task {
	return []task.Task{
		{ID: "a", Name: "nightly", CronExpr: "0 3 * * *", Prompt: "p", Enabled: true},
		{ID: "b", Name: "weekly", CronExpr: "0 3 * * 1", Prompt: "p", Enabled: true},
	}
}

func newUnsavedTestPane(t *testing.T, tasks []task.Task) *TaskPane {
	t.Helper()
	require.NoError(t, keys.ApplyOverrides(nil))
	t.Cleanup(func() { require.NoError(t, keys.ApplyOverrides(nil)) })
	tp := NewTaskPane()
	tp.SetSize(80, 40)
	tp.SetTasks(tasks)
	tp.SetFocus(true)
	return tp
}

func pressTaskKey(tp *TaskPane, key string) {
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)})
}

// rowLine returns the list line that carries the task's name.
func taskRowLine(t *testing.T, out, name string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, name) {
			return line
		}
	}
	t.Fatalf("no row for %q in:\n%s", name, out)
	return ""
}

func TestTaskPaneUnsavedMarkerOnDirtyRowOnly(t *testing.T) {
	tp := newUnsavedTestPane(t, unsavedTestTasks())

	out := tp.String()
	assert.NotContains(t, out, taskUnsavedLabel, "a freshly loaded list has no drafts:\n%s", out)

	pressTaskKey(tp, "x") // toggle "nightly"

	out = tp.String()
	dirty := taskRowLine(t, out, "nightly")
	assert.Contains(t, dirty, "[✗]", "precondition: the toggle reached the row")
	assert.Contains(t, dirty, "nightly · unsaved", "the toggled row says it is a draft:\n%s", out)
	assert.NotContains(t, taskRowLine(t, out, "weekly"), taskUnsavedLabel,
		"an untouched row shows durable state with no marker:\n%s", out)
}

func TestTaskPaneUnsavedMarkerClearsWhenToggleReverted(t *testing.T) {
	tp := newUnsavedTestPane(t, unsavedTestTasks())
	pressTaskKey(tp, "x")
	pressTaskKey(tp, "x")

	out := tp.String()
	assert.NotContains(t, out, taskUnsavedLabel,
		"a toggle pressed twice has nothing to save, so the row reads as saved:\n%s", out)
}

func TestTaskPaneUnsavedMarkerClearsAfterSuccessfulFlush(t *testing.T) {
	tp := newUnsavedTestPane(t, unsavedTestTasks())
	pressTaskKey(tp, "x")
	require.Contains(t, tp.String(), taskUnsavedLabel)

	// What saveContentPaneState does on a successful save: consume, write,
	// acknowledge, then reload from disk, which now carries the edit.
	edits := tp.ConsumeDirty()
	require.Len(t, edits, 1)
	tp.AcknowledgeSavedEdit(edits[0].ID)
	saved := unsavedTestTasks()
	saved[0].Enabled = false
	tp.SetTasks(saved)

	out := tp.String()
	assert.Contains(t, taskRowLine(t, out, "nightly"), "[✗]", "the saved value is still shown")
	assert.NotContains(t, out, taskUnsavedLabel, "a saved row loses the marker:\n%s", out)
}

func TestTaskPaneUnsavedMarkerStaysAfterFailedFlush(t *testing.T) {
	tp := newUnsavedTestPane(t, unsavedTestTasks())
	pressTaskKey(tp, "x")

	edits := tp.ConsumeDirty()
	require.Len(t, edits, 1)
	tp.RestoreFailedEdit(edits[0].ID)
	tp.SetTasks(unsavedTestTasks()) // the reload still holds the old value

	out := tp.String()
	row := taskRowLine(t, out, "nightly")
	assert.Contains(t, row, "[✗]", "the draft is kept")
	assert.Contains(t, row, "· unsaved", "a failed save leaves the row marked as a draft:\n%s", out)
}

func TestTaskPaneUnconfirmedEditIsNotCalledUnsaved(t *testing.T) {
	tp := newUnsavedTestPane(t, unsavedTestTasks())
	pressTaskKey(tp, "x")

	edits := tp.ConsumeDirty()
	require.Len(t, edits, 1)
	tp.HoldUnconfirmedEdit(edits[0].ID)
	tp.SetTasks(unsavedTestTasks())

	row := taskRowLine(t, tp.String(), "nightly")
	assert.Contains(t, row, "· unconfirmed",
		"a held edit the close will not re-send is marked for what it is")
	assert.NotContains(t, row, "· unsaved")
}

func TestTaskPaneEditFormMarksDraft(t *testing.T) {
	base := cronEditTask(t)
	for _, width := range []int{80, 34} {
		tp := newUnsavedTestPane(t, []task.Task{base})
		tp.SetSize(width, 40)
		tp.EnterEditSelected()
		tp.focusIndex = taskFocusTrigger // a selector stop, where x toggles
		tp.updateEditFocus()

		clean := tp.String()
		assert.NotContains(t, clean, taskUnsavedLabel,
			"width %d: a clean form carries no marker:\n%s", width, clean)

		pressTaskKey(tp, "x")
		out := tp.String()
		lines := strings.Split(out, "\n")
		require.NotEmpty(t, lines)
		assert.Contains(t, lines[0], "Edit task "+base.ID+" · unsaved",
			"width %d: the title names the draft:\n%s", width, out)
		footer := lines[len(lines)-2]
		assert.True(t, strings.HasPrefix(strings.TrimSpace(xansi.Strip(footer)), taskUnsavedLabel+" · "),
			"width %d: the footer leads with the marker, so it survives clipping: %q", width, footer)
	}
}

func TestTaskPaneEditFormCreateCarriesNoMarker(t *testing.T) {
	tp := newUnsavedTestPane(t, unsavedTestTasks())
	pressTaskKey(tp, "x")
	tp.EnterCreateMode(t.TempDir())
	assert.NotContains(t, tp.String(), taskUnsavedLabel,
		"a new task's form is not the dirty row's draft")
}

// TestAutomationsRailShowsDurableStateNotDraft pins the other half of #8535:
// the rail outside the overlay renders from the store, never from the pane,
// so a pending toggle does not appear there before it is saved.
func TestAutomationsRailShowsDurableStateNotDraft(t *testing.T) {
	require.NoError(t, keys.ApplyOverrides(nil))
	t.Cleanup(func() { require.NoError(t, keys.ApplyOverrides(nil)) })
	a := newTestAutomations(unsavedTestTasks())
	a.SetRect(layout.Rect{W: 100, H: 4})
	tp := a.TaskPane()
	tp.SetSize(80, 40)
	tp.SetTasks(unsavedTestTasks())
	tp.SetFocus(true)
	pressTaskKey(tp, "x")
	require.Contains(t, tp.String(), "[✗]  nightly · unsaved", "precondition: the pane holds a draft")

	rail := a.View()
	assert.Contains(t, rail, "[✓] nightly", "the rail keeps the durable value:\n%s", rail)
	assert.NotContains(t, rail, "[✗] nightly", "the rail never shows the draft:\n%s", rail)
	assert.NotContains(t, rail, taskUnsavedLabel)
}
