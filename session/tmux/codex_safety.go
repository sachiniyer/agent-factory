package tmux

import (
	"fmt"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/log"
)

const (
	codexSafetyModelVerificationPolls = 30
	// codexSafetySelectionVerificationWindow bounds how long af waits for Codex
	// to paint the row it just moved the cursor to before calling the selection
	// unverifiable.
	//
	// It is a duration and not a poll count on purpose. This handler runs from
	// the daemon's Snapshot poll, whose period is the operator-configurable
	// daemon_poll_interval; a fixed number of captures therefore means anything
	// from a fraction of a second to minutes. A 100ms interval would spend a
	// three-poll budget before a 500ms repaint could possibly land and report
	// ordinary rendering lag as a failed safety operation — the #2673 false
	// ERROR, one layer down.
	codexSafetySelectionVerificationWindow = 5 * time.Second
)

// codexSafetyDialogName names this modal in the "af answered a dialog and the
// pane died" diagnostic (dialog_keystroke.go).
const codexSafetyDialogName = "Codex safety-check"

const (
	codexSafetyRetryLabel       = "Retry with a faster model"
	codexSafetyWaitLabel        = "Keep waiting"
	codexSafetyDismissWaitLabel = "Dismiss and keep waiting"
	codexSafetyLearnLabel       = "Learn more"
)

// codexSafetyPickerVariant pairs a safety picker's identifying message and
// footer with the option labels its picker paints, in the fixed order Codex
// renders them when the modal first appears (row 1 selected). Both wordings
// observed in the wild are covered, and the flat (whitespace-collapsed)
// message form mirrors what codexSafetyPromptCandidate matches on.
type codexSafetyPickerVariant struct {
	message string
	footer  string
	labels  []string
	target  string
}

var codexSafetyPickerVariants = []codexSafetyPickerVariant{
	{
		message: "Additional safety checks This request requires additional safety checks, which can take extra time. Hang tight or retry with a faster model for a quicker response, though it may be less capable of handling complex requests.",
		footer:  "Press enter to confirm or esc to go back",
		labels:  []string{codexSafetyRetryLabel, codexSafetyWaitLabel, codexSafetyLearnLabel},
		target:  codexSafetyWaitLabel,
	},
	{
		message: "Our systems are thinking a bit more about this request before responding. Hang tight or retry with a faster model for a quicker response, though it may be less capable of handling complex requests.",
		footer:  "No action is required. Codex will keep waiting, and this menu will close when the response is ready.",
		labels:  []string{codexSafetyRetryLabel, codexSafetyDismissWaitLabel, codexSafetyLearnLabel},
		target:  codexSafetyDismissWaitLabel,
	},
}

// codexSafetyNow is time.Now, indirected so tests can drive the selection
// verification window without sleeping through it.
var codexSafetyNow = time.Now

// codexSafetyBufferingState spans daemon Snapshot polls. Codex replaces its
// normal composer with the picker, so its default model status line is no
// longer visible by the time af has to decide. lastModel is therefore learned
// from normal panes before the picker appears and compared with the first
// normal footer after it closes.
type codexSafetyBufferingState struct {
	lastModel          string
	expectedModel      string
	modelChangedFrom   string
	modelChangedTo     string
	verificationPolls  int
	awaitingModelCheck bool
	selectionTarget    string
	selectionStarted   time.Time
	selectionPolls     int
	selectionFailed    bool
	notified           bool
}

type codexSafetyDialog struct {
	labels        []string
	selectedIndex int
	targetIndex   int
	targetLabel   string
}

type codexPickerOption struct {
	label    string
	selected bool
}

