package mail

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ReadUnhandledCounts counts exactly what the daemon's own store counts —
// multi-recipient messages once per mailbox, handled acks, and the lines
// load skips (a duplicate id, an orphan ack, an unknown version) — without
// writing anything.
func TestReadUnhandledCountsMatchesTheStore(t *testing.T) {
	dir := t.TempDir()
	log := strings.Join([]string{
		`{"v":1,"kind":"message","id":"01","from":"c","to":"@g","recipients":["w1","w2"],"type":"message","body":"` + strings.Repeat("x", 4096) + `","created_at":"2026-12-24T00:00:00Z"}`,
		`{"v":1,"kind":"message","id":"02","from":"c","to":"w1","recipients":["w1"],"type":"message","created_at":"2026-12-24T00:00:00Z"}`,
		`{"v":1,"kind":"message","id":"03","from":"c","to":"w2","recipients":["w2"],"type":"message","created_at":"2026-12-24T00:00:00Z"}`,
		`{"v":1,"kind":"handled","id":"01","recipient":"w2","at":"2026-12-24T00:01:00Z"}`,
		`{"v":1,"kind":"handled","id":"03","recipient":"w2","at":"2026-12-24T00:01:00Z"}`,
		`{"v":1,"kind":"message","id":"02","from":"c","to":"w3","recipients":["w3"],"type":"message","created_at":"2026-12-24T00:00:00Z"}`,
		`{"v":1,"kind":"handled","id":"99","recipient":"w1","at":"2026-12-24T00:01:00Z"}`,
		`{"v":2,"kind":"message","id":"04","from":"c","to":"w1","recipients":["w1"],"type":"message","created_at":"2026-12-24T00:00:00Z"}`,
		`not json`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, logFileName), []byte(log), 0o600))

	counts, err := ReadUnhandledCounts(dir)
	require.NoError(t, err)
	require.Equal(t, map[string]int{"w1": 2}, counts,
		"w1 has 01 and 02 unhandled; w2 handled both of its; the duplicate 02 to w3, the orphan ack and the v2 line count for nothing")

	s, err := Open(dir)
	require.NoError(t, err)
	for _, r := range []string{"w1", "w2", "w3"} {
		require.Equal(t, s.UnhandledCountFor(r), counts[r], "same count as the daemon's store for %s", r)
	}
}

// The read writes nothing: a torn final line — possibly the daemon's append
// in progress — is skipped and left exactly where it is, where Open would
// truncate it; a missing directory is an empty store and is not created; a
// symlink at the log's path is refused, as Open refuses it.
func TestReadUnhandledCountsWritesNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, logFileName)
	content := `{"v":1,"kind":"message","id":"01","from":"c","to":"w1","recipients":["w1"],"type":"message","created_at":"2026-12-24T00:00:00Z"}` + "\n" +
		`{"v":1,"kind":"message","id":"02","from":"c","to":"w1","recip`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, old, old))

	counts, err := ReadUnhandledCounts(dir)
	require.NoError(t, err)
	require.Equal(t, map[string]int{"w1": 1}, counts, "the torn line is not a message")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, content, string(after), "the torn tail is left for the writer")
	st, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, st.ModTime().Equal(old), "the log was not touched")

	missing := filepath.Join(t.TempDir(), "no-such-project")
	counts, err = ReadUnhandledCounts(missing)
	require.NoError(t, err)
	require.Empty(t, counts)
	_, err = os.Stat(missing)
	require.True(t, os.IsNotExist(err), "a missing mail directory is not created")

	linked := t.TempDir()
	require.NoError(t, os.Symlink(path, filepath.Join(linked, logFileName)))
	_, err = ReadUnhandledCounts(linked)
	require.Error(t, err, "a symlinked log is refused, as Open refuses it")
}
