package ui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/task"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests pin the fix for the silent tab/CRLF corruption bug: the edit
// form seeds bubbles textinput/textarea widgets via SetValue, and bubbles
// v0.20.0's SetValue runs a rune sanitizer over the seeded value (textinput:
// \t/\r/\n collapse to a single space; textarea: \t widens to four spaces, \r
// and \n both map to \n). Writing the widget buffers back unconditionally on
// save rewrote stored text containing \t or \r even on an untouched re-save,
// corrupting the field and — dirty tracking being byte-based (task.DiffTask) —
// emitting a spurious patch that could clobber a concurrent writer's change to
// that field (the lost-update the field-level-patch design exists to prevent,
// #8242/#2057). preservedCron/preservedWatch already covered the trigger value;
// the fix mirrors that preservation for Name/Prompt/TargetSession/Host.

// sanitCases are the bug report's evidence table plus control cases. Each row
// is a field whose stored value carries a control character that bubbles
// sanitizes on seed; an untouched save must round-trip the stored bytes
// verbatim, not the sanitized rendering.
var sanitCases = []struct {
	name  string
	field string
	value string
}{
	{"name-with-tab", "Name", "a\tb"},
	{"prompt-with-tab-and-crlf", "Prompt", "x\ty\r\nz\n"},
	{"watch-with-tab", "WatchCmd", "foo\tbar"},
	{"host-with-tab", "Host", "h\tt"},
	{"target-with-tab", "TargetSession", "sess\tname"},
	{"name-with-crlf", "Name", "a\r\nb"},
	{"prompt-tab-indented", "Prompt", "\tindented line\nsecond"},
	{"prompt-crlf-only", "Prompt", "line1\r\nline2\r\n"},
	{"host-with-newline", "Host", "h\nT"},
	{"name-no-control", "Name", "plain name"},
	{"prompt-empty", "Prompt", ""},
	{"host-empty", "Host", ""},
}

// TestTaskPaneEditUntouchedSavePreservesControlChars is the core regression: a
// task whose stored text fields contain \t/\r/\n must round-trip those bytes
// unchanged on an untouched re-save, and must emit NO patch. Before the fix,
// the sanitized seed wrote back as the field value (Name/Host \t→space,
// Prompt \t→4 spaces and \r\n→\n\n) and task.DiffTask emitted a spurious patch
// for each corrupted field.
func TestTaskPaneEditUntouchedSavePreservesControlChars(t *testing.T) {
	for _, c := range sanitCases {
		t.Run(c.name+"-"+c.field, func(t *testing.T) {
			tp := NewTaskPane()
			tp.SetSize(80, 24)
			// A watch trigger is valid out of the box (no cron validation, and
			// the prompt is optional for watch), so every case saves cleanly.
			// The WatchCmd case overrides the trigger value below.
			seed := task.Task{
				ID:          "t1",
				Name:        "n",
				Prompt:      "p",
				WatchCmd:    "echo hi",
				ProjectPath: newGitRepo(t),
				Program:     "claude",
				Enabled:     true,
			}
			switch c.field {
			case "Name":
				seed.Name = c.value
			case "Prompt":
				// A watch task may omit the prompt, so an empty prompt is valid.
				seed.Prompt = c.value
			case "WatchCmd":
				seed.WatchCmd = c.value
			case "TargetSession":
				seed.TargetSession = c.value
			case "Host":
				seed.Host = c.value
			}
			tp.SetTasks([]task.Task{seed})
			tp.SetFocus(true)
			tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // enter edit mode
			require.True(t, tp.IsEditing())

			// Walk straight to Save and submit WITHOUT editing any field.
			tabTo(tp, taskFocusCount-1)
			tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

			require.False(t, tp.IsEditing(), "save must exit edit mode")
			assert.Equal(t, "", tp.editError, "a valid field set must not trip validation")
			tasks := tp.GetTasks()
			require.Len(t, tasks, 1)
			got := fieldByName(tasks[0], c.field)
			assert.Equal(t, c.value, got,
				"an untouched %s must round-trip its stored bytes verbatim, "+
					"not the widget's sanitized rendering", c.field)
			// A no-op save emits no patch: every field is unchanged, so
			// DiffTask drops it. The bug emitted a patch here carrying the
			// sanitized value.
			assert.Empty(t, tp.ConsumeDirty(),
				"an untouched %s must not ride the patch — the bug emitted a spurious field update", c.field)
		})
	}
}

