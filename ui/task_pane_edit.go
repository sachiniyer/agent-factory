package ui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/task"
)

// taskLabelWidth is the form's label column, in cells. It must exceed the
// longest label ("Max runs:", 9 cells) so a value never touches its label, and
// every width budget — inputs, wrapped explanations and their continuation
// indent — derives from it.
const taskLabelWidth = 10

// validateForm enforces the shared create/edit form contract, mirroring
// `af tasks add` (api/tasks.go). The trigger-type selector already guarantees
// at most one trigger, so validation reduces to: a name, a non-empty value
// for the selected trigger, and — for cron tasks only — a valid cron
// expression plus a non-empty prompt. Watch tasks may omit the prompt: each
// event defaults to the raw emitted line. The project path is validated for
// BOTH trigger types (#924): a corrupt or non-existent repo path used to be
// saved silently and only surfaced when the scheduler fired. Returns the
// inline error and the focus stop to render it under, or ("", -1) when valid.
func (s *TaskPane) validateForm() (string, int) {
	if strings.TrimSpace(s.editName.Value()) == "" {
		return "name is required", taskFocusName
	}
	switch s.editTrigger {
	case editTriggerWatch:
		if strings.TrimSpace(s.editWatch.Value()) == "" {
			return "watch command is required", taskFocusTriggerValue
		}
	case editTriggerCron:
		// The schedule picker owns the generated cron and its own validation
		// (a weekly needs a day, custom needs a valid expression); it round-
		// trips the same task.ValidateCronExpr gate the raw field used (#2057).
		if msg := s.schedule.validate(); msg != "" {
			return msg, taskFocusTriggerValue
		}
		if strings.TrimSpace(s.editPrompt.Value()) == "" {
			return "prompt must be non-empty", taskFocusPrompt
		}
	default:
		// "none" carries no value to check — but only a disabled task may save
		// without a trigger (task.ValidateTrigger requires exactly one once
		// enabled), so an enabled task pointed at none is refused here rather
		// than by the daemon. Create mode never reaches this arm: its selector
		// omits none entirely.
		if s.creating || (s.selectedTaskInRange() && s.tasks[s.selectedIdx].Enabled) {
			return "an enabled task needs a trigger — pick cron or watch, or press x to disable it", taskFocusTrigger
		}
	}

	// The cap field is editable only while the shape can carry one, so an
	// inapplicable buffer never reaches this check — and an applicable one is
	// parsed by the same rule the web form uses (task.ParseCapInput, pinned by
	// the shared vectors in task/testdata/cap_vectors.json).
	// Mail needs a session to wait in (task.validateDeliver): refused here
	// rather than silently reverted to typing.
	if s.editDeliver == task.DeliverMail && task.CanonicalTargetSession(s.editTarget.Value()) == "" {
		return "mail delivery needs a target session — name one, or switch to default or prompt", taskFocusDeliver
	}
	if s.capApplies() {
		if _, ok := task.ParseCapInput(s.editMaxRuns.Value()); !ok {
			return "max runs must be a non-negative integer", taskFocusMaxRuns
		}
	}

	// Expand a leading ~ (filepath.Abs does not), resolve to absolute, and
	// require a real git repo — the same check RunTask/the watcher apply at
	// fire time (git.IsGitRepo). Persist the normalized value back into the
	// field so what we validate is exactly what gets stored (#924).
	rawPath := strings.TrimSpace(s.editPath.Value())
	if rawPath == "" {
		return "project path is required", taskFocusPath
	}
	absPath, err := ResolveTaskProjectPath(rawPath)
	if err != nil {
		return fmt.Sprintf("invalid path: %v", err), taskFocusPath
	}
	if isRemoteTaskTarget() {
		// The path is on the daemon's host: this machine's git cannot vouch for
		// it, and the daemon refuses a non-repository when it takes the task.
		s.editPath.SetValue(absPath)
		return "", -1
	}
	if err := git.CheckGitRepo(absPath); err != nil {
		if config.RepoProbeUnanswered(err) {
			// No path in this one: the error renders directly under the field
			// holding it, and the overlay is narrow enough that repeating it
			// truncates the actionable half away (play-tested).
			return "could not check — git did not answer; try again", taskFocusPath
		}
		return fmt.Sprintf("%s is not a git repository", absPath), taskFocusPath
	}
	s.editPath.SetValue(absPath)
	return "", -1
}

// textFocusStop reports whether the focused form stop accepts free-text input.
// The list verbs r/x/D route only at selector/button stops, so a text field
// always receives the rune as a typed character rather than triggering the
// verb: typing r, x, or D into Name, the watch command, the prompt, the
// target session, or the path must insert the character. The cron trigger
// value is a text stop too — although its numeric cells ignore letters, the
// schedule picker's Custom/raw-cron cell is a free-text input that r/x/D must
// reach — so the verbs never fire while the trigger value is focused.
func (s *TaskPane) textFocusStop() bool {
	return textStopAt(s.focusIndex, s.capApplies(), s.editTrigger != editTriggerNone)
}

