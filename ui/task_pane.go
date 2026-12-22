package ui

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/schedule"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"

	"github.com/charmbracelet/bubbles/runeutil"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// programDefaultLabel is the selector option that resolves to an empty Program
// string (the daemon then falls back to the user's configured default_program).
const programDefaultLabel = "Use config default"

// watchRunNowRefusal explains why "run now" is unavailable on a watch task.
// Both surfaces that accept r (the list and the editor) report it, so it lives
// in one place rather than drifting between them.
const watchRunNowRefusal = "Watch tasks run on output, not manually."

// taskPlaceholderStyle renders form placeholders faint so an example (the
// cron "e.g. 0 9 * * 1-5") can never be mistaken for a typed value.
var taskPlaceholderStyle = lipgloss.NewStyle().
	Foreground(activeTheme.InkMuted)

// taskFormMoreStyle dims the ↑/↓ markers flagging fields scrolled out of a
// height-clamped edit form (#1098).
var taskFormMoreStyle = lipgloss.NewStyle().Foreground(activeTheme.InkMuted)

// Edit-form focus stops, in tab order. The form is grouped: Essentials
// (name, trigger, prompt) then Delivery (target session, on-complete, max
// runs, path, program).
// The trigger is a two-step stop: a cron|watch|none type selector followed by
// the matching value input — only the selected trigger's field is shown, which
// makes the at-most-one-trigger contract (#782) structural instead of a
// validation error.
const (
	taskFocusName         = iota
	taskFocusTrigger      // trigger-type selector: cron | watch | none (edit only)
	taskFocusTriggerValue // cron expression or watch command, per the selector
	taskFocusPrompt
	taskFocusTarget
	taskFocusDeliver    // delivery mode: prompt | mail (task/deliver.go)
	taskFocusOnComplete // spawned-session lifecycle: keep | archive | kill (#2595)
	taskFocusMaxRuns    // watch-task in-flight session cap (#4180)
	taskFocusHost       // listed host sessions are placed on (#5571 W6.3)
	taskFocusPath
	taskFocusProgram
	taskFocusSave
	taskFocusCount
)

// editTriggerKind is the form's trigger-type selection. It is the trigger's
// own state — not derivable from the two value buffers, whose contents persist
// across selection changes and can describe a trigger the task does not have.
type editTriggerKind int

const (
	editTriggerCron editTriggerKind = iota
	editTriggerWatch
	editTriggerNone
)

