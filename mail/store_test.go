package mail

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openAt is Open with the store clock pinned to a test-controlled time.
func openAt(t *testing.T, dir string, now time.Time) *Store {
	t.Helper()
	s, err := Open(dir)
	require.NoError(t, err)
	cur := now
	s.now = func() time.Time { return cur }
	return s
}

func testMessage() Message {
	return Message{
		From:       "coord",
		To:         "worker",
		Recipients: []string{"worker"},
		Type:       TypeMessage,
		Subject:    "brief",
		Body:       "do the thing",
	}
}

func TestAppendReopenRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC))

	m1 := testMessage()
	m1.Payload = []byte(`{"pr": 42, "head": "abc123"}`)
	m1.ReplyTo = "01JC0000000000000000000000"
	got1, err := s.Append(m1)
	require.NoError(t, err)
	require.NotEmpty(t, got1.ID)
	assert.False(t, got1.CreatedAt.IsZero())
	m2 := testMessage()
	m2.To = "@idle"
	m2.Recipients = []string{"w1", "w2"}
	got2, err := s.Append(m2)
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(got2.ID, "w1"))
	require.NoError(t, s.MarkNudged(got2.ID, "w2"))

	// Reopen and check every field survives.
	s2, err := Open(dir)
	require.NoError(t, err)

	back1, err := s2.Get(got1.ID)
	require.NoError(t, err)
	assert.Equal(t, got1.ID, back1.ID)
	assert.Equal(t, "coord", back1.From)
	assert.Equal(t, "worker", back1.To)
	assert.Equal(t, []string{"worker"}, back1.Recipients)
	assert.Equal(t, TypeMessage, back1.Type)
	assert.Equal(t, "brief", back1.Subject)
	assert.Equal(t, "do the thing", back1.Body)
	assert.Equal(t, "01JC0000000000000000000000", back1.ReplyTo)
	assert.JSONEq(t, `{"pr": 42, "head": "abc123"}`, string(back1.Payload))
	assert.True(t, back1.CreatedAt.Equal(got1.CreatedAt))

	back2, err := s2.Get(got2.ID)
	require.NoError(t, err)
	assert.Contains(t, back2.HandledAt, "w1")
	assert.NotContains(t, back2.HandledAt, "w2")
	assert.Contains(t, back2.NudgedAt, "w2")
	// Both are unhandled: got1 was never handled, got2 still waits on w2.
	assert.Equal(t, 2, s2.UnhandledCount())

	// Order is preserved: oldest first.
	list := s2.List(ListFilter{})
	require.Len(t, list, 2)
	assert.Equal(t, got1.ID, list[0].ID)
	assert.Equal(t, got2.ID, list[1].ID)
}

func TestOpenCreatesDirAndFilePermissions(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "mail", "repo1")
	s := openAt(t, dir, time.Now())
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	_, err = s.Append(testMessage())
	require.NoError(t, err)
	finfo, err := os.Stat(filepath.Join(dir, logFileName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), finfo.Mode().Perm())
}

func TestTornLastLineIsTruncatedAndStoreKeepsWorking(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())
	got, err := s.Append(testMessage())
	require.NoError(t, err)

	// Simulate a crash mid-append: a partial record with no newline.
	path := filepath.Join(dir, logFileName)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = f.Write([]byte(`{"v":1,"kind":"message","id":"01PARTIAL`))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	s2, err := Open(dir)
	require.NoError(t, err)
	back, err := s2.Get(got.ID)
	require.NoError(t, err)
	assert.Equal(t, got.ID, back.ID)

	// The torn tail was truncated: the file ends on the good record's
	// boundary.
	info, err := os.Stat(path)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, info.Size(), int64(len(data)))
	assert.True(t, bytes.HasSuffix(data, []byte("}\n")), "log should end on a record boundary, got %q", data[len(data)-8:])

	// The next append lands on the boundary instead of gluing onto the torn
	// bytes, and both records survive a reopen.
	got2, err := s2.Append(testMessage())
	require.NoError(t, err)
	s3, err := Open(dir)
	require.NoError(t, err)
	assert.Len(t, s3.List(ListFilter{}), 2)
	_, err = s3.Get(got2.ID)
	require.NoError(t, err)
}

