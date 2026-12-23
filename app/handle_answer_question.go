package app

import (
	"errors"
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/overlay"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// Answering an `af ask` question from the TUI (#8448 PR 3). The agent asked
// the human and kept working; the selected row reads "? <header>", and the
// answer key opens a form over the question. The TUI is the sessionless
// operator — the one caller the daemon lets answer a question to human — so
// every request carries the project and no session id, exactly as
// `af ask answer` from a terminal outside any session does. Nothing reaches
// the agent's pane: the agent polls `af ask get` and finds the answer there.

// askHuman is the address of a question put to the human — the operator the
// TUI answers as.
const askHuman = "human"

// listQuestionsThroughDaemon lists the project's open questions to the
// operator. A read, so it rides the retrying transport. A package var so the
// app test suite can stub it without dialing a real daemon.
var listQuestionsThroughDaemon = func(req daemon.ListQuestionsRequest) (daemon.ListQuestionsResponse, error) {
	var resp daemon.ListQuestionsResponse
	err := withDaemonHTTP(func(c *apiclient.Client) error {
		r, e := c.ListQuestions(req)
		resp = r
		return e
	})
	return resp, err
}

// getQuestionThroughDaemon reads one question as it stands — the standing
// answer after a refused submit. A package var for the same reason.
var getQuestionThroughDaemon = func(req daemon.GetQuestionRequest) (daemon.QuestionView, error) {
	var resp daemon.QuestionView
	err := withDaemonHTTP(func(c *apiclient.Client) error {
		r, e := c.GetQuestion(req)
		resp = r
		return e
	})
	return resp, err
}

// answerQuestionThroughDaemon sends the answer. A mutation: the first answer
// stands, so it is never re-sent once the daemon may have received it.
var answerQuestionThroughDaemon = func(req daemon.AnswerQuestionRequest) (daemon.AnswerQuestionResponse, error) {
	var resp daemon.AnswerQuestionResponse
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		r, e := c.AnswerQuestion(req)
		resp = r
		return e
	})
	return resp, err
}

// questionLoadedMsg carries the question the answer key asked for.
type questionLoadedMsg struct {
	target sessionActionTarget
	view   daemon.QuestionView
	open   int
	found  bool
	err    error
}

// questionAnsweredMsg reports a submitted answer. standing is the question as
// the daemon holds it after a refusal: answered there means someone else's
// answer landed first (the 409 case), and the TUI shows that one.
type questionAnsweredMsg struct {
	target   sessionActionTarget
	view     daemon.QuestionView
	standing *daemon.QuestionView
	err      error
}

// pickQuestion chooses which of the asker's open questions to human the
// overlay shows: the one whose attention request the row shows, else the
// newest — the one the daemon re-raises attention for once an older one is
// answered. open is how many the asker has. A question stamped with its
// asker's session id must carry this session's (#8668): a reused title's new
// holder never answers for the session that had it before.
func pickQuestion(questions []daemon.QuestionView, title, sessionID, rowQID string) (view daemon.QuestionView, open int, ok bool) {
	asker := mail.QuestionFilter{From: title, FromSessionID: sessionID}
	for _, q := range questions {
		if !asker.MatchesAsker(q.From, q.FromSessionID, q.CreatedAt) || q.To != askHuman || q.State != daemon.QuestionStateOpen {
			continue
		}
		open++
		if !ok || view.ID != rowQID {
			view, ok = q, true
		}
	}
	return view, open, ok
}

// handleAnswerQuestion is the answer key. It works on any row, not only one
// whose mark says "?": a question stays open after `!` dismissed its
// attention request, and it must stay answerable from here.
func (m *home) handleAnswerQuestion() (tea.Model, tea.Cmd) {
	selected := m.sidebar.RowVerbTarget()
	if selected == nil {
		return m, m.noRowTargetNotice()
	}
	if selected.IsTearingDown() {
		return m, m.handleNotice(fmt.Errorf("session '%s' is being deleted", selected.Title))
	}
	rowQID := ""
	if tree.QuestionShown(selected) {
		rowQID = selected.Attention().QuestionID()
	}
	target := captureSessionActionTarget(selected, m.repoID)
	list := listQuestionsThroughDaemon
	return m, func() tea.Msg {
		resp, err := list(daemon.ListQuestionsRequest{RepoID: target.repoID, State: daemon.QuestionStateOpen})
		if err != nil {
			return questionLoadedMsg{target: target, err: err}
		}
		view, open, ok := pickQuestion(resp.Questions, target.title, target.id, rowQID)
		return questionLoadedMsg{target: target, view: view, open: open, found: ok}
	}
}