// TaskPane renders an inline task editor in the right pane.
type TaskPane struct {
	showActions bool
	unavailable string
	tasks       []task.Task
	selectedIdx int

	// Edit mode
	editing    bool
	editName   textinput.Model
	editPrompt textarea.Model
	// Trigger state: editTrigger selects which trigger kind — and so which of
	// the two value buffers — is shown, edited, and saved. "none" exists
	// because a task can genuinely have no trigger (a disabled draft,
	// task.ValidateTrigger): without it the form could only display such a
	// task as a cron task, and the picker's reset defaults (daily 9:00) were
	// silently written back on save (#8128). It is offered only in edit mode —
	// a new task is armed on create, which requires a trigger — and saving it
	// requires the task be disabled, which validateForm enforces.
	// Both buffers stay alive so flipping the selector back and forth never
	// loses typed input; save resolves to at most one via triggerValues.
	editTrigger editTriggerKind
	// schedule is the friendly cron-free picker that replaces the raw-cron
	// input for a time trigger (#2057). It owns the generated cron; editWatch
	// stays the plain command input for a watch trigger.
	schedule   *schedulePicker
	editWatch  textinput.Model
	editTarget textinput.Model
	// editMaxRuns is the watch-task concurrency-cap input (#4180): a plain text
	// input like Target, rendered only while the shape can carry a cap
	// (task.CapApplies) — otherwise its row carries the reason instead.
	editMaxRuns textinput.Model
	// editHost is the listed host the task's sessions are placed on, by NAME. Free
	// text rather than a picker: the store refuses a name outside the global host
	// list with the same message every surface gives, so a typo cannot be saved.
	editHost textinput.Model
	editPath textinput.Model
	// Program selector state. editProgramOptions is the list of choices shown
	// inline (index 0 is always the "use config default" entry, followed by
	// tmux.SupportedPrograms, optionally followed by a trailing keep option
	// preserving a stored value the local binary does not recognize — see
	// setProgramFromValue). Per-task Program is restricted to the agent enum
	// (#658); per-task paths-with-flags are out of scope.
	editProgramOptions []string
	editProgramIdx     int
	// Spawned-session lifecycle selector state (#2595). editOnCompleteOptions
	// is task.OnCompleteValues() verbatim — the SERVED order, least destructive
	// first — rather than a copy, so a verb added there reaches this picker with
	// no change here (the #1970 rule: a surface must not carry its own copy of an
	// enum the daemon owns).
	editOnCompleteOptions []string
	editOnCompleteIdx     int
	// editDeliverMail is the delivery-mode toggle: false types the prompt
	// (the default), true stores it as af mail (task.DeliverMail).
	editDeliverMail bool
	editError       string // last validation error shown to the user
	editErrorField  int    // focus stop the error is rendered under (-1 = none)
	// listNotice is the list-mode counterpart of editError: edit mode hangs a
	// validation message under the offending field, but list mode has no
	// fields, so a refused action (r on a watch task) reported nothing and the
	// key looked dead (#2137). The notice renders just above the hint row and
	// clears on the next keypress, so it reads as feedback for one action
	// rather than a stale error.
	listNotice string
	focusIndex int
	// formScroll is the edit form's line offset when the pane is shorter than
	// the rendered form (#1098): renderEditMode windows the form so the
	// focused field stays in view instead of clipping off the top.
	formScroll int

	// Create mode
	creating   bool
	createPath string
	// createDefaultPath is the daemon-host project root the app layer seeds so a
	// remote create form is prefilled with a path on the DAEMON'S host rather
	// than the local cwd (ui/task_path_target.go). Set from m.repoRoot — which
	// in remote mode comes from the daemon's registry, never from a local git
	// probe — on startup and project switch, and cleared on a rescope.
	createDefaultPath string
	pendingCreate     bool
	pendingTrigger    bool
	pendingTriggerID  string

	width, height int
	dirty         bool
	// dirtyIDs records which tasks the user actually edited (toggle/enabled or
	// field edit) since the pane was loaded, keyed by task ID. saveContentPaneState
	// persists ONLY these, so a save can't overwrite an unmodified task whose
	// on-disk copy a concurrent writer (CLI/daemon) changed while the pane was
	// open — the lost-update in #1213. Deletions stay tracked separately in
	// `deleted` (mirrors ConsumeDeleted).
	dirtyIDs map[string]bool
	// originals holds the task record as loaded (keyed by ID) so ConsumeDirty
	// can diff each edited task against the copy the pane started from and emit a
	// FIELD-LEVEL patch (task.DiffTask). Sending only the changed fields — not
	// the whole task — means a save of one field can never clobber a field
	// another writer changed out-of-band while the editor was open (#1700).
	originals map[string]task.Task
	// discardedDrafts names the drafts DiscardDeletedDraft dropped because a
	// save proved their task deleted (#4798), until the app takes them as one
	// notice with TakeDiscardedDraftNotice.
	discardedDrafts []string
	// unconfirmedIDs marks held edits whose save may have landed with only its
	// reply lost (#4824). They stay in dirtyIDs, so the draft is kept and shown,
	// but ConsumeDirty skips them: an automatic save must not re-send a patch
	// the daemon may already hold. A new edit to the task clears the mark.
	// settledDrafts and unconfirmedQuitWarned carry their notices; see
	// task_pane_unconfirmed.go.
	unconfirmedIDs        map[string]bool
	settledDrafts         []string
	unconfirmedQuitWarned bool
	// crossRepoRetargets names edits that a save retargeted out of the active
	// project — the task landed in another repo, so the active-scope reload
	// below drops its row from the pane. draining via
	// TakeCrossRepoRetargetNotice surfaces where it landed instead of the silent
	// drop that invites a re-edit (#1836). See task_pane_crossrepo.go.
	crossRepoRetargets []crossRepoRetarget
	deleted            []task.Task
	hasFocus           bool

	// now is inherited from the owning AutomationsPane and passed to each
	// schedule picker for its custom-cron next-run preview.
	now func() time.Time
}

// NewTaskPane creates a new task pane.
func NewTaskPane() *TaskPane {
	return &TaskPane{now: time.Now}
}

func (s *TaskPane) setNowForTest(now func() time.Time) {
	s.now = now
	if s.schedule != nil {
		s.schedule.now = now
	}
}

// SetSize sets the display dimensions.
func (s *TaskPane) SetSize(width, height int) {
	s.width = width
	s.height = height
}

// The TaskPane's task-list, selection, dirty-tracking, and focus/mode state
// accessors live in task_pane_state.go (SetTasks, GetTasks, SelectTask,
// ConsumeDirty, ConsumeDeleted, IsDirty, focus/mode getters), and the
// list-mode renderer and its row summaries live in task_pane_list.go. This
// file keeps the create/edit form, the String dispatcher, and key handling.

