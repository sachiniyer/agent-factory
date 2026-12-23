package daemon

// The `af ask` rules (#8448), pinned on the handlers:
//
//   - the asker is stamped from the caller, and a question has one addressee;
//   - only the addressee answers — a question to human only the sessionless
//     human, never an agent session; a question to a session only that
//     session; nobody their own question;
//   - the first answer stands, a second is refused and changes nothing;
//   - asking human raises "needs you" on the asker, and answering clears only
//     the request that question raised.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/mail"
)

func askOptions(labels ...string) []mail.QuestionOption {
	out := make([]mail.QuestionOption, len(labels))
	for i, l := range labels {
		out[i] = mail.QuestionOption{Label: l}
	}
	return out
}

func (f *mailFixture) ask(t *testing.T, req AskQuestionRequest) AskQuestionResponse {
	t.Helper()
	if req.Question == "" {
		req.Question = "Which database?\nWe need one by Friday."
	}
	if req.Options == nil {
		req.Options = askOptions("Postgres", "SQLite")
	}
	var resp AskQuestionResponse
	require.NoError(t, f.cs.askQuestion(req, &resp))
	return resp
}

func (f *mailFixture) answer(req AnswerQuestionRequest) (AnswerQuestionResponse, error) {
	var resp AnswerQuestionResponse
	err := f.cs.answerQuestion(req, &resp)
	return resp, err
}

// A session can never answer a question to human — not the asker, not a
// sibling — and the sessionless human can.
func TestAsk_OnlyTheHumanAnswersAQuestionToHuman(t *testing.T) {
	f := newMailFixture(t)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	assert.Equal(t, "me", q.From, "the asker is stamped from the caller")
	assert.Equal(t, "human", q.To, "an empty to defaults to human")

	// The asker is refused as the asker (403); any other session gets the one
	// not-found refusal an unknown id gets (404).
	_, err := f.answer(AnswerQuestionRequest{SessionID: f.me.ID, ID: q.ID, Choices: []string{"Postgres"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), AskOwnQuestionLead)
	assert.Equal(t, http.StatusForbidden, mailHTTPStatus(t, err))
	_, err = f.answer(AnswerQuestionRequest{SessionID: f.peer.ID, ID: q.ID, Choices: []string{"Postgres"}})
	require.Error(t, err, "a sibling session must not answer a question to human")
	assert.Contains(t, err.Error(), AskNoSuchQuestionLead)
	assert.Equal(t, http.StatusNotFound, mailHTTPStatus(t, err))

	resp, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q.ID, Choices: []string{"Postgres"}})
	require.NoError(t, err)
	assert.Equal(t, QuestionStateAnswered, resp.State)
	require.NotNil(t, resp.Answer)
	assert.Equal(t, "human", resp.Answer.From)
	assert.Equal(t, []string{"Postgres"}, resp.Answer.Choices)

	// The asker reads the answer back.
	var got GetQuestionResponse
	require.NoError(t, f.cs.getQuestion(context.Background(), GetQuestionRequest{SessionID: f.me.ID, ID: q.ID}, &got))
	assert.Equal(t, QuestionStateAnswered, got.State)
	assert.Equal(t, resp.Answer.ID, got.Answer.ID)
}

// The first answer stands: a second is a 409 and the stored answer is the
// first one.
func TestAsk_SecondAnswerIsRefusedAndTheFirstStands(t *testing.T) {
	f := newMailFixture(t)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	first, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q.ID, Choices: []string{"SQLite"}})
	require.NoError(t, err)

	_, err = f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q.ID, Choices: []string{"Postgres"}})
	require.Error(t, err)
	assert.ErrorContains(t, err, mail.ErrAlreadyAnswered.Error())
	assert.Equal(t, http.StatusConflict, mailHTTPStatus(t, err))

	var got GetQuestionResponse
	require.NoError(t, f.cs.getQuestion(context.Background(), GetQuestionRequest{SessionID: f.me.ID, ID: q.ID}, &got))
	assert.Equal(t, first.Answer.ID, got.Answer.ID)
	assert.Equal(t, []string{"SQLite"}, got.Answer.Choices)
}

