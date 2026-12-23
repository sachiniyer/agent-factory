package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// questionRowInstance is a live row whose attention request the open question
// qid raised, the way daemon/ask.go raiseAskAttention leaves it (#8448).
func questionRowInstance(t *testing.T, title, qid string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	_, err = inst.SetOwnedAttention("Which DB?", session.AttentionOriginAskPrefix+qid, time.Now())
	require.NoError(t, err)
	return inst
}

func openQuestion(id, from string, multi, other bool) daemon.QuestionView {
	return daemon.QuestionView{
		ID: id, RepoID: "repo-1", From: from, To: askHuman, State: daemon.QuestionStateOpen,
		Question: "Which database should the cache use?", Header: "Which DB?",
		Options: []mail.QuestionOption{{Label: "Postgres", Description: "the one we run"}, {Label: "SQLite"}},
		Multi:   multi, AllowOther: other,
	}
}

// stubAskSeams swaps the three daemon seams for the length of a test.
func stubAskSeams(t *testing.T,
	list func(daemon.ListQuestionsRequest) (daemon.ListQuestionsResponse, error),
	answer func(daemon.AnswerQuestionRequest) (daemon.AnswerQuestionResponse, error),
	get func(daemon.GetQuestionRequest) (daemon.QuestionView, error),
) {
	t.Helper()
	pl, pa, pg := listQuestionsThroughDaemon, answerQuestionThroughDaemon, getQuestionThroughDaemon
	listQuestionsThroughDaemon, answerQuestionThroughDaemon, getQuestionThroughDaemon = list, answer, get
	t.Cleanup(func() {
		listQuestionsThroughDaemon, answerQuestionThroughDaemon, getQuestionThroughDaemon = pl, pa, pg
	})
}

func TestPickQuestionPrefersTheRowsQuestionElseTheNewest(t *testing.T) {
	qs := []daemon.QuestionView{
		openQuestion("q-1", "worker", false, false),
		openQuestion("q-2", "other", false, false),
		openQuestion("q-3", "worker", false, false),
		{ID: "q-4", From: "worker", To: "reviewer", State: daemon.QuestionStateOpen},
		openQuestion("q-5", "worker", false, false),
	}
	view, open, ok := pickQuestion(qs, "worker", "", "q-3")
	require.True(t, ok)
	require.Equal(t, "q-3", view.ID, "the question whose mark the row shows")
	require.Equal(t, 3, open, "only the asker's open questions to human count")

	view, _, ok = pickQuestion(qs, "worker", "", "")
	require.True(t, ok)
	require.Equal(t, "q-5", view.ID, "without a mark, the newest — list order is oldest first")

	view, _, ok = pickQuestion(qs, "worker", "", "gone")
	require.True(t, ok)
	require.Equal(t, "q-5", view.ID, "a mark naming an answered question falls back to the newest")

	_, open, ok = pickQuestion(qs, "nobody", "", "")
	require.False(t, ok)
	require.Zero(t, open)

	// #8668: a question stamped with its asker's id goes with that session,
	// not with whoever holds the title now.
	stamped := openQuestion("q-6", "worker", false, false)
	stamped.FromSessionID = "sess-old"
	_, open, _ = pickQuestion(append(qs, stamped), "worker", "sess-new", "")
	require.Equal(t, 3, open, "the earlier holder's stamped question is not the new holder's")
	view, open, ok = pickQuestion(append(qs, stamped), "worker-1", "sess-old", "")
	require.True(t, ok)
	require.Equal(t, "q-6", view.ID, "the renamed session keeps its stamped question")
	require.Equal(t, 1, open)
}

// openAnswerForm drives the answer key through the list fetch to the open
// form.
func openAnswerForm(t *testing.T, h *home) {
	t.Helper()
	_, cmd := h.handleAnswerQuestion()
	require.NotNil(t, cmd)
	msg := cmd()
	loaded, ok := msg.(questionLoadedMsg)
	require.True(t, ok)
	_, _ = h.Update(loaded)
	require.Equal(t, stateAnswerQuestion, h.state)
	require.NotNil(t, h.answerOverlay)
}