// textStopAt is the pure form of textFocusStop. capApplies is whether the form's
// current shape carries a run cap, which decides if the cap row is a text stop;
// hasTriggerValue is whether the trigger-value row holds an input at all — a
// "none" trigger renders a reason line instead, so the stop routes verbs like a
// selector.
func textStopAt(focusIndex int, capApplies bool, hasTriggerValue bool) bool {
	switch focusIndex {
	case taskFocusName, taskFocusPrompt, taskFocusTarget, taskFocusHost, taskFocusPath:
		return true
	case taskFocusTriggerValue:
		return hasTriggerValue
	case taskFocusMaxRuns:
		// The cap row is a live text input only when the shape carries one;
		// inapplicable it renders a reason line and routes verbs like a
		// selector, matching the input gate in handleEditMode (#4180).
		return capApplies
	}
	return false
}

func (s *TaskPane) handleEditMode(msg tea.KeyMsg) bool {
	// Retain unsaved form text after a failed refresh, but do not act on the
	// stale selected task until a successful refresh restores availability.
	// In recovery the verb glyphs are inert at every stop — no run, toggle,
	// or delete, and not typed either — so a stale keystroke can't act on a
	// task the pane cannot safely touch; ordinary letters still type.
	if s.unavailable != "" && s.editing && !s.creating {
		switch msg.String() {
		case "r", "x", "D":
			return true
		}
	}
	// The list verbs stay reachable from selector/button stops so the #1249
	// one-step edit flow does not hide them (#1288). They are routed ONLY at
	// non-text stops: when Name, the watch command, the prompt, the target
	// session, the path, or the cron picker's raw-cron cell is focused, r/x/D
	// must be typed characters, not triggers. D is deliberately absent here —
	// an edit-form delete is confirmed by the app layer (handleStateTasks)
	// exactly like list mode, so a text field can type a capital D and no
	// delete is ever immediate.
	if s.editing && !s.creating && !s.textFocusStop() {
		switch msg.String() {
		case "r":
			s.runSelectedTask()
			return true
		case "x":
			s.toggleSelectedTask()
			return true
		}
	}
	switch msg.Type {
	case tea.KeyTab:
		s.focusIndex = (s.focusIndex + 1) % taskFocusCount
		s.updateEditFocus()
	case tea.KeyShiftTab:
		s.focusIndex = (s.focusIndex + taskFocusCount - 1) % taskFocusCount
		s.updateEditFocus()
	case tea.KeyEsc, tea.KeyCtrlC:
		s.editing = false
		s.creating = false
		s.editError = ""
		s.editErrorField = -1
	case tea.KeyEnter:
		// The prompt keeps Enter for newlines; every other field submits, so
		// the footer's blanket "enter save" holds wherever focus is (#1098 —
		// Enter on the Name field used to be a dead key).
		if s.focusIndex == taskFocusPrompt {
			s.editPrompt, _ = s.editPrompt.Update(msg)
			return true
		}
		if s.unavailable != "" && s.editing && !s.creating {
			return true
		}
		if errMsg, errField := s.validateForm(); errMsg != "" {
			s.editError = errMsg
			s.editErrorField = errField
			// Land focus on the offending field so its inline error is in
			// view even when the clamped form has it scrolled off-screen.
			if errField >= 0 && errField != s.focusIndex {
				s.focusIndex = errField
				s.updateEditFocus()
			}
			return true
		}
		s.editError = ""
		s.editErrorField = -1
		cron, watch := s.triggerValues()
		if s.creating {
			s.pendingCreate = true
			s.creating = false
		} else {
			// A discard that removed the form's row closes the form, so this
			// branch should never run with the cursor out of range. The guard
			// keeps a future row-removal path from writing the form's stale
			// buffers into whatever row the cursor re-clamped onto (#4798
			// follow-up): consume the keystroke without saving.
			if !s.selectedTaskInRange() {
				return true
			}
			// Mirror the create path (app.handleTaskCreate): expand a
			// leading ~ then resolve to an absolute form so an empty or
			// relative value behaves the same when the scheduler fires
			// as it does in the TUI trigger (#641, #924). validateForm
			// already normalized editPath, so this is idempotent.
			absPath, err := ResolveTaskProjectPath(s.editPath.Value())
			if err != nil {
				s.editError = fmt.Sprintf("invalid path: %v", err)
				s.editErrorField = taskFocusPath
				return true
			}
			// Preserve the stored spelling when the user did not change a field
			// semantically. bubbles v0.20.0's textinput/textarea SetValue run a
			// rune sanitizer over the seeded value (textinput: \t/\r/\n collapse
			// to a single space; textarea: \t widens to four spaces, \r and \n
			// both map to \n), so the widget buffers diverge from the loaded
			// original even on an untouched save. Writing them back
			// unconditionally would rewrite stored text containing \t or \r
			// (silent corruption of e.g. a tab-indented or CRLF prompt) and —
			// dirty tracking being byte-based (task.DiffTask) — emit a spurious
			// patch that can clobber a concurrent writer's change to that
			// field. preservedCron/preservedWatch already cover the trigger
			// value (#8242/#2057); the same preservation is applied here to the
			// remaining text fields (Name/Prompt/Target/Host). The diff
			// baseline is the loaded original, so preserve against it. Host is
			// additionally edge-trimmed on save (and stored trimmed), so its
			// mirrored sanitizer trims too.
			name := s.editName.Value()
			prompt := s.editPrompt.Value()
			target := s.editTarget.Value()
			host := strings.TrimSpace(s.editHost.Value())
			if orig, ok := s.originals[s.tasks[s.selectedIdx].ID]; ok {
				cron = preservedCron(orig.CronExpr, cron)
				watch = preservedWatch(orig.WatchCmd, watch)
				name = preservedTextField(orig.Name, name, sanitizeTextInput)
				prompt = preservedTextField(orig.Prompt, prompt, sanitizeTextArea)
				target = preservedTextField(orig.TargetSession, target, sanitizeTextInput)
				host = preservedTextField(orig.Host, host, sanitizeTextInputTrimmed)
			}
			s.tasks[s.selectedIdx].Name = name
			s.tasks[s.selectedIdx].Prompt = prompt
			s.tasks[s.selectedIdx].CronExpr = cron
			s.tasks[s.selectedIdx].WatchCmd = watch
			s.tasks[s.selectedIdx].TargetSession = target
			s.tasks[s.selectedIdx].OnComplete = s.onCompleteValue()
			s.tasks[s.selectedIdx].Deliver = s.deliverValue()
			s.tasks[s.selectedIdx].MaxConcurrentRuns = s.capValue()
			s.tasks[s.selectedIdx].Host = host
			s.tasks[s.selectedIdx].ProjectPath = absPath
			s.tasks[s.selectedIdx].Program = s.programValue()
			s.markTaskDirty(s.tasks[s.selectedIdx].ID)
			s.editing = false
		}
		return true
	default:
		switch s.focusIndex {
		case taskFocusName:
			s.editName, _ = s.editName.Update(msg)
		case taskFocusTrigger:
			s.handleTriggerKey(msg)
		case taskFocusTriggerValue:
			switch s.editTrigger {
			case editTriggerWatch:
				s.editWatch, _ = s.editWatch.Update(msg)
			case editTriggerCron:
				s.schedule.handleKey(msg)
			}
			// editTriggerNone has no value input — the row is explanatory.
		case taskFocusPrompt:
			s.editPrompt, _ = s.editPrompt.Update(msg)
		case taskFocusTarget:
			s.editTarget, _ = s.editTarget.Update(msg)
		case taskFocusDeliver:
			modes := []string{"", task.DeliverMail, task.DeliverPrompt}
			step := 0
			switch msg.String() {
			case "down", "j", "right", "l", " ":
				step = 1
			case "up", "k", "left", "h":
				step = len(modes) - 1
			}
			for i, mode := range modes {
				if step != 0 && mode == s.editDeliver {
					s.editDeliver = modes[(i+step)%len(modes)]
					break
				}
			}
		case taskFocusOnComplete:
			s.handleOnCompleteKey(msg)
		case taskFocusMaxRuns:
			// Same refusal as the lifecycle selector's: a shape that cannot
			// carry a cap must not accept digits for one either — its row
			// renders the reason instead of the input.
			if s.capApplies() {
				s.editMaxRuns, _ = s.editMaxRuns.Update(msg)
			}
		case taskFocusHost:
			s.editHost, _ = s.editHost.Update(msg)
		case taskFocusPath:
			s.editPath, _ = s.editPath.Update(msg)
		case taskFocusProgram:
			s.handleProgramKey(msg)
		}
	}
	return true
}