// handleQuestionLoaded opens the overlay on the fetched question, unless the
// user moved on to another overlay while the list was in flight.
func (m *home) handleQuestionLoaded(msg questionLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.handleError(fmt.Errorf("could not load the questions of session '%s': %w", msg.target.title, msg.err))
	}
	if !msg.found {
		return m, m.handleNotice(fmt.Errorf("session '%s' has no open question for you", msg.target.title))
	}
	// The load is fenced by the project and the row it was started for: one
	// that lands after the TUI left that project, or after the cursor moved
	// to another session, is dropped rather than opened over a rail it does
	// not belong to — the form would answer the old question there.
	if m.state != stateDefault || !m.questionLoadStillCurrent(msg.target) {
		return m, nil
	}
	q := msg.view
	opts := make([]overlay.AnswerOption, len(q.Options))
	for i, o := range q.Options {
		opts[i] = overlay.AnswerOption{Label: o.Label, Description: o.Description}
	}
	m.answerOverlay = overlay.NewAnswerOverlay(overlay.AnswerQuestion{
		Asker: q.From, Header: q.Header, Question: q.Question, Options: opts,
		Multi: q.Multi, AllowOther: q.AllowOther, Open: msg.open,
	})
	m.answerTarget = msg.target
	m.answerQuestion = q
	m.layoutAnswerOverlay()
	m.state = stateAnswerQuestion
	return m, nil
}

// questionLoadStillCurrent reports whether the TUI still shows the project
// and the selected session a question load was started for.
func (m *home) questionLoadStillCurrent(target sessionActionTarget) bool {
	if target.repoID != m.repoID || m.leavingProject() {
		return false
	}
	selected := m.sidebar.RowVerbTarget()
	return selected != nil && captureSessionActionTarget(selected, m.repoID).sameIdentity(target)
}

// layoutAnswerOverlay sizes the answer form like the other pickers.
func (m *home) layoutAnswerOverlay() {
	if m.answerOverlay == nil {
		return
	}
	// A floor keeps the form readable on a narrow terminal; SetMaxSize still
	// caps it to the screen.
	m.answerOverlay.SetWidth(max(int(float32(m.termWidth)*0.6), 60))
	m.answerOverlay.SetMaxSize(m.termWidth, m.termHeight)
}

// handleStateAnswerQuestion routes keys while the form is open. Esc closes it
// and changes nothing. Enter checks the answer against the question first —
// the same rule the daemon applies — so a form that cannot be sent stays open
// and says why, rather than round-tripping into the error box.
func (m *home) handleStateAnswerQuestion(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.answerOverlay == nil {
		m.state = stateDefault
		return m, nil
	}
	if !m.answerOverlay.HandleKeyPress(msg) {
		return m, nil
	}
	if !m.answerOverlay.IsSubmitted() {
		m.closeAnswerOverlay()
		return m, nil
	}
	choices, text := m.answerOverlay.Answer()
	q := m.answerQuestion
	payload := mail.QuestionPayload{
		Question: q.Question, Header: q.Header, Options: q.Options,
		Multi: q.Multi, AllowOther: q.AllowOther,
	}
	answer := mail.AnswerPayload{Choices: choices, Text: text}
	if err := mail.ValidateAnswer(payload, &answer); err != nil {
		m.answerOverlay.Reopen(answerRefusalText(err, q, len(choices) == 0 && strings.TrimSpace(text) == ""))
		return m, nil
	}
	target := m.answerTarget
	m.closeAnswerOverlay()
	return m, m.answerQuestionCmd(target, q, answer)
}