// TestAnswerQuestionSendsTheChoiceAsTheOperator pins the round trip: the
// answer key lists the project's open questions as the sessionless operator,
// opens the form on the row's question, and enter sends the cursor's option
// for that question — no session id, so the daemon stamps the answer human.
func TestAnswerQuestionSendsTheChoiceAsTheOperator(t *testing.T) {
	h := newTestHome(t)
	h.store.AddInstance(questionRowInstance(t, "worker", "q-1"))
	h.sidebar.SetSelectedInstance(0)

	var listed daemon.ListQuestionsRequest
	var sent []daemon.AnswerQuestionRequest
	q := openQuestion("q-1", "worker", false, true)
	stubAskSeams(t,
		func(req daemon.ListQuestionsRequest) (daemon.ListQuestionsResponse, error) {
			listed = req
			return daemon.ListQuestionsResponse{Questions: []daemon.QuestionView{q}}, nil
		},
		func(req daemon.AnswerQuestionRequest) (daemon.AnswerQuestionResponse, error) {
			sent = append(sent, req)
			v := q
			v.State = daemon.QuestionStateAnswered
			v.Answer = &daemon.AnswerView{From: askHuman, Choices: req.Choices}
			return daemon.AnswerQuestionResponse{QuestionView: v}, nil
		},
		func(daemon.GetQuestionRequest) (daemon.QuestionView, error) {
			t.Fatal("a landed answer needs no read-back")
			return daemon.QuestionView{}, nil
		})

	openAnswerForm(t, h)
	require.Equal(t, daemon.ListQuestionsRequest{RepoID: h.repoID, State: daemon.QuestionStateOpen}, listed,
		"the list names the project and no session: the operator's identity")

	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyDown})
	_, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.Equal(t, stateDefault, h.state, "enter closes the form")
	require.Nil(t, h.answerOverlay)
	require.NotNil(t, cmd)
	done, ok := cmd().(questionAnsweredMsg)
	require.True(t, ok)
	require.Equal(t, []daemon.AnswerQuestionRequest{{RepoID: "repo-1", ID: "q-1", Choices: []string{"SQLite"}}}, sent)
	require.Empty(t, sent[0].SessionID)

	_, _ = h.Update(done)
	require.Equal(t, "Answered 'worker' · SQLite", statusNoticeText(h))
}

// TestAnswerQuestionEscChangesNothing pins esc: the form closes and no answer
// is sent.
func TestAnswerQuestionEscChangesNothing(t *testing.T) {
	h := newTestHome(t)
	h.store.AddInstance(questionRowInstance(t, "worker", "q-1"))
	h.sidebar.SetSelectedInstance(0)
	stubAskSeams(t,
		func(daemon.ListQuestionsRequest) (daemon.ListQuestionsResponse, error) {
			return daemon.ListQuestionsResponse{Questions: []daemon.QuestionView{openQuestion("q-1", "worker", false, true)}}, nil
		},
		func(daemon.AnswerQuestionRequest) (daemon.AnswerQuestionResponse, error) {
			t.Fatal("esc must not send an answer")
			return daemon.AnswerQuestionResponse{}, nil
		}, nil)

	openAnswerForm(t, h)
	_, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEsc})
	require.Equal(t, stateDefault, h.state)
	require.Nil(t, h.answerOverlay)
	if cmd != nil {
		_, isAnswer := cmd().(questionAnsweredMsg)
		require.False(t, isAnswer)
	}
}

// TestAnswerQuestionUnfitAnswerKeepsTheFormOpen pins the local check: a
// multi-select with nothing checked is refused in the form, in its own words,
// and nothing is sent.
func TestAnswerQuestionUnfitAnswerKeepsTheFormOpen(t *testing.T) {
	h := newTestHome(t)
	h.store.AddInstance(questionRowInstance(t, "worker", "q-1"))
	h.sidebar.SetSelectedInstance(0)
	stubAskSeams(t,
		func(daemon.ListQuestionsRequest) (daemon.ListQuestionsResponse, error) {
			return daemon.ListQuestionsResponse{Questions: []daemon.QuestionView{openQuestion("q-1", "worker", true, false)}}, nil
		},
		func(daemon.AnswerQuestionRequest) (daemon.AnswerQuestionResponse, error) {
			t.Fatal("an answer that cannot fit must not be sent")
			return daemon.AnswerQuestionResponse{}, nil
		}, nil)

	openAnswerForm(t, h)
	h.answerOverlay.SetMaxSize(100, 40)
	_, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.Nil(t, cmd)
	require.Equal(t, stateAnswerQuestion, h.state, "the form stays open")
	require.Contains(t, h.answerOverlay.Render(), "Check at least one option with space.")
}

