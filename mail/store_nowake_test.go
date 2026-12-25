package mail

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --no-wake is stored on the message (#8235): it survives a reopen and a
// compaction, so a restarted daemon still leaves the message out of
// wake-on-mail.
func TestNoWakeSurvivesReopenAndCompaction(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
	quiet := testMessage()
	quiet.NoWake = true
	gotQuiet, err := s.Append(quiet)
	require.NoError(t, err)
	gotLoud, err := s.Append(testMessage())
	require.NoError(t, err)

	s2, err := Open(dir)
	require.NoError(t, err)
	back, err := s2.Get(gotQuiet.ID)
	require.NoError(t, err)
	assert.True(t, back.NoWake)
	back, err = s2.Get(gotLoud.ID)
	require.NoError(t, err)
	assert.False(t, back.NoWake)

	_, err = s2.Compact(time.Hour)
	require.NoError(t, err)
	s3, err := Open(dir)
	require.NoError(t, err)
	back, err = s3.Get(gotQuiet.ID)
	require.NoError(t, err)
	assert.True(t, back.NoWake, "compaction rewrites the line with the flag")
}

// AnyUnnudgedDirect sees only mail sent straight to a named recipient that is
// neither handled nor nudged for it and that accept passes.
func TestAnyUnnudgedDirect(t *testing.T) {
	s := openAt(t, t.TempDir(), time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
	all := func(*Message) bool { return true }
	worker := map[string]bool{"worker": true}
	any := func(r map[string]bool, accept func(*Message) bool) bool {
		return s.AnyUnnudgedDirect(r, time.Time{}, 50, accept)
	}
	assert.False(t, any(worker, all), "empty store")

	group := testMessage()
	group.To = "@idle"
	_, err := s.Append(group)
	require.NoError(t, err)
	assert.False(t, any(worker, all), "a group send is not direct")

	direct, err := s.Append(testMessage())
	require.NoError(t, err)
	assert.True(t, any(worker, all))
	assert.False(t, any(map[string]bool{"other": true}, all), "another recipient")
	assert.False(t, any(worker, func(*Message) bool { return false }), "accept refuses")

	require.NoError(t, s.MarkNudged(direct.ID, "worker"))
	assert.False(t, any(worker, all), "already nudged")

	handled, err := s.Append(testMessage())
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(handled.ID, "worker"))
	assert.False(t, any(worker, all), "already handled")
}

// The age limit's edge: a message created exactly at since counts, one a
// nanosecond older does not.
func TestAnyUnnudgedDirect_SinceEdge(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	s := openAt(t, t.TempDir(), at)
	_, err := s.Append(testMessage())
	require.NoError(t, err)
	all := func(*Message) bool { return true }
	worker := map[string]bool{"worker": true}
	assert.True(t, s.AnyUnnudgedDirect(worker, at, 50, all), "created at since")
	assert.False(t, s.AnyUnnudgedDirect(worker, at.Add(time.Nanosecond), 50, all), "older than since")
}

// The backlog limit's edge: a recipient with maxBacklog unhandled messages
// counts, one with maxBacklog+1 does not, whatever else is unread elsewhere.
func TestAnyUnnudgedDirect_BacklogEdge(t *testing.T) {
	s := openAt(t, t.TempDir(), time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
	all := func(*Message) bool { return true }
	worker := map[string]bool{"worker": true}
	for i := 0; i < 3; i++ {
		_, err := s.Append(testMessage())
		require.NoError(t, err)
	}
	assert.True(t, s.AnyUnnudgedDirect(worker, time.Time{}, 3, all), "exactly at the limit")
	assert.False(t, s.AnyUnnudgedDirect(worker, time.Time{}, 2, all), "one over the limit")
}

// fiftyThousandStore is a store holding 50,000 unhandled direct messages
// spread over 500 recipients, all older than the last hour except the newest
// recent ones, built in memory (50,000 fsynced appends would take minutes).
func fiftyThousandStore(t testing.TB, now time.Time, recent int) (*Store, map[string]bool) {
	t.Helper()
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	const n, people = 50_000, 500
	recipients := map[string]bool{}
	for i := 0; i < n; i++ {
		to := fmt.Sprintf("w%03d", i%people)
		recipients[to] = true
		age := 48 * time.Hour
		if i >= n-recent {
			age = time.Minute
		}
		m := &Message{ID: fmt.Sprintf("id%06d", i), From: "coord", To: to, Recipients: []string{to},
			Type: TypeMessage, CreatedAt: now.Add(-age - time.Duration(n-i)*time.Millisecond)}
		s.order = append(s.order, m)
		s.byID[m.ID] = m
	}
	s.mu.Lock()
	s.recountUnhandledLocked()
	s.mu.Unlock()
	return s, recipients
}

// The owed check's cost on a 50,000-message store (#8235 review): it walks
// back only through the last hour's mail, so a store full of old unread mail
// costs one look, not 50,000, on every status tick.
func TestAnyUnnudgedDirect_CostIsTheLastHourNotTheStore(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	all := func(*Message) bool { return false } // never stop early
	for _, recent := range []int{0, 7} {
		s, recipients := fiftyThousandStore(t, now, recent)
		// Every recipient holds 100 unhandled messages; lift the backlog
		// limit so only the age limit bounds the walk.
		_, visited := s.anyUnnudgedDirect(recipients, now.Add(-time.Hour), 1<<30, all)
		assert.Equal(t, recent+1, visited, "the walk stops at the first message older than the hour")
		_, visited = s.anyUnnudgedDirect(recipients, now.Add(-time.Hour), 50, all)
		assert.Zero(t, visited, "with every recipient over the backlog limit nothing is walked")
	}
}

func BenchmarkAnyUnnudgedDirect50k(b *testing.B) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	s, recipients := fiftyThousandStore(b, now, 0)
	none := func(*Message) bool { return false }
	b.Run("age limit", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			s.AnyUnnudgedDirect(recipients, now.Add(-time.Hour), 1<<30, none)
		}
	})
	b.Run("no limits (the old walk)", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			s.AnyUnnudgedDirect(recipients, time.Time{}, 1<<30, none)
		}
	})
}