func TestCorruptMiddleLineIsSkippedNotFatal(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())
	good1, err := s.Append(testMessage())
	require.NoError(t, err)
	good2 := testMessage()
	good2.Subject = "second"
	got2, err := s.Append(good2)
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(got2.ID, "worker"))

	// Inject garbage between valid lines: bad JSON, an unknown version, an
	// unknown kind, and an ack for a message that does not exist.
	path := filepath.Join(dir, logFileName)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	lines := bytes.SplitAfter(data, []byte("\n"))
	var out bytes.Buffer
	out.Write(lines[0])
	out.WriteString("this is not json\n")
	out.WriteString(`{"v":99,"kind":"message","id":"future"}` + "\n")
	out.WriteString(`{"v":1,"kind":"telepathy","id":"x"}` + "\n")
	out.WriteString(`{"v":1,"kind":"handled","id":"ghost","recipient":"worker","at":"2026-12-09T00:00:00Z"}` + "\n")
	for _, l := range lines[1:] {
		out.Write(l)
	}
	require.NoError(t, os.WriteFile(path, out.Bytes(), 0o600))

	s2, err := Open(dir)
	require.NoError(t, err)
	assert.Equal(t, 4, s2.SkippedLines())
	assert.Len(t, s2.List(ListFilter{}), 2)
	assert.Equal(t, good1.ID, s2.List(ListFilter{})[0].ID)

	// The handled event that followed the corruption still landed.
	back2, err := s2.Get(got2.ID)
	require.NoError(t, err)
	assert.Contains(t, back2.HandledAt, "worker")
	assert.Equal(t, 1, s2.UnhandledCount())
}

func TestHandledPerRecipientForGroupExpansion(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())
	m := testMessage()
	m.To = "@idle"
	m.Recipients = []string{"w1", "w2", "w3"}
	got, err := s.Append(m)
	require.NoError(t, err)

	require.NoError(t, s.MarkHandled(got.ID, "w1"))
	// w1 sees nothing; w2 and w3 still do.
	assert.Empty(t, s.Unhandled("w1", UnhandledFilter{}))
	assert.Len(t, s.Unhandled("w2", UnhandledFilter{}), 1)
	assert.Len(t, s.Unhandled("w3", UnhandledFilter{}), 1)
	assert.Equal(t, 1, s.UnhandledCount(), "still unhandled while any recipient has not handled")

	// Idempotent: re-marking w1 is a no-op, not an error or a second line.
	before, err := os.ReadFile(filepath.Join(dir, logFileName))
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(got.ID, "w1"))
	after, err := os.ReadFile(filepath.Join(dir, logFileName))
	require.NoError(t, err)
	assert.Equal(t, len(before), len(after), "duplicate handled mark must not grow the log")

	require.NoError(t, s.MarkHandled(got.ID, "w2"))
	require.NoError(t, s.MarkHandled(got.ID, "w3"))
	assert.Equal(t, 0, s.UnhandledCount())

	// And the per-recipient state survives a reopen.
	s2, err := Open(dir)
	require.NoError(t, err)
	assert.Empty(t, s2.Unhandled("w2", UnhandledFilter{}))
	assert.Equal(t, 0, s2.UnhandledCount())
}

func TestMarkHandledRejectsNonRecipientAndUnknownID(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())
	got, err := s.Append(testMessage())
	require.NoError(t, err)

	err = s.MarkHandled(got.ID, "intruder")
	assert.ErrorIs(t, err, ErrNotRecipient)
	err = s.MarkHandled("01JC0000000000000000000000", "worker")
	assert.ErrorIs(t, err, ErrNotFound)
	err = s.MarkNudged(got.ID, "intruder")
	assert.ErrorIs(t, err, ErrNotRecipient)
}

func TestCompactionDropsOldFullyHandledKeepsUnhandled(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-40 * 24 * time.Hour)
	s := openAt(t, dir, old)

	// Written "40 days ago": one fully handled, one partially handled
	// (2 recipients, 1 handled), one never handled.
	mHandled := testMessage()
	oldHandled, err := s.Append(mHandled)
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(oldHandled.ID, "worker"))

	mPartial := testMessage()
	mPartial.Recipients = []string{"w1", "w2"}
	oldPartial, err := s.Append(mPartial)
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(oldPartial.ID, "w1"))
	require.NoError(t, s.MarkNudged(oldPartial.ID, "w2"))

	oldUnhandled, err := s.Append(testMessage())
	require.NoError(t, err)

	// Back to the present: a young fully handled message must also survive.
	s.now = time.Now
	youngHandled, err := s.Append(testMessage())
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(youngHandled.ID, "worker"))

	res, err := s.Compact(DefaultRetention)
	require.NoError(t, err)
	assert.Equal(t, 3, res.MessagesKept)
	assert.Equal(t, 1, res.MessagesDropped)

	_, err = s.Get(oldHandled.ID)
	assert.ErrorIs(t, err, ErrNotFound)
	for _, id := range []string{oldPartial.ID, oldUnhandled.ID, youngHandled.ID} {
		_, err := s.Get(id)
		assert.NoError(t, err, id)
	}

	// Reopen: the compacted log still loads, with handled/nudged state.
	s2, err := Open(dir)
	require.NoError(t, err)
	assert.Equal(t, 0, s2.SkippedLines())
	back, err := s2.Get(oldPartial.ID)
	require.NoError(t, err)
	assert.Contains(t, back.HandledAt, "w1")
	assert.Contains(t, back.NudgedAt, "w2")
	assert.Equal(t, 2, s2.UnhandledCount())
}

