package ui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/task"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTaskPaneEditUntouchedSavePreservesNonCanonicalCron is the core regression
// for #8242: opening the edit form on a task whose stored cron is non-canonical
// but semantically preset-parseable, then saving WITHOUT touching the trigger,
// must round-trip the stored bytes unchanged and emit NO cron_expr patch.
//
// Before the fix, the picker seeded via schedule.ParseCron (which is lenient —
// leading zeros via strconv.Atoi, dow 7 as a Sunday alias, unsorted day lists)
// and saved via Schedule.Cron() (which canonicalizes), so an untouched save
// rewrote the spelling and the byte-based task.DiffTask emitted a spurious
// patch — the exact lost-update the field-level-patch design exists to prevent.
// Each row is the reproduction from the bug report's evidence table.
func TestTaskPaneEditUntouchedSavePreservesNonCanonicalCron(t *testing.T) {
	cases := []struct {
		name string
		cron string
	}{
		{"leading-zero-minute-hour-daily", "05 04 * * *"},
		{"zero-padded-minute-every-n-hours", "00 */3 * * *"},
		{"zero-padded-step-minutes", "*/05 * * * *"},
		{"dow-7-is-sunday", "0 9 * * 7"},
		{"unsorted-dow-list", "0 9 * * 2,1"},
		// A Custom cron whose stored bytes carry surrounding whitespace (legacy
		// data, a hand-edited tasks.json — every in-repo surface trims on the
		// way in). The picker seeds the raw field verbatim but trims on the way
		// out, so an untouched save must round-trip the padded stored bytes
		// rather than rewrite them to the trimmed regeneration (#8604). This is
		// the cron twin of the watch-whitespace case below.
		{"padded-custom-cron", "  0 9 * * 1-5  "},
		// The canonical control: already byte-identical to what the picker
		// regenerates, so it round-tripped even before the fix.
		{"canonical-daily", "0 9 * * *"},
		{"canonical-weekly", "0 9 * * 1,3"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.NoError(t, task.ValidateCronExpr(c.cron),
				"precondition: the non-canonical spelling must be a storable, valid cron")
			tp := NewTaskPane()
			tp.SetSize(80, 24)
			tp.SetTasks([]task.Task{{
				ID:          "abc",
				Name:        "scheduled",
				Prompt:      "do it",
				CronExpr:    c.cron,
				ProjectPath: newGitRepo(t),
				Program:     "claude",
				Enabled:     true,
			}})
			tp.SetFocus(true)
			tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // enter edit mode
			require.True(t, tp.IsEditing())

			// Walk straight to Save and submit without editing any field.
			tabTo(tp, taskFocusCount-1)
			tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

			require.False(t, tp.IsEditing(), "save must exit edit mode")
			assert.Equal(t, "", tp.editError, "a valid cron must not trip validation")
			tasks := tp.GetTasks()
			require.Len(t, tasks, 1)
			assert.Equal(t, c.cron, tasks[0].CronExpr,
				"an untouched cron must round-trip its stored spelling verbatim, "+
					"not the picker's canonical regeneration")
			// A no-op save emits no patch: every field is unchanged, so DiffTask
			// drops it. The bug emitted a cron_expr patch here carrying the
			// canonicalized value.
			assert.Empty(t, tp.ConsumeDirty(),
				"an untouched trigger must not ride the patch — the bug emitted a spurious cron_expr")
		})
	}
}

