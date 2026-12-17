package ui

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/schedule"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"

	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"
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
	// tmux.SupportedPrograms). Per-task Program is restricted to the agent
	// enum (#658); per-task paths-with-flags are out of scope.
	editProgramOptions []string
	editProgramIdx     int
	// Spawned-session lifecycle selector state (#2595). editOnCompleteOptions
	// is task.OnCompleteValues() verbatim — the SERVED order, least destructive
	// first — rather than a copy, so a verb added there reaches this picker with
	// no change here (the #1970 rule: a surface must not carry its own copy of an
	// enum the daemon owns).
	editOnCompleteOptions []string
	editOnCompleteIdx     int
	editError             string // last validation error shown to the user
	editErrorField        int    // focus stop the error is rendered under (-1 = none)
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
// ConsumeDirty, ConsumeDeleted, IsDirty, focus/mode getters). This file keeps
// the create/edit form, rendering, and key handling.

// initForm builds the shared create/edit field set. A nil task initializes an
// empty create form (path prefilled with defaultPath); otherwise the fields
// are seeded from the task being edited.
func (s *TaskPane) initForm(tsk *task.Task, defaultPath string) {
	name := textinput.New()
	name.Placeholder = "Task name"
	name.PlaceholderStyle = taskPlaceholderStyle
	name.CharLimit = 64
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
	watch.CharLimit = 256
	watch.Blur()

	host := textinput.New()
	host.Placeholder = "(repo backend · a name from your hosts list)"
	host.PlaceholderStyle = taskPlaceholderStyle
	host.CharLimit = 64
	host.Blur()

	target := textinput.New()
	target.Placeholder = "(new session per run)"
	target.PlaceholderStyle = taskPlaceholderStyle
	target.CharLimit = 64
	target.Blur()

	maxRuns := textinput.New()
	maxRuns.Placeholder = "0 · unlimited"
	maxRuns.PlaceholderStyle = taskPlaceholderStyle
	maxRuns.CharLimit = 24
	maxRuns.Blur()

	path := textinput.New()
	path.PlaceholderStyle = taskPlaceholderStyle
	path.CharLimit = 256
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
// SupportedPrograms entry pre-selects that canonical option; any non-enum
// value (legacy task data from before #658) is treated as the default so
// the user can re-pick a canonical option without losing edits to other
// fields. Save-side validation rejects non-enum Program writes outright.
func (s *TaskPane) setProgramFromValue(value string) {
	opts := make([]string, 0, len(tmux.SupportedPrograms)+1)
	opts = append(opts, programDefaultLabel)
	opts = append(opts, tmux.SupportedPrograms...)
	s.editProgramOptions = opts

	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		s.editProgramIdx = 0
		return
	}
	for i, p := range tmux.SupportedPrograms {
		if trimmed == p {
			s.editProgramIdx = i + 1
			return
		}
	}
	s.editProgramIdx = 0
}

// programValue returns the Program string corresponding to the current
// selector state: "" for the default option, or the canonical agent name
// otherwise.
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

// watchTaskStatus derives the supervision state shown for a watch task from
// the fields the daemon persists (#782 phase 2): the watcher supervisor
// records "stopped" (script exited 0) and "errored" (crash loop) in
// LastRunStatus — since #797 the latter as "errored: <why>", which the
// errored detail row renders in full; any other value on an enabled watch
// task means the daemon (re-)arms its watcher on start/reload, i.e.
// "watching". A disabled watch task has no watcher, so it reads "stopped".
func watchTaskStatus(tsk task.Task) string {
	if !tsk.Enabled {
		return "stopped"
	}
	switch {
	case tsk.LastRunStatus == "stopped":
		return "stopped"
	case tsk.LastRunStatus == "errored" || strings.HasPrefix(tsk.LastRunStatus, "errored:"):
		return "errored"
	}
	return "watching"
}

// taskEnabledGlyph is a task's enabled state as the list row shows it. The
// edit form's x toggle hint carries the same glyph (#7135), so the two read
// alike.
func taskEnabledGlyph(enabled bool) string {
	if enabled {
		return "[✓]"
	}
	return "[✗]"
}

// taskTriggerSummary is the one-line trigger column for a list row: the cron
// expression, or the watch command with its supervision status.
func taskTriggerSummary(tsk task.Task) string {
	if tsk.IsWatch() {
		return fmt.Sprintf("watch: %s [%s]", tsk.WatchCmd, watchTaskStatus(tsk))
	}
	if tsk.CronExpr == "" {
		return "No trigger"
	}
	return tsk.CronExpr
}

// taskDeliverySummary is the one-line delivery column: where a fire lands.
func taskDeliverySummary(tsk task.Task) string {
	if tsk.TargetSession != "" {
		return "→ " + tsk.TargetSession
	}
	return "new session"
}

func (s *TaskPane) renderListMode() string {
	out, _ := s.renderListModeRows()
	return out
}

