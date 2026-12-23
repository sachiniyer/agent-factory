package mail

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testQuestionPayload() QuestionPayload {
	return QuestionPayload{
		Question: "Which database?\nWe need one by Friday.",
		Options: []QuestionOption{
			{Label: "Postgres", Description: "the default"},
			{Label: "SQLite"},
		},
		AllowOther: true,
	}
}

func appendQuestion(t *testing.T, s *Store, from, to string, q QuestionPayload) Message {
	t.Helper()
	require.NoError(t, ValidateQuestion(&q))
	raw, err := json.Marshal(q)
	require.NoError(t, err)
	m, err := s.Append(Message{
		From: from, To: to, Recipients: []string{to}, Type: TypeQuestion,
		Subject: QuestionSummary(q), Body: q.Question, Payload: raw,
	})
	require.NoError(t, err)
	return m
}

func answerMessage(t *testing.T, from, qid string, a AnswerPayload) Message {
	t.Helper()
	raw, err := json.Marshal(a)
	require.NoError(t, err)
	return Message{From: from, To: "w1", Recipients: []string{"w1"}, ReplyTo: qid, Payload: raw}
}

func TestValidateQuestion(t *testing.T) {
	ok := testQuestionPayload()
	ok.Question = "  padded  "
	ok.Options[0].Label = " Postgres "
	require.NoError(t, ValidateQuestion(&ok))
	assert.Equal(t, "padded", ok.Question)
	assert.Equal(t, "Postgres", ok.Options[0].Label)

	many := make([]QuestionOption, 9)
	for i := range many {
		many[i] = QuestionOption{Label: string(rune('a' + i))}
	}
	cases := map[string]func(q *QuestionPayload){
		"empty question":     func(q *QuestionPayload) { q.Question = "  " },
		"no options":         func(q *QuestionPayload) { q.Options = nil },
		"nine options":       func(q *QuestionPayload) { q.Options = many },
		"duplicate label":    func(q *QuestionPayload) { q.Options[1].Label = "postgres" },
		"empty label":        func(q *QuestionPayload) { q.Options[1].Label = " " },
		"multiline label":    func(q *QuestionPayload) { q.Options[1].Label = "a\nb" },
		"long label":         func(q *QuestionPayload) { q.Options[1].Label = strings.Repeat("x", MaxOptionLabelRunes+1) },
		"long description":   func(q *QuestionPayload) { q.Options[1].Description = strings.Repeat("x", MaxOptionDescRunes+1) },
		"multiline header":   func(q *QuestionPayload) { q.Header = "a\nb" },
		"long question":      func(q *QuestionPayload) { q.Question = strings.Repeat("x", MaxQuestionTextRunes+1) },
		"escape in question": func(q *QuestionPayload) { q.Question = "hi \x1b[2J" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			q := testQuestionPayload()
			mutate(&q)
			assert.ErrorIs(t, ValidateQuestion(&q), ErrInvalidQuestion)
		})
	}
	// A long header is cut, not refused.
	long := testQuestionPayload()
	long.Header = strings.Repeat("x", MaxQuestionHeader+10)
	require.NoError(t, ValidateQuestion(&long))
	assert.Equal(t, MaxQuestionHeader, utf8.RuneCountInString(long.Header))
	assert.True(t, strings.HasSuffix(long.Header, "…"))

	// Eight options and a non-ASCII question at the rune limit are fine.
	q := testQuestionPayload()
	q.Options = many[:8]
	q.Question = strings.Repeat("é", MaxQuestionTextRunes)
	assert.NoError(t, ValidateQuestion(&q))
}

func TestValidateAnswer(t *testing.T) {
	single := testQuestionPayload()
	noOther := testQuestionPayload()
	noOther.AllowOther = false
	multi := testQuestionPayload()
	multi.Multi = true

	good := []struct {
		name string
		q    QuestionPayload
		a    AnswerPayload
	}{
		{"one choice", single, AnswerPayload{Choices: []string{"Postgres"}}},
		{"other text", single, AnswerPayload{Text: "MySQL"}},
		{"multi choices", multi, AnswerPayload{Choices: []string{"Postgres", "SQLite"}}},
		{"multi choices plus text", multi, AnswerPayload{Choices: []string{"SQLite"}, Text: "and Redis"}},
	}
	for _, c := range good {
		t.Run(c.name, func(t *testing.T) {
			a := c.a
			assert.NoError(t, ValidateAnswer(c.q, &a))
		})
	}
	bad := []struct {
		name string
		q    QuestionPayload
		a    AnswerPayload
	}{
		{"nothing", single, AnswerPayload{}},
		{"unknown label", single, AnswerPayload{Choices: []string{"MySQL"}}},
		{"label case differs", single, AnswerPayload{Choices: []string{"postgres"}}},
		{"two choices on single", single, AnswerPayload{Choices: []string{"Postgres", "SQLite"}}},
		{"text without allow_other", noOther, AnswerPayload{Text: "MySQL"}},
		{"choice and text on single", single, AnswerPayload{Choices: []string{"Postgres"}, Text: "x"}},
		{"repeated choice", multi, AnswerPayload{Choices: []string{"SQLite", "SQLite"}}},
		{"long text", single, AnswerPayload{Text: strings.Repeat("x", MaxAnswerTextRunes+1)}},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			a := c.a
			assert.ErrorIs(t, ValidateAnswer(c.q, &a), ErrInvalidAnswer)
		})
	}
}