func TestCompactionNeverDropsUnhandled(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now().Add(-365*24*time.Hour))
	got, err := s.Append(testMessage())
	require.NoError(t, err)
	res, err := s.Compact(24 * time.Hour) // even an aggressive retention keeps it
	require.NoError(t, err)
	assert.Equal(t, 1, res.MessagesKept)
	assert.Equal(t, 0, res.MessagesDropped)
	_, err = s.Get(got.ID)
	require.NoError(t, err)
}

func TestBounds(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())

	t.Run("body limit", func(t *testing.T) {
		m := testMessage()
		m.Body = strings.Repeat("x", MaxBodyBytes+1)
		_, err := s.Append(m)
		assert.ErrorIs(t, err, ErrBodyTooLarge)
		m.Body = strings.Repeat("x", MaxBodyBytes)
		_, err = s.Append(m)
		assert.NoError(t, err)
	})

	t.Run("payload limit", func(t *testing.T) {
		m := testMessage()
		m.Payload = []byte(fmt.Sprintf(`{"pad":"%s"}`, strings.Repeat("x", MaxPayloadBytes)))
		_, err := s.Append(m)
		assert.ErrorIs(t, err, ErrPayloadTooLarge)
	})

	t.Run("payload must be an object", func(t *testing.T) {
		for _, p := range [][]byte{
			[]byte(`[1,2,3]`),
			[]byte(`"a string"`),
			[]byte(`42`),
			[]byte(`null`),
			[]byte(`{"truncated"`),
		} {
			m := testMessage()
			m.Payload = p
			_, err := s.Append(m)
			assert.ErrorIs(t, err, ErrPayloadNotObject, "payload %s", p)
		}
		m := testMessage()
		m.Payload = []byte(`{}`)
		_, err := s.Append(m)
		assert.NoError(t, err)
	})

	t.Run("subject is one line", func(t *testing.T) {
		m := testMessage()
		m.Subject = "one\ntwo"
		_, err := s.Append(m)
		assert.ErrorIs(t, err, ErrSubjectNotSingleLine)
		m.Subject = "one\rtwo"
		_, err = s.Append(m)
		assert.ErrorIs(t, err, ErrSubjectNotSingleLine)
	})

	t.Run("unknown type refused", func(t *testing.T) {
		m := testMessage()
		m.Type = "telepathy"
		_, err := s.Append(m)
		assert.ErrorIs(t, err, ErrUnknownType)
	})

	t.Run("addresses validated", func(t *testing.T) {
		m := testMessage()
		m.From = "@idle"
		_, err := s.Append(m)
		assert.ErrorIs(t, err, ErrInvalidAddress, "a group cannot be a sender")

		m = testMessage()
		m.Recipients = []string{"@idle"}
		_, err = s.Append(m)
		assert.ErrorIs(t, err, ErrInvalidAddress, "a group cannot be a stored recipient")

		m = testMessage()
		m.Recipients = []string{"daemon"}
		_, err = s.Append(m)
		assert.ErrorIs(t, err, ErrInvalidAddress, "sender-only addresses cannot receive mail")

		m = testMessage()
		m.To = "task:abc"
		_, err = s.Append(m)
		assert.ErrorIs(t, err, ErrInvalidAddress, "to cannot be sender-only")

		m = testMessage()
		m.Recipients = nil
		_, err = s.Append(m)
		assert.ErrorIs(t, err, ErrInvalidAddress, "a message needs a recipient")

		m = testMessage()
		m.From = "task:abc-1_2"
		m.To = "human"
		m.Recipients = []string{"human"}
		_, err = s.Append(m)
		assert.NoError(t, err, "sender-only addresses may send")
	})
}

