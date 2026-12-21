package ui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// This file pins the fix for the version-skew program-preservation bug: the
// TUI task edit form's program selector built its options only from the local
// binary's compile-time tmux.SupportedPrograms list, so a stored Program value
// the local binary did not recognize — common under client/daemon version skew
// (docs/http-api.md: "the daemon is upgraded independently of its clients") —
// was collapsed to "Use config default". An untouched save then wrote "" back,
// silently rewriting the daemon-valid per-task agent to the config default.
// The fix appends a trailing keep option seeded from the stored value, mirroring
// the web UI's programChoices `keep` choice (web/src/programs.ts), so the
// selector faithfully displays and round-trips any value the local binary does
// not know.

// TestTaskPaneEditModePreservesDaemonValidProgramUnderSkew is the core
// version-skew regression: a task whose Program is a bare agent name the
// daemon knows but the local TUI binary does not (e.g. "opencode" on a
// client built before it was added to tmux.SupportedPrograms) must round-trip
// that value unchanged on an untouched save. Before the fix the selector
// collapsed any value absent from the local list to "Use config default",
// silently rewriting the per-task agent to "" — durable data loss triggered by
// merely opening the editor to change an unrelated field from a stale client.
func TestTaskPaneEditModePreservesDaemonValidProgramUnderSkew(t *testing.T) {
	// A bare agent name that is not in this binary's tmux.SupportedPrograms,
	// simulating a daemon-valid enum value an older client does not know.
	const skewProgram = "future-agent"
	for _, p := range tmux.SupportedPrograms {
		if p == skewProgram {
			t.Fatalf("test fixture %q must not be in SupportedPrograms; pick a different name", skewProgram)
		}
	}

	tp := NewTaskPane()
	tp.SetTasks([]task.Task{{
		ID:          "abc",
		Name:        "nightly",
		Prompt:      "do it",
		CronExpr:    "* * * * *",
		ProjectPath: newGitRepo(t),
		Program:     skewProgram,
		Enabled:     true,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // enter edit mode
	require.True(t, tp.IsEditing())

	// The selector must have appended a trailing keep option seeded from the
	// stored value, and it must be the selected option.
	require.NotEmpty(t, tp.editProgramOptions)
	lastIdx := len(tp.editProgramOptions) - 1
	assert.Equal(t, skewProgram, tp.editProgramOptions[lastIdx],
		"a trailing keep option must hold the stored value")
	assert.Equal(t, lastIdx, tp.editProgramIdx,
		"the keep option must be pre-selected")

	// Tab to Save and submit without touching the selector.
	tabTo(tp, taskFocusCount-1)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	require.False(t, tp.IsEditing(), "save should exit edit mode")
	assert.Equal(t, "", tp.editError, "a valid field set must not trip validation")
	tasks := tp.GetTasks()
	require.Len(t, tasks, 1)
	assert.Equal(t, skewProgram, tasks[0].Program,
		"daemon-valid program unknown to the local binary must round-trip unchanged")
	// No program patch: the saved value is byte-identical to the loaded
	// original, so task.DiffTask produces an empty diff and ConsumeDirty
	// returns nothing.
	assert.Empty(t, tp.ConsumeDirty(),
		"an untouched save must not emit a program patch under version skew")
}

// TestTaskPaneEditModeKeepOptionSelectable verifies the keep option is
// navigable: after opening a task whose Program is unknown to the local
// binary, stepping the selector away from the keep option to a known program
// persists the known program, and stepping to "Use config default"
// intentionally clears the per-task program.
func TestTaskPaneEditModeKeepOptionSelectable(t *testing.T) {
	const unknown = "future-agent"
	for _, p := range tmux.SupportedPrograms {
		if p == unknown {
			t.Fatalf("test fixture %q must not be in SupportedPrograms", unknown)
		}
	}

	t.Run("intentional_clear", func(t *testing.T) {
		tp := NewTaskPane()
		tp.SetTasks([]task.Task{{
			ID:          "abc",
			Name:        "nightly",
			Prompt:      "do it",
			CronExpr:    "* * * * *",
			ProjectPath: newGitRepo(t),
			Program:     unknown,
			Enabled:     true,
		}})
		tp.SetFocus(true)
		tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // enter edit mode
		require.True(t, tp.IsEditing())

		// Step the selector UP from the keep option all the way to
		// "Use config default" (index 0).
		tabTo(tp, taskFocusProgram)
		for tp.editProgramIdx > 0 {
			tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyUp})
		}
		assert.Equal(t, 0, tp.editProgramIdx,
			"stepping up to index 0 lands on the default sentinel")

		// Save — this intentionally clears the per-task program.
		tabTo(tp, taskFocusCount-1-taskFocusProgram)
		tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

		require.False(t, tp.IsEditing())
		tasks := tp.GetTasks()
		require.Len(t, tasks, 1)
		assert.Equal(t, "", tasks[0].Program,
			"selecting 'Use config default' must clear the per-task program")
		dirty := tp.ConsumeDirty()
		require.Len(t, dirty, 1, "a genuine clear must emit a program patch")
		require.NotNil(t, dirty[0].Update.Program, "the patch must carry the program field")
		assert.Equal(t, "", *dirty[0].Update.Program, "the patch must clear the program")
	})

	t.Run("switch_to_known_program", func(t *testing.T) {
		tp := NewTaskPane()
		tp.SetTasks([]task.Task{{
			ID:          "abc",
			Name:        "nightly",
			Prompt:      "do it",
			CronExpr:    "* * * * *",
			ProjectPath: newGitRepo(t),
			Program:     unknown,
			Enabled:     true,
		}})
		tp.SetFocus(true)
		tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // enter edit mode
		require.True(t, tp.IsEditing())

		// Step the selector UP from the keep option to the last SupportedPrograms
		// entry (the option right before the keep option).
		tabTo(tp, taskFocusProgram)
		tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyUp})
		lastSupported := tmux.SupportedPrograms[len(tmux.SupportedPrograms)-1]
		assert.Equal(t, lastSupported, tp.editProgramOptions[tp.editProgramIdx],
			"stepping up from keep lands on the last known program")

		// Save — this switches the per-task program to the known agent.
		tabTo(tp, taskFocusCount-1-taskFocusProgram)
		tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

		require.False(t, tp.IsEditing())
		tasks := tp.GetTasks()
		require.Len(t, tasks, 1)
		assert.Equal(t, lastSupported, tasks[0].Program,
			"selecting a known program must persist it")
		dirty := tp.ConsumeDirty()
		require.Len(t, dirty, 1, "a genuine change must emit a program patch")
		require.NotNil(t, dirty[0].Update.Program)
		assert.Equal(t, lastSupported, *dirty[0].Update.Program)
	})
}

// TestTaskPaneEditModeProgramKeepOptionNotInCreateMode verifies the keep
// option is never appended in create mode: a new task has no stored value to
// preserve, so the selector offers only the default sentinel and the local
// binary's SupportedPrograms.
func TestTaskPaneEditModeProgramKeepOptionNotInCreateMode(t *testing.T) {
	tp := NewTaskPane()
	tp.EnterCreateMode(newGitRepo(t))

	expected := len(tmux.SupportedPrograms) + 1 // default + supported
	assert.Equal(t, expected, len(tp.editProgramOptions),
		"create mode must offer only the default and known programs — no keep option")
	assert.Equal(t, 0, tp.editProgramIdx,
		"create mode must pre-select the default sentinel")
}
