package session

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
	require.Len(t, steps, 5, "steps: %q", steps)
	require.Equal(t, "sealing 1 session against new archives", steps[0])
	require.Equal(t, "grouping 1 session by project", steps[1])
	require.Equal(t, "projecting project "+repoPath+" (1 session)", steps[2])
	require.Contains(t, steps[3], "taking the instances lock of project "+repoPath)
	require.Contains(t, steps[4], "writing project "+repoPath)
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
		require.Equal(t, sealLockWaitStep, step)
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

// TestShutdownCheckpointProbesEachWorkspacePathOnce (#8861): a stop with 6,173
// archived rows spent 3.9 s in what was logged as sealing. The seal is a flag
// per row; the time went to grouping, which ran a git probe for every unpinned
// worktree-less row. The probe now runs once per distinct workspace path in a
// save, every row is still sealed and written, and the grouping is its own step.
func TestShutdownCheckpointProbesEachWorkspacePathOnce(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repoA, repoB := t.TempDir(), t.TempDir()
	probes := map[string]int{}
	unwrapped := storagePathRepoID
	storagePathRepoID = func(path string) string {
		probes[path]++
		return unwrapped(path)
	}
	t.Cleanup(func() { storagePathRepoID = unwrapped })

	var instances []*Instance
	for n := 0; n < 60; n++ {
		path := repoA
		if n%3 == 0 {
			path = repoB
		}
		inst, err := FromInstanceData(InstanceData{
			ID: fmt.Sprintf("archived-%d", n), Title: fmt.Sprintf("archived-%d", n), Path: path,
			Program: "claude", Status: Archived, Liveness: LiveArchived, BackendType: "docker",
			Branch: fmt.Sprintf("af/archived-%d", n), CreatedAt: time.Now(),
		})
		require.NoError(t, err)
		require.Empty(t, inst.GetRepoPath(), "anti-vacuous: the row has no worktree, so its key needs the probe")
		instances = append(instances, inst)
	}
	alive := makeAliveInstance("alive", repoA)
	instances = append(instances, alive)

	state := newMockStorage()
	storage, err := NewStorage(state, "")
	require.NoError(t, err)
	var steps []string
	require.NoError(t, storage.SaveInstancesForShutdown(instances, func(step string) { steps = append(steps, step) }))

	require.Equal(t, map[string]int{repoA: 1, repoB: 1}, probes, "one probe per workspace path, not per row")
	require.Equal(t, "sealing 61 sessions against new archives", steps[0])
	require.Equal(t, "grouping 61 sessions by project", steps[1])
	for _, inst := range instances {
		inst.mu.RLock()
		sealed := inst.archiveCheckpointSealed
		inst.mu.RUnlock()
		require.True(t, sealed, "%s was not sealed", inst.Title)
	}
	require.Len(t, readDisk(t, state, repoA), 41)
	require.Len(t, readDisk(t, state, repoB), 20)
}

// TestStorageKeyIsUnchangedByThePerSaveProbeMemo (#8861): reusing one git
// probe per workspace path must give every row exactly the key the per-row
// resolution gave it — for rows inside a repository, in its subdirectory,
// outside any repository, with a recorded worktree root, and already pinned.
func TestStorageKeyIsUnchangedByThePerSaveProbeMemo(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	gitRepo := t.TempDir()
	require.NoError(t, exec.Command("git", "init", "-q", gitRepo).Run())
	sub := filepath.Join(gitRepo, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	plain := t.TempDir()

	build := func() []*Instance {
		var out []*Instance
		for n, path := range []string{gitRepo, sub, plain, gitRepo, sub, plain, filepath.Join(plain, "gone")} {
			inst, err := FromInstanceData(InstanceData{
				ID: fmt.Sprintf("remote-%d", n), Title: fmt.Sprintf("remote-%d", n), Path: path,
				Program: "claude", Status: Archived, Liveness: LiveArchived, BackendType: "docker",
				CreatedAt: time.Now(),
			})
			require.NoError(t, err)
			out = append(out, inst)
		}
		out = append(out, makeAliveInstance("local-git", gitRepo), makeAliveInstance("local-plain", plain))
		pinned := makeAliveInstance("pinned", plain)
		pinned.PinStorageRepoID("pinned-key")
		return append(out, pinned)
	}

	want := map[string]string{}
	for _, inst := range build() {
		want[inst.Title] = inst.repoIDForStorage()
	}
	require.NotEqual(t, want["remote-0"], want["remote-2"], "anti-vacuous: the probe tells a repository from a plain path")
	require.Equal(t, want["remote-0"], want["remote-1"], "anti-vacuous: a subdirectory resolves to its repository")

	pathIDs := map[string]string{}
	for _, inst := range build() {
		require.Equal(t, want[inst.Title], inst.repoIDForStorageResolving(pathIDs), inst.Title)
	}
}
