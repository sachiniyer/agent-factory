package mail

// The dispatch record (#8235 PR 4): open/close/reuse cycle, idempotent open,
// the once-ever notice marks, compaction folding dispatch events back into
// the rewritten log, and restart round-trip. The store's fsync durability is
// covered by store_test.go; these cover the dispatch index's own rules.

import (
	"encoding/json"
	"errors"
	"os"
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

// PublishDispatchNotice is the sweep's atomic gate: the daemon snapshots
// OpenDispatches() outside the lock, so a finish (or a re-dispatch) can
// retire the snapshot before the notice writes. The publish must re-check
// under the store lock and refuse a stale snapshot — a stale notice over a
// reported finish is exactly the mis-framing this op exists to kill (Codex
// on #8254).
func TestPublishDispatchNoticeRefusesAStaleSnapshot(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))
	d := openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaCreate)

	// The healthy publish: still this session's open record, unmarked.
	notice := func() Message {
		return Message{From: "daemon", To: "coord", Type: TypeStatus,
			Recipients: []string{"coord"}, Subject: "s", Body: "b", ReplyTo: d.ID}
	}
	stored, published, err := s.PublishDispatchNotice(d.SessionID, d.ID, DispatchNoticeIdle, notice())
	require.NoError(t, err)
	require.True(t, published)
	assert.Equal(t, d.ID, stored.ReplyTo)

	// A second publish reports unmarked-and-false rather than double-sending.
	_, published, err = s.PublishDispatchNotice(d.SessionID, d.ID, DispatchNoticeIdle, notice())
	require.NoError(t, err)
	assert.False(t, published, "the once-ever mark gates")

	// The STALE snapshot: a finish lands (the worker reported), then the
	// sweep's pre-finish snapshot tries to publish an ended notice — the
	// store must refuse because d is no longer the session's open record.
	_, closed, err := s.FinishDispatch(d.SessionID, string(TypeDone), "report-1")
	require.NoError(t, err)
	require.True(t, closed)
	_, published, err = s.PublishDispatchNotice(d.SessionID, d.ID, DispatchNoticeEnded, notice())
	require.NoError(t, err)
	assert.False(t, published, "a finished dispatch must not take a late ended notice")

	// Same protection against a SUPERSEDED snapshot: a re-dispatch opened a
	// newer record — the old snapshot's notice must not land on the new lane.
	d2, opened, err := s.OpenDispatch(Dispatch{SessionID: "sid-w2", Title: "w2", ReportTo: "coord", Via: DispatchViaSendPrompt})
	require.NoError(t, err)
	require.True(t, opened)
	d3, err := s.Redispatch(Dispatch{SessionID: "sid-w2", Title: "w2", ReportTo: "coord", Via: DispatchViaBrief})
	require.NoError(t, err)
	require.NotEqual(t, d2.ID, d3.ID)
	_, published, err = s.PublishDispatchNotice(d2.SessionID, d2.ID, DispatchNoticeIdle, notice())
	require.NoError(t, err)
	assert.False(t, published, "a superseded dispatch must not take its notice on the new lane")

	// …but the CURRENT record can.
	_, published, err = s.PublishDispatchNotice(d3.SessionID, d3.ID, DispatchNoticeIdle, notice())
	require.NoError(t, err)
	assert.True(t, published)

	// Refusals on nonsense input.
	_, published, err = s.PublishDispatchNotice("sid-w2", d3.ID, "bogus", notice())
	assert.Error(t, err)
	assert.False(t, published)
	_, published, err = s.PublishDispatchNotice("sid-nobody", "ghost", DispatchNoticeIdle, notice())
	require.NoError(t, err)
	assert.False(t, published)
}