func TestQuestionSummary(t *testing.T) {
	q := testQuestionPayload()
	assert.Equal(t, "Which database?", QuestionSummary(q))
	q.Header = "DB choice"
	assert.Equal(t, "DB choice", QuestionSummary(q))
}

func TestAppendAnswerFirstWinsAndReopens(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())
	q := appendQuestion(t, s, "w1", "human", testQuestionPayload())

	st, err := s.Question(q.ID)
	require.NoError(t, err)
	assert.Nil(t, st.Answer)

	first, err := s.AppendAnswer(answerMessage(t, "human", q.ID, AnswerPayload{Choices: []string{"Postgres"}}))
	require.NoError(t, err)
	assert.Equal(t, TypeAnswer, first.Type)

	_, err = s.AppendAnswer(answerMessage(t, "human", q.ID, AnswerPayload{Choices: []string{"SQLite"}}))
	assert.ErrorIs(t, err, ErrAlreadyAnswered)

	// The answer is the first one, the question is handled for the answerer,
	// and both survive a reopen.
	s2, err := Open(dir)
	require.NoError(t, err)
	st, err = s2.Question(q.ID)
	require.NoError(t, err)
	require.NotNil(t, st.Answer)
	assert.Equal(t, first.ID, st.Answer.ID)
	a, err := DecodeAnswer(*st.Answer)
	require.NoError(t, err)
	assert.Equal(t, []string{"Postgres"}, a.Choices)
	assert.Contains(t, st.Question.HandledAt, "human")
}

func TestAppendAnswerRefusals(t *testing.T) {
	s := openAt(t, t.TempDir(), time.Now())
	q := appendQuestion(t, s, "w1", "human", testQuestionPayload())
	plain, err := s.Append(testMessage())
	require.NoError(t, err)

	_, err = s.AppendAnswer(answerMessage(t, "human", "01NOPE", AnswerPayload{Text: "x"}))
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = s.AppendAnswer(answerMessage(t, "human", plain.ID, AnswerPayload{Text: "x"}))
	assert.ErrorIs(t, err, ErrNotQuestion)
	// The asker is not a recipient of its own question.
	_, err = s.AppendAnswer(answerMessage(t, "w1", q.ID, AnswerPayload{Text: "x"}))
	assert.ErrorIs(t, err, ErrNotRecipient)
	_, err = s.Question(plain.ID)
	assert.ErrorIs(t, err, ErrNotQuestion)
	// The store refuses an answer that does not fit, whoever built it.
	_, err = s.AppendAnswer(answerMessage(t, "human", q.ID, AnswerPayload{Choices: []string{"MySQL"}}))
	assert.ErrorIs(t, err, ErrInvalidAnswer)
}

func TestConcurrentAnswersOnlyOneLands(t *testing.T) {
	s := openAt(t, t.TempDir(), time.Now())
	q := appendQuestion(t, s, "w1", "human", testQuestionPayload())
	const n = 16
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = s.AppendAnswer(answerMessage(t, "human", q.ID, AnswerPayload{Text: "x"}))
		}()
	}
	wg.Wait()
	landed := 0
	for _, err := range errs {
		if err == nil {
			landed++
		} else {
			assert.ErrorIs(t, err, ErrAlreadyAnswered)
		}
	}
	assert.Equal(t, 1, landed)
}