// initForm builds the shared create/edit field set. A nil task initializes an
// empty create form (path prefilled with defaultPath); otherwise the fields
// are seeded from the task being edited.
func (s *TaskPane) initForm(tsk *task.Task, defaultPath string) {
	// NO CharLimit on these text fields: bubbles textinput.SetValue silently
	// truncates to CharLimit, so seeding a stored value longer than the limit
	// corrupted it on open and pressing Enter wrote the clipped value back
	// (config_pane.go documents the same fix/rationale). The store imposes no
	// length cap on any field, so long CLI/web values round-trip intact. maxRuns
	// is exempt: strconv.Itoa(int) is always short, so its CharLimit can't truncate.
	name := textinput.New()
	name.Placeholder = "Task name"
	name.PlaceholderStyle = taskPlaceholderStyle
	name.Focus()

	prompt := textarea.New()
	prompt.ShowLineNumbers = false
	prompt.Prompt = ""
	prompt.Blur()
	prompt.FocusedStyle.CursorLine = lipgloss.NewStyle()
	prompt.FocusedStyle.Placeholder = taskPlaceholderStyle
	prompt.BlurredStyle.Placeholder = taskPlaceholderStyle
	prompt.CharLimit = 0
	prompt.MaxHeight = 0

	// The time trigger is edited through the friendly schedule picker (#2057)
	// rather than a raw-cron field; the picker generates the cron the store
	// still persists. It is seeded below from the task's existing cron.
	picker := newSchedulePicker()
	picker.now = s.now

	watch := textinput.New()
	watch.Placeholder = "Long-running command · one output line triggers one run"
	watch.PlaceholderStyle = taskPlaceholderStyle
	watch.Blur()

	host := textinput.New()
	host.Placeholder = "(repo backend · a name from your hosts list)"
	host.PlaceholderStyle = taskPlaceholderStyle
	host.Blur()

	target := textinput.New()
	target.Placeholder = "(new session per run)"
	target.PlaceholderStyle = taskPlaceholderStyle
	target.Blur()

	maxRuns := textinput.New()
	maxRuns.Placeholder = "0 · unlimited"
	maxRuns.PlaceholderStyle = taskPlaceholderStyle
	maxRuns.CharLimit = 24
	maxRuns.Blur()

	path := textinput.New()
	path.PlaceholderStyle = taskPlaceholderStyle
	path.Blur()

	if tsk != nil {
		name.SetValue(tsk.Name)
		prompt.SetValue(tsk.Prompt)
		watch.SetValue(tsk.WatchCmd)
		target.SetValue(tsk.TargetSession)
		host.SetValue(tsk.Host)
		path.SetValue(tsk.ProjectPath)
		if tsk.MaxConcurrentRuns > 0 {
			// 0 stores as "unlimited" and seeds an empty field — the same
			// empty-means-default convention the target field uses — so only a
			// positive cap is shown as a value.
			maxRuns.SetValue(strconv.Itoa(tsk.MaxConcurrentRuns))
		}
		switch {
		case tsk.IsWatch():
			s.editTrigger = editTriggerWatch
		case strings.TrimSpace(tsk.CronExpr) != "":
			s.editTrigger = editTriggerCron
		default:
			// A task with neither trigger is a draft. It must open as "none",
			// not as the picker's reset defaults — showing it as a daily
			// 9:00 cron is how a save silently WROTE that schedule (#8128).
			s.editTrigger = editTriggerNone
		}
		s.setProgramFromValue(tsk.Program)
		s.setOnCompleteFromValue(tsk.OnComplete)
		s.editDeliverMail = tsk.DeliversMail()
		// Re-open an existing time trigger on its matching preset when the cron
		// maps cleanly; otherwise ParseCron falls back to Custom with the raw
		// expression shown, so nothing is lost (#2057).
		if s.editTrigger == editTriggerCron {
			sc, _ := schedule.ParseCron(tsk.CronExpr)
			picker.seed(sc)
		}
	} else {
		path.SetValue(defaultPath)
		s.editTrigger = editTriggerCron
		s.setProgramFromValue("")
		s.setOnCompleteFromValue("")
		s.editDeliverMail = false
	}

	s.editName = name
	s.editPrompt = prompt
	s.schedule = picker
	s.editWatch = watch
	s.editTarget = target
	s.editMaxRuns = maxRuns
	s.editHost = host
	s.editPath = path
	s.focusIndex = taskFocusName
	s.editError = ""
	s.editErrorField = -1
	s.listNotice = ""
	s.formScroll = 0
}

