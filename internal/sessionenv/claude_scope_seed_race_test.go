package sessionenv

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// captureClaudeSeedWarnings swaps the seed's warning sink for the test, so a
// skipped seed is observable and does not print to the test's stderr.
func captureClaudeSeedWarnings(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var got []string
	prev := warnClaudeSeed
	warnClaudeSeed = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { warnClaudeSeed = prev })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

// raceTestSeedLockWait is the lock budget the concurrency tests run under.
// They prove the lock serializes every writer without losing an entry, not
// that a contended merge finishes inside the production bound: a loaded -race
// runner can stretch one merge past that bound, which is a skipped seed and
// not a lost entry (#8415).
const raceTestSeedLockWait = 30 * time.Second

// setClaudeSeedLockWait sets the seed lock budget for the test's duration.
func setClaudeSeedLockWait(t *testing.T, wait time.Duration) {
	t.Helper()
	prev := claudeSeedLockWait
	claudeSeedLockWait = wait
	t.Cleanup(func() { claudeSeedLockWait = prev })
}

// assertNoSeedTemp fails if any staging file — the old fixed name or a
// per-writer CreateTemp name — is left in dir.
func assertNoSeedTemp(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		assert.False(t, strings.Contains(entry.Name(), ".af-seed") && strings.HasSuffix(entry.Name(), ".tmp"),
			"staging file %s lingered", entry.Name())
	}
}

// seedOperatorState writes a .claude.json the operator (or claude) already
// owns, so the concurrency tests also prove a peer's merge never drops it.
func seedOperatorState(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, claudeConfigFile),
		[]byte(`{"userID":"operator","numStartups":12345678901234567890,"projects":{"/operator/repo":{"history":["keep"]}}}`), 0o600))
}

func assertEveryWriterLanded(t *testing.T, dir string, worktrees []string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, claudeConfigFile))
	require.NoError(t, err)
	doc, err := decodeClaudeState(raw)
	require.NoError(t, err, "a concurrent seed left a torn .claude.json:\n%s", raw)
	assert.Equal(t, "operator", doc["userID"])
	assert.Contains(t, string(raw), "12345678901234567890", "a 64-bit number must not be rounded through float64")
	projects, ok := doc["projects"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, projects, "/operator/repo", "the operator's project entry survived")
	for _, worktree := range worktrees {
		project, ok := projects[worktree].(map[string]any)
		if assert.True(t, ok, "writer for %s lost its project entry", worktree) {
			assert.Equal(t, true, project["hasTrustDialogAccepted"])
		}
	}
	settings := readJSONFile(t, filepath.Join(dir, claudeSettingsFile))
	assert.Equal(t, true, settings["skipDangerousModePermissionPrompt"])
	assertNoSeedTemp(t, dir)
}

