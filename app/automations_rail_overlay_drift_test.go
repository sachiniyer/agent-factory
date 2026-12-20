package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/task"
)

// TestShowTasksOverlayOpensRailSelectedTaskAfterDrift is the app-level half of
// the rail-cursor drift regression: positioning the cursor on automation X,
// letting the 750ms poll replace the projection's task list out-of-band (an
// `af tasks remove` of a task ABOVE the cursor, a reordering hand-edit, or a
// remote-mode peer), and then pressing Enter must still open the edit form of
// automation X — NOT the task that silently re-pointed onto the cursor's stale
// index.
//
// refreshTasks (app/sync.go) feeds the same list to BOTH the projection store
// and the TaskPane; showTasksOverlay reads the rail's SelectedTaskIndex off the
// projection and hands it to sp.SelectTask, then drops into the edit form. With
// an index-only cursor, SelectedTaskIndex returned the stale index after the
// swap (naming a different task); with ID tracking it re-resolves and Enter
// still names the task the user selected.
func TestShowTasksOverlayOpensRailSelectedTaskAfterDrift(t *testing.T) {
	h := newTestHome(t)
	initial := []task.Task{
		{ID: "t1", Name: "alpha", CronExpr: "0 3 * * *", Enabled: true},
		{ID: "t2", Name: "beta", CronExpr: "0 4 * * *", Enabled: true},
		{ID: "t3", Name: "gamma", CronExpr: "0 5 * * *", Enabled: true},
	}
	sp := h.automations.TaskPane()
	// Mirror refreshTasks: the same list is fed to both the projection (the rail
	// reads it) and the TaskPane (the overlay hosts it).
	sp.SetTasks(initial)
	h.store.SetTasks(initial)

	// Position the rail cursor on beta (index 1).
	require.True(t, h.automations.SelectTaskByID("t2"),
		"precondition: the rail cursor selects beta by ID")

	// The 750ms poll replaces the task list wholesale. An out-of-band removal of
	// alpha (above the cursor) compacts the slice, so the cursor's raw index 1
	// now names gamma. Pre-fix this is exactly the drift that re-pointed Enter.
	drifted := []task.Task{
		{ID: "t2", Name: "beta", CronExpr: "0 4 * * *", Enabled: true},
		{ID: "t3", Name: "gamma", CronExpr: "0 5 * * *", Enabled: true},
	}
	h.store.SetTasks(drifted)
	sp.SetTasks(drifted)

	// Enter on the rail opens the task manager overlay preselected on — and
	// dropped straight into the edit form of — the rail cursor's task (#1249).
	_, _ = h.showTasksOverlay()
	require.Equal(t, stateTasks, h.state, "Enter opened the tasks overlay")
	require.True(t, sp.IsEditing(), "the overlay drops straight into the edit form")

	editing, ok := sp.SelectedTask()
	require.True(t, ok, "the overlay must be editing a task")
	assert.Equal(t, "t2", editing.ID,
		"Enter must open the task the cursor was positioned on (beta), not the task that drifted onto its index (gamma)")
	assert.Equal(t, "beta", editing.Name, "the edit form is seeded with the selected task's name")
}

// TestShowTasksOverlayOpensRailSelectedTaskAfterReorder covers the reorder
// branch of the same drift: the list is reshuffled rather than shrunk, so every
// index names a different task. The rail cursor must follow its task by ID, and
// Enter must open that task's edit form.
func TestShowTasksOverlayOpensRailSelectedTaskAfterReorder(t *testing.T) {
	h := newTestHome(t)
	initial := []task.Task{
		{ID: "t1", Name: "alpha", CronExpr: "0 3 * * *", Enabled: true},
		{ID: "t2", Name: "beta", CronExpr: "0 4 * * *", Enabled: true},
		{ID: "t3", Name: "gamma", CronExpr: "0 5 * * *", Enabled: true},
	}
	sp := h.automations.TaskPane()
	sp.SetTasks(initial)
	h.store.SetTasks(initial)

	// Cursor on gamma (index 2).
	require.True(t, h.automations.SelectTaskByID("t3"))

	// A hand-edit of tasks.json rotated the rows: gamma is now first, so index 2
	// (the cursor's old position) now names beta.
	reordered := []task.Task{
		{ID: "t3", Name: "gamma", CronExpr: "0 5 * * *", Enabled: true},
		{ID: "t1", Name: "alpha", CronExpr: "0 3 * * *", Enabled: true},
		{ID: "t2", Name: "beta", CronExpr: "0 4 * * *", Enabled: true},
	}
	h.store.SetTasks(reordered)
	sp.SetTasks(reordered)

	_, _ = h.showTasksOverlay()
	require.Equal(t, stateTasks, h.state)
	editing, ok := sp.SelectedTask()
	require.True(t, ok)
	assert.Equal(t, "t3", editing.ID,
		"Enter must follow gamma by ID through the reorder, not open beta at the stale index")
}