// handleCodexSafetyBuffering detects and dismisses Codex's model-routing
// picker without making the faster-model action reachable by accident.
//
// This is called by CheckAndHandleTrustPrompt on the daemon's continuous poll,
// against arbitrary visible output. Detection is consequently anchored on the
// complete dialog chrome, navigation targets the literal label (never its
// displayed ordinal), and Enter is sent only after a second capture proves the
// intended row is selected. A later poll compares Codex's default status-line
// model with the pre-dialog value and retains a verified change for the shared
// session observation, as well as logging it.
func (t *TmuxSession) handleCodexSafetyBuffering(content string) bool {
	targetLabel, safetyPromptPresent, safetyPromptActive := t.inspectCodexSafetyPrompt(content)
	dialog, dialogPresent := parseCodexSafetyDialog(content, targetLabel, safetyPromptActive)
	model := codexStatusLineModel(content)
	state := &t.codexSafety

	if state.awaitingModelCheck {
		t.verifyCodexSafetyModel(model, dialogPresent)
		// Startup treats false as permission to deliver the queued prompt. The
		// accepted picker can take another frame to close, so keep blocking while
		// its live modal shell remains visible.
		return safetyPromptPresent
	}

	// Navigation and terminal painting are asynchronous. Once af has sent the
	// cursor movement, do not send it again from the next Snapshot poll: a stale
	// frame can otherwise make repeated Down keys overshoot the safe row. Keep
	// failing closed until a later capture proves the literal target owns the
	// cursor, and surface an error only when that proof stays absent for the
	// whole render window.
	//
	// The pending selection outlives every capture that does not answer the
	// question. Only two things end it: the target row proven selected, or
	// positive evidence the picker closed. Holding costs a session that stays
	// blocked on a modal it was already blocked on, which the startup path
	// bounds and reports; releasing early costs a second movement key af cannot
	// take back.
	if state.selectionTarget != "" {
		switch {
		case dialogPresent && codexSafetySelectionVerified(dialog, state.selectionTarget):
			if state.selectionFailed {
				log.InfoLog.Printf(
					"Codex session %q additional safety-check selection became verifiable after %d polls",
					t.sanitizedName, state.selectionPolls,
				)
			}
			state.clearSelectionVerification()
		case safetyPromptPresent || !t.codexPickerProvenClosed():
			// Either the picker is still on screen with the wrong row selected,
			// or the capture matches no Codex shape at all because it landed
			// mid-repaint. Both are pending renders. Releasing here on the
			// second one would let the next complete-but-stale frame re-enter
			// navigation below and send the same movement key twice.
			t.recordPendingCodexSafetySelection()
			return true
		default:
			state.clearSelectionVerification()
			if model != "" {
				state.observeModel(model)
			}
			state.notified = false
			log.InfoLog.Printf("Codex session %q additional safety checks resolved before af accepted a choice", t.sanitizedName)
			return true
		}
	}

	if !dialogPresent {
		if safetyPromptPresent {
			if !state.notified {
				log.WarningLog.Printf(
					"Codex session %q is stalled on additional safety checks, but af could not safely select %q from the rendered options",
					t.sanitizedName, targetLabel,
				)
				state.notified = true
			}
			return true
		}
		// The safety picker paints top-down: message, option rows, then
		// footer. codexSafetyPromptCandidate requires the footer to end the
		// pane, so a mid-repaint frame — message and option rows on screen,
		// footer not yet drawn — matches no recognized shape. On fresh
		// state, that frame fell through to the "pane is clear" return
		// below, and the delivery that followed pasted the user's prompt
		// into the live picker whose trailing Enter confirmed the
		// preselected "Retry with a faster model" row — the #2181/#2220
		// failure every other Codex dialog branch was hardened against.
		// Fail closed the way the sibling handlers do: when the footer gate
		// misses but the pane still carries picker-shaped trailing rows,
		// consult the hidden-cursor oracle and hold while the cursor is
		// hidden. A visible cursor (ordinary composer, e.g. quoted
		// transcript) still releases the pane, preserving today's
		// anti-false-positive behavior. Mirrors
		// codexDirectoryTrustTrailingRows / codexDirectoryTrustQuestionTail
		// and the update picker's "partial repaint reports the prompt as
		// present" rule.
		if codexSafetyPartialCandidate(content) {
			cursor, err := t.readPaneCursorState()
			if err != nil || !cursor.Visible {
				return true
			}
		}
		if model != "" {
			state.observeModel(model)
		}
		state.notified = false
		return false
	}

	if model != "" {
		// Some terminal layouts can leave the status line visible below a
		// picker. Prefer that freshest baseline when it is available.
		state.lastModel = model
	}
	if !state.notified {
		log.WarningLog.Printf(
			"Codex session %q hit additional safety checks; selecting %q and preserving the current model",
			t.sanitizedName, dialog.targetLabel,
		)
		state.notified = true
	}

	keys := navigationKeys(dialog.selectedIndex, dialog.targetIndex)
	if len(keys) > 0 {
		if err := t.tapPromptKeys(keys...); err != nil {
			log.ErrorLog.Printf("could not navigate Codex additional safety checks for session %q: %v", t.sanitizedName, err)
			return true
		}
		state.beginSelectionVerification(dialog.targetLabel)

		// Selection is a terminal UI state, not a numbered form value. Read
		// the pane again and require the literal wait label to own the cursor
		// before Enter can possibly reach the picker (#2181).
		selectedContent, err := t.CapturePaneContent()
		if err != nil {
			log.ErrorLog.Printf("could not verify Codex additional safety-check selection for session %q: %v", t.sanitizedName, err)
			return true
		}
		selectedTarget, selectedPromptPresent, selectedPromptActive := t.inspectCodexSafetyPrompt(selectedContent)
		selectedDialog, stillPresent := parseCodexSafetyDialog(selectedContent, selectedTarget, selectedPromptActive)
		if !stillPresent {
			if selectedPromptPresent || !t.codexPickerProvenClosed() {
				t.recordPendingCodexSafetySelection()
				return true
			}
			state.clearSelectionVerification()
			if current := codexStatusLineModel(selectedContent); current != "" {
				state.observeModel(current)
			}
			state.notified = false
			log.InfoLog.Printf("Codex session %q additional safety checks resolved before af accepted a choice", t.sanitizedName)
			return true
		}
		dialog = selectedDialog
		if !codexSafetySelectionVerified(dialog, state.selectionTarget) {
			t.recordPendingCodexSafetySelection()
			return true
		}
		state.clearSelectionVerification()
	}

	if err := t.tapPromptKeys("Enter"); err != nil {
		log.ErrorLog.Printf("could not accept Codex additional safety checks for session %q: %v", t.sanitizedName, err)
		return true
	}
	t.noteDialogKeystroke(codexSafetyDialogName, dialog.targetLabel, "Enter")
	state.expectedModel = state.lastModel
	state.verificationPolls = 0
	state.awaitingModelCheck = true
	return true
}