// EnterCreateMode initializes empty edit fields for creating a new task. An
// empty defaultPath (e.g. the in-pane "n" handler on a fresh pane, or after a
// project switch dropped the remembered path) is seeded so the prefill never
// names a checkout on the wrong host.
//
// Remotely (--daemon-url / W9.7) every project path names a checkout on the
// DAEMON'S host, so this machine's cwd is the wrong machine's path and must
// not be the prefill: the default comes from s.createDefaultPath (the active
// project's repo root, set by the app from m.repoRoot, itself sourced from
// the daemon's registry). An empty seed leaves the field empty for the user
// to type a daemon-side checkout explicitly rather than silently binding the
// task to a directory that does not exist on the daemon, or — when the same
// path exists on both hosts — to a different directory there.
//
// Locally the #924 rationale stands: the cwd is a usually-valid prefill the
// save-time path validation would otherwise reject as empty.
func (s *TaskPane) EnterCreateMode(defaultPath string) {
	if defaultPath == "" {
		if isRemoteTaskTarget() {
			defaultPath = s.createDefaultPath
		} else if cwd, err := os.Getwd(); err == nil {
			defaultPath = cwd
		}
	}
	s.createPath = defaultPath
	s.initForm(nil, defaultPath)
	s.creating = true
	s.hasFocus = true
}

// setProgramFromValue initializes the selector state from a stored Program
// string. An empty value selects "(use config default)"; a value matching a
// SupportedPrograms entry pre-selects that canonical option; any other value
// is preserved verbatim as a trailing keep option so an untouched save
// round-trips it unchanged.
//
// The keep option exists for client/daemon version skew: the daemon is
// upgraded independently of its clients (docs/http-api.md), so a newer daemon
// legitimately stores per-task agent values an older TUI binary's compile-time
// SupportedPrograms list does not contain. Collapsing such a value to the
// "Use config default" sentinel meant an untouched save silently rewrote it to
// "" — durable loss of the task's explicit per-task agent assignment, with a
// spurious program patch the daemon accepted (validation is skipped when the
// merged value is empty). This mirrors the web UI's programChoices `keep`
// choice (web/src/programs.ts): the daemon is the authority on what it
// accepts, so a client that vetoed a value it merely does not recognize would
// be the hardcoded-enum bug wearing a different hat. An untouched save now
// emits no program patch at all (task.DiffTask sees the same value); the
// daemon never validates a value the client does not recognize.
func (s *TaskPane) setProgramFromValue(value string) {
	opts := make([]string, 0, len(tmux.SupportedPrograms)+2)
	opts = append(opts, programDefaultLabel)
	opts = append(opts, tmux.SupportedPrograms...)

	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		s.editProgramOptions = opts
		s.editProgramIdx = 0
		return
	}
	for i, p := range tmux.SupportedPrograms {
		if trimmed == p {
			s.editProgramOptions = opts
			s.editProgramIdx = i + 1
			return
		}
	}
	// The stored value is not in the local binary's list. Append it as a
	// trailing keep option and select it, so the selector faithfully displays
	// and round-trips the daemon-valid value verbatim. Use the raw (untrimmed)
	// value so an untouched save is byte-identical to the loaded original and
	// task.DiffTask emits no patch.
	opts = append(opts, value)
	s.editProgramOptions = opts
	s.editProgramIdx = len(opts) - 1
}

// programValue returns the Program string corresponding to the current
// selector state: "" for the default option, a canonical agent name for a
// SupportedPrograms entry, or the raw stored value verbatim for the keep
// option (see setProgramFromValue).
func (s *TaskPane) programValue() string {
	if s.editProgramIdx <= 0 || s.editProgramIdx >= len(s.editProgramOptions) {
		return ""
	}
	return s.editProgramOptions[s.editProgramIdx]
}

// setOnCompleteFromValue initializes the spawned-session lifecycle selector
// from a stored OnComplete verb (#2595). The stored form is lowercase, and
// EMPTY means keep — task.CanonicalOnComplete is the one function that says so,
// and it is asked here rather than re-implemented, so a legacy row written
// before the field existed seeds the same option as an explicit "keep".
//
// An unrecognized verb seeds keep. That is the safe direction and matches
// setProgramFromValue: the alternative is an out-of-range index, which would
// render nothing and save a value the user never saw. It cannot arise from the
// daemon — task.ValidateTrigger rejects an unknown verb on the way in — so it
// only covers a hand-edited tasks.json.
func (s *TaskPane) setOnCompleteFromValue(value string) {
	s.editOnCompleteOptions = task.OnCompleteValues()
	canonical := task.CanonicalOnComplete(value)
	for i, v := range s.editOnCompleteOptions {
		if v == canonical {
			s.editOnCompleteIdx = i
			return
		}
	}
	s.editOnCompleteIdx = 0
}