func TestUnhandledCapRefusesWithoutDropping(t *testing.T) {
	dir := t.TempDir()
	// Write a log already at the cap directly — appending 10,000 records
	// through the fsync path would make the suite slow for no extra signal.
	path := filepath.Join(dir, logFileName)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	var buf bytes.Buffer
	for i := 0; i < MaxUnhandledMessages; i++ {
		fmt.Fprintf(&buf, `{"v":1,"kind":"message","id":"%026d","from":"coord","to":"w","recipients":["w"],"type":"message","created_at":"2026-12-09T00:00:00Z"}`+"\n", i)
	}
	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o600))

	s := openAt(t, dir, time.Now())
	assert.Equal(t, MaxUnhandledMessages, s.UnhandledCount())
	_, err := s.Append(to("w")) // the full mailbox; another one is TestUnhandledCapIsPerMailbox
	assert.ErrorIs(t, err, ErrUnhandledCap)
	// And the old mail is all still there: nothing was dropped to make room.
	assert.Len(t, s.List(ListFilter{}), MaxUnhandledMessages)
}

func TestIDOrdering(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	var ids []string
	var cur time.Time
	s, err := Open(dir)
	require.NoError(t, err)
	cur = base
	s.now = func() time.Time { return cur }

	for i := 0; i < 20; i++ {
		cur = base.Add(time.Duration(i) * time.Millisecond)
		got, err := s.Append(testMessage())
		require.NoError(t, err)
		ids = append(ids, got.ID)
	}
	for i := 1; i < len(ids); i++ {
		assert.Greater(t, ids[i], ids[i-1], "lexical order must be time order")
	}
	// Same-millisecond appends stay unique.
	cur = base
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		got, err := s.Append(testMessage())
		require.NoError(t, err)
		require.Len(t, got.ID, 26)
		assert.False(t, seen[got.ID], "duplicate id %s", got.ID)
		seen[got.ID] = true
		assert.True(t, got.ID[0] <= '7', "ULID overflow bound: first char %c", got.ID[0])
	}
}

func TestListAndUnhandledFilters(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	var cur time.Time
	s, err := Open(dir)
	require.NoError(t, err)
	cur = base
	s.now = func() time.Time { return cur }

	mk := func(from, to string, recips []string, typ Type) Message {
		m := Message{From: from, To: to, Recipients: recips, Type: typ, Body: "b"}
		_, err := s.Append(m)
		require.NoError(t, err)
		return m
	}
	cur = base
	a := mk("alice", "w1", []string{"w1"}, TypeMessage)
	cur = base.Add(time.Hour)
	mk("bob", "w1", []string{"w1"}, TypeQuestion)
	cur = base.Add(2 * time.Hour)
	mk("alice", "w2", []string{"w2"}, TypeDone)

	// Unhandled: type and from filters, oldest first, limit.
	w1 := s.Unhandled("w1", UnhandledFilter{})
	require.Len(t, w1, 2)
	assert.Equal(t, TypeMessage, w1[0].Type)
	assert.Equal(t, TypeQuestion, w1[1].Type)

	qs := s.Unhandled("w1", UnhandledFilter{Types: []Type{TypeQuestion}})
	require.Len(t, qs, 1)
	assert.Equal(t, TypeQuestion, qs[0].Type)

	fromAlice := s.Unhandled("w1", UnhandledFilter{From: "alice"})
	require.Len(t, fromAlice, 1)

	limited := s.Unhandled("w1", UnhandledFilter{Limit: 1})
	require.Len(t, limited, 1)

	// List: to / from / unhandledOnly / since / limit.
	require.NoError(t, s.MarkHandled(w1[0].ID, "w1"))
	_ = a

	assert.Len(t, s.List(ListFilter{To: "w2"}), 1)
	assert.Len(t, s.List(ListFilter{From: "alice"}), 2)
	assert.Len(t, s.List(ListFilter{To: "w1", UnhandledOnly: true}), 1, "w1 handled the first")
	assert.Len(t, s.List(ListFilter{UnhandledOnly: true}), 2)
	assert.Len(t, s.List(ListFilter{Since: 90 * time.Minute}), 2, "now seam is at base+2h")
	assert.Len(t, s.List(ListFilter{Limit: 2}), 2)
}