// A question to a session is answered by that session only, and nobody
// answers their own question.
func TestAsk_QuestionToASessionIsAnsweredOnlyByIt(t *testing.T) {
	f := newMailFixture(t)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID, To: "peer", AllowOther: true})
	assert.False(t, q.Attention, "a question to a session does not flag the human")

	_, err := f.answer(AnswerQuestionRequest{SessionID: f.me.ID, ID: q.ID, Text: "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), AskOwnQuestionLead)

	for _, req := range []AnswerQuestionRequest{
		{SessionID: f.lurker.ID, ID: q.ID, Text: "x"},
		{RepoID: f.repoA, ID: q.ID, Text: "x"}, // the human is not its addressee either
	} {
		_, err := f.answer(req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), AskNoSuchQuestionLead)
		assert.Equal(t, http.StatusNotFound, mailHTTPStatus(t, err))
	}

	resp, err := f.answer(AnswerQuestionRequest{SessionID: f.peer.ID, ID: q.ID, Text: "MySQL"})
	require.NoError(t, err)
	assert.Equal(t, "peer", resp.Answer.From)
	assert.Equal(t, "MySQL", resp.Answer.Text)
}

// Reading is for the two parties only.
func TestAsk_OnlyTheAskerAndAddresseeRead(t *testing.T) {
	f := newMailFixture(t)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID, To: "peer"})
	var got GetQuestionResponse
	err := f.cs.getQuestion(context.Background(), GetQuestionRequest{SessionID: f.lurker.ID, ID: q.ID}, &got)
	require.Error(t, err)
	assert.Equal(t, http.StatusNotFound, mailHTTPStatus(t, err))
	require.NoError(t, f.cs.getQuestion(context.Background(), GetQuestionRequest{SessionID: f.peer.ID, ID: q.ID}, &got))
	assert.Equal(t, "Which database?\nWe need one by Friday.", got.Question)

	var list ListQuestionsResponse
	require.NoError(t, f.cs.listQuestions(ListQuestionsRequest{SessionID: f.lurker.ID}, &list))
	assert.Empty(t, list.Questions)
	require.NoError(t, f.cs.listQuestions(ListQuestionsRequest{SessionID: f.peer.ID}, &list))
	require.Len(t, list.Questions, 1)
	assert.Equal(t, q.ID, list.Questions[0].ID)
}

func TestAsk_RefusesBadQuestionsAndAddressees(t *testing.T) {
	f := newMailFixture(t)
	for name, req := range map[string]AskQuestionRequest{
		"group":           {SessionID: f.me.ID, To: "@idle", Question: "q", Options: askOptions("a")},
		"itself":          {SessionID: f.me.ID, To: "me", Question: "q", Options: askOptions("a")},
		"no options":      {SessionID: f.me.ID, Question: "q", Options: []mail.QuestionOption{}},
		"duplicate label": {SessionID: f.me.ID, Question: "q", Options: askOptions("a", "A")},
		"nine options":    {SessionID: f.me.ID, Question: "q", Options: askOptions("1", "2", "3", "4", "5", "6", "7", "8", "9")},
	} {
		var resp AskQuestionResponse
		err := f.cs.askQuestion(req, &resp)
		require.Errorf(t, err, name)
		assert.Equalf(t, http.StatusBadRequest, mailHTTPStatus(t, err), name)
	}
	var resp AskQuestionResponse
	err := f.cs.askQuestion(AskQuestionRequest{SessionID: f.me.ID, To: "ghost", Question: "q", Options: askOptions("a")}, &resp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailUnknownRecipientLead)
}