// onCompleteApplies reports whether the form's CURRENT target-session value
// leaves room for a spawned-session lifecycle. It asks
// task.CanonicalTargetSession — the same function task.onCompleteApplies,
// ValidateTrigger and deliverTaskPrompt ask — because a form that answered
// "does this task have a target session?" its own way would offer a verb the
// daemon then refuses, which is the two-answers defect CanonicalTargetSession
// exists to remove.
func (s *TaskPane) onCompleteApplies() bool {
	return task.CanonicalTargetSession(s.editTarget.Value()) == ""
}

// capApplies reports whether the form's CURRENT shape can carry a concurrency
// cap (#4180). It asks task.CapApplies — the one predicate, shared with
// ValidateTrigger and the web's pinned twin — feeding it the form's own ground
// truths: the trigger selector for "is a watch task" and the target field for
// the canonical emptiness test. A form that answered either its own way would
// offer a cap the daemon then refuses, which is the two-answers defect the
// predicate exists to remove.
func (s *TaskPane) capApplies() bool {
	return task.CapApplies(s.editTrigger == editTriggerWatch, s.editTarget.Value())
}

// capValue returns the cap to save for the current input, in the STORED form:
// 0 for unlimited, and 0 as well when the form's shape cannot carry one. That
// is not the input being ignored — the row is rendered inapplicable in that
// state and refuses input — it is the save agreeing with what the daemon's
// merge would do anyway (task.clearInapplicableCap), so the patch DiffTask
// emits cannot carry a cap ValidateTrigger would reject. ParseCapInput's
// failure is unreachable here: validateForm gates the save on it.
func (s *TaskPane) capValue() int {
	if !s.capApplies() {
		return 0
	}
	n, _ := task.ParseCapInput(s.editMaxRuns.Value())
	return n
}

// deliverValue returns the Deliver mode to save, in the STORED form: "" for
// prompt, so an untouched task's record stays byte-identical.
func (s *TaskPane) deliverValue() string {
	if s.editDeliverMail {
		return task.DeliverMail
	}
	return ""
}

// onCompleteValue returns the OnComplete verb to save for the current selector
// state, in the STORED form: "" for keep, so an untouched task's record is
// byte-identical to what it was before the field existed (task.canonicalizeOnComplete).
//
// A task with a target session saves "" whatever the selector shows. That is not
// the selector being ignored — the selector is rendered inapplicable in that
// state and refuses input — it is the save agreeing with what the daemon would
// do anyway (task.clearInapplicableOnComplete), so the patch task.DiffTask emits
// cannot carry a verb ValidateTrigger would reject.
func (s *TaskPane) onCompleteValue() string {
	if !s.onCompleteApplies() {
		return ""
	}
	if s.editOnCompleteIdx <= 0 || s.editOnCompleteIdx >= len(s.editOnCompleteOptions) {
		return ""
	}
	verb := s.editOnCompleteOptions[s.editOnCompleteIdx]
	if verb == task.OnCompleteKeep {
		return ""
	}
	return verb
}

// triggerValues resolves the two trigger buffers to the at-most-one contract:
// only the selected trigger type's value is returned; the inactive buffer is
// discarded regardless of content, so a save can never produce both. "none"
// produces neither — a triggerless task saves triggerless instead of gaining
// the picker's reset schedule (#8128).
func (s *TaskPane) triggerValues() (cron, watch string) {
	switch s.editTrigger {
	case editTriggerWatch:
		return "", strings.TrimSpace(s.editWatch.Value())
	case editTriggerCron:
		return s.schedule.Cron(), ""
	}
	return "", ""
}

// preservedCron returns the cron string to write for a time-triggered task on
// save. The schedule picker canonicalizes its generated cron (no leading zeros,
// Sunday as 0, a sorted day list) while schedule.ParseCron is deliberately
// lenient and accepts those spellings as the same preset (#2057). Without
// preservation, an untouched save rewrites the stored spelling and — because
// dirty tracking is byte-based (task.DiffTask) — emits a spurious cron_expr
// patch that can clobber a concurrent writer's trigger change (#8242, the
// lost-update the field-level patch design exists to prevent).
//
// When the stored expression is semantically equivalent to the picker's
// regeneration (schedule.EquivalentCron), the stored bytes are returned verbatim
// so the trigger round-trips unchanged; otherwise the picker's canonical cron is
// used. An empty stored expression (a watch/none task being switched to cron,
// or the trigger being shed) always takes the generated value.
func preservedCron(stored, generated string) string {
	if strings.TrimSpace(stored) == "" {
		return generated
	}
	if schedule.EquivalentCron(stored, generated) {
		return stored
	}
	return generated
}

