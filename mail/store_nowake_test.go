package mail

import (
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
	assert.False(t, s.AnyUnnudgedDirect(worker, all), "empty store")

	group := testMessage()
	group.To = "@idle"
	_, err := s.Append(group)
	require.NoError(t, err)
	assert.False(t, s.AnyUnnudgedDirect(worker, all), "a group send is not direct")

	direct, err := s.Append(testMessage())
	require.NoError(t, err)
	assert.True(t, s.AnyUnnudgedDirect(worker, all))
	assert.False(t, s.AnyUnnudgedDirect(map[string]bool{"other": true}, all), "another recipient")
	assert.False(t, s.AnyUnnudgedDirect(worker, func(*Message) bool { return false }), "accept refuses")

	require.NoError(t, s.MarkNudged(direct.ID, "worker"))
	assert.False(t, s.AnyUnnudgedDirect(worker, all), "already nudged")

	handled, err := s.Append(testMessage())
	require.NoError(t, err)
	require.NoError(t, s.MarkHandled(handled.ID, "worker"))
	assert.False(t, s.AnyUnnudgedDirect(worker, all), "already handled")
}