func TestQuestionsFilter(t *testing.T) {
	s := openAt(t, t.TempDir(), time.Now())
	q1 := appendQuestion(t, s, "w1", "human", testQuestionPayload())
	q2 := appendQuestion(t, s, "w2", "human", testQuestionPayload())
	q3 := appendQuestion(t, s, "w1", "w2", testQuestionPayload())
	_, err := s.Append(testMessage())
	require.NoError(t, err)
	_, err = s.AppendAnswer(answerMessage(t, "human", q2.ID, AnswerPayload{Text: "x"}))
	require.NoError(t, err)

	ids := func(sts []QuestionState) []string {
		out := []string{}
		for _, st := range sts {
			out = append(out, st.Question.ID)
		}
		return out
	}
	assert.Equal(t, []string{q1.ID, q2.ID, q3.ID}, ids(s.Questions(QuestionFilter{})))
	assert.Equal(t, []string{q1.ID, q3.ID}, ids(s.Questions(QuestionFilter{Open: true})))
	assert.Equal(t, []string{q2.ID}, ids(s.Questions(QuestionFilter{Answered: true})))
	assert.Equal(t, []string{q1.ID, q2.ID}, ids(s.Questions(QuestionFilter{Party: "human"})))
	assert.Equal(t, []string{q2.ID, q3.ID}, ids(s.Questions(QuestionFilter{Party: "w2"})))
	assert.Equal(t, []string{q1.ID, q3.ID}, ids(s.Questions(QuestionFilter{Party: "w1", Open: true, Answered: true})))
}

func TestCompactionKeepsOpenQuestionsAndTheirAnswers(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now().Add(-40*24*time.Hour))
	// An open question the human already read with `af mail check`: handled,
	// old, and still waiting — it must survive.
	open := appendQuestion(t, s, "w1", "human", testQuestionPayload())
	require.NoError(t, s.MarkHandled(open.ID, "human"))
	// An answered question whose answer the asker read: the pair is the
	// session's history and is kept forever (2026-12-17).
	done := appendQuestion(t, s, "w1", "human", testQuestionPayload())
	ans, err := s.AppendAnswer(answerMessage(t, "human", done.ID, AnswerPayload{Text: "x"}))
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(ans.ID, "w1"))
	// Ordinary handled mail of the same age still goes.
	plain, err := s.Append(testMessage())
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(plain.ID, "worker"))

	s.now = time.Now
	res, err := s.Compact(DefaultRetention)
	require.NoError(t, err)
	assert.Equal(t, 3, res.MessagesKept)
	assert.Equal(t, 1, res.MessagesDropped)
	_, err = s.Question(open.ID)
	assert.NoError(t, err)
	st, err := s.Question(done.ID)
	require.NoError(t, err)
	require.NotNil(t, st.Answer)
	assert.Equal(t, ans.ID, st.Answer.ID)
	_, err = s.Get(plain.ID)
	assert.ErrorIs(t, err, ErrNotFound)

	// An answered question kept for a reason of its own (here: the answerer's
	// handled mark is missing) keeps its answer too, so it never reads as
	// open again.
	s.now = func() time.Time { return time.Now().Add(-40 * 24 * time.Hour) }
	q := appendQuestion(t, s, "w1", "w2", testQuestionPayload())
	raw, _ := json.Marshal(AnswerPayload{Text: "x"})
	a, err := s.Append(Message{From: "w2", To: "w1", Recipients: []string{"w1"}, Type: TypeAnswer, ReplyTo: q.ID, Payload: raw})
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(a.ID, "w1"))
	s.now = time.Now
	_, err = s.Compact(DefaultRetention)
	require.NoError(t, err)
	st, err = s.Question(q.ID)
	require.NoError(t, err)
	require.NotNil(t, st.Answer)
	assert.Equal(t, a.ID, st.Answer.ID)
}

func TestDecodeQuestionRefusesUnstructured(t *testing.T) {
	_, err := DecodeQuestion(Message{ID: "x", Type: TypeQuestion, Body: "free-form"})
	assert.ErrorIs(t, err, ErrNotQuestion)
	_, err = DecodeQuestion(Message{ID: "x", Type: TypeMessage})
	assert.ErrorIs(t, err, ErrNotQuestion)
}