// preservedWatch returns the watch command to write for a watch-triggered task
// on save. The form seeds the watch input via textinput SetValue, which runs
// bubbles v0.20.0's rune sanitizer (\t/\r/\n collapse to a single space), and
// triggerValues trims the buffer's surrounding whitespace; without preservation
// an untouched save would rewrite a stored WatchCmd containing \t or \r —
// interior control characters as well as legacy edge whitespace the CLI would
// have trimmed on add — and the byte-based DiffTask would emit a spurious
// watch_cmd patch that can clobber a concurrent writer's change (#8242). When
// the trimmed buffer is the sanitized-and-trimmed rendering of the stored
// original (the user left the field untouched), the stored bytes are returned
// verbatim; a genuine edit uses the trimmed buffer.
func preservedWatch(stored, generated string) string {
	if sanitizeTextInputTrimmed(stored) == strings.TrimSpace(generated) {
		return stored
	}
	return generated
}

// preservedTextField returns the value to persist for a text-input/textarea-
// seeded field on save. bubbles v0.20.0 sanitizes the seeded value inside
// SetValue (see sanitizeTextInput/sanitizeTextArea), so the widget buffer no
// longer matches the loaded original even when the user changed nothing.
// Writing the buffer back unconditionally would rewrite stored text containing
// \t or \r (silent corruption of e.g. a tab-indented or CRLF prompt) and —
// dirty tracking being byte-based (task.DiffTask) — emit a spurious patch that
// can clobber a concurrent writer's change to that field (#8242/#2057's class,
// extended to Name/Prompt/Target/Host). When the buffer is the sanitized
// rendering of the stored original (the user left the field untouched), the
// stored bytes are returned verbatim; a genuine edit uses the buffer.
//
// sanitize mirrors the seeding widget's sanitizer so the comparison matches
// what SetValue produced when the form was opened.
func preservedTextField(stored, buffer string, sanitize func(string) string) string {
	if sanitize(stored) == buffer {
		return stored
	}
	return buffer
}

// sanitizeTextInput mirrors bubbles textinput.Model.SetValue's rune sanitizer:
// tabs, carriage returns, and newlines each collapse to a single space, and
// every other control rune (plus utf8.RuneError) is dropped. The edit form
// seeds Name/WatchCmd/TargetSession/Host via textinput SetValue, so this is the
// sanitized rendering preservedTextField compares the buffer against. Watch is
// already covered by preservedWatch (which trims); this helper applies the raw
// sanitizer with no trimming.
func sanitizeTextInput(s string) string {
	san := runeutil.NewSanitizer(runeutil.ReplaceTabs(" "), runeutil.ReplaceNewlines(" "))
	return string(san.Sanitize([]rune(s)))
}

// sanitizeTextInputTrimmed mirrors what the Host field's save path produces:
// textinput sanitization (sanitizeTextInput) followed by the edge trim the
// save branch applies (and the daemon re-applies on store). Host is stored
// trimmed, so both sides of the preservation comparison trim.
func sanitizeTextInputTrimmed(s string) string {
	return strings.TrimSpace(sanitizeTextInput(s))
}

// sanitizeTextArea mirrors bubbles textarea.Model.SetValue's rune sanitizer:
// tabs widen to four spaces, carriage returns and newlines both map to a single
// newline, and every other control rune (plus utf8.RuneError) is dropped. The
// textarea's SetValue splits the sanitized runes into rows and Value rejoins
// them with "\n" (trimming the single trailing newline the rejoin appends),
// which is identity for a sanitized string — so re-applying just the sanitizer
// reproduces what the widget's Value() returns after seeding. The edit form
// seeds Prompt via textarea SetValue, so this is the sanitized rendering
// preservedTextField compares the buffer against.
func sanitizeTextArea(s string) string {
	san := runeutil.NewSanitizer()
	return string(san.Sanitize([]rune(s)))
}

// HasPendingCreate returns true if a new task was submitted and needs saving.
func (s *TaskPane) HasPendingCreate() bool {
	return s.pendingCreate
}

// TaskDraft is the create form's submitted content, handed to the app layer to
// finish into a task.Task (it supplies the id, creation time, and the program
// default the form leaves empty).
//
// A struct rather than the tuple this used to return. Eight same-typed strings
// in a row is a transposition the compiler cannot see, and the form only grows:
// the seventh (program) and eighth (on-complete) both arrived after the shape
// was chosen, and a ninth would arrive the same way.
type TaskDraft struct {
	Name          string
	Prompt        string
	Cron          string
	WatchCmd      string
	TargetSession string
	Path          string
	// Program is the user-supplied agent override; empty means "use the
	// caller's default".
	Program string
	// OnComplete is the spawned-session lifecycle verb in its STORED form
	// (#2595): "" for keep, and "" as well when the draft names a target
	// session, which cannot carry one. See TaskPane.onCompleteValue.
	OnComplete string
	// Deliver is the delivery mode in its STORED form: "" for prompt, or
	// "mail". See TaskPane.deliverValue.
	Deliver string
	// MaxConcurrentRuns is the watch-task concurrency cap in its STORED form
	// (#4180): 0 for unlimited, and 0 as well when the draft's shape cannot
	// carry one. See TaskPane.capValue.
	MaxConcurrentRuns int
	// Host is the listed host name the task's sessions are placed on, or "".
	Host string
}