// TestAnswerQuestionConflictShowsTheStandingAnswer pins the 409: someone
// answered first, so the TUI reads the question back and shows the answer
// that stands rather than a bare refusal.
func TestAnswerQuestionConflictShowsTheStandingAnswer(t *testing.T) {
	h := newTestHome(t)
	q := openQuestion("q-1", "worker", false, true)
	standing := q
	standing.State = daemon.QuestionStateAnswered
	standing.Answer = &daemon.AnswerView{From: askHuman, Choices: []string{"Postgres"}}
	stubAskSeams(t, nil,
		func(daemon.AnswerQuestionRequest) (daemon.AnswerQuestionResponse, error) {
			return daemon.AnswerQuestionResponse{}, errors.New("question is already answered")
		},
		func(req daemon.GetQuestionRequest) (daemon.QuestionView, error) {
			require.Equal(t, daemon.GetQuestionRequest{RepoID: "repo-1", ID: "q-1"}, req)
			return standing, nil
		})

	target := sessionActionTarget{id: "worker-id", title: "worker", repoID: h.repoID}
	done, ok := h.answerQuestionCmd(target, q, mail.AnswerPayload{Choices: []string{"SQLite"}})().(questionAnsweredMsg)
	require.True(t, ok)
	require.NotNil(t, done.standing)
	_, _ = h.Update(done)
	require.True(t, statusNoticeIsFailure(h))
	require.Equal(t, "question from 'worker' was already answered by human: Postgres", statusNoticeText(h))
}

// TestAnswerQuestionNoOpenQuestionIsANotice pins the key on a row with
// nothing to answer: a notice, and no form.
func TestAnswerQuestionNoOpenQuestionIsANotice(t *testing.T) {
	h := newTestHome(t)
	inst, _ := attentionActionInstance(t, "worker")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	stubAskSeams(t,
		func(daemon.ListQuestionsRequest) (daemon.ListQuestionsResponse, error) {
			return daemon.ListQuestionsResponse{}, nil
		}, nil, nil)

	_, cmd := h.handleAnswerQuestion()
	_, _ = h.Update(cmd())
	require.Equal(t, stateDefault, h.state)
	require.Nil(t, h.answerOverlay)
	require.Equal(t, "session 'worker' has no open question for you", statusNoticeText(h))
}

// TestDismissOnQuestionRowLeavesTheQuestionOpen pins the `!` decision: on a
// row whose mark stands for a question, `!` retires only the attention
// request — the same keyed clear as any row — and says the question stays
// open and which key still answers it.
func TestDismissOnQuestionRowLeavesTheQuestionOpen(t *testing.T) {
	h := newTestHome(t)
	inst := questionRowInstance(t, "worker", "q-1")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	var got daemon.SetAttentionRequest
	restore := SetAttentionClearerForTest(func(req daemon.SetAttentionRequest) error {
		got = req
		return nil
	})
	defer restore()

	_, cmd := h.handleDismissAttention()
	require.NotNil(t, cmd)
	done, ok := cmd().(attentionDismissedMsg)
	require.True(t, ok)
	require.True(t, got.Clear, "a dismiss, not an answer")
	require.True(t, done.question)
	_, _ = h.Update(done)
	require.Equal(t, "Attention dismissed on 'worker' · the question stays open · i answers it", statusNoticeText(h))
}

// TestAnswerRefusalTextKeepsTheReason pins the form's wording: only an empty
// answer gets the "how to answer here" sentence; a too-long free text keeps
// the daemon's own reason rather than being told to pick an option.
func TestAnswerRefusalTextKeepsTheReason(t *testing.T) {
	q := openQuestion("q-1", "worker", false, true)
	payload := mail.QuestionPayload{Question: q.Question, Options: q.Options, AllowOther: true}

	empty := mail.AnswerPayload{}
	err := mail.ValidateAnswer(payload, &empty)
	require.Error(t, err)
	require.Equal(t, "Type an answer on the Other line, or pick an option.", answerRefusalText(err, q, true))

	long := mail.AnswerPayload{Text: strings.Repeat("x", mail.MaxAnswerTextRunes+1)}
	err = mail.ValidateAnswer(payload, &long)
	require.Error(t, err)
	got := answerRefusalText(err, q, false)
	require.Contains(t, got, "the limit is 2000")
	require.NotContains(t, got, "Other line")
}