// TestTaskPaneEditUntouchedCronSeedsPresetPreview confirms the non-canonical
// spelling still opens on its matching preset (the picker's UX property), so the
// preservation fix did not regress the "re-opens as its preset" behavior from
// #2057. The save-side preservation and the seed-side preset-mapping are
// independent: ParseCron maps "05 04 * * *" to Daily either way.
func TestTaskPaneEditUntouchedCronSeedsPresetPreview(t *testing.T) {
	tp := NewTaskPane()
	tp.SetSize(80, 24)
	tp.SetTasks([]task.Task{{
		ID:          "abc",
		Name:        "scheduled",
		Prompt:      "do it",
		CronExpr:    "0 9 * * 7",
		ProjectPath: newGitRepo(t),
		Program:     "claude",
		Enabled:     true,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})
	require.True(t, tp.IsEditing())
	// dow 7 maps to Sunday, so the weekly preset preview names Sunday.
	assert.Contains(t, tp.String(), "Every week on Sun at 9:00 AM",
		"a non-canonical dow-7 cron still seeds its matching preset preview")
}

// TestTaskPaneEditGenuineScheduleChangeDoesPatch is the control that the fix does
// not suppress a REAL trigger edit: editing the schedule and saving must still
// emit a cron_expr patch with the new canonical value. The preservation only
// kicks in when the trigger is semantically unchanged.
func TestTaskPaneEditGenuineScheduleChangeDoesPatch(t *testing.T) {
	tp := NewTaskPane()
	tp.SetSize(80, 24)
	tp.SetTasks([]task.Task{{
		ID:          "abc",
		Name:        "scheduled",
		Prompt:      "do it",
		CronExpr:    "0 9 * * *",
		ProjectPath: newGitRepo(t),
		Program:     "claude",
		Enabled:     true,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // edit mode, focus on Name
	require.True(t, tp.IsEditing())

	// Walk into the schedule picker (Daily: cellType, cellHour, cellMinute,
	// cellMeridiem), bump the hour from 9 to 10, then save.
	tabTo(tp, taskFocusTriggerValue)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})  // cellType -> cellHour (Daily cells)
	tp.HandleKeyPress(keyType(tea.KeyRight))          // 9 -> 10
	tabTo(tp, taskFocusCount-1-taskFocusTriggerValue) // walk to Save
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	require.False(t, tp.IsEditing())
	assert.Equal(t, "0 10 * * *", tp.GetTasks()[0].CronExpr,
		"a genuine schedule edit rewrites the stored cron to the new canonical value")
	dirty := tp.ConsumeDirty()
	require.Len(t, dirty, 1, "a genuine trigger edit must ride the patch")
	require.NotNil(t, dirty[0].Update.CronExpr)
	assert.Equal(t, "0 10 * * *", *dirty[0].Update.CronExpr,
		"the patch carries the new cron value")
}

// TestTaskPaneEditSwitchTriggerAwayClearsCron pins that switching a task's
// trigger away from cron (to none) still clears CronExpr via the patch — the
// preservation fix must not keep a stale cron when the user genuinely sheds the
// trigger.
func TestTaskPaneEditSwitchTriggerAwayClearsCron(t *testing.T) {
	tp := NewTaskPane()
	tp.SetSize(80, 24)
	tp.SetTasks([]task.Task{{
		ID:          "abc",
		Name:        "scheduled",
		Prompt:      "do it",
		CronExpr:    "0 9 * * *",
		ProjectPath: newGitRepo(t),
		Program:     "claude",
		Enabled:     false, // a disabled task may shed its trigger (task.ValidateTrigger)
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // edit mode
	require.True(t, tp.IsEditing())

	// Move the trigger selector cron -> watch -> none (two rights in edit mode).
	tabTo(tp, taskFocusTrigger)
	tp.HandleKeyPress(keyType(tea.KeyRight)) // cron -> watch
	tp.HandleKeyPress(keyType(tea.KeyRight)) // watch -> none
	// Tab to Save and submit. (taskFocusTrigger is index 1; Save is last.)
	tabTo(tp, taskFocusCount-1-taskFocusTrigger)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	require.False(t, tp.IsEditing())
	assert.Equal(t, "", tp.GetTasks()[0].CronExpr,
		"switching to none clears the stored cron")
	dirty := tp.ConsumeDirty()
	require.Len(t, dirty, 1)
	require.NotNil(t, dirty[0].Update.CronExpr)
	assert.Equal(t, "", *dirty[0].Update.CronExpr,
		"shedding the cron trigger rides an empty cron_expr on the patch")
}

// TestTaskPaneEditUntouchedSavePreservesWatchWhitespace is the watch-trigger
// twin: a stored WatchCmd with surrounding whitespace (legacy data / a
// hand-edited tasks.json — the CLI trims on add/update) must round-trip
// unchanged on an untouched save, because triggerValues trims and the
// byte-based DiffTask would otherwise emit a spurious watch_cmd patch carrying
// the trimmed value.
func TestTaskPaneEditUntouchedSavePreservesWatchWhitespace(t *testing.T) {
	stored := "  tail -F /var/log/syslog  "
	tp := NewTaskPane()
	tp.SetSize(80, 24)
	tp.SetTasks([]task.Task{{
		ID:          "wt",
		Name:        "watcher",
		Prompt:      "react",
		WatchCmd:    stored,
		ProjectPath: newGitRepo(t),
		Program:     "claude",
		Enabled:     true,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // edit mode
	require.True(t, tp.IsEditing())

	tabTo(tp, taskFocusCount-1) // Save
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	require.False(t, tp.IsEditing())
	assert.Equal(t, "", tp.editError)
	tasks := tp.GetTasks()
	require.Len(t, tasks, 1)
	assert.Equal(t, stored, tasks[0].WatchCmd,
		"an untouched watch command must round-trip its stored bytes verbatim, "+
			"including surrounding whitespace")
	assert.Empty(t, tp.ConsumeDirty(),
		"an untouched watch must not ride the patch — the bug emitted a trimmed watch_cmd")
}

// TestTaskPaneEditGenuineWatchChangeDoesPatch is the control for the watch arm:
// editing the watch command and saving must still emit a watch_cmd patch with
// the new (trimmed) value.
func TestTaskPaneEditGenuineWatchChangeDoesPatch(t *testing.T) {
	tp := NewTaskPane()
	tp.SetSize(80, 24)
	tp.SetTasks([]task.Task{{
		ID:          "wt",
		Name:        "watcher",
		Prompt:      "react",
		WatchCmd:    "tail -F /old",
		ProjectPath: newGitRepo(t),
		Program:     "claude",
		Enabled:     true,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // edit mode
	require.True(t, tp.IsEditing())

	// Walk to the watch field, replace its value with a new command.
	tabTo(tp, taskFocusTriggerValue)
	// Clear and retype. The watch input is a plain textinput; backspace the
	// existing value then type the new one.
	for range "tail -F /old" {
		tp.HandleKeyPress(keyType(tea.KeyBackspace))
	}
	for _, r := range "tail -F /new" {
		tp.HandleKeyPress(keyRunes(string(r)))
	}
	tabTo(tp, taskFocusCount-1-taskFocusTriggerValue) // Save
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	require.False(t, tp.IsEditing())
	assert.Equal(t, "tail -F /new", tp.GetTasks()[0].WatchCmd,
		"a genuine watch edit rewrites the stored value")
	dirty := tp.ConsumeDirty()
	require.Len(t, dirty, 1)
	require.NotNil(t, dirty[0].Update.WatchCmd)
	assert.Equal(t, "tail -F /new", *dirty[0].Update.WatchCmd)
}

// TestPreservedCronAndWatchHelpers unit-tests the pure helpers directly,
// covering the corner cases the end-to-end tests don't reach (empty stored,
// trigger-shed, Custom) without the form/keypress machinery.
func TestPreservedCronAndWatchHelpers(t *testing.T) {
	// preservedCron
	assert.Equal(t, "5 4 * * *", preservedCron("", "5 4 * * *"),
		"empty stored (new/none task switched to cron) takes the generated value")
	assert.Equal(t, "05 04 * * *", preservedCron("05 04 * * *", "5 4 * * *"),
		"non-canonical-but-equivalent stored is preserved verbatim")
	assert.Equal(t, "5 5 * * *", preservedCron("0 9 * * *", "5 5 * * *"),
		"a genuinely different schedule uses the generated value")
	assert.Equal(t, "", preservedCron("0 9 * * *", ""),
		"shedding the cron trigger clears it (generated is \"\")")
	assert.Equal(t, "0 9 * * 7", preservedCron("0 9 * * 7", "0 9 * * 0"),
		"dow-7 stored spelling is preserved against its canonical Sunday-0 form")
	assert.Equal(t, "  0 9 * * 1-5  ", preservedCron("  0 9 * * 1-5  ", "0 9 * * 1-5"),
		"a padded Custom cron is preserved verbatim when the picker trims on the way out (#8604)")

	// preservedWatch
	assert.Equal(t, "tail -F x", preservedWatch("", "tail -F x"),
		"empty stored (new watch) takes the generated value")
	assert.Equal(t, "  tail -F x  ", preservedWatch("  tail -F x  ", "tail -F x"),
		"whitespace-only-different stored watch is preserved verbatim")
	assert.Equal(t, "tail -F y", preservedWatch("tail -F x", "tail -F y"),
		"a genuinely changed watch uses the generated value")
	assert.Equal(t, "", preservedWatch("tail -F x", ""),
		"shedding the watch trigger clears it (generated is \"\")")
}

// TestTaskPaneEditUntouchedSaveMidScheduleStaysCanonical pins a weekly whose
// display order (Mon-first) differs from the cron field's sorted order
// (Sun-first): Sun+Sat seeds the picker, and an untouched save must preserve the
// stored spelling rather than rewrite to the picker's display-order
// regeneration. The comparison goes through ParseCron on both sides, which
// normalizes weekday order, so this holds for any day combination.
func TestTaskPaneEditUntouchedSaveMidScheduleStaysCanonical(t *testing.T) {
	for _, c := range []string{"0 9 * * 6,0", "0 9 * * 0,6"} {
		t.Run(c, func(t *testing.T) {
			require.NoError(t, task.ValidateCronExpr(c))
			tp := NewTaskPane()
			tp.SetSize(80, 24)
			tp.SetTasks([]task.Task{{
				ID:          "wk",
				Name:        "weekend",
				Prompt:      "do it",
				CronExpr:    c,
				ProjectPath: newGitRepo(t),
				Program:     "claude",
				Enabled:     true,
			}})
			tp.SetFocus(true)
			tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})
			require.True(t, tp.IsEditing())
			tabTo(tp, taskFocusCount-1)
			tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})
			require.False(t, tp.IsEditing())
			assert.Equal(t, c, tp.GetTasks()[0].CronExpr,
				"weekend weekly must round-trip regardless of day-field order")
			assert.Empty(t, tp.ConsumeDirty())
		})
	}
}
