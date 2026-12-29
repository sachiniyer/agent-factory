package session

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestSaveInstancesForShutdown_FencesArchiveAfterFinalSnapshot covers finding
// 3970544710. A control RPC can reach BeginArchive after the checkpoint's
// locked snapshot but before its durable write. The terminal checkpoint must
// either include that archive's settled outcome or refuse to start it.
func TestSaveInstancesForShutdown_FencesArchiveAfterFinalSnapshot(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repoPath := t.TempDir()
	state := newMockStorage()
	target := &Instance{
		ID: "post-snapshot-id", Title: "post-snapshot", Path: repoPath,
		Program: "claude", started: true, liveness: LiveRunning,
		backend: &dockerBackend{},
	}
	alive := makeAliveInstance("alive", repoPath)
	archiveStarted := false
	var beginErr error
	state.beforeSave = func() {
		beginErr = target.Transition(BeginArchive())
		if beginErr != nil {
			return
		}
		archiveStarted = true
		target.recordArchivePush("af/post-snapshot")
		require.NoError(t, target.Transition(CommitArchive()))
	}

	storage, err := NewStorage(state, "")
	require.NoError(t, err)
	require.NoError(t, storage.SaveInstancesForShutdown([]*Instance{target, alive}, nil))

	for _, row := range readDisk(t, state, repoPath) {
		if row.ID != target.ID {
			continue
		}
		if archiveStarted {
			if row.Liveness != LiveArchived || row.Branch != "af/post-snapshot" {
				t.Fatalf("archive committed after the final snapshot but the shutdown checkpoint wrote stale state: "+
					"Liveness=%v Branch=%q, want LiveArchived and %q", row.Liveness, row.Branch, "af/post-snapshot")
			}
			return
		}
		require.ErrorContains(t, beginErr, "shutdown checkpoint")
		if row.Liveness != LiveRunning || row.Branch != "" {
			t.Fatalf("checkpoint-fenced archive changed durable state: Liveness=%v Branch=%q", row.Liveness, row.Branch)
		}
		return
	}
	t.Fatal("shutdown checkpoint erased the live session")
}

func TestSaveInstancesForShutdown_WaitsForArchiveAlreadyInFlight(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repoPath := t.TempDir()
	state := newMockStorage()
	target := &Instance{
		ID: "in-flight-id", Title: "in-flight", Path: repoPath,
		Program: "claude", started: true, liveness: LiveRunning,
		backend: &dockerBackend{},
	}
	alive := makeAliveInstance("alive", repoPath)
	require.NoError(t, target.Transition(BeginArchive()))

	storage, err := NewStorage(state, "")
	require.NoError(t, err)
	saved := make(chan error, 1)
	go func() {
		saved <- storage.SaveInstancesForShutdown([]*Instance{target, alive}, nil)
	}()

	require.Eventually(t, func() bool {
		target.mu.Lock()
		defer target.mu.Unlock()
		return target.archiveCheckpointSealed
	}, time.Second, time.Millisecond)
	select {
	case err := <-saved:
		t.Fatalf("shutdown checkpoint returned before the admitted archive settled: %v", err)
	default:
	}

	target.recordArchivePush("af/in-flight")
	require.NoError(t, target.Transition(CommitArchive()))
	require.NoError(t, <-saved)

	for _, row := range readDisk(t, state, repoPath) {
		if row.ID != target.ID {
			continue
		}
		if row.Liveness != LiveArchived || row.Branch != "af/in-flight" {
			t.Fatalf("shutdown checkpoint missed the admitted archive's settled state: "+
				"Liveness=%v Branch=%q, want LiveArchived and %q", row.Liveness, row.Branch, "af/in-flight")
		}
		return
	}
	t.Fatal("shutdown checkpoint erased the settled archive")
}

// TestShutdownCheckpointNotesEachStep (#6976): the final save tells its caller
// which project's lock it is taking and which project it is writing, so a
// save abandoned at its deadline can be logged with the step it was in.
func TestShutdownCheckpointNotesEachStep(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repoPath := t.TempDir()
	state := newMockStorage()
	storage, err := NewStorage(state, "")
	require.NoError(t, err)

	var steps []string
	alive := makeAliveInstance("alive", repoPath)
	require.NoError(t, storage.SaveInstancesForShutdown([]*Instance{alive}, func(step string) { steps = append(steps, step) }))
	require.Len(t, steps, 4, "steps: %q", steps)
	require.Equal(t, "sealing 1 session against new archives", steps[0])
	require.Equal(t, "projecting project "+repoPath+" (1 session)", steps[1])
	require.Contains(t, steps[2], "taking the instances lock of project "+repoPath)
	require.Contains(t, steps[3], "writing project "+repoPath)
	require.NotEmpty(t, readDisk(t, state, repoPath), "anti-vacuous: the save wrote")
}

// TestShutdownCheckpointNotesTheWaitForASessionUnderLock (#8861): a stop spent
// 3.98 s in "taking the session snapshot" and nothing said whether that was
// waiting for locks or per-row work. A seal that must wait for a session's lock
// held by another goroutine now notes that wait as its own step before it
// blocks, and notes the sealing work again once it has the lock.
func TestShutdownCheckpointNotesTheWaitForASessionUnderLock(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repoPath := t.TempDir()
	state := newMockStorage()
	storage, err := NewStorage(state, "")
	require.NoError(t, err)

	free := makeAliveInstance("free", repoPath)
	held := makeAliveInstance("held", repoPath)
	held.mu.RLock() // another goroutine's hold, as a probe's would be

	steps := make(chan string, 16)
	saved := make(chan error, 1)
	go func() {
		saved <- storage.SaveInstancesForShutdown([]*Instance{free, held}, func(step string) { steps <- step })
	}()
	require.Equal(t, "sealing 2 sessions against new archives", <-steps)
	select {
	case step := <-steps:
		// The seal reached the held lock and said so before blocking on it.
		require.Equal(t, "waiting for a session's lock while sealing (1 of 2 sealed)", step)
	case err := <-saved:
		t.Fatalf("the save finished while a session's lock was held: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the seal blocked on a held session lock without noting the wait")
	}
	select {
	case err := <-saved:
		t.Fatalf("the save finished while a session's lock was held: %v", err)
	default:
	}

	held.mu.RUnlock()
	require.NoError(t, <-saved)
	close(steps)
	var rest []string
	for step := range steps {
		rest = append(rest, step)
	}
	require.NotEmpty(t, rest)
	require.Equal(t, "sealing 2 sessions against new archives", rest[0], "the sealing work resumes as its own step once the lock is taken")
}
