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
	q.CreatedAt = at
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
			answeredQuestion("q-2", "worker", now.Add(2*time.Second)),
			answeredQuestion("q-1", "worker", now.Add(time.Second)),
		}}, nil
	}, nil, nil)

	_, cmd := h.handleAnsweredQuestions()
	require.NotNil(t, cmd)
	_, _ = h.Update(cmd())

	assert.Equal(t, daemon.QuestionStateAnswered, listed.State)
	assert.Equal(t, "worker", listed.From)
	assert.Equal(t, inst.ID, listed.FromSessionID, "the history is read by the session's id (#8668)")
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

// An older daemon ignores the filter fields and sends no total: the TUI applies
// them itself (Codex on #8666) — only the session's own answered questions to
// human, none older than the session, newest first, cut to the limit, with the
// total counted before the cut.
func TestAnsweredEntriesApplyTheFilterForAnOlderDaemon(t *testing.T) {
	born := time.Now().Truncate(time.Second)
	req := daemon.ListQuestionsRequest{From: "worker", Since: born, Limit: 2, Order: daemon.QuestionOrderNewest}
	other := answeredQuestion("q-3", "other", born.Add(time.Minute))
	toPeer := answeredQuestion("q-4", "worker", born.Add(time.Minute))
	toPeer.To = "reviewer"
	reused := answeredQuestion("q-0", "worker", born.Add(-time.Hour)) // the title's previous holder
	oldest := answeredQuestion("q-1", "worker", born)
	oldest.Header = "First"
	middle := answeredQuestion("q-2", "worker", born.Add(time.Minute))
	middle.Header = "Second"
	newest := answeredQuestion("q-5", "worker", born.Add(2*time.Minute))
	newest.Header = "Third"
	// Oldest first, as an older daemon returns them.
	got, total := answeredEntries(daemon.ListQuestionsResponse{Questions: []daemon.QuestionView{
		reused, oldest, other, toPeer, middle, openQuestion("q-6", "worker", false, false), newest,
	}}, req)
	assert.Equal(t, 3, total, "the count is taken before the limit")
	require.Len(t, got, 2)
	assert.Equal(t, "Third", got[0].Summary, "newest first")
	assert.Equal(t, "Second", got[1].Summary)
	assert.Equal(t, []string{"Postgres"}, got[0].Choices)
	assert.Equal(t, askHuman, got[0].By)

	// A current daemon's total is kept.
	_, total = answeredEntries(daemon.ListQuestionsResponse{Total: 40, Questions: []daemon.QuestionView{newest}}, req)
	assert.Equal(t, 40, total)
}

// #8668: a question stamped with its asker's id is kept by the id alone — the
// session renamed to free its title keeps it, a later holder never gets it.
func TestAnsweredEntriesMatchTheAskersSessionID(t *testing.T) {
	born := time.Now()
	mine := answeredQuestion("q-1", "worker", born.Add(-time.Hour)) // asked as "worker", before a rename
	mine.FromSessionID = "sess-old"
	mine.Header = "Mine"
	theirs := answeredQuestion("q-2", "worker-1", born.Add(time.Minute))
	theirs.FromSessionID = "sess-new"
	resp := daemon.ListQuestionsResponse{Questions: []daemon.QuestionView{mine, theirs}}

	got, _ := answeredEntries(resp, daemon.ListQuestionsRequest{From: "worker-1", FromSessionID: "sess-old", Since: born})
	require.Len(t, got, 1)
	assert.Equal(t, "Mine", got[0].Summary)
	got, _ = answeredEntries(resp, daemon.ListQuestionsRequest{From: "worker", FromSessionID: "sess-other"})
	assert.Empty(t, got)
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
