package ui

import (
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/task"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// driftTasks is the projection's initial task list, in a known file order:
// alpha, beta, gamma. The names are deliberately distinct from the IDs so an
// assertion on the rendered row name catches an index that drifted onto a
// different task (the failure mode the bug report reproduces).
func driftTasks() []task.Task {
	return []task.Task{
		{ID: "t1", Name: "alpha", CronExpr: "0 3 * * *", Enabled: true},
		{ID: "t2", Name: "beta", CronExpr: "0 4 * * *", Enabled: true},
		{ID: "t3", Name: "gamma", CronExpr: "0 5 * * *", Enabled: true},
	}
}

// automationsCursorLine returns the rendered rail row that carries the ▾ cursor
// marker, or "" when no row is marked (the rail is unfocused or empty). The
// caller asserts which task name that row names, which is what the user sees.
func automationsCursorLine(t *testing.T, a *AutomationsPane) string {
	t.Helper()
	for _, line := range strings.Split(stripANSI(a.View()), "\n") {
		if strings.Contains(line, selectMarkerGlyph) {
			return line
		}
	}
	return ""
}

const selectMarkerGlyph = "▾"

// selectedTaskNameIs asserts the rail cursor names the task with the given name:
// the rendered ▾ row contains wantName, and SelectedTaskIndex resolves onto the
// task whose ID is wantID. The test name carries the intent; this helper stays
// terse so every call asserts the same two facts the same way.
func selectedTaskNameIs(t *testing.T, a *AutomationsPane, wantName, wantID string) {
	t.Helper()
	line := automationsCursorLine(t, a)
	require.NotEmpty(t, line, "the focused rail must mark a cursor row")
	assert.Containsf(t, line, wantName, "cursor row %q must name %q", line, wantName)
	idx := a.SelectedTaskIndex()
	require.GreaterOrEqual(t, idx, 0, "SelectedTaskIndex must resolve to a task, not -1")
	tasks := a.proj.GetTasks()
	require.Less(t, idx, len(tasks), "SelectedTaskIndex is past the task list")
	assert.Equalf(t, wantID, tasks[idx].ID, "cursor must resolve onto task %q by ID", wantID)
}

// TestAutomationsCursorFollowsTaskByIDAfterRemovalAbove is the rail's half of the
// drift the bug report reproduces: the cursor is positioned by ID, then the 750ms
// poll replaces the projection's task list with a fresh disk read. An out-of-band
// `af tasks remove` of a task ABOVE the cursor compacts the slice, so the cursor's
// raw index now names the task below. Pre-fix the cursor stayed on that index and
// silently named the wrong task; post-fix it re-resolves by ID and keeps naming
// the selected task.
func TestAutomationsCursorFollowsTaskByIDAfterRemovalAbove(t *testing.T) {
	a := newTestAutomations(driftTasks())
	a.SetRect(layout.Rect{W: 60, H: 6})
	a.Focus()

	require.True(t, a.SelectTaskByID("t2"), "precondition: select beta by ID")
	selectedTaskNameIs(t, a, "beta", "t2")

	// Out-of-band removal of alpha (above the cursor): index 1 now names gamma.
	a.proj.SetTasks([]task.Task{
		{ID: "t2", Name: "beta", CronExpr: "0 4 * * *", Enabled: true},
		{ID: "t3", Name: "gamma", CronExpr: "0 5 * * *", Enabled: true},
	})

	selectedTaskNameIs(t, a, "beta", "t2")
	assert.NotContains(t, automationsCursorLine(t, a), "gamma",
		"the stale index (1) must not have re-pointed the cursor at gamma")
}

// TestAutomationsCursorFollowsTaskByIDAfterReorder reproduces the reorder branch:
// a hand-edit of tasks.json (or a remote peer) rotates the rows, so the cursor's
// raw index now names a different task. The cursor must follow the tracked task by
// ID rather than the index that no longer names it.
func TestAutomationsCursorFollowsTaskByIDAfterReorder(t *testing.T) {
	a := newTestAutomations(driftTasks())
	a.SetRect(layout.Rect{W: 60, H: 6})
	a.Focus()

	require.True(t, a.SelectTaskByID("t3")) // gamma, index 2
	selectedTaskNameIs(t, a, "gamma", "t3")

	// Rotate the list so gamma is now first; index 2 (the old cursor position)
	// now names beta.
	a.proj.SetTasks([]task.Task{
		{ID: "t3", Name: "gamma", CronExpr: "0 5 * * *", Enabled: true},
		{ID: "t1", Name: "alpha", CronExpr: "0 3 * * *", Enabled: true},
		{ID: "t2", Name: "beta", CronExpr: "0 4 * * *", Enabled: true},
	})

	selectedTaskNameIs(t, a, "gamma", "t3")
}

// TestAutomationsCursorFallsBackToNeighbourWhenTaskRemoved pins the documented
// fallback: when the tracked task itself is gone (removed out-of-band), the
// cursor keeps its position clamped into the new list — landing on the neighbour
// that took its place — AND re-binds the tracked ID to that neighbour, so a later
// poll follows the neighbour by ID instead of re-clamping from a stale index and
// drifting again. Mirrors TaskPane.selectTaskID's "lands on a neighbour" contract.
func TestAutomationsCursorFallsBackToNeighbourWhenTaskRemoved(t *testing.T) {
	a := newTestAutomations(driftTasks())
	a.SetRect(layout.Rect{W: 60, H: 6})
	a.Focus()

	require.True(t, a.SelectTaskByID("t2")) // beta, index 1
	selectedTaskNameIs(t, a, "beta", "t2")

	// beta itself is removed out-of-band. Index 1 now names gamma.
	a.proj.SetTasks([]task.Task{
		{ID: "t1", Name: "alpha", CronExpr: "0 3 * * *", Enabled: true},
		{ID: "t3", Name: "gamma", CronExpr: "0 5 * * *", Enabled: true},
	})
	selectedTaskNameIs(t, a, "gamma", "t3")

	// A second poll reorders the list. Pre-fix a clamp-only cursor would keep
	// the raw index (1), and after this rotation index 1 names alpha — drifting
	// again even though the user's cursor had "settled" on gamma. The re-bind
	// makes the cursor follow gamma by ID through the further change.
	a.proj.SetTasks([]task.Task{
		{ID: "t3", Name: "gamma", CronExpr: "0 5 * * *", Enabled: true},
		{ID: "t1", Name: "alpha", CronExpr: "0 3 * * *", Enabled: true},
	})
	selectedTaskNameIs(t, a, "gamma", "t3")
}

// TestAutomationsCursorScrollThenDrift pins the keyboard/wheel path: a scroll
// move (up/down/j/k, or wheel) re-binds the tracked ID to the task it lands on,
// so a list swap AFTER a scroll still resolves through the new ID rather than the
// pre-scroll index. Without the re-bind a scroll-set cursor would drift exactly
// like the click-set one.
func TestAutomationsCursorScrollThenDrift(t *testing.T) {
	a := newTestAutomations(driftTasks())
	a.SetRect(layout.Rect{W: 60, H: 6})
	a.Focus()

	// Walk the cursor down to gamma by keyboard. Each move re-binds the tracked
	// ID to the task it lands on.
	a.ScrollDown() // alpha -> beta
	a.ScrollDown() // beta  -> gamma
	selectedTaskNameIs(t, a, "gamma", "t3")

	// Rotate so gamma is now first; index 2 (the cursor's position) names beta.
	a.proj.SetTasks([]task.Task{
		{ID: "t3", Name: "gamma", CronExpr: "0 5 * * *", Enabled: true},
		{ID: "t1", Name: "alpha", CronExpr: "0 3 * * *", Enabled: true},
		{ID: "t2", Name: "beta", CronExpr: "0 4 * * *", Enabled: true},
	})
	selectedTaskNameIs(t, a, "gamma", "t3")
}

// TestAutomationsCursorStaysPutOnInPlaceUpdate pins the non-regression: a
// same-position reload (an edit replaces a row in place, the most common in-app
// write path) must not move the cursor. Both ID tracking and the old clamp-only
// code handle this; the test guards against a future change that re-binds on a
// matching ID by mistake.
func TestAutomationsCursorStaysPutOnInPlaceUpdate(t *testing.T) {
	a := newTestAutomations(driftTasks())
	a.SetRect(layout.Rect{W: 60, H: 6})
	a.Focus()

	require.True(t, a.SelectTaskByID("t2"))
	selectedTaskNameIs(t, a, "beta", "t2")

	// An edit reloads beta in place — same ID, same position, mutated fields.
	a.proj.SetTasks([]task.Task{
		{ID: "t1", Name: "alpha", CronExpr: "0 3 * * *", Enabled: true},
		{ID: "t2", Name: "beta-renamed", CronExpr: "0 4 * * */2", Enabled: true},
		{ID: "t3", Name: "gamma", CronExpr: "0 5 * * *", Enabled: true},
	})
	selectedTaskNameIs(t, a, "beta-renamed", "t2")
}
