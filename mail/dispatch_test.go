package mail

// The dispatch record (#8235 PR 4): open/close/reuse cycle, idempotent open,
// the once-ever notice marks, compaction folding dispatch events back into
// the rewritten log, and restart round-trip. The store's fsync durability is
// covered by store_test.go; these cover the dispatch index's own rules.

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func openTestDispatch(t *testing.T, s *Store, sessionID, title, reportTo, via string) Dispatch {
	t.Helper()
	d, opened, err := s.OpenDispatch(Dispatch{
		SessionID: sessionID, Title: title, ReportTo: reportTo, Via: via,
	})
	require.NoError(t, err)
	require.True(t, opened)
	require.NotEmpty(t, d.ID)
	return d
}

func TestOpenDispatchRoundTripsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	s := openAt(t, dir, now)

	d := openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaCreate)
	assert.Equal(t, now.UTC(), d.OpenedAt)
	assert.True(t, d.Open())

	s2, err := Open(dir)
	require.NoError(t, err)
	open := s2.OpenDispatches()
	require.Len(t, open, 1)
	assert.Equal(t, d.ID, open[0].ID)
	assert.Equal(t, "w1", open[0].Title)
	assert.Equal(t, "coord", open[0].ReportTo)
	assert.Equal(t, DispatchViaCreate, open[0].Via)

	got, ok := s2.OpenDispatchForSession("sid-w1")
	require.True(t, ok)
	assert.Equal(t, d.ID, got.ID)
}

func TestOpenDispatchIsIdempotentPerSession(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))

	first := openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaCreate)
	second, opened, err := s.OpenDispatch(Dispatch{
		SessionID: "sid-w1", Title: "w1", ReportTo: "coord", Via: DispatchViaSendPrompt,
	})
	require.NoError(t, err)
	assert.False(t, opened, "a second open on the same session must not displace the first")
	assert.Equal(t, first.ID, second.ID)
	assert.Equal(t, DispatchViaCreate, second.Via, "the returned record is the existing dispatch")
	assert.Len(t, s.OpenDispatches(), 1)
}

func TestFinishDispatchClosesBySession(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))

	openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaCreate)
	msg, err := s.Append(testMessage())
	require.NoError(t, err)

	closed, ok, err := s.FinishDispatch("sid-w1", string(TypeDone), msg.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.False(t, closed.Open())
	assert.Equal(t, string(TypeDone), closed.Finish)
	assert.Equal(t, msg.ID, closed.FinishMessageID)

	// A second finish finds nothing open — the post-supersede finish case.
	_, ok, err = s.FinishDispatch("sid-w1", string(TypeDone), "another")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, s.OpenDispatches())
}

func TestRedispatchSupersedesThenOpens(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))

	first := openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaSendPrompt)
	second, err := s.Redispatch(Dispatch{
		SessionID: "sid-w1", Title: "w1", ReportTo: "coord", Via: DispatchViaBrief,
	})
	require.NoError(t, err)
	assert.NotEqual(t, first.ID, second.ID)

	open := s.OpenDispatches()
	require.Len(t, open, 1)
	assert.Equal(t, second.ID, open[0].ID)

	s2, err := Open(dir)
	require.NoError(t, err)
	var superseded *Dispatch
	s2.mu.Lock()
	for _, d := range s2.dispatchOrder {
		if d.ID == first.ID {
			cp := *d
			superseded = &cp
		}
	}
	s2.mu.Unlock()
	require.NotNil(t, superseded, "the old dispatch must survive in the index")
	assert.False(t, superseded.Open())
	assert.Equal(t, DispatchFinishSuperseded, superseded.Finish)

	// The old dispatch's close-by-id is inert — the sweep cannot retire the
	// NEW open record by reaching through the session.
	_, cok, err := s2.CloseDispatch(first.ID, DispatchFinishEnded, "x")
	require.NoError(t, err)
	assert.False(t, cok)
	stillOpen, ok := s2.OpenDispatchForSession("sid-w1")
	require.True(t, ok)
	assert.Equal(t, second.ID, stillOpen.ID)
}