// handleTriggerKey moves the trigger-type selector: cron, watch, then none.
// Create mode stops at watch — a new task is armed on create, which requires a
// trigger, so "none" is an edit-mode choice only. Other keys are ignored so
// the selector behaves like a list, not a free-text input.
func (s *TaskPane) handleTriggerKey(msg tea.KeyMsg) {
	last := editTriggerNone
	if s.creating {
		last = editTriggerWatch
	}
	switch msg.String() {
	case "left", "h", "up", "k":
		if s.editTrigger > 0 {
			s.editTrigger--
		}
	case "right", "l", "down", "j":
		if s.editTrigger < last {
			s.editTrigger++
		}
	}
}

// handleProgramKey moves the selector cursor when the Program field has focus.
// Left/h and right/l step the selection (up/down work too); other keys are
// ignored so the selector behaves like a list, not a free-text input (#492).
func (s *TaskPane) handleProgramKey(msg tea.KeyMsg) {
	if len(s.editProgramOptions) == 0 {
		return
	}
	switch msg.String() {
	case "up", "k", "left", "h":
		if s.editProgramIdx > 0 {
			s.editProgramIdx--
		}
	case "down", "j", "right", "l":
		if s.editProgramIdx < len(s.editProgramOptions)-1 {
			s.editProgramIdx++
		}
	}
}