func TestAsk_AnswerMustFitTheQuestion(t *testing.T) {
	f := newMailFixture(t)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	for name, req := range map[string]AnswerQuestionRequest{
		"unknown label":  {RepoID: f.repoA, ID: q.ID, Choices: []string{"MySQL"}},
		"two on single":  {RepoID: f.repoA, ID: q.ID, Choices: []string{"Postgres", "SQLite"}},
		"text, no other": {RepoID: f.repoA, ID: q.ID, Text: "MySQL"},
		"nothing":        {RepoID: f.repoA, ID: q.ID},
	} {
		_, err := f.answer(req)
		require.Errorf(t, err, name)
		assert.Equalf(t, http.StatusBadRequest, mailHTTPStatus(t, err), name)
	}
	// None of the refusals answered it.
	var got GetQuestionResponse
	require.NoError(t, f.cs.getQuestion(context.Background(), GetQuestionRequest{SessionID: f.me.ID, ID: q.ID}, &got))
	assert.Equal(t, QuestionStateOpen, got.State)
	assert.Nil(t, got.Answer)
}

// Asking human raises "needs you" on the asker with the question's summary,
// and answering clears exactly that request.
func TestAsk_AttentionIsRaisedAndClearedByItsOwnQuestion(t *testing.T) {
	f := newMailFixture(t)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID, Header: "DB choice"})
	require.True(t, q.Attention)
	att := f.me.Attention()
	require.NotNil(t, att)
	assert.Equal(t, "DB choice", att.Reason)
	assert.Equal(t, askAttentionOriginPrefix+q.ID, att.Origin)

	_, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q.ID, Choices: []string{"Postgres"}})
	require.NoError(t, err)
	assert.Nil(t, f.me.Attention(), "answering clears the request the question raised")
}

// Answering never clears an attention request the question did not raise.
func TestAsk_AnswerLeavesAnUnrelatedAttentionRequest(t *testing.T) {
	f := newMailFixture(t)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	require.True(t, q.Attention)

	// The agent raises its own request after asking.
	var set SetAttentionResponse
	require.NoError(t, f.cs.SetAttention(SetAttentionRequest{ID: f.me.ID, Reason: "look at the build"}, &set))

	_, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q.ID, Choices: []string{"Postgres"}})
	require.NoError(t, err)
	att := f.me.Attention()
	require.NotNil(t, att, "the agent's own request survives the answer")
	assert.Equal(t, "look at the build", att.Reason)
}

// With two open questions, answering the newer one re-raises the flag for
// the older one; answering a question whose flag was already replaced leaves
// the current flag alone.
func TestAsk_AttentionFollowsTheOpenQuestions(t *testing.T) {
	f := newMailFixture(t)
	q1 := f.ask(t, AskQuestionRequest{SessionID: f.me.ID, Header: "first"})
	q2 := f.ask(t, AskQuestionRequest{SessionID: f.me.ID, Header: "second"})
	require.Equal(t, askAttentionOriginPrefix+q2.ID, f.me.Attention().Origin)

	// q1's flag was replaced by q2's: answering q1 must not clear q2's.
	_, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q1.ID, Choices: []string{"Postgres"}})
	require.NoError(t, err)
	require.NotNil(t, f.me.Attention())
	assert.Equal(t, askAttentionOriginPrefix+q2.ID, f.me.Attention().Origin)

	// Answering q2 clears its flag and, nothing else being open, leaves none.
	_, err = f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q2.ID, Choices: []string{"Postgres"}})
	require.NoError(t, err)
	assert.Nil(t, f.me.Attention())

	// Two open, newest answered first: the flag moves to the older one.
	q3 := f.ask(t, AskQuestionRequest{SessionID: f.me.ID, Header: "third"})
	q4 := f.ask(t, AskQuestionRequest{SessionID: f.me.ID, Header: "fourth"})
	_, err = f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q4.ID, Choices: []string{"Postgres"}})
	require.NoError(t, err)
	require.NotNil(t, f.me.Attention())
	assert.Equal(t, askAttentionOriginPrefix+q3.ID, f.me.Attention().Origin)
	assert.Equal(t, "third", f.me.Attention().Reason)
}

// Racing answers: exactly one lands.
func TestAsk_ConcurrentAnswersOneWins(t *testing.T) {
	f := newMailFixture(t)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q.ID, Choices: []string{"Postgres"}})
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		}
	}
	assert.Equal(t, 1, ok)
}

