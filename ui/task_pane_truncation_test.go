package ui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/schedule"
	"github.com/sachiniyer/agent-factory/task"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Regression coverage for the truncating-CharLimit bug in the task edit form
// and schedule picker. bubbles textinput.SetValue silently clips a seeded value
// to CharLimit, so opening the edit form on a task whose cron/watch/path/name
// (etc.) exceeded the field's CharLimit loaded a corrupted copy, and pressing
// Enter wrote the truncated value back even when the user never touched the
// field. The same pattern had already been removed from config_pane.go; these
// tests pin the same guarantee for the task editor and the schedule picker's
// raw-cron input.

// longCronRepro is the exact 74-character, fully valid cron from the bug
// report. Its 64-rune prefix ("...15 * 01,02,03,0") is itself a syntactically
// valid 5-field cron, so the truncating CharLimit let the save through and
// silently dropped runs Thu–Sun. Exceeds the picker's old raw CharLimit of 64.
const longCronRepro = "0,5,10,15,20,25,30,35,40,45,50,55 0,4,8,12,16,20 15 * 01,02,03,04,05,06,07"

// repeatStr builds a string of at least minLen runes by repeating sep-delimited
// occurrences of seed. Used to exceed each field's former CharLimit (name/host/
// target 64, watch/path 256) with a value that is still a plausible stored value.
func repeatStr(seed string, minLen int) string {
	var b strings.Builder
	for b.Len() < minLen {
		if b.Len() > 0 {
			b.WriteByte('-')
		}
		b.WriteString(seed)
	}
	return b.String()
}

// TestTaskPaneEditFormSeedsLongFieldsWithoutTruncation is the direct pin: every
// textinput that used to carry a truncating CharLimit must now seed a stored
// value longer than that limit verbatim. The old CharLimits were name/host/target
// 64, watch/path 256. This is the seeding contract alone, which is where the
// corruption originated — re-adding any CharLimit would fail here.
func TestTaskPaneEditFormSeedsLongFieldsWithoutTruncation(t *testing.T) {
	longName := repeatStr("task-name-segment", 80) // > 64
	longWatch := repeatStr("watch-cmd-token", 280) // > 256
	longHost := repeatStr("host-segment", 80)      // > 64
	longTarget := repeatStr("target-segment", 80)  // > 64
	longPath := repeatStr("/deep/nested/dir", 280) // > 256
	longPrompt := repeatStr("prompt segment", 300) // textarea, was CharLimit 0 (unaffected)

	tp := NewTaskPane()
	tsk := task.Task{
		ID:            "abc",
		Name:          longName,
		Prompt:        longPrompt,
		WatchCmd:      longWatch,
		Host:          longHost,
		TargetSession: longTarget,
		ProjectPath:   longPath,
		CronExpr:      longCronRepro,
		Enabled:       true,
	}
	tp.initForm(&tsk, "")

	assert.Equal(t, longName, tp.editName.Value(), "long Name must seed without truncation")
	assert.Equal(t, longPrompt, tp.editPrompt.Value(), "Prompt must seed without truncation (no CharLimit)")
	assert.Equal(t, longWatch, tp.editWatch.Value(), "long WatchCmd must seed without truncation (>256)")
	assert.Equal(t, longHost, tp.editHost.Value(), "long Host must seed without truncation (>64)")
	assert.Equal(t, longTarget, tp.editTarget.Value(), "long TargetSession must seed without truncation (>64)")
	assert.Equal(t, longPath, tp.editPath.Value(), "long ProjectPath must seed without truncation (>256)")
}

// TestSchedulePickerSeedRoundTripsLongCustomCron unit-tests the picker's seed
// path directly: a Custom schedule whose raw expression exceeds the old 64-rune
// CharLimit must load intact into the raw input, round-trip through Cron(), and
// validate. Before the fix, seed's p.raw.SetValue(sc.Raw) clipped to 64 runes —
// and when the clip landed mid-token validate() refused the save with an
// "invalid cron" error for a field the user never edited.
func TestSchedulePickerSeedRoundTripsLongCustomCron(t *testing.T) {
	require.NoError(t, task.ValidateCronExpr(longCronRepro),
		"precondition: the long cron must be valid")
	require.Greater(t, len([]rune(longCronRepro)), 64,
		"precondition: the cron must exceed the old 64-rune CharLimit")

	p := newSchedulePicker()
	p.seed(schedule.Schedule{Type: schedule.Custom, Raw: longCronRepro})

	assert.Equal(t, schedule.Custom, p.kind())
	assert.Equal(t, longCronRepro, p.raw.Value(),
		"seed must load the full expression, not the 64-rune prefix")
	assert.Equal(t, longCronRepro, p.Cron(),
		"Cron() must regenerate the full seeded expression")
	assert.Equal(t, "", p.validate(),
		"the full expression is valid, so the picker must accept it")
}

// TestTaskPaneEditSaveRoundTripsLongCronUntouched is the end-to-end repro from
// the bug report: open edit mode on a task stored with longCronRepro and press
// Enter via a real KeyEnter without touching any field. The stored cron must
// be preserved byte-for-byte, and the emitted patch must be empty — an
// untouched trigger must not ride the patch (the property commit 69db1703
// pinned for the triggerless case). Before the fix the cron was clipped to 64
// runes and the patch carried the truncated value, silently dropping Thu–Sun.
func TestTaskPaneEditSaveRoundTripsLongCronUntouched(t *testing.T) {
	require.NoError(t, task.ValidateCronExpr(longCronRepro))
	tp := NewTaskPane()
	tp.SetTasks([]task.Task{{
		ID:          "abc",
		Name:        "dense-schedule",
		Prompt:      "do it",
		CronExpr:    longCronRepro,
		ProjectPath: newGitRepo(t),
		Program:     "claude",
		Enabled:     true,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // enter edit mode
	require.True(t, tp.IsEditing())
	// The schedule picker must have seeded the full long expression (it parses
	// to a Custom schedule), not a 64-rune clip — this is the seeding the save
	// below reads back through triggerValues().
	assert.Equal(t, longCronRepro, tp.schedule.raw.Value(),
		"entering edit mode must seed the full long cron into the picker's raw input")
	assert.Equal(t, longCronRepro, tp.schedule.Cron(),
		"the picker's generated cron must round-trip the seeded expression")

	// Walk straight to Save and submit without editing any field.
	tabTo(tp, taskFocusCount-1)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	assert.False(t, tp.IsEditing(), "save must exit edit mode")
	assert.Equal(t, "", tp.editError, "a valid long cron must not trip validation")
	tasks := tp.GetTasks()
	if assert.Len(t, tasks, 1) {
		assert.Equal(t, longCronRepro, tasks[0].CronExpr,
			"an untouched long cron must round-trip intact (was clipped to 64 runes)")
	}
	// A no-op save emits no patch: every field is unchanged, so DiffTask drops
	// it. The bug emitted a patch here carrying the TRUNCATED cron (a non-empty
	// DiffTask because the clipped value differed from the original); an empty
	// dirty set proves no corrupting write is queued.
	dirty := tp.ConsumeDirty()
	assert.Empty(t, dirty, "a no-op save must emit no patch — the bug emitted one carrying the truncated cron")
}