// A brief write that LANDED but could not be confirmed durable must still
// run its dispatch bookkeeping: the message is already readable in the
// index, so skipping the records would leave the new brief answerable with
// no open dispatch behind it (Codex on #8254). The durability error still
// reports — only rejected writes return before the records.
func TestAppendWithDispatches_LandedErrorStillRecords(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))
	old := openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaCreate)

	injected := errors.New("injected sync failure")
	s.appendRec = func(path string, rec []byte) (int, error) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return 0, err
		}
		n, _ := f.Write(rec) // lands in full; fsync is what "fails"
		_ = f.Close()
		return n, injected
	}

	stored, err := s.AppendWithDispatches(testMessage(), []Dispatch{
		{SessionID: "sid-w1", Title: "w1", ReportTo: "coord", Via: DispatchViaBrief},
	})
	require.ErrorIs(t, err, ErrDurabilityUnconfirmed, "the durability verdict still reports")
	require.NotEmpty(t, stored.ID, "the landed message's identity comes back")

	// The bookkeeping ran anyway: the old dispatch superseded, the new lane open.
	got, ok := s.OpenDispatchForSession("sid-w1")
	require.True(t, ok)
	assert.NotEqual(t, old.ID, got.ID)
	assert.Equal(t, DispatchViaBrief, got.Via)

	// And a REJECTED write (validation failure — nothing landed) skips them.
	_, err = s.AppendWithDispatches(Message{}, []Dispatch{
		{SessionID: "sid-w2", Title: "w2", ReportTo: "coord", Via: DispatchViaBrief},
	})
	assert.Error(t, err)
	_, ok = s.OpenDispatchForSession("sid-w2")
	assert.False(t, ok, "a rejected message records no dispatch")
}

// The composition the daemon's guard used to miss (#8302 follow-up): the
// message appends and fsyncs cleanly, but a dispatch record that rides the
// same call fails to LAND — appendLine's not-landed path, a plain "append
// mail record" error, NOT ErrDurabilityUnconfirmed. AppendWithDispatches
// returns errors.Join(nil, derr): a stored.ID-bearing message paired with a
// plain error class. The handler must key on stored.ID, not the error class,
// or it drops the id and a retry duplicates the landed message.
func TestAppendWithDispatches_LandedMessageUnlandedDispatchReturnsPlainError(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))
	old := openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaCreate)

	// The message's own append performs the exact production append+fsync;
	// every later write (the dispatch record) returns (0, err), so
	// appendLine takes its not-landed path (n < len(rec), the plain class).
	calls := 0
	s.appendRec = func(path string, rec []byte) (int, error) {
		calls++
		if calls == 1 {
			return appendRecordSynced(path, rec)
		}
		return 0, errors.New("injected ENOSPC")
	}

	stored, err := s.AppendWithDispatches(testMessage(), []Dispatch{
		{SessionID: "sid-w1", Title: "w1", ReportTo: "coord", Via: DispatchViaBrief},
	})
	require.NotEmpty(t, stored.ID, "the message landed, fsynced, and was indexed")
	assert.False(t, errors.Is(err, ErrDurabilityUnconfirmed),
		"an unlanded dispatch record is NOT the durability class the old guard keyed on")
	assert.ErrorContains(t, err, "append mail record",
		"it is the plain class appendLine emits on a not-landed write")

	// The message really is in the index — a polling worker can read it, so a
	// retry that re-appended would deliver it twice.
	got, gerr := s.Get(stored.ID)
	require.NoError(t, gerr)
	assert.Equal(t, "do the thing", got.Body)

	// The old dispatch stayed open: the supersede close is part of the
	// dispatch record that failed to land, so no reopen ran behind it.
	open := s.OpenDispatches()
	require.Len(t, open, 1)
	assert.Equal(t, old.ID, open[0].ID)
}

// FinishWithReport's parallel composition: the report lands and fsyncs
// cleanly, but the dispatch close riding the same call fails to land —
// errors.Join(err=nil, cerr), a plain error with a non-empty stored.ID, not
// the durability class. The handler must key on stored.ID here too.
func TestFinishWithReport_LandedReportUnlandedCloseReturnsPlainError(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))
	openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaCreate)

	calls := 0
	s.appendRec = func(path string, rec []byte) (int, error) {
		calls++
		if calls == 1 {
			return appendRecordSynced(path, rec)
		}
		return 0, errors.New("injected ENOSPC")
	}

	stored, closed, hasClosed, err := s.FinishWithReport("sid-w1", string(TypeDone), Message{
		From: "w1", To: "coord", Recipients: []string{"coord"},
		Type: TypeDone, Body: "shipped",
	})
	require.NotEmpty(t, stored.ID, "the report landed and was indexed")
	assert.False(t, errors.Is(err, ErrDurabilityUnconfirmed),
		"an unlanded close is NOT the durability class the old guard keyed on")
	assert.ErrorContains(t, err, "append mail record")
	assert.False(t, hasClosed, "the close did not land, so the dispatch stays open")
	assert.True(t, closed.Open())

	got, gerr := s.Get(stored.ID)
	require.NoError(t, gerr)
	assert.Equal(t, "shipped", got.Body)
	require.Len(t, s.OpenDispatches(), 1)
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