// handleOnCompleteKey steps the spawned-session lifecycle selector, mirroring
// handleProgramKey: left/h and right/l move the choice (up/down too) and every
// other key is ignored, so the field behaves like a list rather than a text
// input.
//
// It refuses to move while a target session is set. The verb governs a session
// the task CREATES, and a target-session task delivers into one the user named
// for reuse, so there is nothing for it to govern (task.onCompleteApplies) — and
// a stored pair the daemon would reject (task.ValidateTrigger) must not be
// reachable from the form at all. The row says so in place of the options, so a
// dead key is explained rather than merely dead.
func (s *TaskPane) handleOnCompleteKey(msg tea.KeyMsg) {
	if !s.onCompleteApplies() || len(s.editOnCompleteOptions) == 0 {
		return
	}
	switch msg.String() {
	case "up", "k", "left", "h":
		if s.editOnCompleteIdx > 0 {
			s.editOnCompleteIdx--
		}
	case "down", "j", "right", "l":
		if s.editOnCompleteIdx < len(s.editOnCompleteOptions)-1 {
			s.editOnCompleteIdx++
		}
	}
}

func (s *TaskPane) updateEditFocus() {
	s.editName.Blur()
	s.editPrompt.Blur()
	s.editWatch.Blur()
	s.editTarget.Blur()
	s.editMaxRuns.Blur()
	s.editHost.Blur()
	s.editPath.Blur()
	// The schedule picker is active only while it is the focused trigger value
	// on a cron task; blur it otherwise so its raw-cron cursor stays hidden.
	s.schedule.setFocused(s.focusIndex == taskFocusTriggerValue && s.editTrigger == editTriggerCron)

	switch s.focusIndex {
	case taskFocusName:
		s.editName.Focus()
	case taskFocusTriggerValue:
		if s.editTrigger == editTriggerWatch {
			s.editWatch.Focus()
		}
	case taskFocusPrompt:
		s.editPrompt.Focus()
	case taskFocusTarget:
		s.editTarget.Focus()
	case taskFocusMaxRuns:
		s.editMaxRuns.Focus()
	case taskFocusHost:
		s.editHost.Focus()
	case taskFocusPath:
		s.editPath.Focus()
	}
}

