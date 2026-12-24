package mail

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The unhandled cap is per recipient mailbox (#8833): a few full mailboxes
// must not stop mail to every other one in the project.

// fillMailbox writes a log holding MaxUnhandledMessages unhandled messages to
// recipient, straight to disk: appending 10,000 records through the fsync
// path would make the suite slow for no extra signal.
func fillMailbox(t *testing.T, dir, recipient string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	var buf bytes.Buffer
	for i := 0; i < MaxUnhandledMessages; i++ {
		fmt.Fprintf(&buf, `{"v":1,"kind":"message","id":"%026d","from":"coord","to":%q,"recipients":[%q],"type":"message","created_at":"2026-12-09T00:00:00Z"}`+"\n", i, recipient, recipient)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, logFileName), buf.Bytes(), 0o600))
}

func to(rs ...string) Message {
	m := testMessage()
	m.To, m.Recipients = rs[0], rs
	return m
}

func TestUnhandledCapIsPerMailbox(t *testing.T) {
	dir := t.TempDir()
	fillMailbox(t, dir, "w1")
	s := openAt(t, dir, time.Now())
	require.Equal(t, MaxUnhandledMessages, s.UnhandledCountFor("w1"))

	_, err := s.Append(to("w2"))
	require.NoError(t, err, "a full mailbox does not stop mail to another")
	assert.Equal(t, 1, s.UnhandledCountFor("w2"))

	_, err = s.Append(to("w1"))
	require.ErrorIs(t, err, ErrUnhandledCap)
	assert.Contains(t, err.Error(), `mailbox "w1" holds 10000 unhandled message(s)`, "the refusal names the full mailbox")
	assert.Contains(t, err.Error(), "`af mail check`", "and what clears it")
	assert.Contains(t, err.Error(), "mail store is at the 10,000 unhandled-message cap: ", "a released af on the gob socket matches this text for exit code 3")
	assert.NotContains(t, err.Error(), "mail list", "no advice the sender cannot act on")

	// Several recipients: refused whole if any one mailbox is full, by name,
	// and nothing is stored for the others either.
	before := len(s.List(ListFilter{}))
	_, err = s.Append(to("w2", "w1"))
	require.ErrorIs(t, err, ErrUnhandledCap)
	assert.Contains(t, err.Error(), `mailbox "w1"`)
	assert.Len(t, s.List(ListFilter{}), before, "nothing was stored")
	assert.Equal(t, 1, s.UnhandledCountFor("w2"))
}

func TestUnhandledCapHandlingOneFreesAPlace(t *testing.T) {
	dir := t.TempDir()
	fillMailbox(t, dir, "w1")
	s := openAt(t, dir, time.Now())
	_, err := s.Append(to("w1"))
	require.ErrorIs(t, err, ErrUnhandledCap)

	require.NoError(t, s.MarkHandled(fmt.Sprintf("%026d", 0), "w1"))
	assert.Equal(t, MaxUnhandledMessages-1, s.UnhandledCountFor("w1"))
	_, err = s.Append(to("w1"))
	require.NoError(t, err, "handling one message frees a place")
	_, err = s.Append(to("w1"))
	require.ErrorIs(t, err, ErrUnhandledCap, "and only one")
}

// The counts are right after a reopen and after a compaction, with messages
// to several recipients, one recipient listed twice, and partial handling.
func TestUnhandledCountsAcrossReopenAndCompaction(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	s := openAt(t, dir, now)
	ab, err := s.Append(to("a", "b"))
	require.NoError(t, err)
	onlyA, err := s.Append(to("a"))
	require.NoError(t, err)
	_, err = s.Append(to("b", "c"))
	require.NoError(t, err)
	_, err = s.Append(to("c", "c")) // a repeated recipient counts once
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(ab.ID, "a"))

	want := func(s *Store, a, b, c, total int, when string) {
		t.Helper()
		assert.Equal(t, a, s.UnhandledCountFor("a"), "a %s", when)
		assert.Equal(t, b, s.UnhandledCountFor("b"), "b %s", when)
		assert.Equal(t, c, s.UnhandledCountFor("c"), "c %s", when)
		assert.Equal(t, total, s.UnhandledCount(), "total %s", when)
	}
	want(s, 1, 2, 2, 4, "after appends and a partial handle")
	want(openAt(t, dir, now), 1, 2, 2, 4, "after reopen")

	// Fully handle one message, then compact far in the future so it drops.
	require.NoError(t, s.MarkHandled(onlyA.ID, "a"))
	want(s, 0, 2, 2, 3, "after the last handle")
	s.now = func() time.Time { return now.Add(2 * DefaultRetention) }
	_, err = s.Compact(DefaultRetention)
	require.NoError(t, err)
	want(s, 0, 2, 2, 3, "after compaction")
	want(openAt(t, dir, now), 0, 2, 2, 3, "after compaction and reopen")
}

// The compound writes refuse whole: no dispatch, close or handled mark is
// left behind for a message the cap refused.
func TestUnhandledCapLeavesNoHalfWrittenCompound(t *testing.T) {
	dir := t.TempDir()
	fillMailbox(t, dir, "w1")
	s := openAt(t, dir, time.Now())

	_, err := s.AppendWithDispatches(to("w1"), []Dispatch{
		{SessionID: "sid-w1", Title: "w1", ReportTo: "coord", Via: DispatchViaBrief},
	})
	require.ErrorIs(t, err, ErrUnhandledCap)
	assert.Empty(t, s.OpenDispatches(), "a refused brief opens no dispatch")

	d := openTestDispatch(t, s, "sid-w2", "w2", "w1", DispatchViaCreate)
	_, _, hasClosed, err := s.FinishWithReport("sid-w2", string(TypeDone), Message{
		From: "w2", To: "w1", Recipients: []string{"w1"}, Type: TypeDone, Body: "shipped",
	})
	require.ErrorIs(t, err, ErrUnhandledCap)
	assert.False(t, hasClosed)
	open, ok := s.OpenDispatchForSession("sid-w2")
	require.True(t, ok, "a refused report leaves the dispatch open")
	assert.Equal(t, d.ID, open.ID)

	q := appendQuestion(t, s, "w1", "human", testQuestionPayload())
	_, err = s.AppendAnswer(answerMessage(t, "human", q.ID, AnswerPayload{Choices: []string{"Postgres"}}))
	require.ErrorIs(t, err, ErrUnhandledCap, "the answer goes to the full mailbox w1")
	assert.Equal(t, 1, s.UnhandledCountFor("human"), "a refused answer does not mark the question handled")
	state, err := s.Question(q.ID)
	require.NoError(t, err)
	assert.Nil(t, state.Answer, "and the question stays open")
}

// A released af on the gob socket maps exit code 3 by matching this exact
// text, so it must not change (#8835 review, P2).
func TestUnhandledCapKeepsItsReleasedText(t *testing.T) {
	assert.Equal(t, "mail store is at the 10,000 unhandled-message cap", ErrUnhandledCap.Error())
}