func TestGetUnknownID(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())
	_, err := s.Get("01JC0000000000000000000000")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestConcurrentAppends(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())

	const writers = 8
	const each = 25
	var wg sync.WaitGroup
	ids := make(chan string, writers*each)
	errs := make(chan error, writers*each)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				m := testMessage()
				m.Subject = fmt.Sprintf("w%d-%d", w, i)
				got, err := s.Append(m)
				if err != nil {
					errs <- err
					continue
				}
				ids <- got.ID
			}
		}(w)
	}
	wg.Wait()
	close(ids)
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent append failed: %v", err)
	}
	seen := map[string]bool{}
	for id := range ids {
		assert.False(t, seen[id], "duplicate id %s", id)
		seen[id] = true
	}
	assert.Len(t, seen, writers*each)

	// And every one of them is durable.
	s2, err := Open(dir)
	require.NoError(t, err)
	assert.Len(t, s2.List(ListFilter{}), writers*each)
	assert.Equal(t, writers*each, s2.UnhandledCount())
}

// If torn-tail recovery cannot repair the file — its truncate and its
// re-align both fail — the store must refuse writes rather than glue an
// acknowledged record onto the torn bytes into one unparseable line.
func TestWriteRefusedWhenTornTailCannotBeRepaired(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())
	got, err := s.Append(testMessage())
	require.NoError(t, err)

	path := filepath.Join(dir, logFileName)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = f.Write([]byte(`{"v":1,"kind":"mes`))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// Reopen with recovery seams that cannot fix the tail.
	s2 := newStore(dir)
	injected := errors.New("injected recovery failure")
	s2.truncate = func(string, int64) error { return injected }
	s2.appendRaw = func(string, []byte) error { return injected }
	require.NoError(t, s2.load())
	require.Error(t, s2.writeBlocked)

	// Reads still work; every write refuses.
	back, err := s2.Get(got.ID)
	require.NoError(t, err)
	assert.Equal(t, got.ID, back.ID)
	_, err = s2.Append(testMessage())
	assert.ErrorIs(t, err, s2.writeBlocked)
	assert.ErrorIs(t, s2.MarkHandled(got.ID, "worker"), s2.writeBlocked)

	// A compaction repairs by construction: it rewrites the file whole.
	_, err = s2.Compact(DefaultRetention)
	require.NoError(t, err)
	assert.NoError(t, s2.writeBlocked)
	_, err = s2.Append(testMessage())
	require.NoError(t, err)
}

// The same refusal when the torn record happens at write time rather than
// at load.
func TestWriteRefusedWhenTornWriteCannotBeRepaired(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())
	injected := errors.New("injected write failure")
	s.appendRec = func(path string, rec []byte) (int, error) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return 0, err
		}
		n, _ := f.Write(rec[:len(rec)/2]) // a real short write on disk
		_ = f.Close()
		return n, injected
	}
	s.truncate = func(string, int64) error { return injected }
	s.appendRaw = func(string, []byte) error { return injected }

	_, err := s.Append(testMessage())
	assert.ErrorIs(t, err, injected)
	require.Error(t, s.writeBlocked)
	_, err = s.Append(testMessage())
	assert.ErrorIs(t, err, s.writeBlocked, "further writes must be refused")
}

// A swapped-in symlink must refuse every append — the file is reopened per
// write, so the link check cannot live only in Open.
func TestAppendRefusesSwappedInSymlink(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())
	_, err := s.Append(testMessage())
	require.NoError(t, err)

	path := filepath.Join(dir, logFileName)
	target := filepath.Join(dir, "elsewhere.jsonl")
	require.NoError(t, os.WriteFile(target, nil, 0o600))
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink(target, path))

	_, err = s.Append(testMessage())
	assert.ErrorIs(t, err, config.ErrManagedFileSymlink)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Empty(t, data, "no bytes may be written through the link")
}

// An ack whose record landed but never fsynced is indexed — but its retry
// must re-confirm durability instead of returning success on the still
// unconfirmed record.
func TestAckRetryReconfirmsDurability(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())
	got, err := s.Append(testMessage())
	require.NoError(t, err)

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

	err = s.MarkHandled(got.ID, "worker")
	assert.ErrorIs(t, err, injected)
	// The landed-but-unsynced class is distinguishable — the daemon's claim
	// loop owns the item it consumed rather than hiding it behind an error
	// the transport drops (Codex on #8248).
	assert.ErrorIs(t, err, ErrDurabilityUnconfirmed)

	// Retry while the file still cannot be synced: still an error, never a
	// silent "already handled" success — and still the same class, since the
	// record stays indexed.
	s.syncFile = func(string) error { return injected }
	err = s.MarkHandled(got.ID, "worker")
	assert.ErrorIs(t, err, injected)
	assert.ErrorIs(t, err, ErrDurabilityUnconfirmed)

	// Once storage recovers, the same retry confirms the record and
	// answers nil.
	s.syncFile = fsyncFile
	assert.NoError(t, s.MarkHandled(got.ID, "worker"))
	assert.NoError(t, s.MarkHandled(got.ID, "worker"))
}