func (s *TaskPane) renderEditMode() string {
	unavailable := s.unavailable != "" && s.editing && !s.creating
	t := CurrentTheme()
	editTitleStyle := DialogTitleStyle().
		MarginBottom(1)

	labelStyle := lipgloss.NewStyle().Bold(true)
	groupStyle := lipgloss.NewStyle().Bold(true).Foreground(t.Ink)
	hintStyle := DialogHintStyle()
	errorStyle := lipgloss.NewStyle().Foreground(t.Dead).Bold(true)

	buttonStyle := lipgloss.NewStyle().Foreground(t.Ink)
	focusedButtonStyle := buttonStyle.
		Background(t.Accent).
		Foreground(t.Surface)

	inputWidth := s.width - taskLabelWidth
	if inputWidth < 1 {
		inputWidth = 1
	}
	s.editName.Width = inputWidth
	promptWidth := s.width
	if promptWidth < 1 {
		promptWidth = 1
	}
	s.editPrompt.SetWidth(promptWidth)
	if s.height > 0 {
		s.editPrompt.SetHeight(s.height / 4)
	}
	s.schedule.setWidth(s.width)
	s.editWatch.Width = inputWidth
	s.editTarget.Width = inputWidth
	s.editMaxRuns.Width = inputWidth
	s.editHost.Width = inputWidth
	s.editPath.Width = inputWidth

	// The prompt's role depends on the trigger: cron tasks require it, watch
	// tasks default each event to the raw emitted line, and a triggerless
	// draft has nothing that consumes it.
	if s.editTrigger == editTriggerWatch {
		s.editPrompt.Placeholder = "Optional · {{line}} inserts the event"
	} else {
		s.editPrompt.Placeholder = "Enter task prompt…"
	}

	label := func(text string) string {
		return labelStyle.Render(fmt.Sprintf("%-*s", taskLabelWidth, text))
	}
	// fieldErr renders the inline validation message directly under the
	// field it belongs to, instead of a global error footer — ellipsized to
	// the pane width so a long message (e.g. a full path in "not a git
	// repository") marks its cut.
	fieldErr := func(field int) string {
		if s.editError != "" && s.editErrorField == field {
			return errorStyle.Render(fitLine("  ! "+s.editError, s.width)) + "\n"
		}
		return ""
	}

	var b strings.Builder
	// Track the focused stop's line range while building, so the form can be
	// windowed to the pane height with the focused field scrolled into view
	// (#1098): below ~15 terminal rows the form is taller than the overlay,
	// and without a window the top fields clip off-screen while still holding
	// focus. markStart/markEnd bracket each focus stop's lines (including its
	// inline error, so validation messages scroll into view too).
	focusStart, focusEnd := -1, -1
	markStart := func(stop int) {
		if stop == s.focusIndex {
			focusStart = strings.Count(b.String(), "\n")
		}
	}
	markEnd := func(stop int) {
		if stop == s.focusIndex {
			focusEnd = strings.Count(b.String(), "\n")
		}
	}

	if s.creating {
		b.WriteString(editTitleStyle.Render("New task"))
	} else if s.selectedTaskInRange() {
		tsk := s.tasks[s.selectedIdx]
		b.WriteString(editTitleStyle.Render(s.withDraftLabel("Edit task "+tsk.ID, tsk)))
	}
	b.WriteString("\n")

	b.WriteString(groupStyle.Render("Essentials"))
	b.WriteString("\n")
	markStart(taskFocusName)
	b.WriteString(label("Name:"))
	b.WriteString(s.editName.View())
	b.WriteString("\n")
	b.WriteString(fieldErr(taskFocusName))
	markEnd(taskFocusName)
	markStart(taskFocusTrigger)
	b.WriteString(label("Trigger:"))
	b.WriteString(s.renderTriggerSelector())
	b.WriteString("\n")
	// A watch task's "run now" is refused by the daemon (#1758); pressing r
	// lands its explanation here, under the trigger-type selector.
	b.WriteString(fieldErr(taskFocusTrigger))
	markEnd(taskFocusTrigger)
	markStart(taskFocusTriggerValue)
	switch s.editTrigger {
	case editTriggerWatch:
		b.WriteString(label("Watch:"))
		b.WriteString(s.editWatch.View())
	case editTriggerCron:
		// The picker renders its own multi-line block (type selector,
		// contextual inputs, preview, read-only cron) in place of the raw field.
		b.WriteString(s.schedule.render())
	default:
		// No value input exists for "none" — the row says what it means,
		// the same way the cap row renders its inapplicable reason.
		b.WriteString(label("Value:"))
		b.WriteString(hintStyle.Render(s.wrapFieldText("none — the task saves with no trigger")))
	}
	b.WriteString("\n")
	b.WriteString(fieldErr(taskFocusTriggerValue))
	markEnd(taskFocusTriggerValue)
	markStart(taskFocusPrompt)
	b.WriteString(labelStyle.Render("Prompt:"))
	if s.editTrigger != editTriggerCron {
		// Only the cron arm refuses an empty prompt — a watch falls back to
		// the event line, and a triggerless draft has nothing to deliver yet.
		b.WriteString(hintStyle.Render(" (optional)"))
	}
	b.WriteString("\n")
	b.WriteString(s.editPrompt.View())
	b.WriteString("\n")
	b.WriteString(fieldErr(taskFocusPrompt))
	markEnd(taskFocusPrompt)
	b.WriteString("\n")

	b.WriteString(groupStyle.Render("Delivery"))
	b.WriteString("\n")
	markStart(taskFocusTarget)
	b.WriteString(label("Target:"))
	b.WriteString(s.editTarget.View())
	b.WriteString("\n")
	markEnd(taskFocusTarget)
	markStart(taskFocusDeliver)
	b.WriteString(label("Deliver:"))
	b.WriteString(s.renderDeliverSelector())
	b.WriteString("\n")
	b.WriteString(fieldErr(taskFocusDeliver))
	markEnd(taskFocusDeliver)
	markStart(taskFocusOnComplete)
	b.WriteString(label("On done:"))
	b.WriteString(s.renderOnCompleteSelector())
	b.WriteString("\n")
	markEnd(taskFocusOnComplete)
	markStart(taskFocusMaxRuns)
	b.WriteString(label("Max runs:"))
	b.WriteString(s.renderCapField())
	b.WriteString("\n")
	b.WriteString(fieldErr(taskFocusMaxRuns))
	markEnd(taskFocusMaxRuns)
	markStart(taskFocusHost)
	b.WriteString(label("Host:"))
	b.WriteString(s.editHost.View())
	b.WriteString("\n")
	b.WriteString(fieldErr(taskFocusHost))
	markEnd(taskFocusHost)
	markStart(taskFocusPath)
	b.WriteString(label("Path:"))
	b.WriteString(s.editPath.View())
	b.WriteString("\n")
	b.WriteString(fieldErr(taskFocusPath))
	markEnd(taskFocusPath)
	markStart(taskFocusProgram)
	b.WriteString(label("Program:"))
	b.WriteString(s.renderProgramSelector())
	b.WriteString("\n")
	markEnd(taskFocusProgram)
	b.WriteString("\n")

	submitLabel := " Save "
	if s.creating {
		submitLabel = " Create "
	}
	markStart(taskFocusSave)
	if unavailable {
		b.WriteString(hintStyle.Render("Save unavailable"))
	} else if s.focusIndex == taskFocusSave {
		b.WriteString(focusedButtonStyle.Render(submitLabel))
	} else {
		b.WriteString(buttonStyle.Render(submitLabel))
	}
	b.WriteString("\n")
	markEnd(taskFocusSave)
	b.WriteString("\n")
	// Every hint below names only keys that do what it says at the focused
	// stop (#6400). Two keys are never advertised for that reason. The
	// configured quit key is gated on !IsEditing && !IsCreating in
	// handleStateTasks (#1961), so it types into a text field and is dead at
	// every other form stop. And Enter types a newline into the prompt
	// (handleEditMode), so the prompt's hints leave the submit key out.
	if s.creating {
		tiers := []string{
			"tab/shift+tab fields · enter create · esc cancel",
			"tab fields · enter create · esc cancel",
			"tab fields · esc cancel",
		}
		if s.focusIndex == taskFocusPrompt {
			tiers = []string{"tab/shift+tab fields · esc cancel", "tab fields · esc cancel"}
		}
		b.WriteString(ActionHint(fitLine(firstFittingTier(tiers, s.width), s.width)))
	} else if unavailable {
		b.WriteString(s.unavailableEditNotice())
		b.WriteString("\n")
		b.WriteString(ActionHint(fitLine("tab fields · typing · esc back", s.width)))
	} else {
		hint := []string{"tab/shift+tab fields · enter save", "tab fields · enter save"}
		if s.focusIndex == taskFocusPrompt {
			hint = []string{"tab/shift+tab fields", "tab fields"}
		}
		b.WriteString(ActionHint(fitLine(firstFittingTier(hint, s.width), s.width)))
		b.WriteString("\n")
		// The action row is contextual (#5538), the same contract the Trigger
		// selector's "←/→ switch" already follows: r/x/D fire only from
		// selector/button stops. At a text stop they are typed input (#4838).
		var tiers, draftFallback []string
		if s.textFocusStop() {
			// A text stop lists no verb at all, not even as a destination
			// (#6400). The row used to read "tab → r run now · …", and
			// play-testers pressed r and renamed the task. It names only
			// what works in the field: typing, tab to move on, esc for the
			// list, where n and r are live. The verbs appear on this row at
			// the stops where they fire. The schedule picker prints its own
			// per-cell key hint above, and most of its cells take no typing,
			// so the row leaves the typing claim to that hint.
			tiers = []string{
				"type to edit · tab next · esc list",
				"tab next · esc list",
				"esc list",
			}
			if s.focusIndex == taskFocusTriggerValue && s.editTrigger == editTriggerCron {
				tiers = tiers[1:]
			}
		} else {
			// Three tiers, not two (#3630). The old ladder jumped straight from
			// the full row to a much shorter one, and of everything it dropped
			// it dropped esc's LABEL — the one key here whose destination
			// ("back to the list", not "out of the manager") is not guessable
			// from the glyph. The middle tier abbreviates the verbs and keeps
			// every destination.
			//
			// x flips the draft's enabled flag, and the form has no Enabled
			// field, so the toggle carries the list row's [✓]/[✗] glyph
			// (#7135). Without it x changed nothing on screen, and a second
			// press silently undid the first. It rides on this row, not the
			// title, because this is the one row that is always visible when
			// x is advertised: the title scrolls away at the lower stops of
			// a windowed form. The narrowest tier is 34 cells, the overlay's
			// content width at the 40-column hard minimum.
			toggle := "x toggle"
			if s.selectedTaskInRange() {
				toggle = taskEnabledGlyph(s.tasks[s.selectedIdx].Enabled) + " " + toggle
			}
			tiers = []string{
				"r run now · " + toggle + " · D delete · esc list",
				"r run · " + toggle + " · D del · esc list",
				"r run · " + toggle + " · D del · esc",
			}
			// A watch task can't be manually run (#1758): drop "r run" so the
			// editor never advertises an action that always fails.
			if s.selectedTaskIsWatch() {
				tiers = []string{
					toggle + " · D delete · esc list",
					toggle + " · D del · esc list",
					toggle + " · D del · esc",
				}
			}
			// A draft's marker (#8535) leads every tier; where none fits,
			// it keeps the toggle state and esc and drops the other verbs.
			draftFallback = []string{toggle + " · esc"}
		}
		tiers = s.withDraftTiers(tiers, draftFallback...)
		b.WriteString(ActionHint(fitLine(firstFittingTier(tiers, s.width), s.width)))
	}

	return fitBlockToSize(s.clampFormToHeight(b.String(), focusStart, focusEnd), s.width, 0, 0)
}