// Two sessions on one named account start their panes at the same moment; for
// a LOCAL account that dir is the operator's real registry. Every writer's
// project entry and every pre-existing key must survive, the file must parse,
// and no staging file may linger (#8314). flock is per open file description,
// so goroutines that each open the lock file contend exactly like processes.
func TestMergeClaudeFirstRun_ConcurrentWritersKeepEveryEntry(t *testing.T) {
	setClaudeSeedLockWait(t, raceTestSeedLockWait)
	warnings := captureClaudeSeedWarnings(t)
	dir := t.TempDir()
	seedOperatorState(t, dir)

	const writers = 24
	worktrees := make([]string, writers)
	for i := range worktrees {
		worktrees[i] = fmt.Sprintf("/work/repo-%02d", i)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, worktree := range worktrees {
		wg.Add(1)
		go func(bypass bool, worktree string) {
			defer wg.Done()
			<-start
			mergeClaudeFirstRun(dir, worktree, bypass)
		}(i%2 == 0, worktree)
	}
	close(start)
	wg.Wait()

	assert.Empty(t, warnings(), "no writer should have skipped")
	assertEveryWriterLanded(t, dir, worktrees)
}

const (
	claudeSeedHelperDirEnv     = "AF_TEST_CLAUDE_SEED_DIR"
	claudeSeedHelperProjectEnv = "AF_TEST_CLAUDE_SEED_PROJECT"
	// claudeSeedHelperLockWaitEnv carries the parent's lock budget into the
	// helper process; only the helper reads it.
	claudeSeedHelperLockWaitEnv = "AF_TEST_CLAUDE_SEED_LOCK_WAIT"
)

// TestClaudeSeedHelperProcess is one pane's seed, run in its own process by
// TestMergeClaudeFirstRun_ConcurrentProcessesKeepEveryEntry.
func TestClaudeSeedHelperProcess(t *testing.T) {
	dir := os.Getenv(claudeSeedHelperDirEnv)
	if dir == "" {
		t.Skip("helper process for TestMergeClaudeFirstRun_ConcurrentProcessesKeepEveryEntry")
	}
	if raw := os.Getenv(claudeSeedHelperLockWaitEnv); raw != "" {
		wait, err := time.ParseDuration(raw)
		if err != nil {
			t.Fatalf("parse %s=%q: %v", claudeSeedHelperLockWaitEnv, raw, err)
		}
		setClaudeSeedLockWait(t, wait)
	}
	captureClaudeSeedWarnings(t)
	if !mergeClaudeFirstRun(dir, os.Getenv(claudeSeedHelperProjectEnv), true) {
		t.Fatal("seed did not write")
	}
}

// The same race across real processes: the lock must hold between separate
// pane shims, not only inside one address space (#8314).
func TestMergeClaudeFirstRun_ConcurrentProcessesKeepEveryEntry(t *testing.T) {
	dir := t.TempDir()
	seedOperatorState(t, dir)
	home := t.TempDir()

	const writers = 8
	worktrees := make([]string, writers)
	cmds := make([]*exec.Cmd, writers)
	outputs := make([]*strings.Builder, writers)
	for i := range cmds {
		worktrees[i] = fmt.Sprintf("/proc-work/repo-%02d", i)
		cmd := exec.Command(os.Args[0], "-test.run=^TestClaudeSeedHelperProcess$", "-test.count=1")
		cmd.Env = append(os.Environ(),
			"HOME="+home,
			"AGENT_FACTORY_HOME="+filepath.Join(home, ".agent-factory"),
			claudeSeedHelperDirEnv+"="+dir,
			claudeSeedHelperProjectEnv+"="+worktrees[i],
			claudeSeedHelperLockWaitEnv+"="+raceTestSeedLockWait.String(),
		)
		outputs[i] = &strings.Builder{}
		cmd.Stdout = outputs[i]
		cmd.Stderr = outputs[i]
		cmds[i] = cmd
	}
	for i, cmd := range cmds {
		require.NoError(t, cmd.Start(), "start writer %d", i)
	}
	for i, cmd := range cmds {
		assert.NoError(t, cmd.Wait(), "writer %d failed:\n%s", i, outputs[i])
	}
	assertEveryWriterLanded(t, dir, worktrees)
}

// The re-read happens under the lock: a key a peer wrote while this writer
// waited is carried forward, and a writer that cannot get the lock within
// the bound skips seeding instead of writing unserialized (#8314).
func TestMergeClaudeFirstRun_WaitsForLockThenRereads(t *testing.T) {
	warnings := captureClaudeSeedWarnings(t)
	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigFile)

	unlock, err := lockClaudeScope(dir, time.Second)
	require.NoError(t, err)

	prevWait := claudeSeedLockWait
	claudeSeedLockWait = 30 * time.Millisecond
	assert.False(t, mergeClaudeFirstRun(dir, "/work/a", false), "a held lock past the bound must skip")
	claudeSeedLockWait = prevWait
	assertNoSeedTemp(t, dir)
	_, err = os.Stat(path)
	assert.True(t, os.IsNotExist(err), "a skipped seed writes nothing")
	if got := warnings(); assert.Len(t, got, 1) {
		assert.Contains(t, got[0], "still seeding")
	}

	done := make(chan bool, 1)
	go func() { done <- mergeClaudeFirstRun(dir, "/work/a", false) }()
	time.Sleep(20 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("the merge finished while a peer held the lock")
	default:
	}
	// The peer holding the lock writes its own key before releasing.
	require.NoError(t, os.WriteFile(path, []byte(`{"peerKey":"from-the-holder"}`), 0o600))
	unlock()
	require.True(t, <-done)

	doc := readJSONFile(t, path)
	assert.Equal(t, "from-the-holder", doc["peerKey"], "the merge must read the file after the lock, not before")
	assert.Contains(t, doc["projects"].(map[string]any), "/work/a")
}