// codexPickerProvenClosed reports POSITIVE evidence that Codex's modal
// picker no longer owns the pane: a visible terminal cursor, which its
// ListSelectionView never exposes and its ordinary composer always does. It is
// the same oracle the Codex picker inspectors trust to decide a picker IS
// active, read in the other direction.
//
// The absence of the picker's chrome is deliberately not accepted as that
// evidence. A capture can land while Codex has cleared the menu and not yet
// finished repainting it, matching neither shape; treating that frame as a
// resolved picker releases a selection af has already navigated and cannot
// take back. An unreadable cursor is likewise not proof, so it holds too: this
// runs only in the narrow window between af moving the cursor and seeing where
// it landed, and every outcome of holding is recoverable while accepting the
// wrong row is not.
func (t *TmuxSession) codexPickerProvenClosed() bool {
	cursor, err := t.readPaneCursorState()
	if err != nil {
		return false
	}
	return cursor.Visible
}

func codexSafetySelectionVerified(dialog codexSafetyDialog, target string) bool {
	return target != "" &&
		dialog.targetLabel == target &&
		dialog.selectedIndex == dialog.targetIndex &&
		dialog.selectedIndex >= 0 &&
		dialog.selectedIndex < len(dialog.labels) &&
		dialog.labels[dialog.selectedIndex] == target
}

// recordPendingCodexSafetySelection keeps a navigated-but-unproven selection
// pending and escalates once its render window has elapsed. af keeps failing
// closed afterwards either way — the escalation is the operator-visible signal,
// not a change of behavior.
func (t *TmuxSession) recordPendingCodexSafetySelection() {
	state := &t.codexSafety
	state.selectionPolls++
	elapsed := codexSafetyNow().Sub(state.selectionStarted)
	if state.selectionFailed || elapsed < codexSafetySelectionVerificationWindow {
		return
	}
	state.selectionFailed = true
	log.ErrorLog.Printf(
		"refusing to accept Codex additional safety checks for session %q: could not verify %q as the selected row after %s and %d polls",
		t.sanitizedName, state.selectionTarget, elapsed.Round(time.Millisecond), state.selectionPolls,
	)
}

func (s *codexSafetyBufferingState) beginSelectionVerification(target string) {
	s.selectionTarget = target
	s.selectionStarted = codexSafetyNow()
	s.selectionPolls = 0
	s.selectionFailed = false
}