// ConsumePendingCreate returns the submitted create data and clears the pending flag.
func (s *TaskPane) ConsumePendingCreate() TaskDraft {
	s.pendingCreate = false
	cronVal, watchVal := s.triggerValues()
	return TaskDraft{
		Name:              s.editName.Value(),
		Prompt:            s.editPrompt.Value(),
		Cron:              cronVal,
		WatchCmd:          watchVal,
		TargetSession:     s.editTarget.Value(),
		Path:              s.editPath.Value(),
		Program:           s.programValue(),
		OnComplete:        s.onCompleteValue(),
		Deliver:           s.deliverValue(),
		MaxConcurrentRuns: s.capValue(),
		Host:              strings.TrimSpace(s.editHost.Value()),
	}
}

// HasPendingTrigger returns true if a task was triggered to run immediately.
func (s *TaskPane) HasPendingTrigger() bool {
	return s.pendingTrigger
}

// ConsumePendingTrigger returns the triggered task and clears the flag.
func (s *TaskPane) ConsumePendingTrigger() *task.Task {
	id := s.pendingTriggerID
	hadPending := s.pendingTrigger
	s.pendingTrigger = false
	s.pendingTriggerID = ""
	if id != "" {
		for i := range s.tasks {
			if s.tasks[i].ID == id {
				tsk := s.tasks[i]
				return &tsk
			}
		}
		return nil
	}
	if hadPending {
		return nil
	}
	if s.selectedIdx >= 0 && s.selectedIdx < len(s.tasks) {
		tsk := s.tasks[s.selectedIdx]
		return &tsk
	}
	return nil
}

// HandleKeyPress processes a key press. Returns true if consumed.
func (s *TaskPane) HandleKeyPress(msg tea.KeyMsg) bool {
	if !s.hasFocus {
		return false
	}
	// The notice is feedback for the key that produced it; every later key is a
	// new action, so drop it up front and let this key's handler set its own.
	// Clearing here (rather than in handleNormalMode) also means a notice set
	// inside the editor can't follow the user back out to the list.
	s.listNotice = ""
	if s.editing || s.creating {
		return s.handleEditMode(msg)
	}
	return s.handleNormalMode(msg)
}

func (s *TaskPane) handleNormalMode(msg tea.KeyMsg) bool {
	if msg.String() == "ctrl+c" || configuredQuitKey(msg) {
		return false
	}
	// A failed refresh retains the last tasks internally so a later successful
	// sync can reconcile them, but recovery mode deliberately renders no
	// selection. Keep every selection-dependent key inert until the data is
	// available again; `n` and Esc remain live affordances in the recovery
	// footer.
	if s.unavailable != "" {
		switch msg.String() {
		case "up", "k", "down", "j", "x", "D", "enter", "r":
			return true
		}
	}
	switch msg.String() {
	case "?":
		s.showActions = !s.showActions
		return true
	case "esc":
		// Route the close through SetFocus(false) so the pendingCreate /
		// pendingTrigger / pendingTriggerID clears the #1531 contract relies on
		// actually run. Writing hasFocus directly bypasses them, so a pending
		// run-now whose pre-trigger flush failed survives the close and fires on
		// the first keypress after reopen (SetTasks preserves it deliberately for
		// the mid-flush reload, #1474, so the close is the only drop).
		s.SetFocus(false)
		return true
	case "up", "k":
		if s.selectedIdx > 0 {
			s.selectedIdx--
		}
		return true
	case "down", "j":
		if s.selectedIdx < len(s.tasks)-1 {
			s.selectedIdx++
		}
		return true
	case "x":
		s.toggleSelectedTask()
		return true
	case "D":
		s.deleteSelectedTask()
		return true
	case "enter":
		if len(s.tasks) > 0 {
			s.enterEditMode()
		}
		return true
	case "r":
		s.runSelectedTask()
		return true
	case "n":
		s.EnterCreateMode(s.createPath)
		return true
	}
	return true
}

func (s *TaskPane) selectedTaskInRange() bool {
	return s.selectedIdx >= 0 && s.selectedIdx < len(s.tasks)
}

// selectedTaskIsWatch reports whether the currently-selected task is a watch
// task. Watch tasks fire from their watch command's stdout and cannot be
// manually triggered (RunTask refuses them), so the "run now" affordance is
// suppressed for them (#1758).
func (s *TaskPane) selectedTaskIsWatch() bool {
	return s.selectedTaskInRange() && s.tasks[s.selectedIdx].IsWatch()
}