// A created mailbox directory is itself an entry in its parent: every
// missing ancestor's parent must be synced, or a crash can lose the whole
// fresh subtree no matter how well the file is synced.
func TestSyncNewDirEntriesTargets(t *testing.T) {
	base := t.TempDir()
	var synced []string
	record := func(p string) error {
		synced = append(synced, p)
		return nil
	}

	// Two missing levels below an existing base.
	require.NoError(t, syncNewDirEntries(filepath.Join(base, "mail", "repo1"), record))
	assert.Equal(t, []string{filepath.Join(base, "mail"), base}, synced,
		"each new dir's parent plus the first existing ancestor")

	// Parent already exists: only it needs syncing for the new leaf entry.
	synced = nil
	require.NoError(t, syncNewDirEntries(filepath.Join(base, "repo2"), record))
	assert.Equal(t, []string{base}, synced)

	// And the production path: Open on a fresh tree creates and syncs.
	s, err := Open(filepath.Join(base, "mail", "repo1"))
	require.NoError(t, err)
	_, err = s.Append(testMessage())
	require.NoError(t, err)
}

// A returned Message must be a detached copy: mutating it cannot race the
// index or corrupt a later read.
func TestReturnedMessagesAreDetached(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())
	got, err := s.Append(testMessage())
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(got.ID, "worker"))

	list := s.List(ListFilter{})
	require.Len(t, list, 1)
	list[0].Recipients[0] = "mutated"
	list[0].HandledAt["mutated"] = time.Now()

	back, err := s.Get(got.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"worker"}, back.Recipients)
	assert.NotContains(t, back.HandledAt, "mutated")
}

// The flagged mark (the pump's once-per-batch attention record) is durable
// like nudged: it survives a reopen and a compaction, it is idempotent, and
// it is refused for an address outside the message's expansion.
func TestMarkFlaggedSurvivesReopenAndCompaction(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Now())
	got, err := s.Append(testMessage())
	require.NoError(t, err)
	require.NoError(t, s.MarkNudged(got.ID, "worker"))
	require.NoError(t, s.MarkFlagged(got.ID, "worker"))
	require.NoError(t, s.MarkFlagged(got.ID, "worker"), "a second mark is a no-op")
	assert.ErrorIs(t, s.MarkFlagged(got.ID, "intruder"), ErrNotRecipient)

	s2, err := Open(dir)
	require.NoError(t, err)
	assert.Equal(t, 0, s2.SkippedLines(), "the doubled mark wrote one line, not two")
	back, err := s2.Get(got.ID)
	require.NoError(t, err)
	assert.Contains(t, back.FlaggedAt, "worker")
	assert.Contains(t, back.NudgedAt, "worker")
	assert.NotContains(t, back.HandledAt, "worker", "a flag is not a handle")

	_, err = s2.Compact(DefaultRetention)
	require.NoError(t, err)
	s3, err := Open(dir)
	require.NoError(t, err)
	back, err = s3.Get(got.ID)
	require.NoError(t, err)
	assert.Contains(t, back.FlaggedAt, "worker", "compaction keeps the flag")
	assert.Equal(t, 1, s3.UnhandledCount())
}

func TestAnyUnhandledFrom(t *testing.T) {
	s := openAt(t, t.TempDir(), time.Now())
	assert.False(t, s.AnyUnhandledFrom("task:"), "an empty store owes nothing")
	agent, err := s.Append(testMessage())
	require.NoError(t, err)
	assert.False(t, s.AnyUnhandledFrom("task:"), "agent mail is not task mail")

	m := testMessage()
	m.From = "task:t1"
	tm, err := s.Append(m)
	require.NoError(t, err)
	assert.True(t, s.AnyUnhandledFrom("task:"))
	require.NoError(t, s.MarkHandled(tm.ID, "worker"))
	assert.False(t, s.AnyUnhandledFrom("task:"), "handled task mail owes nothing")
	assert.True(t, s.AnyUnhandledFrom("coord"), "the agent mail is still unhandled")
	_ = agent
}
