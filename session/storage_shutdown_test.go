package session

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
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

// loadFromFile builds rows the way the daemon's loader does: construct each,
// then pin it to the instances/<repoID> file it was read from (pinRowToFile).
func loadFromFile(t *testing.T, fileID string, rows []InstanceData) []*Instance {
	t.Helper()
	rc := NewLoadRestoreContext()
	var out []*Instance
	for _, d := range rows {
		inst, err := FromInstanceDataWithContext(d, rc)
		require.NoError(t, err)
		inst.PinStorageRepoID(fileID)
		out = append(out, inst)
	}
	return out
}

func archivedRemoteRow(n int, path string) InstanceData {
	return InstanceData{
		ID: fmt.Sprintf("archived-%d", n), Title: fmt.Sprintf("archived-%d", n), Path: path,
		Program: "claude", Status: Archived, Liveness: LiveArchived, BackendType: "docker",
		Branch: fmt.Sprintf("af/archived-%d", n), CreatedAt: time.Now(),
	}
}

// TestShutdownCheckpointKeepsLoadedRowsInTheirFileWhenGitFails (#8861): a stop
// with 6,173 archived rows spent 3.9 s in what was logged as sealing. The
// seal is a flag per row; the time went to grouping, which ran a git probe for
// every unpinned worktree-less row, and a probe that failed fell back to the
// raw-path hash and moved the row into another project's file. A row the
// loader read from a file is now pinned to it: the final save probes nothing,
// and with git failing outright every row is still sealed and written back
// to the file it came from.
func TestShutdownCheckpointKeepsLoadedRowsInTheirFileWhenGitFails(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	gitRepo := t.TempDir()
	require.NoError(t, exec.Command("git", "init", "-q", gitRepo).Run())
	sub := filepath.Join(gitRepo, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	fileID := RepoIDForStoragePath(gitRepo)
	require.NotEqual(t, config.RepoIDFromRoot(sub), fileID, "anti-vacuous: the fallback key for the subdirectory is another file")

	probes := 0
	unwrapped := storagePathRepoID
	storagePathRepoID = func(path string) string {
		probes++
		return config.RepoIDFromRoot(path) // what a failed git probe falls back to
	}
	t.Cleanup(func() { storagePathRepoID = unwrapped })

	var rows []InstanceData
	for n := 0; n < 40; n++ {
		rows = append(rows, archivedRemoteRow(n, sub))
	}
	instances := loadFromFile(t, fileID, rows)
	require.Empty(t, instances[0].GetRepoPath(), "anti-vacuous: the row has no worktree, so an unpinned key needs the probe")

	state := newMockStorage()
	storage, err := NewStorage(state, "")
	require.NoError(t, err)
	var steps []string
	require.NoError(t, storage.SaveInstancesForShutdown(instances, func(step string) { steps = append(steps, step) }))

	require.Zero(t, probes, "a loaded row probes nothing at stop")
	require.Equal(t, "sealing 40 sessions against new archives", steps[0])
	require.Equal(t, "grouping 40 sessions by project", steps[1])
	for _, inst := range instances {
		inst.mu.RLock()
		sealed := inst.archiveCheckpointSealed
		inst.mu.RUnlock()
		require.True(t, sealed, "%s was not sealed", inst.Title)
	}
	var written []InstanceData
	require.NoError(t, json.Unmarshal(state.data[fileID], &written))
	require.Len(t, written, 40, "every row is written back to the file it came from")
	require.Len(t, state.data, 1, "no row moved into another file: %v", maps.Keys(state.data))
}

// TestStorageKeyOfALoadedRowIsItsFile (#8861): pinning at load leaves every
// row's key what it was whenever the row sat in the file its path resolves
// to — inside a repository, in its subdirectory, outside any repository, or
// at a path that is gone — and where the two disagree the row stays in its
// file, the key every targeted write already uses for it. A fresh row nobody
// pinned still resolves as before.
func TestStorageKeyOfALoadedRowIsItsFile(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	// Git reports the resolved root, and macOS temp dirs sit behind a symlink (#8984).
	gitRepo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, exec.Command("git", "init", "-q", gitRepo).Run())
	sub := filepath.Join(gitRepo, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	plain := t.TempDir()

	rows := []InstanceData{archivedRemoteRow(0, gitRepo), archivedRemoteRow(1, sub), archivedRemoteRow(2, plain), archivedRemoteRow(3, filepath.Join(plain, "gone"))}
	for _, d := range rows {
		unloaded, err := FromInstanceData(d)
		require.NoError(t, err)
		derived := unloaded.repoIDForStorage()
		require.Equal(t, derived, loadFromFile(t, derived, []InstanceData{d})[0].repoIDForStorage(), d.Path)
		require.Equal(t, "the-file", loadFromFile(t, "the-file", []InstanceData{d})[0].repoIDForStorage(), d.Path)
	}
	fresh := makeAliveInstance("fresh", gitRepo)
	require.Equal(t, config.RepoIDFromRoot(filepath.Clean(gitRepo)), fresh.repoIDForStorage(), "a fresh row with a worktree root still hashes it")
}