// A waiting get wakes on the answer rather than sleeping out its wait.
func TestAsk_GetWaitWakesOnTheAnswer(t *testing.T) {
	f := newMailFixture(t)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	done := make(chan GetQuestionResponse, 1)
	go func() {
		var got GetQuestionResponse
		_ = f.cs.getQuestion(context.Background(), GetQuestionRequest{SessionID: f.me.ID, ID: q.ID, WaitMs: 60_000}, &got)
		done <- got
	}()
	time.Sleep(50 * time.Millisecond)
	_, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q.ID, Choices: []string{"SQLite"}})
	require.NoError(t, err)
	select {
	case got := <-done:
		assert.Equal(t, QuestionStateAnswered, got.State)
	case <-time.After(10 * time.Second):
		t.Fatal("a waiting GetQuestion did not wake on the answer")
	}
}

// --all spans every project for the human and is refused for a session.
func TestAsk_ListAllProjectsIsHumanOnly(t *testing.T) {
	f := newMailFixture(t)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	var list ListQuestionsResponse
	require.NoError(t, f.cs.listQuestions(ListQuestionsRequest{AllProjects: true}, &list))
	require.Len(t, list.Questions, 1)
	assert.Equal(t, q.ID, list.Questions[0].ID)
	assert.Equal(t, f.repoA, list.Questions[0].RepoID)

	err := f.cs.listQuestions(ListQuestionsRequest{SessionID: f.me.ID, AllProjects: true}, &list)
	require.Error(t, err)
	assert.Equal(t, http.StatusForbidden, mailHTTPStatus(t, err))

	// Answered questions leave the default (open) list.
	_, err = f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q.ID, Choices: []string{"SQLite"}})
	require.NoError(t, err)
	require.NoError(t, f.cs.listQuestions(ListQuestionsRequest{RepoID: f.repoA}, &list))
	assert.Empty(t, list.Questions)
	require.NoError(t, f.cs.listQuestions(ListQuestionsRequest{RepoID: f.repoA, State: "answered"}, &list))
	assert.Len(t, list.Questions, 1)
}

// A raise that runs after the answer landed — the ask racing its own answer —
// does nothing: "needs you" never stands for an answered question (Codex on
// #8515).
func TestAsk_RaiseAfterTheAnswerIsANoOp(t *testing.T) {
	f := newMailFixture(t)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID, To: "peer"}) // no flag raised for a session question
	_, err := f.answer(AnswerQuestionRequest{SessionID: f.peer.ID, ID: q.ID, Choices: []string{"Postgres"}})
	require.NoError(t, err)
	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	assert.False(t, f.mgr.raiseAskAttention(f.repoA, "me", q.ID, "late", box))
	assert.Nil(t, f.me.Attention())
}

// An id the caller may not touch answers exactly like an id that does not
// exist — same status, same text with the id swapped — for a foreign
// question, for foreign plain mail, on both GetQuestion and AnswerQuestion.
// No caller learns from a refusal whether an id exists or whose it is.
func TestAsk_ForeignAndUnknownIDsAreIndistinguishable(t *testing.T) {
	f := newMailFixture(t)
	foreignQ := f.ask(t, AskQuestionRequest{SessionID: f.me.ID, To: "peer"})
	foreignMail := f.send(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "private"})
	const unknown = "01ZZZZZZZZZZZZZZZZZZZZZZZZ"

	refusal := func(id string, answer bool) (int, string) {
		var err error
		if answer {
			_, err = f.answer(AnswerQuestionRequest{SessionID: f.lurker.ID, ID: id, Text: "x"})
		} else {
			var got GetQuestionResponse
			err = f.cs.getQuestion(context.Background(), GetQuestionRequest{SessionID: f.lurker.ID, ID: id}, &got)
		}
		require.Error(t, err)
		return mailHTTPStatus(t, err), strings.ReplaceAll(err.Error(), id, "<ID>")
	}
	for _, answer := range []bool{false, true} {
		wantCode, wantMsg := refusal(unknown, answer)
		assert.Equal(t, http.StatusNotFound, wantCode)
		for _, id := range []string{foreignQ.ID, foreignMail.ID} {
			code, msg := refusal(id, answer)
			assert.Equal(t, wantCode, code, "answer=%v id=%s", answer, id)
			assert.Equal(t, wantMsg, msg, "answer=%v id=%s", answer, id)
		}
	}
}

