package app

import (
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// attentionDismissedMsg reports completion of an async attention dismiss
// (#8449 TP-1, `!`). A nil err means the keyed clear landed; a non-nil err is
// surfaced in the error box unless the mutation outcome is uncertain or
// committed, which report their own shapes like the other row verbs.
type attentionDismissedMsg struct {
	target sessionActionTarget
	setAt  time.Time
	// question is set when the dismissed request stood for an open `af ask`
	// question (#8448): the question itself stays open, and the message says
	// so and names the key that still answers it.
	question bool
	err      error
}

// handleDismissAttention is the explicit dismiss verb (#8449 TP-1, `!`): the
// TUI's answer to the × on the web's session-header Attention chip and to
// `af sessions attention --clear`. It retires exactly the request the row
// showed — the keyed clear carries that request's set_at, so an agent that
// raised a newer one in the meantime keeps it. The daemon RPC writes durable
// state, so it runs off the event loop like the kill/archive commands rather
// than freezing the TUI.
//
// On a row whose request stands for an open `af ask` question (#8448), `!`
// still dismisses only the request: that is what the web's chip × and
// `af sessions attention --clear` do to the same request, and the question
// stays open — in `af ask list`, on the web, and behind the answer key here,
// which works on the row with or without the mark. Opening the answer form
// instead would make `!` mean "dismiss" on one row and "answer" on the next,
// and leave no way to say "not now" to a question.
func (m *home) handleDismissAttention() (tea.Model, tea.Cmd) {
	selected := m.sidebar.RowVerbTarget()
	if selected == nil {
		return m, m.noRowTargetNotice()
	}
	if selected.IsTearingDown() {
		return m, m.handleNotice(fmt.Errorf("session '%s' is being deleted", selected.Title))
	}
	att := selected.Attention()
	if att == nil || !tree.AttentionShown(selected) {
		return m, m.handleNotice(fmt.Errorf("session '%s' is not asking for attention", selected.Title))
	}
	target := captureSessionActionTarget(selected, m.repoID)
	return m, m.dismissAttentionCmd(target, att.SetAt, att.QuestionID() != "")
}

// dismissAttentionCmd runs the daemon clear off the event loop, mirroring
// resumeFromLimitCmd.
func (m *home) dismissAttentionCmd(target sessionActionTarget, setAt time.Time, question bool) tea.Cmd {
	clear := clearAttentionThroughDaemon
	return func() tea.Msg {
		err := clear(target.clearAttentionRequest(setAt))
		if err != nil && !apiclient.IsMutationCommitted(err) {
			log.ErrorLog.Printf("could not dismiss attention on session %q: %v", target.title, err)
		}
		return attentionDismissedMsg{target: target, setAt: setAt, question: question, err: err}
	}
}

// handleAttentionDismissed finalizes an async attention dismiss. On success
// the daemon cleared the request, persisted, and published the row; clear the
// local projection optimistically — keyed to the same request the RPC named,
// so a newer request the agent raised since the keypress survives here too —
// for instant feedback (the mark disappears without waiting for the next
// snapshot reconcile). A committed settlement warning clears the row too and
// remains visible as a completion message; a clean failure lands in the error
// box.
func (m *home) handleAttentionDismissed(msg attentionDismissedMsg) (tea.Model, tea.Cmd) {
	committedWarning := msg.err != nil && apiclient.IsMutationCommitted(msg.err)
	if msg.err != nil && !committedWarning {
		if mutationOutcomeUnknown(msg.err) {
			return m, m.handleError(mutationOutcomeError(
				fmt.Sprintf("dismissing attention on session '%s'", msg.target.title), "the session's row", msg.err))
		}
		return m, m.handleError(fmt.Errorf("failed to dismiss attention on session '%s': %w", msg.target.title, msg.err))
	}
	if inst := m.resolveSessionActionTarget(msg.target); inst != nil {
		inst.ClearAttention(msg.setAt)
	}
	done := fmt.Sprintf("Attention dismissed on '%s'", msg.target.title)
	if msg.question {
		done += " · the question stays open"
		if key := keys.GlobalKeyBindings[keys.KeyAnswerQuestion].Help().Key; key != "" {
			done += " · " + key + " answers it"
		}
	}
	if committedWarning {
		return m, m.showTransientMessage(fmt.Sprintf("%s, with warning: %v", done, msg.err))
	}
	return m, m.showTransientMessage(done)
}