// An old question answered late is kept while its fresh answer is: the asker
// must read the answer, not a not-found (Codex on #8515).
func TestCompactionKeepsAnOldQuestionUnderAFreshAnswer(t *testing.T) {
	s := openAt(t, t.TempDir(), time.Now().Add(-40*24*time.Hour))
	q := appendQuestion(t, s, "w1", "human", testQuestionPayload())
	s.now = time.Now
	a, err := s.AppendAnswer(answerMessage(t, "human", q.ID, AnswerPayload{Text: "x"}))
	require.NoError(t, err)

	_, err = s.Compact(DefaultRetention)
	require.NoError(t, err)
	st, err := s.Question(q.ID)
	require.NoError(t, err, "the answered question must survive while its answer does")
	require.NotNil(t, st.Answer)
	assert.Equal(t, a.ID, st.Answer.ID)

	// Once the answer is read and old, the pair is still kept, together.
	require.NoError(t, s.MarkHandled(a.ID, "w1"))
	s.now = func() time.Time { return time.Now().Add(400 * 24 * time.Hour) }
	_, err = s.Compact(DefaultRetention)
	require.NoError(t, err)
	st, err = s.Question(q.ID)
	require.NoError(t, err)
	require.NotNil(t, st.Answer)
	assert.Equal(t, a.ID, st.Answer.ID)
}

// Only the settling answer rides with its question. A plain `--type answer`
// reply to the same question is ordinary mail and compacts on the 30-day
// rule, so the forever exemption cannot be used to pin arbitrary mail.
func TestCompactionDropsPlainRepliesToKeptQuestions(t *testing.T) {
	s := openAt(t, t.TempDir(), time.Now().Add(-40*24*time.Hour))
	q := appendQuestion(t, s, "w1", "human", testQuestionPayload())
	plain, err := s.Append(Message{From: "human", To: "w1", Recipients: []string{"w1"}, Type: TypeAnswer, ReplyTo: q.ID, Body: "postgres pls"})
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(plain.ID, "w1"))
	a, err := s.AppendAnswer(answerMessage(t, "human", q.ID, AnswerPayload{Choices: []string{"Postgres"}}))
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(a.ID, "w1"))

	s.now = time.Now
	res, err := s.Compact(DefaultRetention)
	require.NoError(t, err)
	assert.Equal(t, 2, res.MessagesKept)
	assert.Equal(t, 1, res.MessagesDropped)
	_, err = s.Get(plain.ID)
	assert.ErrorIs(t, err, ErrNotFound)
	st, err := s.Question(q.ID)
	require.NoError(t, err)
	require.NotNil(t, st.Answer)
	assert.Equal(t, a.ID, st.Answer.ID)
}

// Thousands of kept pairs stay cheap to compact and reload, survive both, and
// do not count against the unhandled cap once read.
func TestCompactionKeepsManyAnsweredPairsCheaply(t *testing.T) {
	const pairs = 3000
	dir := t.TempDir()
	s := openAt(t, dir, time.Now().Add(-400*24*time.Hour))
	for range pairs {
		q := appendQuestion(t, s, "w1", "human", testQuestionPayload())
		a, err := s.AppendAnswer(answerMessage(t, "human", q.ID, AnswerPayload{Choices: []string{"SQLite"}}))
		require.NoError(t, err)
		require.NoError(t, s.MarkHandled(a.ID, "w1"))
	}
	assert.Equal(t, 0, s.UnhandledCount(), "answered, read pairs are not unhandled mail")

	s.now = time.Now
	start := time.Now()
	res, err := s.Compact(DefaultRetention)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Equal(t, 2*pairs, res.MessagesKept)
	assert.Equal(t, 0, res.MessagesDropped)

	start = time.Now()
	r, err := Open(dir)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Equal(t, 0, r.UnhandledCount())
	assert.Len(t, r.Questions(QuestionFilter{Party: "w1", Answered: true}), pairs)
}

// A reply sent as plain mail — type answer, reply_to the question, but no
// structured payload, or one that does not fit — is not the answer: the
// question stays open and the validated answer still lands (Codex on #8515).
func TestUnstructuredReplyIsNotTheAnswer(t *testing.T) {
	s := openAt(t, t.TempDir(), time.Now())
	q := appendQuestion(t, s, "w1", "human", testQuestionPayload())
	for _, payload := range [][]byte{nil, []byte(`{}`), []byte(`{"choices":["MySQL"]}`)} {
		_, err := s.Append(Message{From: "human", To: "w1", Recipients: []string{"w1"}, Type: TypeAnswer, ReplyTo: q.ID, Body: "postgres pls", Payload: payload})
		require.NoError(t, err)
	}
	st, err := s.Question(q.ID)
	require.NoError(t, err)
	assert.Nil(t, st.Answer, "an unstructured reply does not settle the question")
	assert.Len(t, s.Questions(QuestionFilter{Open: true}), 1)

	a, err := s.AppendAnswer(answerMessage(t, "human", q.ID, AnswerPayload{Choices: []string{"Postgres"}}))
	require.NoError(t, err, "the validated answer is not blocked by the plain reply")
	st, err = s.Question(q.ID)
	require.NoError(t, err)
	require.NotNil(t, st.Answer)
	assert.Equal(t, a.ID, st.Answer.ID)
}