// renderListModeRows draws the task list and reports, for each line it draws,
// the index of the task shown there or -1 — header and detail lines alike, from
// the one pass and the one window, so a click zone always names the task the
// frame drew on that line (#7175).
func (s *TaskPane) renderListModeRows() (string, []int) {
	if s.unavailable != "" {
		return s.renderListRecovery("Cannot load tasks", "The last loaded tasks are retained. "+s.unavailable, "Check the task file.", true), nil
	}
	if len(s.tasks) == 0 {
		return s.renderListRecovery("No tasks", "", "Press n to create one.", false), nil
	}
	t := CurrentTheme()
	tStyle := DialogTitleStyle()
	selectedStyle := lipgloss.NewStyle().Bold(true).Background(t.SurfaceRaised).Foreground(t.Ink)
	enabledStyle := lipgloss.NewStyle().Foreground(t.Ink)
	disabledStyle := lipgloss.NewStyle().Foreground(t.Ink)
	detailStyle := lipgloss.NewStyle().Foreground(t.InkMuted)
	erroredStyle := lipgloss.NewStyle().Foreground(t.Dead)

	var b strings.Builder
	b.WriteString(tStyle.Render("Tasks"))
	b.WriteString("\n\n")

	// Width available to the indented detail lines under the selected row.
	detailWidth := s.width - 8
	if detailWidth < 1 {
		detailWidth = 1
	}

	selectedStart, selectedEnd := 2, 2
	var sourceRows []int
	for i, tsk := range s.tasks {
		rowStart := strings.Count(b.String(), "\n")
		if i == s.selectedIdx {
			selectedStart = rowStart
		}
		status := taskEnabledGlyph(tsk.Enabled)
		style := enabledStyle
		if !tsk.Enabled {
			style = disabledStyle
		}

		// Names and the next occurrence lead; mechanical details expand only
		// beneath the selected task.
		parts := []string{status}
		if tsk.Name != "" {
			parts = append(parts, tsk.Name)
		}
		if tsk.Enabled && tsk.NextRunAt != nil {
			parts = append(parts, "next "+nextRunLabel(tsk, s.now()))
		}
		header := s.withDraftLabel(strings.Join(parts, "  "), tsk)

		isSelected := i == s.selectedIdx
		if isSelected && s.hasFocus {
			b.WriteString(fitLine(SelectionMarker("▸ ")+selectedStyle.Render(header), s.width))
		} else {
			b.WriteString(fitLine(style.Render("  "+header), s.width))
		}
		b.WriteString("\n")

		// An errored task gets its full failure summary on a detail line — the
		// only always-on detail, and only when errored. Originally watch-only for
		// a crash-looped watcher's #797 summary; a cron task's failure is just as
		// actionable, and an arming refusal (#2929) may be the ONLY thing a task
		// ever reports, since a task that never armed never runs to write a
		// status of its own.
		if strings.HasPrefix(tsk.LastRunStatus, "errored:") {
			b.WriteString(erroredStyle.Render(fitLine("      "+tsk.LastRunStatus, s.width)))
			b.WriteString("\n")
		}

		// The selected row expands with prompt + agent + last-run detail.
		if isSelected {
			for _, detail := range []string{taskTriggerSummary(tsk), taskDeliverySummary(tsk)} {
				b.WriteString(detailStyle.Render(fitLine("      "+detail, s.width)) + "\n")
			}
			if snippet := promptSnippet(tsk.Prompt, detailWidth); snippet != "" {
				b.WriteString(detailStyle.Render("      " + snippet))
				b.WriteString("\n")
			}
			lastRun := "never"
			if tsk.LastRunAt != nil {
				lastRun = tsk.LastRunAt.Format("Jan 02 15:04")
			}
			programLabel := tsk.Program
			if programLabel == "" {
				programLabel = programDefaultLabel
			}
			detail := fmt.Sprintf("      %s · last: %s", programLabel, lastRun)
			if tsk.LastRunStatus != "" {
				// The full errored summary already has its own line above;
				// keep this column short.
				statusLabel := tsk.LastRunStatus
				if strings.HasPrefix(statusLabel, "errored:") {
					statusLabel = "errored"
				}
				detail += " · " + statusLabel
			}
			b.WriteString(detailStyle.Render(fitLine(detail, s.width)))
			b.WriteString("\n")
		}
		// The task's own lines — header and details, not the blank separator.
		for line := rowStart; line < strings.Count(b.String(), "\n"); line++ {
			sourceRows = tagLine(sourceRows, line, i)
		}
		b.WriteString("\n")
		if isSelected {
			selectedEnd = strings.Count(b.String(), "\n")
		}
	}

	// A refused action reports directly above the hint row, styled like the
	// editor's inline field error so the two surfaces read the same. It is
	// word-wrapped rather than ellipsized: the consequential half of this
	// message is its tail, and a clipped tail reads as no explanation at all
	// (#1973). pinnedFooter keeps the notice on screen with the hint when a
	// long task list would otherwise scroll it off.
	pinnedFooter := 1
	if s.listNotice != "" {
		noticeStyle := lipgloss.NewStyle().Foreground(t.Dead).Bold(true)
		noticeWidth := s.width - 4
		if noticeWidth < 1 {
			noticeWidth = 1
		}
		for i, line := range strings.Split(xansi.Wrap(s.listNotice, noticeWidth, ""), "\n") {
			// The "! " marker leads the first line; continuations align under
			// the text rather than under the marker.
			indent := "    "
			if i == 0 {
				indent = "  ! "
			}
			b.WriteString(noticeStyle.Render(fitLine(indent+line, s.width)))
			b.WriteString("\n")
			pinnedFooter++
		}
	}

	b.WriteString(ActionHint(fitLine(s.listModeHint(), s.width)))

	text := b.String()
	plan := fitTaskListPlan(text, s.height, pinnedFooter, selectedStart, selectedEnd)
	return renderFitPlan(strings.Split(text, "\n"), plan, s.width), planRows(plan, sourceRows)
}

// promptSnippet collapses a prompt to a single line truncated to maxWidth,
// for the selected list row's detail line.
func promptSnippet(prompt string, maxWidth int) string {
	fields := strings.Fields(prompt)
	if len(fields) == 0 {
		return ""
	}
	line := strings.Join(fields, " ")
	runes := []rune(line)
	if maxWidth > 1 && len(runes) > maxWidth {
		return string(runes[:maxWidth-1]) + "…"
	}
	return line
}