func (s *codexSafetyBufferingState) clearSelectionVerification() {
	s.selectionTarget = ""
	s.selectionStarted = time.Time{}
	s.selectionPolls = 0
	s.selectionFailed = false
}

func (t *TmuxSession) verifyCodexSafetyModel(model string, dialogPresent bool) {
	state := &t.codexSafety
	if dialogPresent || model == "" {
		state.verificationPolls++
		if state.verificationPolls < codexSafetyModelVerificationPolls {
			return
		}
		log.WarningLog.Printf(
			"Codex session %q additional safety checks were answered, but af could not read a post-dialog model footer after %d polls",
			t.sanitizedName, state.verificationPolls,
		)
		state.finishModelVerification(model)
		return
	}

	switch {
	case state.expectedModel == "":
		log.WarningLog.Printf(
			"Codex session %q additional safety checks were answered, but af had no pre-dialog model footer to compare with current model %q",
			t.sanitizedName, model,
		)
	case model != state.expectedModel:
		log.ErrorLog.Printf(
			"Codex session %q model changed after additional safety checks: before %q, after %q; possible unintended downgrade",
			t.sanitizedName, state.expectedModel, model,
		)
		state.recordModelChange(state.expectedModel, model)
	default:
		log.InfoLog.Printf(
			"Codex session %q additional safety checks: verified model unchanged: %s",
			t.sanitizedName, model,
		)
	}
	state.observeModel(model)
	state.finishModelVerification(model)
}

func (s *codexSafetyBufferingState) finishModelVerification(model string) {
	if model == "" {
		model = s.lastModel
	}
	*s = codexSafetyBufferingState{
		lastModel:        model,
		modelChangedFrom: s.modelChangedFrom,
		modelChangedTo:   s.modelChangedTo,
	}
}

// observeModel keeps a verified model-change diagnostic live while Codex stays
// on the changed model, updates its current value if Codex changes again, and
// clears it only when the original pre-dialog model is visible again. A later
// safety dialog that preserves the already-changed model therefore cannot erase
// the earlier warning merely by comparing equal to its newer local baseline.
func (s *codexSafetyBufferingState) observeModel(model string) {
	if model == "" {
		return
	}
	s.lastModel = model
	if s.modelChangedFrom == "" {
		return
	}
	if model == s.modelChangedFrom {
		s.modelChangedFrom = ""
		s.modelChangedTo = ""
		return
	}
	s.modelChangedTo = model
}

func (s *codexSafetyBufferingState) recordModelChange(before, after string) {
	if before == "" || after == "" || before == after {
		return
	}
	if s.modelChangedFrom == "" {
		s.modelChangedFrom = before
	}
	s.modelChangedTo = after
}

// CodexSafetyModelChange returns the active post-safety-dialog model change.
// It is retained across pane polls so every observation surface can render the
// same state, rather than trying to rediscover a one-shot log message.
func (t *TmuxSession) CodexSafetyModelChange() (before, after string, changed bool) {
	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	state := &t.codexSafety
	if state.modelChangedFrom == "" || state.modelChangedTo == "" {
		return "", "", false
	}
	return state.modelChangedFrom, state.modelChangedTo, true
}

func (t *TmuxSession) resetCodexSafetyState() {
	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	t.codexSafety = codexSafetyBufferingState{}
}