// firstFittingTier returns the first hint in tiers (longest first) that fits
// width, or the last one when none does. An unsized pane takes the full hint.
func firstFittingTier(tiers []string, width int) string {
	for _, tier := range tiers {
		if width <= 0 || lipgloss.Width(tier) <= width {
			return tier
		}
	}
	return tiers[len(tiers)-1]
}

// clampFormToHeight windows the rendered edit form to the pane height, keeping
// the focused field's lines in view (#1098). The key-hint footer stays pinned
// as the last visible line so tab/esc are always discoverable, and dim ↑/↓
// markers flag fields scrolled out of the window. focusStart/focusEnd are the
// focused stop's line range, end-exclusive; a form that already fits renders
// unchanged.
func (s *TaskPane) clampFormToHeight(content string, focusStart, focusEnd int) string {
	maxH := s.height
	lines := strings.Split(content, "\n")
	if maxH <= 0 || len(lines) <= maxH {
		return content
	}
	if maxH < 3 {
		maxH = 3
	}
	footerRows := 1
	if s.unavailable != "" && s.editing && !s.creating {
		footerRows += strings.Count(s.unavailableEditNotice(), "\n") + 1
	}
	hint := strings.Join(lines[len(lines)-footerRows:], "\n")
	body := lines[:len(lines)-footerRows]
	visible := maxH - footerRows
	if visible > len(body) {
		// The raised floor can exceed a short body (degenerate heights); a
		// window larger than the body would slice past its end.
		visible = len(body)
	}

	off := s.formScroll
	if off > len(body)-visible {
		off = len(body) - visible
	}
	if off < 0 {
		off = 0
	}
	if focusStart >= 0 {
		// Bottom edge first, then top: when the range is taller than the
		// window the field's first line wins.
		if focusEnd > off+visible {
			off = focusEnd - visible
		}
		if focusStart < off {
			off = focusStart
		}
	}
	s.formScroll = off

	win := make([]string, visible)
	copy(win, body[off:off+visible])
	inFocusRange := func(line int) bool {
		return focusStart >= 0 && line >= focusStart && line < focusEnd
	}
	if off > 0 && !inFocusRange(off) {
		win[0] = taskFormMoreStyle.Render("  ↑ more")
	}
	if last := off + visible - 1; last < len(body)-1 && !inFocusRange(last) {
		win[visible-1] = taskFormMoreStyle.Render("  ↓ more")
	}
	return strings.Join(append(win, hint), "\n")
}