func (m *home) closeAnswerOverlay() {
	m.answerOverlay = nil
	m.state = stateDefault
	m.menu.SetState(ui.StateDefault)
}

// answerRefusalText turns a local validation refusal into the form's words.
// An empty answer — the one a form can easily send — says how to give one
// here, since the daemon's wording names the CLI's flags; any other refusal
// (a free text over the length limit) keeps the daemon's own reason.
func answerRefusalText(err error, q daemon.QuestionView, empty bool) string {
	if !errors.Is(err, mail.ErrInvalidAnswer) {
		return err.Error()
	}
	if empty {
		switch {
		case q.Multi && q.AllowOther:
			return "Check an option with space, or type an answer on the Other line."
		case q.Multi:
			return "Check at least one option with space."
		case q.AllowOther:
			return "Type an answer on the Other line, or pick an option."
		}
	}
	msg := strings.TrimPrefix(err.Error(), mail.ErrInvalidAnswer.Error()+": ")
	if msg == "" {
		return err.Error()
	}
	return strings.ToUpper(msg[:1]) + msg[1:] + "."
}

// answerQuestionCmd sends the answer off the event loop. On a refusal it reads
// the question back, so a 409 — someone answered first, from the web or a
// terminal — shows the answer that stands instead of a bare error.
func (m *home) answerQuestionCmd(target sessionActionTarget, q daemon.QuestionView, a mail.AnswerPayload) tea.Cmd {
	send, get := answerQuestionThroughDaemon, getQuestionThroughDaemon
	return func() tea.Msg {
		resp, err := send(daemon.AnswerQuestionRequest{RepoID: q.RepoID, ID: q.ID, Choices: a.Choices, Text: a.Text})
		if err == nil || apiclient.IsMutationCommitted(err) {
			return questionAnsweredMsg{target: target, view: resp.QuestionView, err: err}
		}
		log.ErrorLog.Printf("could not answer question %s of session %q: %v", q.ID, target.title, err)
		out := questionAnsweredMsg{target: target, view: q, err: err}
		if !mutationOutcomeUnknown(err) {
			if standing, gerr := get(daemon.GetQuestionRequest{RepoID: q.RepoID, ID: q.ID}); gerr == nil && standing.Answer != nil {
				out.standing = &standing
			}
		}
		return out
	}
}

// handleQuestionAnswered reports the outcome. The daemon clears the asking
// row's "?" itself and publishes it, so the TUI needs no optimistic clear.
func (m *home) handleQuestionAnswered(msg questionAnsweredMsg) (tea.Model, tea.Cmd) {
	if msg.standing != nil {
		return m, m.handleError(fmt.Errorf("question from '%s' was already answered by %s: %s",
			msg.target.title, msg.standing.Answer.From, answerSummary(msg.standing.Answer.Choices, msg.standing.Answer.Text)))
	}
	if msg.err != nil && !apiclient.IsMutationCommitted(msg.err) {
		if mutationOutcomeUnknown(msg.err) {
			return m, m.handleError(mutationOutcomeError(
				fmt.Sprintf("answering the question from '%s'", msg.target.title), "`af ask get "+msg.view.ID+"`", msg.err))
		}
		return m, m.handleError(fmt.Errorf("failed to answer the question from '%s': %w", msg.target.title, msg.err))
	}
	summary := "sent"
	if msg.view.Answer != nil {
		summary = answerSummary(msg.view.Answer.Choices, msg.view.Answer.Text)
	}
	if msg.err != nil {
		return m, m.showTransientMessage(fmt.Sprintf("Answered '%s' · %s, with warning: %v", msg.target.title, summary, msg.err))
	}
	return m, m.showTransientMessage(fmt.Sprintf("Answered '%s' · %s", msg.target.title, summary))
}

// answerSummary is an answer on one line: the choices, then any free text.
func answerSummary(choices []string, text string) string {
	parts := append([]string(nil), choices...)
	if t := strings.Join(strings.Fields(text), " "); t != "" {
		parts = append(parts, fmt.Sprintf("%q", t))
	}
	if len(parts) == 0 {
		return "no answer"
	}
	return strings.Join(parts, " · ")
}