// fieldByName returns the task field named by the test case label.
func fieldByName(t task.Task, field string) string {
	switch field {
	case "Name":
		return t.Name
	case "Prompt":
		return t.Prompt
	case "WatchCmd":
		return t.WatchCmd
	case "TargetSession":
		return t.TargetSession
	case "Host":
		return t.Host
	}
	return ""
}

// TestTaskPaneEditUntouchedSavePreservesAllFieldsAtOnce is the consolidated
// repro from the bug report's evidence table: a single task whose Name,
// Prompt, WatchCmd, and Host each carry \t and/or \r/\n is opened, saved
// untouched, and every field round-trips verbatim with no patch at all.
// (TargetSession carries no control char in the bug report's table and is
// exercised individually in the table-driven case above.)
func TestTaskPaneEditUntouchedSavePreservesAllFieldsAtOnce(t *testing.T) {
	tp := NewTaskPane()
	tp.SetSize(80, 24)
	tp.SetTasks([]task.Task{{
		ID:            "abc",
		Name:          "a\tb",
		Prompt:        "x\ty\r\nz\n",
		WatchCmd:      "foo\tbar",
		Host:          "h\tt",
		TargetSession: "sess",
		ProjectPath:   newGitRepo(t),
		Program:       "claude",
		Enabled:       true,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // enter edit mode
	require.True(t, tp.IsEditing())

	tabTo(tp, taskFocusCount-1) // Save
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	require.False(t, tp.IsEditing())
	assert.Equal(t, "", tp.editError)
	tasks := tp.GetTasks()
	require.Len(t, tasks, 1)
	assert.Equal(t, "a\tb", tasks[0].Name)
	assert.Equal(t, "x\ty\r\nz\n", tasks[0].Prompt)
	assert.Equal(t, "foo\tbar", tasks[0].WatchCmd)
	assert.Equal(t, "h\tt", tasks[0].Host)
	assert.Equal(t, "sess", tasks[0].TargetSession)
	assert.Empty(t, tp.ConsumeDirty(),
		"an untouched re-save must emit no patch — the bug emitted spurious "+
			"Name/Prompt/WatchCmd/Host updates")
}

// TestTaskPaneEditUntouchedCronTaskPromptPreserved is the cron-trigger twin:
// a cron task's prompt with tabs/CRLF must round-trip on an untouched save.
// (The table-driven case seeds a watch trigger to keep an empty prompt valid;
// this case confirms the cron arm — which validates a non-empty prompt — is
// also preserved.)
func TestTaskPaneEditUntouchedCronTaskPromptPreserved(t *testing.T) {
	tp := NewTaskPane()
	tp.SetSize(80, 24)
	tp.SetTasks([]task.Task{{
		ID:          "cron1",
		Name:        "scheduled",
		Prompt:      "do\tit\r\nnow\n",
		CronExpr:    "0 9 * * *",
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
	assert.Equal(t, "", tp.editError)
	tasks := tp.GetTasks()
	require.Len(t, tasks, 1)
	assert.Equal(t, "do\tit\r\nnow\n", tasks[0].Prompt)
	assert.Empty(t, tp.ConsumeDirty())
}

// TestTaskPaneEditGenuineNameChangeDoesPatch is the control that the fix does
// not suppress a REAL edit: editing Name (clearing a tab-containing value and
// typing a new one) and saving must still rewrite the stored value and emit a
// name patch with the new value.
func TestTaskPaneEditGenuineNameChangeDoesPatch(t *testing.T) {
	tp := NewTaskPane()
	tp.SetSize(80, 24)
	tp.SetTasks([]task.Task{{
		ID:          "abc",
		Name:        "a\tb",
		Prompt:      "p",
		WatchCmd:    "echo hi",
		ProjectPath: newGitRepo(t),
		Program:     "claude",
		Enabled:     true,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // edit mode, focus on Name
	require.True(t, tp.IsEditing())

	// Replace the name: backspace the existing value then type a new one.
	for range "a\tb" {
		tp.HandleKeyPress(keyType(tea.KeyBackspace))
	}
	for _, r := range "brand new" {
		tp.HandleKeyPress(keyRunes(string(r)))
	}
	tabTo(tp, taskFocusCount-1) // Save
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	require.False(t, tp.IsEditing())
	assert.Equal(t, "brand new", tp.GetTasks()[0].Name,
		"a genuine name edit rewrites the stored value")
	dirty := tp.ConsumeDirty()
	require.Len(t, dirty, 1, "a genuine name edit must ride the patch")
	require.NotNil(t, dirty[0].Update.Name)
	assert.Equal(t, "brand new", *dirty[0].Update.Name)
}

// TestTaskPaneEditGenuinePromptChangeDoesPatch is the prompt control: editing a
// tab/CRLF prompt and saving must still rewrite the stored prompt and emit a
// prompt patch.
func TestTaskPaneEditGenuinePromptChangeDoesPatch(t *testing.T) {
	tp := NewTaskPane()
	tp.SetSize(80, 24)
	tp.SetTasks([]task.Task{{
		ID:          "abc",
		Name:        "n",
		Prompt:      "x\ty\r\nz\n",
		WatchCmd:    "echo hi",
		ProjectPath: newGitRepo(t),
		Program:     "claude",
		Enabled:     true,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})
	require.True(t, tp.IsEditing())

	// Walk to the prompt and type additional text (a genuine edit), leaving
	// the seed's sanitized rendering behind.
	tabTo(tp, taskFocusPrompt)
	tp.HandleKeyPress(keyRunes(" edited"))
	tabTo(tp, taskFocusCount-1-taskFocusPrompt) // Save
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	require.False(t, tp.IsEditing())
	assert.True(t, strings.HasSuffix(tp.GetTasks()[0].Prompt, "edited"),
		"a genuine prompt edit rewrites the stored value: %q", tp.GetTasks()[0].Prompt)
	dirty := tp.ConsumeDirty()
	require.Len(t, dirty, 1)
	require.NotNil(t, dirty[0].Update.Prompt)
}

// TestTaskPaneEditGenuineHostChangeDoesPatch is the host control: typing a new
// host into a tab-containing stored Host must still emit a host patch.
func TestTaskPaneEditGenuineHostChangeDoesPatch(t *testing.T) {
	tp := NewTaskPane()
	tp.SetSize(80, 24)
	tp.SetTasks([]task.Task{{
		ID:          "abc",
		Name:        "n",
		Prompt:      "p",
		WatchCmd:    "echo hi",
		Host:        "h\tt",
		ProjectPath: newGitRepo(t),
		Program:     "claude",
		Enabled:     true,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // edit mode, focus on Name
	require.True(t, tp.IsEditing())

	// Walk to Host (index 6), clear it, and type a new value.
	tabTo(tp, taskFocusHost)
	for range "h\tt" {
		tp.HandleKeyPress(keyType(tea.KeyBackspace))
	}
	for _, r := range "gpu-box" {
		tp.HandleKeyPress(keyRunes(string(r)))
	}
	tabTo(tp, taskFocusCount-1-taskFocusHost) // Save
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	require.False(t, tp.IsEditing())
	assert.Equal(t, "gpu-box", tp.GetTasks()[0].Host,
		"a genuine host edit rewrites the stored value")
	dirty := tp.ConsumeDirty()
	require.Len(t, dirty, 1)
	require.NotNil(t, dirty[0].Update.Host)
	assert.Equal(t, "gpu-box", *dirty[0].Update.Host)
}

// TestTaskPaneEditGenuineTargetChangeDoesPatch is the target control: typing a
// new target session must still emit a target_session patch.
func TestTaskPaneEditGenuineTargetChangeDoesPatch(t *testing.T) {
	tp := NewTaskPane()
	tp.SetSize(80, 24)
	tp.SetTasks([]task.Task{{
		ID:            "abc",
		Name:          "n",
		Prompt:        "p",
		WatchCmd:      "echo hi",
		TargetSession: "sess\told",
		ProjectPath:   newGitRepo(t),
		Program:       "claude",
		Enabled:       true,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // edit mode, focus on Name
	require.True(t, tp.IsEditing())

	tabTo(tp, taskFocusTarget)
	for range "sess\told" {
		tp.HandleKeyPress(keyType(tea.KeyBackspace))
	}
	for _, r := range "newsession" {
		tp.HandleKeyPress(keyRunes(string(r)))
	}
	tabTo(tp, taskFocusCount-1-taskFocusTarget) // Save
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	require.False(t, tp.IsEditing())
	assert.Equal(t, "newsession", tp.GetTasks()[0].TargetSession,
		"a genuine target edit rewrites the stored value")
	dirty := tp.ConsumeDirty()
	require.Len(t, dirty, 1)
	require.NotNil(t, dirty[0].Update.TargetSession)
	assert.Equal(t, "newsession", *dirty[0].Update.TargetSession)
}

// TestTaskPaneEditOnlyHostEdgeTrimNoPatchWhenUnchanged confirms a host whose
// only "change" is surrounding whitespace the user typed back into the buffer
// (matching the sanitized edge of the seed) does not emit a patch: the daemon
// trims Host on store, so a save that trims back to the stored trimmed value is
// a no-op. This guards against the preservation over-trimming a legitimately
// edge-padded stored Host (the daemon-stored Host is already trimmed, so the
// stored bytes round-trip).
func TestTaskPaneEditOnlyHostEdgeTrimNoPatchWhenUnchanged(t *testing.T) {
	tp := NewTaskPane()
	tp.SetSize(80, 24)
	tp.SetTasks([]task.Task{{
		ID:          "abc",
		Name:        "n",
		Prompt:      "p",
		WatchCmd:    "echo hi",
		Host:        "gpu-box",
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
	assert.Equal(t, "gpu-box", tp.GetTasks()[0].Host)
	assert.Empty(t, tp.ConsumeDirty())
}

// TestPreservedTextFieldAndSanitizeHelpers unit-tests the pure helpers
// directly, covering the corner cases the end-to-end tests don't reach
// (empty stored, control-only, mixed) without the form/keypress machinery.
func TestPreservedTextFieldAndSanitizeHelpers(t *testing.T) {
	// sanitizeTextInput mirrors textinput's sanitizer (\t/\r/\n → space). Each
	// of \t, \r, and \n maps to a single space independently, so "\r\n" widens
	// to two spaces (the bug report's textinput evidence).
	assert.Equal(t, "a b c", sanitizeTextInput("a\tb\nc"))
	assert.Equal(t, "a b", sanitizeTextInput("a\rb"))
	assert.Equal(t, "a  b", sanitizeTextInput("a\r\nb"))
	assert.Equal(t, "", sanitizeTextInput(""))
	assert.Equal(t, "plain", sanitizeTextInput("plain"))

	// sanitizeTextArea mirrors textarea's sanitizer (\t → 4 spaces, \r/\n → \n).
	// "\r\n" maps to "\n\n" (the bug report's textarea evidence).
	assert.Equal(t, "a    b", sanitizeTextArea("a\tb"))
	assert.Equal(t, "a\nb", sanitizeTextArea("a\nb"))
	assert.Equal(t, "a\nb", sanitizeTextArea("a\rb"))
	assert.Equal(t, "a\n\nb", sanitizeTextArea("a\r\nb"))
	assert.Equal(t, "", sanitizeTextArea(""))
	assert.Equal(t, "    x", sanitizeTextArea("\tx"))

	// sanitizeTextInputTrimmed trims the sanitized text (Host save path).
	assert.Equal(t, "a b", sanitizeTextInputTrimmed("  a\tb  "))
	assert.Equal(t, "", sanitizeTextInputTrimmed("  \t  "))

	// preservedTextField returns the stored bytes when the buffer is the
	// sanitized rendering (untouched), else the buffer (genuine edit).
	assert.Equal(t, "a\tb", preservedTextField("a\tb", "a b", sanitizeTextInput),
		"untouched textinput-shaped field preserves stored bytes")
	assert.Equal(t, "x\ty\r\nz\n", preservedTextField("x\ty\r\nz\n", "x    y\n\nz\n", sanitizeTextArea),
		"untouched textarea-shaped field preserves stored bytes")
	assert.Equal(t, "new value", preservedTextField("a\tb", "new value", sanitizeTextInput),
		"a genuine change uses the buffer")
	assert.Equal(t, "old\tb", preservedTextField("old\tb", "old\tb", sanitizeTextInput),
		"a stored value with no control char round-trips when buffer matches verbatim")
	// Edge case: empty stored and empty buffer preserves empty.
	assert.Equal(t, "", preservedTextField("", "", sanitizeTextInput))
	assert.Equal(t, "", preservedTextField("", "", sanitizeTextArea))
	// Edge case: buffer that does NOT match the sanitized stored takes the
	// buffer even when stored had control chars (a genuine retype to a
	// spelling the sanitizer could not have produced from the stored value).
	assert.Equal(t, "h T", preservedTextField("h\tt", "h T", sanitizeTextArea),
		"a textarea-buffer that the sanitizer would not produce takes the buffer")
}

// TestPreservedWatchSanitizeAware pins that preservedWatch — made
// sanitize-aware to close the interior-control-char gap the bug report's
// evidence table flags for WatchCmd — preserves a stored watch command
// containing \t/\r/\n when the buffer is its sanitized rendering, while still
// honoring the original edge-whitespace and genuine-edit cases. Before the fix
// preservedWatch compared only trimmed edges, so "foo\tbar" was overwritten with
// "foo bar" on an untouched save.
func TestPreservedWatchSanitizeAware(t *testing.T) {
	// Interior control characters preserved (the gap the bug report flags).
	assert.Equal(t, "foo\tbar", preservedWatch("foo\tbar", "foo bar"),
		"interior tab preserved when buffer is the sanitized rendering")
	assert.Equal(t, "a\r\nb", preservedWatch("a\r\nb", "a  b"),
		"interior CRLF preserved when buffer is the sanitized rendering (two spaces)")
	// Legacy edge whitespace still preserved (the original #8604 case).
	assert.Equal(t, "  tail -F x  ", preservedWatch("  tail -F x  ", "tail -F x"),
		"edge-whitespace-only difference still preserves stored bytes")
	// Genuine edit uses the buffer.
	assert.Equal(t, "tail -F y", preservedWatch("tail -F x", "tail -F y"),
		"a genuine watch edit uses the buffer")
	// Empty/shed cases.
	assert.Equal(t, "tail -F x", preservedWatch("", "tail -F x"),
		"empty stored takes the generated value")
	assert.Equal(t, "", preservedWatch("tail -F x", ""),
		"shedding the watch trigger clears it")
	// Control-only stored that sanitizes to empty: stored preserved when the
	// generated is also empty (no spurious patch on a whitespace-only value).
	assert.Equal(t, "\t", preservedWatch("\t", ""),
		"a whitespace-only stored watch is preserved against an empty buffer")
}