// Anything that is not one JSON object is the operator's to fix: the seed
// leaves it byte-for-byte, keeps its mode, and says why (#8314).
func TestMergeClaudeFirstRun_LeavesInvalidStateUntouched(t *testing.T) {
	for name, body := range map[string]string{
		"invalid JSON":            `{"projects": [not json`,
		"trailing data":           `{"a":1} {"b":2}`,
		"not an object":           `["list"]`,
		"projects not a map":      `{"projects":"operator-value"}`,
		"project entry not a map": `{"projects":{"/work/x":"operator-value"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			warnings := captureClaudeSeedWarnings(t)
			dir := t.TempDir()
			path := filepath.Join(dir, claudeConfigFile)
			require.NoError(t, os.WriteFile(path, []byte(body), 0o640))
			require.NoError(t, os.Chmod(path, 0o640))
			before, err := os.Stat(path)
			require.NoError(t, err)

			assert.False(t, mergeClaudeFirstRun(dir, "/work/x", false))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, body, string(data))
			after, err := os.Stat(path)
			require.NoError(t, err)
			assert.True(t, os.SameFile(before, after), "the file must not be replaced")
			assert.Equal(t, os.FileMode(0o640), after.Mode().Perm())
			assert.NotEmpty(t, warnings(), "a skipped seed is reported")
			assertNoSeedTemp(t, dir)
		})
	}
}

// A symlinked state file is someone's dotfile arrangement: renaming over it
// would replace the link with a regular file, so it is left alone.
func TestMergeClaudeFirstRun_LeavesSymlinkedStateAlone(t *testing.T) {
	captureClaudeSeedWarnings(t)
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "real.json")
	require.NoError(t, os.WriteFile(target, []byte(`{"mine":true}`), 0o600))
	link := filepath.Join(dir, claudeConfigFile)
	require.NoError(t, os.Symlink(target, link))

	assert.False(t, mergeClaudeFirstRun(dir, "/work/x", false))
	info, err := os.Lstat(link)
	require.NoError(t, err)
	assert.Equal(t, os.ModeSymlink, info.Mode().Type(), "the link must stay a link")
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, `{"mine":true}`, string(data))
}

// A FIFO planted at the state name must not stall the launch on open, and is
// not a state file: the seed skips it.
func TestMergeClaudeFirstRun_SkipsNonRegularStateWithoutBlocking(t *testing.T) {
	captureClaudeSeedWarnings(t)
	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigFile)
	require.NoError(t, unix.Mkfifo(path, 0o600))
	done := make(chan bool, 1)
	go func() { done <- mergeClaudeFirstRun(dir, "/work/x", false) }()
	select {
	case wrote := <-done:
		assert.False(t, wrote)
	case <-time.After(5 * time.Second):
		t.Fatal("seeding blocked opening a FIFO")
	}
	info, err := os.Lstat(path)
	require.NoError(t, err)
	assert.Equal(t, os.ModeNamedPipe, info.Mode().Type())
}

// An existing file keeps the mode the operator gave it; a new one is 0600
// whatever the umask (#8314).
func TestMergeClaudeFirstRun_PreservesModeAndCreatesPrivate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigFile)
	require.NoError(t, os.WriteFile(path, []byte(`{"theme":"light"}`), 0o644))
	require.NoError(t, os.Chmod(path, 0o644))

	require.True(t, mergeClaudeFirstRun(dir, "/work/x", true))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "existing mode preserved")
	assert.Equal(t, "light", readJSONFile(t, path)["theme"])

	info, err = os.Stat(filepath.Join(dir, claudeSettingsFile))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "a new state file is private")
	assertNoSeedTemp(t, dir)
}

// A merge that changes nothing does not rewrite claude's file: steady-state
// launches leave it (and claude's own formatting) alone.
func TestMergeClaudeFirstRun_UnchangedStateIsNotRewritten(t *testing.T) {
	dir := t.TempDir()
	require.True(t, mergeClaudeFirstRun(dir, "/work/x", true))
	before, err := os.Stat(filepath.Join(dir, claudeConfigFile))
	require.NoError(t, err)
	assert.False(t, mergeClaudeFirstRun(dir, "/work/x", true), "nothing new to merge")
	after, err := os.Stat(filepath.Join(dir, claudeConfigFile))
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after))
}

// A failed commit removes its staged temp and leaves the original in place.
func TestMergeClaudeStateFile_FailedRenameLeavesNoTemp(t *testing.T) {
	warnings := captureClaudeSeedWarnings(t)
	prev := renameClaudeState
	renameClaudeState = func(string, string) error { return errors.New("injected rename failure") }
	t.Cleanup(func() { renameClaudeState = prev })

	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigFile)
	require.NoError(t, os.WriteFile(path, []byte(`{"keep":1}`), 0o600))
	assert.False(t, mergeClaudeFirstRun(dir, "/work/x", true))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, `{"keep":1}`, string(data))
	_, err = os.Stat(filepath.Join(dir, claudeSettingsFile))
	assert.True(t, os.IsNotExist(err))
	assertNoSeedTemp(t, dir)
	assert.NotEmpty(t, warnings())
}

// A planted symlink at the lock name must not redirect the lock's O_CREAT
// outside the scope; the seed refuses instead.
func TestLockClaudeScope_RefusesSymlinkedLock(t *testing.T) {
	captureClaudeSeedWarnings(t)
	dir := t.TempDir()
	elsewhere := filepath.Join(t.TempDir(), "planted")
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(dir, claudeSeedLockFile)))
	assert.False(t, mergeClaudeFirstRun(dir, "/work/x", false))
	_, err := os.Lstat(elsewhere)
	assert.True(t, os.IsNotExist(err), "the lock must not create a file through the link")
	_, err = os.Stat(filepath.Join(dir, claudeConfigFile))
	assert.True(t, os.IsNotExist(err))
}