// renderTriggerSelector renders the inline cron|watch type selector on one
// line. The selected type gets the ▸ marker (yellow when focused, dim
// otherwise), matching the Program selector's treatment.
func (s *TaskPane) renderTriggerSelector() string {
	focused := s.focusIndex == taskFocusTrigger
	t := CurrentTheme()
	selectedStyle := lipgloss.NewStyle().Bold(true).Background(t.SurfaceRaised).Foreground(t.Ink)
	dimSelectedStyle := lipgloss.NewStyle().Foreground(t.Ink)
	normalStyle := lipgloss.NewStyle().Foreground(t.Ink)
	hintStyle := DialogHintStyle()

	option := func(name string, sel bool) string {
		switch {
		case sel && focused:
			return SelectionMarker("▸ ") + selectedStyle.Render(name)
		case sel:
			return dimSelectedStyle.Render("▸ " + name)
		default:
			return normalStyle.Render("  " + name)
		}
	}
	out := option("cron", s.editTrigger == editTriggerCron) + "  " + option("watch", s.editTrigger == editTriggerWatch)
	if !s.creating {
		// "none" exists because a disabled task may carry no trigger at all;
		// a new task is armed on create and always needs one.
		out += "  " + option("none", s.editTrigger == editTriggerNone)
	}
	if focused {
		out += hintStyle.Render("   ←/→ switch")
	}
	return out
}

// renderDeliverSelector renders the delivery-mode toggle in the selector
// shape: the current mode, with ←/→ switching when focused.
func (s *TaskPane) renderDeliverSelector() string {
	t := CurrentTheme()
	hintStyle := DialogHintStyle()
	value := s.editDeliver
	if value == "" {
		value = "default"
	}
	if s.focusIndex != taskFocusDeliver {
		return lipgloss.NewStyle().Foreground(t.Ink).Render(value)
	}
	selectedStyle := lipgloss.NewStyle().Bold(true).Background(t.SurfaceRaised).Foreground(t.Ink)
	picker := SelectionMarker("◂ ") + selectedStyle.Render(value) + SelectionMarker(" ▸")
	hint := "←/→ " + task.DeliverHint(s.editDeliver)
	if s.width > 0 && taskLabelWidth+lipgloss.Width(picker)+3+lipgloss.Width(hint) > s.width {
		return picker + "\n" + strings.Repeat(" ", taskLabelWidth) + hintStyle.Render(s.wrapFieldText(hint))
	}
	return picker + hintStyle.Render("   "+hint)
}

