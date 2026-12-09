package ui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/task"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The #8128 tests: the edit form's trigger selector is tri-state
// (cron | watch | none), and a task with neither trigger must round-trip
// triggerless instead of gaining the schedule picker's reset "0 9 * * *".
// Split out of task_pane_test.go for the 1500-line test-file lint.

// TestTaskPaneEditModeTriggerlessTaskSavesTriggerless is the #8128 regression:
// a task with neither trigger is a draft, and editing it must not invent one.
// The form opens on "none", and a save that touches only the name emits a
// patch carrying NO trigger field — on the buggy form the picker's reset
// "0 9 * * *" silently became the task's cron.
func TestTaskPaneEditModeTriggerlessTaskSavesTriggerless(t *testing.T) {
	tp := NewTaskPane()
	tp.SetTasks([]task.Task{{
		ID:          "abc",
		Name:        "someday",
		Prompt:      "do it",
		ProjectPath: newGitRepo(t),
		Enabled:     false,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})
	require.True(t, tp.IsEditing())
	assert.Equal(t, editTriggerNone, tp.editTrigger,
		"a task with no trigger must open on \"none\", not the picker's reset cron")

	// Touch only the name so the save emits a patch at all.
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("-renamed")})
	tabTo(tp, taskFocusSave)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	assert.False(t, tp.IsEditing(), "save should exit edit mode")
	assert.Equal(t, "", tp.editError)
	tasks := tp.GetTasks()
	if assert.Len(t, tasks, 1) {
		assert.Equal(t, "", tasks[0].CronExpr, "a triggerless task must not gain a cron on save (#8128)")
		assert.Equal(t, "", tasks[0].WatchCmd)
	}
	dirty := tp.ConsumeDirty()
	if assert.Len(t, dirty, 1) {
		assert.Nil(t, dirty[0].Update.CronExpr, "an untouched trigger must not ride the patch (#8128)")
		assert.Nil(t, dirty[0].Update.WatchCmd, "an untouched trigger must not ride the patch (#8128)")
		if assert.NotNil(t, dirty[0].Update.Name) {
			assert.Equal(t, "someday-renamed", *dirty[0].Update.Name)
		}
	}
}

// TestTaskPaneEditModeNoneRefusesEnabledTask pins the guard half of #8128:
// "none" is a real selection an edit can make, but only a disabled task may
// hold it (task.ValidateTrigger requires exactly one trigger once enabled) —
// the form refuses the combination instead of letting the daemon bounce it.
func TestTaskPaneEditModeNoneRefusesEnabledTask(t *testing.T) {
	tp := NewTaskPane()
	tp.SetTasks([]task.Task{{
		ID:          "abc",
		Name:        "nightly",
		Prompt:      "do it",
		CronExpr:    "0 0 * * *",
		ProjectPath: newGitRepo(t),
		Enabled:     true,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})
	require.True(t, tp.IsEditing())
	assert.Equal(t, editTriggerCron, tp.editTrigger)

	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyTab})   // -> trigger selector
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRight}) // cron -> watch
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRight}) // watch -> none
	assert.Equal(t, editTriggerNone, tp.editTrigger)

	tabTo(tp, taskFocusSave-taskFocusTrigger)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	assert.True(t, tp.IsEditing(), "form must stay open so user can fix the error")
	assert.Equal(t, "an enabled task needs a trigger — pick cron or watch, or press x to disable it", tp.editError)
	tasks := tp.GetTasks()
	if assert.Len(t, tasks, 1) {
		assert.Equal(t, "0 0 * * *", tasks[0].CronExpr, "rejected edit must not be written back")
	}
}

// TestTaskPaneEditModeDisabledCronToNone exercises the "none" arm end to end:
// a disabled task may deliberately shed its trigger, and the clear must ride
// the patch explicitly so the daemon stores the triggerless draft.
func TestTaskPaneEditModeDisabledCronToNone(t *testing.T) {
	tp := NewTaskPane()
	tp.SetTasks([]task.Task{{
		ID:          "abc",
		Name:        "nightly",
		Prompt:      "do it",
		CronExpr:    "0 0 * * *",
		ProjectPath: newGitRepo(t),
		Enabled:     false,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})
	require.True(t, tp.IsEditing())

	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyTab})   // -> trigger selector
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRight}) // cron -> watch
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRight}) // watch -> none
	assert.Equal(t, editTriggerNone, tp.editTrigger)

	tabTo(tp, taskFocusSave-taskFocusTrigger)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	assert.False(t, tp.IsEditing(), "save should exit edit mode")
	assert.Equal(t, "", tp.editError)
	tasks := tp.GetTasks()
	if assert.Len(t, tasks, 1) {
		assert.Equal(t, "", tasks[0].CronExpr, "choosing none must clear the stored cron")
		assert.Equal(t, "", tasks[0].WatchCmd)
	}
	dirty := tp.ConsumeDirty()
	if assert.Len(t, dirty, 1) {
		if assert.NotNil(t, dirty[0].Update.CronExpr, "the clear must ride the patch explicitly") {
			assert.Equal(t, "", *dirty[0].Update.CronExpr)
		}
	}
}

// TestTaskPaneCreateModeSelectorStopsAtWatch pins the create-mode half of the
// tri-state selector: it cycles cron -> watch and stops — "none" is an
// edit-mode state, since a created task is armed (enabled) and an enabled
// task needs a trigger.
func TestTaskPaneCreateModeSelectorStopsAtWatch(t *testing.T) {
	repo := newGitRepo(t)
	tp := NewTaskPane()
	tp.SetSize(80, 24)
	tp.EnterCreateMode(repo)
	assert.Equal(t, editTriggerCron, tp.editTrigger)

	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyTab})   // name -> trigger selector
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRight}) // cron -> watch
	assert.Equal(t, editTriggerWatch, tp.editTrigger)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRight})
	assert.Equal(t, editTriggerWatch, tp.editTrigger,
		"the create selector must stop at watch — none needs a disabled task (#8128)")
}