// TestQuestionLoadIsFencedByProjectAndSelection pins the load fence: a list
// that lands after the TUI switched project, or after the cursor moved to
// another session, opens no form — submitting it would answer the old
// question over a rail it does not belong to.
func TestQuestionLoadIsFencedByProjectAndSelection(t *testing.T) {
	q := openQuestion("q-1", "worker", false, true)
	setup := func(t *testing.T) (*home, questionLoadedMsg) {
		h := newTestHome(t)
		h.store.AddInstance(questionRowInstance(t, "worker", "q-1"))
		h.store.AddInstance(questionRowInstance(t, "other", "q-2"))
		h.sidebar.SetSelectedInstance(0)
		stubAskSeams(t, func(daemon.ListQuestionsRequest) (daemon.ListQuestionsResponse, error) {
			return daemon.ListQuestionsResponse{Questions: []daemon.QuestionView{q}}, nil
		}, nil, nil)
		_, cmd := h.handleAnswerQuestion()
		loaded, ok := cmd().(questionLoadedMsg)
		require.True(t, ok)
		require.True(t, loaded.found)
		return h, loaded
	}

	t.Run("project switched", func(t *testing.T) {
		h, loaded := setup(t)
		h.repoID = "another-project"
		_, _ = h.Update(loaded)
		require.Equal(t, stateDefault, h.state)
		require.Nil(t, h.answerOverlay)
	})
	t.Run("selection moved", func(t *testing.T) {
		h, loaded := setup(t)
		h.sidebar.SetSelectedInstance(1)
		_, _ = h.Update(loaded)
		require.Equal(t, stateDefault, h.state)
		require.Nil(t, h.answerOverlay)
	})
	t.Run("unchanged", func(t *testing.T) {
		h, loaded := setup(t)
		_, _ = h.Update(loaded)
		require.Equal(t, stateAnswerQuestion, h.state)
	})
}

// TestPaneQuestionBannerAdvertisesTheKeyOnlyForTheCursorTargetSession is the
// #8448 PR 3 wrong-target fix for the pane question banner. The pane banner
// renders its effective instance's open question and used to advertise
// `i answer` for whatever session the pane showed, but the answer key resolves
// its target from the sidebar cursor (RowVerbTarget) — a different session
// whenever the cursor is not on the pane's session. So a multi-pane workspace
// could advertise the key for one asker's question while `i` opened the answer
// form for another session's question. The banner now advertises the key only
// when the pane's effective instance is the cursor's session; the
// `? <question>` row itself is unchanged.
//
// This builds the divergent state with production mechanisms only: `s`'s
// open-pane path (openTestPane) commits a pane to asker; opening a second pane
// moves the focus/preview owner off it, so a later cursor move leaves the
// asker pane committed to asker while the cursor rests on another session.
// The asker pane's banner is then rendered through the real View() path that
// wires SetAnswerTarget to RowVerbTarget.
func TestPaneQuestionBannerAdvertisesTheKeyOnlyForTheCursorTargetSession(t *testing.T) {
	h := newTestHome(t)
	asker := questionRowInstance(t, "asker", "q-1")
	bystander := instanceWithFakeBackend(t, "bystander")
	third := instanceWithFakeBackend(t, "third")
	for _, inst := range []*session.Instance{asker, bystander, third} {
		h.store.AddInstance(inst)
	}
	h.sidebar.SetSelectedInstance(0) // asker
	_ = h.selectionChanged()
	resizeHome(h, 200, 40)

	askerPane := openTestPane(t, h, asker, 0)
	require.Same(t, asker, askerPane.Instance(), "precondition: asker's pane is committed to asker")
	askerWin := h.paneWindows[askerPane.ID()]
	require.NotNil(t, askerWin)
	askerBanner := func() string {
		// View() wires SetAnswerTarget(RowVerbTarget) into each pane, then the
		// window's own View() re-renders the banner against the synced target.
		_ = h.View()
		return askerWin.View()
	}

	// Cursor on asker: the pane's session IS the key's target, so the banner
	// advertises the key beside the question.
	assert.Contains(t, askerBanner(), "Which DB? · i answer",
		"the banner advertises the key when the cursor targets the pane's session")

	// Open a second pane (bystander) so the preview owner is no longer asker's
	// pane, then move the cursor onto third. asker's pane stays committed to
	// asker — the multi-pane divergence — while the key targets third.
	openTestPane(t, h, bystander, 0)
	h.sidebar.SetSelectedInstance(2) // third
	_ = h.selectionChanged()
	require.False(t, h.paneIsPreviewing(askerPane),
		"precondition: asker's pane is committed, not previewing")
	require.Same(t, asker, askerPane.Instance(),
		"precondition: the committed binding is still asker")
	require.Same(t, third, h.sidebar.RowVerbTarget(),
		"precondition: the key targets third, not asker")

	banner := askerBanner()
	assert.Contains(t, banner, "Which DB?",
		"the question row stays even when the key targets another session")
	assert.NotContains(t, banner, "i answer",
		"the banner never advertises a key whose target is not this pane's session")

	// The gate is dynamic: steering the cursor back onto asker re-advertises
	// the key — the banner tracks the cursor's target, not a one-shot drop.
	h.sidebar.SetSelectedInstance(0) // asker
	_ = h.selectionChanged()
	assert.Contains(t, askerBanner(), "Which DB? · i answer",
		"the banner re-advertises the key when the cursor targets the pane again")
}