// parseCodexSafetyDialog admits the observed Codex 0.144.6 picker and the
// current upstream rewording. Both forms require their full prose/chrome plus
// all three exact actions. The selected and target rows are found by label;
// numeric prefixes are parsed only as inert picker syntax.
func parseCodexSafetyDialog(content, targetLabel string, promptActive bool) (codexSafetyDialog, bool) {
	clean := normalizeCodexPane(content)
	if !promptActive {
		return codexSafetyDialog{}, false
	}

	// The visible transcript above the modal is arbitrary agent output and can
	// contain numbered lists. Only the final contiguous numbered block can be
	// the picker: the recognized modal footer permits no numbered output after
	// its option rows.
	var (
		pickerOptions  []codexPickerOption
		currentOptions []codexPickerOption
	)
	for _, line := range strings.Split(clean, "\n") {
		label, selected, ok := codexPickerRow(line)
		if ok {
			currentOptions = append(currentOptions, codexPickerOption{label: label, selected: selected})
			continue
		}
		if len(currentOptions) > 0 {
			pickerOptions = append(pickerOptions[:0], currentOptions...)
			currentOptions = currentOptions[:0]
		}
	}
	if len(currentOptions) > 0 {
		pickerOptions = append(pickerOptions[:0], currentOptions...)
	}

	dialog := codexSafetyDialog{selectedIndex: -1, targetIndex: -1, targetLabel: targetLabel}
	selectedCount := 0
	for _, option := range pickerOptions {
		dialog.labels = append(dialog.labels, option.label)
		idx := len(dialog.labels) - 1
		if option.selected {
			dialog.selectedIndex = idx
			selectedCount++
		}
		if option.label == targetLabel {
			dialog.targetIndex = idx
		}
	}

	if selectedCount != 1 || dialog.targetIndex < 0 || len(dialog.labels) != 3 {
		return codexSafetyDialog{}, false
	}
	seen := make(map[string]bool, len(dialog.labels))
	for _, label := range dialog.labels {
		seen[label] = true
	}
	if !seen[codexSafetyRetryLabel] || !seen[targetLabel] || !seen[codexSafetyLearnLabel] {
		return codexSafetyDialog{}, false
	}
	return dialog, true
}

// inspectCodexSafetyPrompt separates transcript text that quotes the picker
// from Codex's active bottom-pane ListSelectionView. Upstream's selection view
// implements no cursor position, so Codex hides the terminal cursor while it is
// active; the ordinary composer exposes one. The exact dialog shell remains a
// fail-closed startup blocker if the cursor query fails, but it is never
// actionable without the positive hidden-cursor signal.
func (t *TmuxSession) inspectCodexSafetyPrompt(content string) (targetLabel string, promptPresent, promptActive bool) {
	targetLabel, candidate := codexSafetyPromptCandidate(content)
	if !candidate {
		return "", false, false
	}
	cursor, err := t.readPaneCursorState()
	if err != nil {
		return targetLabel, true, false
	}
	if cursor.Visible {
		return "", false, false
	}
	return targetLabel, true, true
}

// codexSafetyPromptCandidate recognizes picker-shaped text independently from
// its option rows. It deliberately does not claim the picker is active: quoted
// transcript can have the same shell, so inspectCodexSafetyPrompt separately
// requires Codex's hidden-cursor modal state before allowing input. The unique
// footer must end the visible pane, apart from the one normal Codex model
// status line that some terminal layouts retain below the picker. Any other
// trailing output rejects the capture.
func codexSafetyPromptCandidate(content string) (string, bool) {
	clean := normalizeCodexPane(content)
	flat := strings.Join(strings.Fields(clean), " ")
	for _, v := range codexSafetyPickerVariants {
		if strings.Contains(flat, v.message) && codexSafetyCandidateFooterEndsPane(clean, flat, v.footer) {
			return v.target, true
		}
	}
	return "", false
}

// codexSafetyPartialCandidate reports whether content carries the safety
// picker's message and a prefix of its option-and-footer rows but NOT the
// footer that ends the pane — a mid-repaint frame codexSafetyPromptCandidate
// declines because it requires the footer.
//
// Codex paints the picker top-down: message, option rows, then footer. A
// capture that lands after the option rows are on screen but before the
// footer is drawn matches no recognized shape, so on fresh state
// handleCodexSafetyBuffering fell through to its "pane is clear" return
// (false) even though the terminal cursor is hidden — the positive oracle
// the codebase trusts as "a modal owns this pane". Every sibling Codex
// dialog handler fails closed on such frames; this helper extends that
// treatment to the safety picker, mirroring codexDirectoryTrustTrailingRows
// / codexDirectoryTrustQuestionTail and the update picker's "partial
// repaint has no safe navigation target yet, report the prompt as present"
// rule.
//
// The safety message identifies the picker variant; the flat tail after it
// must be a proper prefix of the picker's known option-and-footer stream
// (with row 1 selected, the default when the modal first appears).
// Arbitrary output after the picker — quoted transcript proving the text is
// not live — is not a prefix and is correctly declined, so the only
// remaining false-positive risk (picker text quoted above an active composer
// with a visible cursor) is handled by the hidden-cursor oracle the caller
// consults, the same one inspectCodexSafetyPrompt already relies on.
func codexSafetyPartialCandidate(content string) bool {
	clean := normalizeCodexPane(content)
	flat := strings.Join(strings.Fields(clean), " ")
	for _, v := range codexSafetyPickerVariants {
		if !strings.Contains(flat, v.message) {
			continue
		}
		if codexSafetyCandidateFooterEndsPane(clean, flat, v.footer) {
			continue
		}
		msgIdx := strings.LastIndex(flat, v.message)
		tail := flat[msgIdx+len(v.message):]
		stream := " › 1. " + v.labels[0] + " 2. " + v.labels[1] + " 3. " + v.labels[2] + " " + v.footer
		if strings.HasPrefix(stream, tail) {
			return true
		}
	}
	return false
}