// renderOnCompleteSelector renders the spawned-session lifecycle choice on one
// line, in the same shape as the Program selector: the current value, with ←/→
// stepping when focused.
//
// When the form names a target session the row renders the reason instead of the
// options. Showing "keep" there would be the worse lie of the two available:
// it reads as a policy this task carries, when in fact the task has no session
// of its own to apply one to.
func (s *TaskPane) renderOnCompleteSelector() string {
	t := CurrentTheme()
	hintStyle := DialogHintStyle()
	if !s.onCompleteApplies() {
		return hintStyle.Render(s.wrapFieldText("Target session is kept."))
	}

	focused := s.focusIndex == taskFocusOnComplete
	selectedStyle := lipgloss.NewStyle().Bold(true).Background(t.SurfaceRaised).Foreground(t.Ink)
	dimSelectedStyle := lipgloss.NewStyle().Foreground(t.Ink)

	value := task.OnCompleteKeep
	if s.editOnCompleteIdx >= 0 && s.editOnCompleteIdx < len(s.editOnCompleteOptions) {
		value = s.editOnCompleteOptions[s.editOnCompleteIdx]
	}
	if focused {
		picker := SelectionMarker("◂ ") + selectedStyle.Render(value) + SelectionMarker(" ▸")
		hint := "←/→ " + onCompleteHint(value)
		if s.width > 0 && taskLabelWidth+lipgloss.Width(picker)+3+lipgloss.Width(hint) > s.width {
			return picker + "\n" + strings.Repeat(" ", taskLabelWidth) + hintStyle.Render(s.wrapFieldText(hint))
		}
		return picker + hintStyle.Render("   "+hint)
	}
	return dimSelectedStyle.Render(value)
}

// renderCapField renders the watch-task concurrency-cap input, or the reason
// the current shape cannot carry one — the same inapplicable-row pattern as
// renderOnCompleteSelector: showing an editable field there would offer a cap
// ValidateTrigger refuses, so the row says why instead. The reason text is
// task.CapUnavailableReason — the same words the daemon's validator gives and
// the web modal shows (#4180).
func (s *TaskPane) renderCapField() string {
	if s.editTrigger == editTriggerNone {
		return DialogHintStyle().Render(s.wrapFieldText("The task has no trigger."))
	}
	if reason := task.CapUnavailableReason(s.editTrigger == editTriggerWatch, s.editTarget.Value()); reason != "" {
		return DialogHintStyle().Render(s.wrapFieldText(reason))
	}
	return s.editMaxRuns.View()
}

// Keep consequences readable in the actual modal content width, which is
// narrower than the terminal. Continuations align with the value after the
// label column (taskLabelWidth); the form's focus range includes these lines so scrolling
// keeps the whole explanation visible when this field is selected.
func (s *TaskPane) wrapFieldText(text string) string {
	if s.width <= 0 {
		return text
	}
	width := max(1, s.width-taskLabelWidth)
	return strings.ReplaceAll(xansi.Wrap(text, width, ""), "\n", "\n"+strings.Repeat(" ", taskLabelWidth))
}

// onCompleteHint says what the SELECTED verb does to the session a run created,
// beside the picker that sets it. The words are the consequence, not the verb
// again: "kill" beside a bare "change" reads as reversible, and it is the one
// option here whose effect cannot be undone — it deletes the session's worktree
// and prunes the branch it owned (#2595). "permanently" carries that, rather
// than capitals, which this repo reserves for env vars and literal flag names.
func onCompleteHint(value string) string {
	return task.OnCompleteHint(value)
}

// renderProgramSelector renders the agent selector as a single line showing
// the current choice; ←/→ steps through the options when focused.
func (s *TaskPane) renderProgramSelector() string {
	focused := s.focusIndex == taskFocusProgram
	t := CurrentTheme()
	selectedStyle := lipgloss.NewStyle().Bold(true).Background(t.SurfaceRaised).Foreground(t.Ink)
	dimSelectedStyle := lipgloss.NewStyle().Foreground(t.Ink)
	hintStyle := DialogHintStyle()

	value := programDefaultLabel
	if s.editProgramIdx >= 0 && s.editProgramIdx < len(s.editProgramOptions) {
		value = s.editProgramOptions[s.editProgramIdx]
	}
	if focused {
		return SelectionMarker("◂ ") + selectedStyle.Render(value) + SelectionMarker(" ▸") + hintStyle.Render("   ←/→ change agent")
	}
	return dimSelectedStyle.Render(value)
}