// get/wait handing the answer to its asker marks the answer read for the
// asker — only the asker, idempotently — so an asker following the
// documented flow does not accumulate unread answers (Codex on #8515).
func TestAsk_GetMarksTheAnswerReadForTheAskerOnly(t *testing.T) {
	f := newMailFixture(t)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	ans, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q.ID, Choices: []string{"Postgres"}})
	require.NoError(t, err)
	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	handled := func() bool {
		m, err := box.store.Get(ans.Answer.ID)
		require.NoError(t, err)
		_, ok := m.HandledAt["me"]
		return ok
	}
	require.False(t, handled(), "a fresh answer is unread")

	// The addressee (human) reading the question marks nothing.
	var got GetQuestionResponse
	require.NoError(t, f.cs.getQuestion(context.Background(), GetQuestionRequest{RepoID: f.repoA, ID: q.ID}, &got))
	assert.False(t, handled(), "only the asker's read marks the answer")

	// The asker's get marks it, and a second get is a harmless no-op.
	for range 2 {
		require.NoError(t, f.cs.getQuestion(context.Background(), GetQuestionRequest{SessionID: f.me.ID, ID: q.ID}, &got))
		assert.Equal(t, QuestionStateAnswered, got.State)
		assert.True(t, handled())
	}
	assert.Empty(t, box.store.Unhandled("me", mail.UnhandledFilter{}), "nothing left unread for the asker")

	// A waiting get that wakes on the answer marks it too.
	q2 := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	done := make(chan GetQuestionResponse, 1)
	go func() {
		var w GetQuestionResponse
		_ = f.cs.getQuestion(context.Background(), GetQuestionRequest{SessionID: f.me.ID, ID: q2.ID, WaitMs: 60_000}, &w)
		done <- w
	}()
	time.Sleep(50 * time.Millisecond)
	ans2, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q2.ID, Choices: []string{"SQLite"}})
	require.NoError(t, err)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the wait did not wake")
	}
	m, err := box.store.Get(ans2.Answer.ID)
	require.NoError(t, err)
	assert.Contains(t, m.HandledAt, "me")
}

// Three open questions, the newest two answered at once: whichever settle
// runs last, the flag ends on the oldest — the one still open — and never
// drops while it is (Codex on #8515).
func TestAsk_ConcurrentAnswersKeepTheFlagOnTheOldestOpenQuestion(t *testing.T) {
	f := newMailFixture(t)
	for round := range 10 {
		q1 := f.ask(t, AskQuestionRequest{SessionID: f.me.ID, Header: "oldest"})
		q2 := f.ask(t, AskQuestionRequest{SessionID: f.me.ID, Header: "middle"})
		q3 := f.ask(t, AskQuestionRequest{SessionID: f.me.ID, Header: "newest"})
		require.Equal(t, askAttentionOriginPrefix+q3.ID, f.me.Attention().Origin)

		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, id := range []string{q2.ID, q3.ID} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: id, Choices: []string{"Postgres"}})
				assert.NoError(t, err)
			}()
		}
		close(start)
		wg.Wait()

		att := f.me.Attention()
		require.NotNilf(t, att, "round %d: the flag dropped while the oldest question is open", round)
		assert.Equalf(t, askAttentionOriginPrefix+q1.ID, att.Origin, "round %d", round)
		assert.Equalf(t, "oldest", att.Reason, "round %d", round)

		_, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q1.ID, Choices: []string{"Postgres"}})
		require.NoError(t, err)
		require.Nilf(t, f.me.Attention(), "round %d: no open question, no flag", round)
	}
}