func codexSafetyCandidateFooterEndsPane(clean, flat, footer string) bool {
	if strings.HasSuffix(flat, footer) {
		return true
	}

	lines := strings.Split(clean, "\n")
	for idx := len(lines) - 1; idx >= 0; idx-- {
		statusLine := strings.TrimSpace(lines[idx])
		if statusLine == "" {
			continue
		}
		if codexStatusLineModel(statusLine) == "" {
			return false
		}
		candidateSuffix := footer + " " + strings.Join(strings.Fields(statusLine), " ")
		return strings.HasSuffix(flat, candidateSuffix)
	}
	return false
}

func codexPickerRow(line string) (label string, selected bool, ok bool) {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "›") {
		selected = true
		line = strings.TrimSpace(strings.TrimPrefix(line, "›"))
	}
	dot := strings.Index(line, ". ")
	if dot <= 0 {
		return "", false, false
	}
	for _, r := range line[:dot] {
		if r < '0' || r > '9' {
			return "", false, false
		}
	}
	label = strings.TrimSpace(line[dot+2:])
	return label, selected, label != ""
}

func navigationKeys(selected, target int) []string {
	if selected < 0 || target < 0 || selected == target {
		return nil
	}
	key, count := "Down", target-selected
	if count < 0 {
		key, count = "Up", -count
	}
	keys := make([]string, count)
	for idx := range keys {
		keys[idx] = key
	}
	return keys
}

// codexStatusLineModel reads Codex's default `model-with-reasoning ·
// current-dir` status line. Requiring the path-shaped second segment and
// searching only the bottom few visible rows avoids learning a model from
// ordinary transcript prose that happens to contain a middle dot. The model
// segment itself must not carry a line-leading prompt marker — a composer
// line is "glyph · typed text", and typed text ending in " · <path>" is the
// one shape that could otherwise impersonate the footer (#5383).
func codexStatusLineModel(content string) string {
	lines := strings.Split(normalizeCodexPane(content), "\n")
	seen := 0
	for idx := len(lines) - 1; idx >= 0 && seen < 6; idx-- {
		line := strings.TrimSpace(lines[idx])
		if line == "" {
			continue
		}
		seen++
		parts := strings.Split(line, " · ")
		if len(parts) < 2 {
			continue
		}
		directory := strings.TrimSpace(parts[1])
		if directory != "~" && !strings.HasPrefix(directory, "~/") && !strings.HasPrefix(directory, "/") {
			continue
		}
		model := strings.TrimSpace(parts[0])
		if model != "" && !strings.ContainsAny(model, codexComposerGlyphs+"\r\n") {
			return model
		}
	}
	return ""
}

func normalizeCodexPane(content string) string {
	return ansiCSISequence.ReplaceAllString(strings.ReplaceAll(content, "\r\n", "\n"), "")
}

func (t *TmuxSession) tapPromptKeys(keys ...string) error {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	args := []string{"send-keys", "-t", ExactTarget(t.sanitizedName)}
	args = append(args, keys...)
	if err := t.runTmuxBounded(ctx, args...); err != nil {
		joined := strings.Join(keys, " ")
		if ctx.Err() != nil {
			return fmt.Errorf("%w: send-keys %s after %s", ErrTmuxTimeout, joined, tmuxCommandTimeout)
		}
		if !t.ExistsOrUnknown() {
			return fmt.Errorf("%w: send-keys %s", ErrSessionGone, joined)
		}
		return fmt.Errorf("error sending %s keystroke(s): %w", joined, err)
	}
	return nil
}
