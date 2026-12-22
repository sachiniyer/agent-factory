package app

import (
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/overlay"
)

// The answered-questions list (#8448 follow-up): the selected session's
// answered `af ask` questions, newest first, behind KeyAnsweredQuestions (I).
// It is collapsed by default in both senses — nothing shows until the key is
// pressed, and inside, each entry is one line until enter expands it. The TUI
// reads as the sessionless operator, like the answer form, so it sees the
// session's questions to human.

// answeredQuestionsLimit bounds one read: the newest this many are listed, and
// the title still counts every answered question (the response's total).
const answeredQuestionsLimit = 50

// answeredQuestionsRequest is the read for one session's history. A stored
// question records only its asker's title, and a killed session's title can be
// reused, so Since is the session's own creation time: a previous holder's
// questions are older than this session and stay out of its list. It is cut to
// the whole second so a creation time that crossed a coarser clock or format
// can never hide a question the session asked in its first second.
func answeredQuestionsRequest(target sessionActionTarget) daemon.ListQuestionsRequest {
	return daemon.ListQuestionsRequest{
		RepoID: target.repoID,
		State:  daemon.QuestionStateAnswered,
		From:   target.title,
		Since:  target.createdAt.Truncate(time.Second),
		Limit:  answeredQuestionsLimit,
		Order:  daemon.QuestionOrderNewest,
	}
}

// answeredQuestionsLoadedMsg carries the list the key asked for.
type answeredQuestionsLoadedMsg struct {
	target sessionActionTarget
	resp   daemon.ListQuestionsResponse
	err    error
}

// handleAnsweredQuestions is the key: it reads the selected session's history
// off the event loop.
func (m *home) handleAnsweredQuestions() (tea.Model, tea.Cmd) {
	selected := m.sidebar.RowVerbTarget()
	if selected == nil {
		return m, m.noRowTargetNotice()
	}
	target := captureSessionActionTarget(selected, m.repoID)
	list := listQuestionsThroughDaemon
	return m, func() tea.Msg {
		resp, err := list(answeredQuestionsRequest(target))
		return answeredQuestionsLoadedMsg{target: target, resp: resp, err: err}
	}
}

// handleAnsweredQuestionsLoaded opens the list, fenced like the answer form: a
// load that lands after the TUI left the project, moved to another row, or
// opened another overlay is dropped.
func (m *home) handleAnsweredQuestionsLoaded(msg answeredQuestionsLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.handleError(fmt.Errorf("could not load the answered questions of session '%s': %w", msg.target.title, msg.err))
	}
	if m.state != stateDefault || !m.questionLoadStillCurrent(msg.target) {
		return m, nil
	}
	entries := answeredEntries(msg.resp.Questions, msg.target.title)
	if len(entries) == 0 {
		return m, m.handleNotice(fmt.Errorf("session '%s' has no answered questions", msg.target.title))
	}
	m.answeredOverlay = overlay.NewAnsweredOverlay(msg.target.title, msg.resp.Total, entries)
	m.layoutAnsweredOverlay()
	m.state = stateAnsweredQuestions
	return m, nil
}

// answeredEntries maps the daemon's views onto the overlay's entries, keeping
// only answered questions the session asked the human — the daemon already
// filtered them; this guards an older daemon that ignores the new fields.
func answeredEntries(views []daemon.QuestionView, asker string) []overlay.AnsweredEntry {
	out := make([]overlay.AnsweredEntry, 0, len(views))
	for _, q := range views {
		if q.From != asker || q.To != askHuman || q.Answer == nil {
			continue
		}
		out = append(out, overlay.AnsweredEntry{
			Summary:  questionViewSummary(q),
			Question: q.Question,
			Choices:  q.Answer.Choices,
			Text:     q.Answer.Text,
			By:       q.Answer.From,
			At:       q.Answer.CreatedAt,
		})
	}
	return out
}

// questionViewSummary is the header chip, else the question's first line.
func questionViewSummary(q daemon.QuestionView) string {
	if h := strings.TrimSpace(q.Header); h != "" {
		return h
	}
	first, _, _ := strings.Cut(q.Question, "\n")
	return strings.TrimSpace(first)
}

// layoutAnsweredOverlay sizes the list like the answer form.
func (m *home) layoutAnsweredOverlay() {
	if m.answeredOverlay == nil {
		return
	}
	m.answeredOverlay.SetWidth(max(int(float32(m.termWidth)*0.7), 60))
	m.answeredOverlay.SetMaxSize(m.termWidth, m.termHeight)
}

// handleStateAnsweredQuestions routes keys while the list is open; esc closes.
func (m *home) handleStateAnsweredQuestions(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.answeredOverlay == nil || m.answeredOverlay.HandleKeyPress(msg) {
		m.closeAnsweredOverlay()
	}
	return m, nil
}

func (m *home) closeAnsweredOverlay() {
	m.answeredOverlay = nil
	m.state = stateDefault
	m.menu.SetState(ui.StateDefault)
}
