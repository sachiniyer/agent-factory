package ui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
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

// TestTaskPaneEditFormMarksDraft checks the form's two surfaces. The title
// carries the marker, and so does the action row: that row is the one footer
// row a windowed form pins, so the marker must stay there at every stop and
// size, including the 34-column minimum, where it keeps the toggle state too.
func TestTaskPaneEditFormMarksDraft(t *testing.T) {
	base := cronEditTask(t)
	watch := base
	watch.ID = "w1"
	watch.CronExpr = ""
	watch.WatchCmd = "tail -f log"
	type size struct{ w, h int }
	for _, tsk := range []task.Task{base, watch} {
		for _, sz := range []size{{80, 40}, {52, 12}, {34, 10}} {
			for stop := 0; stop < taskFocusCount; stop++ {
				tp := newUnsavedTestPane(t, []task.Task{tsk})
				tp.SetSize(sz.w, sz.h)
				tp.EnterEditSelected()
				tp.focusIndex = taskFocusTrigger // a selector stop, where x toggles
				tp.updateEditFocus()
				pressTaskKey(tp, "x")
				tp.focusIndex = stop
				tp.updateEditFocus()

				out := tp.String()
				lines := strings.Split(out, "\n")
				footer := strings.TrimSpace(xansi.Strip(lines[len(lines)-1]))
				assert.True(t, strings.HasPrefix(footer, taskUnsavedLabel+" · "),
					"%s %dx%d stop %d: the pinned footer leads with the marker: %q", tsk.ID, sz.w, sz.h, stop, footer)
				if !tp.textFocusStop() {
					assert.Contains(t, footer, "[✗]",
						"%s %dx%d stop %d: the marker never pushes out the toggle state: %q", tsk.ID, sz.w, sz.h, stop, footer)
					assert.Contains(t, footer, "esc", "%s %dx%d stop %d: esc stays", tsk.ID, sz.w, sz.h, stop)
				}
				if sz.h == 40 {
					assert.Contains(t, out, "Edit task "+tsk.ID+" · unsaved",
						"%s stop %d: the title names the draft:\n%s", tsk.ID, stop, out)
				}
			}
		}
	}
}

func TestTaskPaneEditFormCleanCarriesNoMarker(t *testing.T) {
	tp := newUnsavedTestPane(t, []task.Task{cronEditTask(t)})
	tp.EnterEditSelected()
	tp.focusIndex = taskFocusTrigger
	tp.updateEditFocus()
	assert.NotContains(t, tp.String(), taskUnsavedLabel)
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

// TestTaskPaneUnsavedMarkerSurvivesNarrowRow pins the marker's reserved room:
// the row is clipped to the pane width, so a long name, or an enabled row's
// next-run label, is truncated instead of the marker.
func TestTaskPaneUnsavedMarkerSurvivesNarrowRow(t *testing.T) {
	next := time.Date(2026, time.December, 18, 3, 0, 0, 0, time.UTC)
	long := []task.Task{{ID: "a", Name: "nightly-production-backup-job", CronExpr: "0 3 * * *", Prompt: "p", Enabled: false, NextRunAt: &next}}
	for _, width := range []int{34, 52} {
		tp := newUnsavedTestPane(t, long)
		tp.setNowForTest(func() time.Time { return next.Add(-time.Hour) })
		tp.SetSize(width, 40)
		pressTaskKey(tp, "x") // enable: the row gains a next-run label too

		row := xansi.Strip(taskRowLine(t, tp.String(), "nightly"))
		assert.Contains(t, row, "[✓]", "precondition: the toggle reached the row")
		assert.Contains(t, row, "… · unsaved", "width %d: the name is truncated, not the marker: %q", width, row)
		assert.LessOrEqual(t, lipgloss.Width(row), width)
	}
}