func (s *TaskPane) toggleSelectedTask() {
	if s.unavailable != "" || !s.selectedTaskInRange() {
		return
	}
	s.tasks[s.selectedIdx].Enabled = !s.tasks[s.selectedIdx].Enabled
	s.markTaskDirty(s.tasks[s.selectedIdx].ID)
}

// SelectedTask returns the selected identity for target-specific confirmations.
func (s *TaskPane) SelectedTask() (task.Task, bool) {
	if s.unavailable != "" {
		// Recovery mode retains tasks internally for the next successful sync,
		// but renders no selection and must not hand that hidden identity to
		// root-routed actions such as the task delete confirmation.
		return task.Task{}, false
	}
	if !s.selectedTaskInRange() {
		return task.Task{}, false
	}
	return s.tasks[s.selectedIdx], true
}

// DeleteTask removes the confirmed identity even if a refresh moved the cursor.
// It refuses stale confirmations after a failed refresh without changing selection.
func (s *TaskPane) DeleteTask(id string) bool {
	if s.unavailable != "" {
		return false
	}
	for i := range s.tasks {
		if s.tasks[i].ID == id {
			s.selectedIdx = i
			s.deleteSelectedTask()
			// A delete confirmed from inside the edit form (the app layer
			// routes edit-mode D through the same confirmation as list mode)
			// returns the pane to list mode — mirroring Esc without dropping
			// overlay focus — so the removed task's stale form is not left
			// open over a shifted selection.
			if s.editing {
				s.editing = false
				s.editError = ""
				s.editErrorField = -1
			}
			return true
		}
	}
	return false
}

func (s *TaskPane) deleteSelectedTask() {
	if s.unavailable != "" || !s.selectedTaskInRange() {
		return
	}
	deleted := s.tasks[s.selectedIdx]
	// Queue the record as LOADED, not the pane copy: an unsaved edit (which the
	// delete below discards) may have retargeted ProjectPath, and the deletion's
	// project CAS must pin the binding the daemon actually stores — pinning a
	// never-persisted path would falsely refuse the delete (#3230). The pane
	// copy is the fallback only for a record SetTasks never snapshotted.
	if original, ok := s.originals[deleted.ID]; ok {
		deleted = original
	}
	s.deleted = append(s.deleted, deleted)
	s.tasks = append(s.tasks[:s.selectedIdx], s.tasks[s.selectedIdx+1:]...)
	// A task queued for deletion must not also be in the update set:
	// removeTaskThroughDaemon handles it, and an update on a just-removed
	// task would log a spurious not-found error.
	delete(s.dirtyIDs, deleted.ID)
	s.dirty = true
	if s.selectedIdx >= len(s.tasks) && s.selectedIdx > 0 {
		s.selectedIdx--
	}
}

func (s *TaskPane) runSelectedTask() {
	if s.unavailable != "" {
		return
	}
	if !s.selectedTaskInRange() {
		s.pendingTrigger = true
		s.pendingTriggerID = ""
		return
	}
	// Watch tasks fire from their watch command's stdout; a manual trigger has
	// no event line to render the prompt, so the daemon refuses them (RunTask).
	// Don't queue a doomed run — surface the reason on whichever surface the
	// key came from (edit mode hangs it under the trigger selector, list mode
	// renders it above the hint row, #2137) and keep the "run now" affordance
	// out of the hints for watch tasks (#1758).
	if s.tasks[s.selectedIdx].IsWatch() {
		s.editError = watchRunNowRefusal
		s.editErrorField = taskFocusTrigger
		s.listNotice = watchRunNowRefusal
		return
	}
	s.pendingTrigger = true
	s.pendingTriggerID = s.tasks[s.selectedIdx].ID
}

func (s *TaskPane) enterEditMode() {
	if s.unavailable != "" {
		return
	}
	tsk := s.tasks[s.selectedIdx]
	s.initForm(&tsk, "")
	s.editing = true
}

// EnterEditSelected drops straight into the edit form for the currently
// selected task, no-op'ing when tasks are unavailable or the list is empty (so it stays
// in list mode where `n` creates the first task). It bounds-guards the
// selected index that the unexported enterEditMode assumes, letting the
// overlay open a task directly into its config in a single action (#1249).
func (s *TaskPane) EnterEditSelected() {
	if len(s.tasks) == 0 {
		return
	}
	s.enterEditMode()
}

// String renders the task pane.
func (s *TaskPane) String() string {
	if s.editing || s.creating {
		return s.renderEditMode()
	}
	return s.renderListMode()
}