// The open-question exemption covers only structured `af ask` questions. A
// plain mail of type question that every recipient handled compacts on the
// ordinary rule, while an old, handled, structured question still waiting for
// its answer is kept (Codex on #8515).
func TestCompactionExemptsOnlyStructuredQuestions(t *testing.T) {
	s := openAt(t, t.TempDir(), time.Now().Add(-40*24*time.Hour))
	plain, err := s.Append(Message{From: "w1", To: "human", Recipients: []string{"human"}, Type: TypeQuestion, Subject: "free-form?", Body: "postgres or sqlite?"})
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(plain.ID, "human"))
	structured := appendQuestion(t, s, "w1", "human", testQuestionPayload())
	require.NoError(t, s.MarkHandled(structured.ID, "human"))

	s.now = time.Now
	res, err := s.Compact(DefaultRetention)
	require.NoError(t, err)
	assert.Equal(t, 1, res.MessagesKept)
	assert.Equal(t, 1, res.MessagesDropped)
	_, err = s.Get(plain.ID)
	assert.ErrorIs(t, err, ErrNotFound, "a handled plain question compacts like any mail")
	_, err = s.Question(structured.ID)
	assert.NoError(t, err, "an open structured question is kept")
}

func TestQuestionsFilterByAskerAndTime(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	s := openAt(t, t.TempDir(), base)
	old := appendQuestion(t, s, "w1", "human", testQuestionPayload())
	s.now = func() time.Time { return base.Add(30 * time.Minute) }
	fresh := appendQuestion(t, s, "w1", "human", testQuestionPayload())
	appendQuestion(t, s, "w2", "human", testQuestionPayload())
	ids := func(sts []QuestionState) []string {
		out := []string{}
		for _, st := range sts {
			out = append(out, st.Question.ID)
		}
		return out
	}
	assert.Equal(t, []string{old.ID, fresh.ID}, ids(s.Questions(QuestionFilter{From: "w1"})))
	assert.Equal(t, []string{fresh.ID}, ids(s.Questions(QuestionFilter{From: "w1", Since: base.Add(time.Minute)})))
	assert.Equal(t, []string{fresh.ID}, ids(s.Questions(QuestionFilter{From: "w1", Since: fresh.CreatedAt})), "since is inclusive")
}

// A question stamped with its asker's session id (#8668) is matched on the
// id: it follows its session through a rename and never shows on a later
// holder of the title. A record stored before the id existed falls back to
// the asker's title and time.
func TestQuestionsFilterByAskerSession(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	s := openAt(t, t.TempDir(), base)
	legacy := appendQuestion(t, s, "w1", "human", testQuestionPayload())
	s.now = func() time.Time { return base.Add(30 * time.Minute) }
	stamped := testQuestionPayload()
	stamped.FromSessionID = "sess-old"
	byOld := appendQuestion(t, s, "w1", "human", stamped)
	stamped.FromSessionID = "sess-new"
	byNew := appendQuestion(t, s, "w1", "human", stamped)
	ids := func(sts []QuestionState) []string {
		out := []string{}
		for _, st := range sts {
			out = append(out, st.Question.ID)
		}
		return out
	}
	// The old session, archived and renamed to w1-1: its stamped question
	// follows it; its legacy one recorded the old title and cannot.
	assert.Equal(t, []string{byOld.ID}, ids(s.Questions(QuestionFilter{From: "w1-1", FromSessionID: "sess-old", Since: base})))
	// The old session before the rename also gets its legacy question.
	assert.Equal(t, []string{legacy.ID, byOld.ID}, ids(s.Questions(QuestionFilter{From: "w1", FromSessionID: "sess-old", Since: base})))
	// The new holder of w1 sees only its own, even with no time floor.
	assert.Equal(t, []string{byNew.ID}, ids(s.Questions(QuestionFilter{From: "w1", FromSessionID: "sess-new", Since: base.Add(20 * time.Minute)})))
	assert.Equal(t, []string{byNew.ID}, ids(s.Questions(QuestionFilter{FromSessionID: "sess-new"})), "with no title, legacy records match nothing")
	// Without a session id the title rule is unchanged.
	assert.Equal(t, []string{legacy.ID, byOld.ID, byNew.ID}, ids(s.Questions(QuestionFilter{From: "w1"})))
}