func TestCloseDispatchByIdLeavesNewerOpenAlone(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))

	openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaCreate)
	second, err := s.Redispatch(Dispatch{
		SessionID: "sid-w1", Title: "w1", ReportTo: "coord", Via: DispatchViaBrief,
	})
	require.NoError(t, err)

	// The ended close the sweep aimed at the SECOND dispatch lands after a
	// THIRD already superseded it: the by-id close is inert, and the current
	// open record is untouched.
	third, err := s.Redispatch(Dispatch{
		SessionID: "sid-w1", Title: "w1", ReportTo: "coord", Via: DispatchViaBrief,
	})
	require.NoError(t, err)
	_, ok, err := s.CloseDispatch(second.ID, DispatchFinishEnded, "m-ended")
	require.NoError(t, err)
	assert.False(t, ok, "the superseded dispatch was already closed by the re-dispatch")

	cur, ok := s.OpenDispatchForSession("sid-w1")
	require.True(t, ok)
	assert.Equal(t, third.ID, cur.ID, "closing the superseded dispatch must not close its replacement")
}

func TestNoteDispatchNoticeRecordsOnceEver(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))
	d := openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaCreate)

	marked, err := s.NoteDispatchNotice(d.ID, DispatchNoticeIdle, "m1")
	require.NoError(t, err)
	assert.True(t, marked)
	again, err := s.NoteDispatchNotice(d.ID, DispatchNoticeIdle, "m2")
	require.NoError(t, err)
	assert.False(t, again, "the second mark must report the notice already sent")

	// The dedupe survives a reopen — restart idempotence.
	s2, err := Open(dir)
	require.NoError(t, err)
	again, err = s2.NoteDispatchNotice(d.ID, DispatchNoticeIdle, "m3")
	require.NoError(t, err)
	assert.False(t, again)

	// The two notices are independent marks.
	marked, err = s2.NoteDispatchNotice(d.ID, DispatchNoticeEnded, "m-end")
	require.NoError(t, err)
	assert.True(t, marked)

	_, err = s2.NoteDispatchNotice(d.ID, "bogus", "m")
	assert.Error(t, err)
	_, err = s2.NoteDispatchNotice("no-such-dispatch", DispatchNoticeIdle, "m")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestDispatchEventsSurviveCompaction(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	s := openAt(t, dir, now)

	// A handled message that compaction would normally drop, plus the
	// dispatch record that must NEVER be dropped.
	msg, err := s.Append(testMessage())
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(msg.ID, "worker"))
	openD := openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaCreate)
	closedSess := openTestDispatch(t, s, "sid-w2", "w2", "human", DispatchViaSendPrompt)
	_, _, err = s.FinishDispatch("sid-w2", string(TypeFailed), msg.ID)
	require.NoError(t, err)
	_, err = s.NoteDispatchNotice(closedSess.ID, DispatchNoticeEnded, "m-end")
	require.NoError(t, err)
	_, err = s.NoteDispatchNotice(openD.ID, DispatchNoticeIdle, "m-idle")
	require.NoError(t, err)

	_, err = s.Compact(0)
	require.NoError(t, err)

	s2, err := Open(dir)
	require.NoError(t, err)
	open := s2.OpenDispatches()
	require.Len(t, open, 1)
	assert.Equal(t, openD.ID, open[0].ID)
	assert.Equal(t, "m-idle", open[0].IdleNoticeID, "notice marks survive compaction")

	// The closed dispatch kept its finish and notice marks too.
	s2.mu.Lock()
	var closed *Dispatch
	for _, d := range s2.dispatchOrder {
		if d.ID == closedSess.ID {
			closed = d
		}
	}
	s2.mu.Unlock()
	require.NotNil(t, closed)
	assert.Equal(t, string(TypeFailed), closed.Finish)
	assert.Equal(t, "m-end", closed.EndedNoticeID)

	// And the notice dedupe still fires after the rewrite.
	again, err := s2.NoteDispatchNotice(closedSess.ID, DispatchNoticeEnded, "dup")
	require.NoError(t, err)
	assert.False(t, again)
}

func TestValidateDispatchOpenRefusesMissingPieces(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))

	for _, d := range []Dispatch{
		{Title: "w1", ReportTo: "coord", Via: DispatchViaCreate},                  // no session id
		{SessionID: "s", ReportTo: "coord", Via: DispatchViaCreate},               // no title
		{SessionID: "s", Title: "w1", ReportTo: "coord"},                          // no via
		{SessionID: "s", Title: "w1", ReportTo: "", Via: DispatchViaCreate},       // empty report_to
		{SessionID: "s", Title: "w1", ReportTo: "@all", Via: DispatchViaCreate},   // a group never stores
		{SessionID: "s", Title: "w1", ReportTo: "daemon", Via: DispatchViaCreate}, // sender-only address
	} {
		_, _, err := s.OpenDispatch(d)
		assert.Error(t, err, "dispatch %+v must be refused", d)
	}
}
