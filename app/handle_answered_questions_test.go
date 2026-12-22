package app

import (
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/keys"
)

func answeredQuestion(id, from string, at time.Time) daemon.QuestionView {
	q := openQuestion(id, from, false, true)
	q.State = daemon.QuestionStateAnswered
	q.Answer = &daemon.AnswerView{ID: id + "-a", From: askHuman, CreatedAt: at, Choices: []string{"Postgres"}}
	return q
}

// The key reads one session's history: its answered questions to human,
// newest first, bounded, and only those asked since the session was created —
// a killed session's reused title must not hand its history to the new one.
func TestAnsweredQuestionsListsTheSessionsHistory(t *testing.T) {
	h := newTestHome(t)
	inst := questionRowInstance(t, "worker", "q-open")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)

	now := time.Now()
	var listed daemon.ListQuestionsRequest
	stubAskSeams(t, func(req daemon.ListQuestionsRequest) (daemon.ListQuestionsResponse, error) {
		listed = req
		return daemon.ListQuestionsResponse{Total: 72, Questions: []daemon.QuestionView{
			answeredQuestion("q-2", "worker", now),
			answeredQuestion("q-1", "worker", now.Add(-time.Hour)),
		}}, nil
	}, nil, nil)

	_, cmd := h.handleAnsweredQuestions()
	require.NotNil(t, cmd)
	_, _ = h.Update(cmd())

	assert.Equal(t, daemon.QuestionStateAnswered, listed.State)
	assert.Equal(t, "worker", listed.From)
	assert.Equal(t, daemon.QuestionOrderNewest, listed.Order)
	assert.Equal(t, answeredQuestionsLimit, listed.Limit)
	assert.Empty(t, listed.SessionID, "the TUI reads as the sessionless operator")
	assert.False(t, listed.Since.IsZero())
	assert.False(t, listed.Since.After(inst.CreatedAt), "since never passes the session's own creation")
	assert.True(t, inst.CreatedAt.Sub(listed.Since) < time.Second)

	require.Equal(t, stateAnsweredQuestions, h.state)
	require.NotNil(t, h.answeredOverlay)
	assert.Equal(t, "Answered questions (72)", h.answeredOverlay.Title())
	assert.Equal(t, -1, h.answeredOverlay.Expanded(), "collapsed by default")

	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	assert.Equal(t, 0, h.answeredOverlay.Expanded())
	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyEsc})
	assert.Equal(t, stateDefault, h.state)
	assert.Nil(t, h.answeredOverlay)
}

func TestAnsweredQuestionsNoneIsANotice(t *testing.T) {
	h := newTestHome(t)
	h.store.AddInstance(questionRowInstance(t, "worker", "q-open"))
	h.sidebar.SetSelectedInstance(0)
	stubAskSeams(t, func(daemon.ListQuestionsRequest) (daemon.ListQuestionsResponse, error) {
		return daemon.ListQuestionsResponse{}, nil
	}, nil, nil)

	_, cmd := h.handleAnsweredQuestions()
	_, _ = h.Update(cmd())
	require.Equal(t, stateDefault, h.state)
	require.Nil(t, h.answeredOverlay)
	require.Equal(t, "session 'worker' has no answered questions", statusNoticeText(h))
}

// An older daemon ignores the filter fields; the TUI still shows only the
// session's own answered questions to human.
func TestAnsweredEntriesKeepOnlyTheAskersAnsweredQuestionsToHuman(t *testing.T) {
	now := time.Now()
	other := answeredQuestion("q-3", "other", now)
	toPeer := answeredQuestion("q-4", "worker", now)
	toPeer.To = "reviewer"
	got := answeredEntries([]daemon.QuestionView{
		answeredQuestion("q-1", "worker", now), other, toPeer, openQuestion("q-5", "worker", false, false),
	}, "worker")
	require.Len(t, got, 1)
	assert.Equal(t, "Which DB?", got[0].Summary)
	assert.Equal(t, []string{"Postgres"}, got[0].Choices)
	assert.Equal(t, askHuman, got[0].By)
}

func TestAnsweredQuestionsLoadIsFencedBySelection(t *testing.T) {
	h := newTestHome(t)
	h.store.AddInstance(questionRowInstance(t, "worker", "q-1"))
	h.store.AddInstance(questionRowInstance(t, "other", "q-2"))
	h.sidebar.SetSelectedInstance(0)
	stubAskSeams(t, func(daemon.ListQuestionsRequest) (daemon.ListQuestionsResponse, error) {
		return daemon.ListQuestionsResponse{Total: 1, Questions: []daemon.QuestionView{answeredQuestion("q-0", "worker", time.Now())}}, nil
	}, nil, nil)
	_, cmd := h.handleAnsweredQuestions()
	loaded := cmd()
	h.sidebar.SetSelectedInstance(1)
	_, _ = h.Update(loaded)
	require.Equal(t, stateDefault, h.state)
	require.Nil(t, h.answeredOverlay)
}

// The default key dispatches the list.
func TestAnsweredQuestionsKeyIsI(t *testing.T) {
	require.Equal(t, keys.KeyAnsweredQuestions, keys.GlobalKeyStringsMap["I"])
}