// One session's history (#8448 follow-up): from keeps one asker, since keeps
// what that session asked once it existed, limit keeps the newest and total
// still counts every match; order newest reverses the list.
func TestAsk_ListFiltersOneSessionsHistory(t *testing.T) {
	f := newMailFixture(t)
	var ids []string
	for range 3 {
		q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
		_, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q.ID, Choices: []string{"SQLite"}})
		require.NoError(t, err)
		ids = append(ids, q.ID)
	}
	other := f.ask(t, AskQuestionRequest{SessionID: f.peer.ID})
	_, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: other.ID, Choices: []string{"SQLite"}})
	require.NoError(t, err)

	var list ListQuestionsResponse
	require.NoError(t, f.cs.listQuestions(ListQuestionsRequest{
		RepoID: f.repoA, State: QuestionStateAnswered, From: "me", Limit: 2, Order: QuestionOrderNewest,
	}, &list))
	assert.Equal(t, 3, list.Total)
	require.Len(t, list.Questions, 2)
	assert.Equal(t, ids[2], list.Questions[0].ID)
	assert.Equal(t, ids[1], list.Questions[1].ID)

	// A time after every question keeps none: a later holder of the title
	// does not inherit them.
	require.NoError(t, f.cs.listQuestions(ListQuestionsRequest{
		RepoID: f.repoA, State: QuestionStateAnswered, From: "me", Since: time.Now().Add(time.Hour),
	}, &list))
	assert.Equal(t, 0, list.Total)
	assert.Empty(t, list.Questions)

	for _, bad := range []ListQuestionsRequest{{RepoID: f.repoA, Order: "sideways"}, {RepoID: f.repoA, Limit: -1}} {
		err := f.cs.listQuestions(bad, &list)
		require.Error(t, err)
		assert.Equal(t, http.StatusBadRequest, mailHTTPStatus(t, err))
	}
}

// #8668: a question records its asker's session id, stamped by the daemon,
// and a history read by that id finds it under any title — the archived
// session renamed to free its title — while a later holder of the title,
// with another id, sees none of it even without a time floor.
func TestAsk_ListMatchesTheAskersSessionID(t *testing.T) {
	f := newMailFixture(t)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	_, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q.ID, Choices: []string{"SQLite"}})
	require.NoError(t, err)

	var list ListQuestionsResponse
	require.NoError(t, f.cs.listQuestions(ListQuestionsRequest{
		RepoID: f.repoA, State: QuestionStateAnswered, From: "me-1", FromSessionID: f.me.ID,
	}, &list))
	require.Len(t, list.Questions, 1, "the renamed session keeps its history")
	assert.Equal(t, q.ID, list.Questions[0].ID)
	assert.Equal(t, f.me.ID, list.Questions[0].FromSessionID)

	require.NoError(t, f.cs.listQuestions(ListQuestionsRequest{
		RepoID: f.repoA, State: QuestionStateAnswered, From: "me", FromSessionID: "a-later-me",
	}, &list))
	assert.Empty(t, list.Questions, "a later holder of the title does not inherit it")
}

// A plain send cannot forge a question's asker id (#8668): histories match on
// it alone, so a question naming another session's id would land in that
// session's history. Only AskQuestion stamps it.
func TestMailSend_RefusesAQuestionNamingAnAskerID(t *testing.T) {
	f := newMailFixture(t)
	forged := json.RawMessage(`{"question":"Which?","options":[{"label":"a"}],"from_session_id":"` + f.peer.ID + `"}`)
	err := f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: "human", Type: string(mail.TypeQuestion), Payload: forged})
	require.Error(t, err)
	assert.Equal(t, http.StatusBadRequest, mailHTTPStatus(t, err))

	var list ListQuestionsResponse
	require.NoError(t, f.cs.listQuestions(ListQuestionsRequest{RepoID: f.repoA, State: "all", FromSessionID: f.peer.ID}, &list))
	assert.Empty(t, list.Questions, "nothing was stored under the peer's id")
}