// The store's one-lock finish (Codex on #8254): the report carries the open
// dispatch's id, the close records the report's id, and a store-side refusal
// — an over-cap mailbox, a bad payload — leaves the dispatch OPEN for the
// corrected retry. A finish with no open dispatch still lands the report.
func TestFinishWithReport(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))
	d := openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaCreate)

	stored, closed, hasClosed, err := s.FinishWithReport("sid-w1", string(TypeDone), Message{
		From: "w1", To: "coord", Recipients: []string{"coord"},
		Type: TypeDone, Body: "shipped",
	})
	require.NoError(t, err)
	require.True(t, hasClosed)
	assert.Equal(t, d.ID, stored.ReplyTo, "the report references the dispatch")
	assert.Equal(t, stored.ID, closed.FinishMessageID, "the close references the report")
	assert.Equal(t, string(TypeDone), closed.Finish)
	assert.Empty(t, s.OpenDispatches())

	// No open dispatch: the report still lands, unlinked.
	stored, _, hasClosed, err = s.FinishWithReport("sid-w1", string(TypeFailed), Message{
		From: "w1", To: "coord", Recipients: []string{"coord"},
		Type: TypeFailed, Body: "gave up",
	})
	require.NoError(t, err)
	assert.False(t, hasClosed)
	assert.Empty(t, stored.ReplyTo)
}

func TestFinishWithReport_RefusalsLeaveDispatchOpen(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))
	d := openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaCreate)
	before := len(s.List(ListFilter{}))

	// Cap refusal: coord's mailbox is full.
	s.unhandledBy = map[string]int{"coord": MaxUnhandledMessages}
	_, _, _, err := s.FinishWithReport("sid-w1", string(TypeDone), Message{
		From: "w1", To: "coord", Recipients: []string{"coord"}, Type: TypeDone,
	})
	require.ErrorIs(t, err, ErrUnhandledCap)
	got, ok := s.OpenDispatchForSession("sid-w1")
	require.True(t, ok)
	assert.Equal(t, d.ID, got.ID, "a refused report must not consume the dispatch")
	assert.Len(t, s.List(ListFilter{}), before, "no report landed")
	s.unhandledBy = nil

	// Validation refusal — payload that is not a JSON object.
	_, _, _, err = s.FinishWithReport("sid-w1", string(TypeDone), Message{
		From: "w1", To: "coord", Recipients: []string{"coord"}, Type: TypeDone,
		Payload: json.RawMessage("[1]"),
	})
	require.ErrorIs(t, err, ErrPayloadNotObject)
	got, ok = s.OpenDispatchForSession("sid-w1")
	require.True(t, ok)
	assert.Equal(t, d.ID, got.ID)
	assert.Len(t, s.List(ListFilter{}), before)
}

// The re-dispatch edge's atomic form: the brief and the new dispatch are
// visible together — the message is readable AND the superseded dispatch is
// closed in the same store read, because both wrote under one lock.
func TestAppendWithDispatches(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))
	first := openTestDispatch(t, s, "sid-w1", "w1", "coord", DispatchViaCreate)

	stored, err := s.AppendWithDispatches(testMessage(), []Dispatch{
		{SessionID: "sid-w1", Title: "w1", ReportTo: "coord", Via: DispatchViaBrief},
	})
	require.NoError(t, err)
	require.NotEmpty(t, stored.ID)

	open := s.OpenDispatches()
	require.Len(t, open, 1)
	assert.NotEqual(t, first.ID, open[0].ID, "the brief superseded the open dispatch")
	assert.Equal(t, DispatchViaBrief, open[0].Via)

	// A refused message carries no dispatch records at all.
	second := open[0]
	_, err = s.AppendWithDispatches(Message{
		From: "coord", To: "w1", Recipients: []string{"w1"},
		Type: TypeMessage, Payload: json.RawMessage("nope"),
	}, []Dispatch{
		{SessionID: "sid-w1", Title: "w1", ReportTo: "coord", Via: DispatchViaBrief},
	})
	require.Error(t, err)
	cur, ok := s.OpenDispatchForSession("sid-w1")
	require.True(t, ok)
	assert.Equal(t, second.ID, cur.ID, "a refused brief must not supersede or reopen")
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
