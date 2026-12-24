package daemon

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

func archiveCleanupTestManager(t *testing.T, command string) (*Manager, string, string) {
	t.Helper()
	manager, repoID, repoPath := newStatusTestManager(t)
	setArchiveCleanupConfig(manager, command, "30d")
	return manager, repoID, repoPath
}

func setArchiveCleanupConfig(m *Manager, command, after string) {
	cfg := *m.Config()
	cfg.ArchiveCleanupCommand = command
	cfg.ArchiveCleanupAfter = after
	m.cfg = &cfg
	if p := m.live.Load(); p != nil {
		next := *p
		next.cfg = &cfg
		m.live.Store(&next)
	}
}

// seedArchivedRows adds n archived rows, archived 31..31+n days ago, without
// worktrees: the pass reads records only, so a thousand-row backlog stays cheap.
func seedArchivedRows(t *testing.T, m *Manager, repoID string, n int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range n {
		id := fmt.Sprintf("backlog-%04d", i)
		archivedAt := time.Now().Add(-time.Duration(31*24+n-i) * time.Hour)
		inst, err := session.FromInstanceData(session.InstanceData{
			ID: id, Title: id, Status: session.Archived, Liveness: session.LiveArchived,
			CreatedAt: archivedAt.Add(-time.Hour), UpdatedAt: archivedAt, ArchivedAt: archivedAt,
			Branch: "af/" + id,
			Worktree: session.GitWorktreeData{RepoPath: "/repos/p", WorktreePath: "/archives/" + id,
				SessionName: id, BranchName: "af/" + id},
		})
		require.NoError(t, err)
		m.mu.Lock()
		m.instances[daemonInstanceKey(repoID, id)] = inst
		m.mu.Unlock()
		ids[i] = id
	}
	return ids
}

func stubArchiveCleanupRun(t *testing.T, fn func(context.Context, string, session.InstanceData, []string) error) {
	t.Helper()
	prev := archiveCleanupRun
	archiveCleanupRun = fn
	t.Cleanup(func() { archiveCleanupRun = prev })
}

func TestArchiveCleanupDue(t *testing.T) {
	now := time.Now()
	old := now.Add(-40 * 24 * time.Hour)
	base := session.InstanceData{Liveness: session.LiveArchived, CreatedAt: old.Add(-time.Hour), UpdatedAt: old, ArchivedAt: old}
	after := 30 * 24 * time.Hour
	assert.True(t, archiveCleanupDue(base, after, now))

	for name, mutate := range map[string]func(*session.InstanceData){
		"live":          func(d *session.InstanceData) { d.Liveness = session.LiveReady },
		"pruned":        func(d *session.InstanceData) { d.PrunedAt = now },
		"killed":        func(d *session.InstanceData) { d.UserKilled = true },
		"in flight":     func(d *session.InstanceData) { d.InFlightOp = session.OpArchiving },
		"too recent":    func(d *session.InstanceData) { d.ArchivedAt = now.Add(-time.Hour) },
		"unprovable":    func(d *session.InstanceData) { d.ArchivedAt = time.Time{}; d.UpdatedAt = d.CreatedAt },
		"legacy recent": func(d *session.InstanceData) { d.ArchivedAt = time.Time{}; d.UpdatedAt = now },
		"sandbox":       func(d *session.InstanceData) { d.BackendType = "sandbox" },
		"ssh":           func(d *session.InstanceData) { d.BackendType = "ssh" },
		"hook":          func(d *session.InstanceData) { d.BackendType = "hook" },
		"docker":        func(d *session.InstanceData) { d.BackendType = "docker" },
	} {
		d := base
		mutate(&d)
		assert.False(t, archiveCleanupDue(d, after, now), name)
	}
	local := base
	local.BackendType = "local"
	assert.True(t, archiveCleanupDue(local, after, now), "an old local archive is still selected")
	legacy := base
	legacy.ArchivedAt = time.Time{}
	assert.True(t, archiveCleanupDue(legacy, after, now), "a legacy row falls back to updated_at, as prune does")
}

// TestArchiveCleanupPass_SkipsARefusedArchive: an archive refused before it
// commits — #8729's unsaved proposal edits, or any other refusal — cancels the
// fence and leaves the row live with no archive time. However long it has been
// idle, the cleanup never runs for it.
func TestArchiveCleanupPass_SkipsARefusedArchive(t *testing.T) {
	manager, repoID, _ := archiveCleanupTestManager(t, "true")
	idle := time.Now().Add(-40 * 24 * time.Hour)
	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "refused", Title: "refused", Status: session.Ready, Liveness: session.LiveReady,
		CreatedAt: idle.Add(-time.Hour), UpdatedAt: idle, Branch: "af/refused",
		Worktree: session.GitWorktreeData{RepoPath: "/repos/p", WorktreePath: "/worktrees/refused",
			SessionName: "refused", BranchName: "af/refused"},
	})
	require.NoError(t, err)
	// The refusal path in archiveRemoteSession: the fence goes up, then is cancelled.
	require.NoError(t, inst.Transition(session.BeginArchive()))
	require.NoError(t, inst.Transition(session.CancelArchive()))
	manager.mu.Lock()
	manager.instances[daemonInstanceKey(repoID, "refused")] = inst
	manager.mu.Unlock()

	data := inst.ToInstanceData()
	require.NotEqual(t, session.LiveArchived, data.Liveness, "premise: a refused archive leaves the row live")
	require.True(t, data.ArchivedAt.IsZero(), "premise: a refused archive stamps no archive time")
	assert.False(t, archiveCleanupDue(data, 30*24*time.Hour, time.Now()))

	ran := 0
	stubArchiveCleanupRun(t, func(context.Context, string, session.InstanceData, []string) error {
		ran++
		return nil
	})
	manager.runArchiveCleanupPass(context.Background())
	assert.Zero(t, ran, "the cleanup command ran for a session whose archive was refused")
}

// TestArchiveCleanupPass_BacklogRestartContinuesWithoutRepeats is #6316's
// first-run case: over a thousand archives are due the moment the keys are set.
// A shutdown part-way through stops the pass, hands back the interrupted
// attempt, and the next daemon finishes the rest without running any finished
// session again.
func TestArchiveCleanupPass_BacklogRestartContinuesWithoutRepeats(t *testing.T) {
	manager, repoID, _ := archiveCleanupTestManager(t, "true")
	ids := seedArchivedRows(t, manager, repoID, 1200)

	var mu sync.Mutex
	runs := map[string]int{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stubArchiveCleanupRun(t, func(c context.Context, _ string, d session.InstanceData, _ []string) error {
		mu.Lock()
		runs[d.ID]++
		n := len(runs)
		mu.Unlock()
		if n == 500 {
			cancel() // the daemon is stopping while this one runs
			<-c.Done()
			return c.Err()
		}
		return nil
	})
	manager.runArchiveCleanupPass(ctx)

	st, err := loadArchiveCleanupState()
	require.NoError(t, err)
	assert.Len(t, cleanupDone(st), 499)
	assert.Empty(t, cleanupAttempts(st), "an attempt cut off by shutdown is handed back")
	assert.Contains(t, cleanupDone(st), ids[0], "oldest archive first")
	assert.Contains(t, cleanupDone(st), ids[498])
	assert.NotContains(t, st.Sessions, ids[499], "the interrupted run is not done")

	// A new daemon on the same AF home, with the same rows.
	restarted := archiveCleanupTestManagerSameHome(t, manager)
	stubArchiveCleanupRun(t, func(_ context.Context, _ string, d session.InstanceData, _ []string) error {
		mu.Lock()
		runs[d.ID]++
		mu.Unlock()
		return nil
	})
	restarted.runArchiveCleanupPass(context.Background())

	require.Len(t, runs, len(ids))
	for _, id := range ids {
		want := 1
		if id == ids[499] {
			want = 2 // interrupted, then run again
		}
		assert.Equalf(t, want, runs[id], "session %s", id)
	}
	st, err = loadArchiveCleanupState()
	require.NoError(t, err)
	assert.Len(t, cleanupDone(st), len(ids))

	// A further pass runs nothing.
	before := len(runs)
	restarted.runArchiveCleanupPass(context.Background())
	assert.Len(t, runs, before)
}

// archiveCleanupTestManagerSameHome builds a second Manager over the first
// one's AF home and rows: a restarted daemon.
func archiveCleanupTestManagerSameHome(t *testing.T, prev *Manager) *Manager {
	t.Helper()
	next, err := NewManager(prev.Config())
	require.NoError(t, err)
	prev.mu.Lock()
	for key, inst := range prev.instances {
		next.mu.Lock()
		next.instances[key] = inst
		next.mu.Unlock()
	}
	prev.mu.Unlock()
	return next
}

// TestArchiveCleanupPass_RetriesThenGivesUp: a failing command is retried at
// later passes up to the limit, and the last failure names the session, the
// reason from the command's output, and the archive path. A changed command
// starts afresh.
func TestArchiveCleanupPass_RetriesThenGivesUp(t *testing.T) {
	manager, repoID, _ := archiveCleanupTestManager(t,
		`echo "af sessions prune: session $AF_SESSION_ID was skipped: uncommitted files" >&2; exit 3`)
	ids := seedArchivedRows(t, manager, repoID, 1)
	warnings := captureWarnings(t)

	for range archiveCleanupMaxAttempts + 2 {
		manager.runArchiveCleanupPass(context.Background())
	}
	st, err := loadArchiveCleanupState()
	require.NoError(t, err)
	assert.Equal(t, archiveCleanupMaxAttempts, st.Sessions[ids[0]].Attempts)
	assert.Empty(t, cleanupDone(st))
	out := warnings.String()
	assert.Contains(t, out, "giving up on session")
	assert.Contains(t, out, ids[0])
	assert.Contains(t, out, "uncommitted files")
	assert.Contains(t, out, "/archives/"+ids[0])
	assert.Contains(t, out, "full output:")

	setArchiveCleanupConfig(manager, "true", "30d")
	manager.runArchiveCleanupPass(context.Background())
	st, err = loadArchiveCleanupState()
	require.NoError(t, err)
	assert.Equal(t, []string{ids[0]}, cleanupDone(st))
	assert.Empty(t, cleanupAttempts(st))
}

// TestArchiveCleanupCommandEnvironment pins what the command receives.
func TestArchiveCleanupCommandEnvironment(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	out := t.TempDir() + "/env"
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	err := runArchiveCleanupCommand(context.Background(),
		`printf '%s|%s|%s|%s|%s|%s|%s' "$AF_SESSION_ID" "$AF_SESSION_TITLE" "$AF_REPO_ROOT" "$AF_ARCHIVE_PATH" "$AF_BRANCH" "$AF_ARCHIVED_AT" "$(ls -A)" > `+out,
		session.InstanceData{ID: "sid", Title: "t", ArchivedAt: at, Branch: "af/t",
			Worktree: session.GitWorktreeData{RepoPath: "/r", WorktreePath: "/a"}}, nil)
	require.NoError(t, err)
	got, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Equal(t, "sid|t|/r|/a|af/t|2026-01-02T03:04:05Z|", string(got), "an empty scratch cwd")
}

// TestArchiveCleanupLoop_DoesNotBlockArchiveOrShutdown: while a cleanup command
// runs, the manager lock is free and a session can be archived; stopping the
// daemon kills the running command rather than waiting out its timeout.
func TestArchiveCleanupLoop_DoesNotBlockArchiveOrShutdown(t *testing.T) {
	manager, repoID, repoPath := archiveCleanupTestManager(t, "sleep 600")
	seedArchivedRows(t, manager, repoID, 3)
	prevDelay := archiveCleanupFirstDelay
	archiveCleanupFirstDelay = time.Millisecond
	t.Cleanup(func() { archiveCleanupFirstDelay = prevDelay })

	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	startArchiveCleanupLoop(manager, stopCh, &wg)

	require.Eventually(t, func() bool {
		st, err := loadArchiveCleanupState()
		return err == nil && len(cleanupAttempts(st)) == 1
	}, 10*time.Second, 10*time.Millisecond, "the first command never started")

	require.True(t, manager.mu.TryLock(), "a running cleanup command must not hold the manager lock")
	manager.mu.Unlock()

	inst, _ := registerArchivable(t, manager, repoID, repoPath, "archived-during-cleanup")
	inst.SetBackend(&recoverFakeBackend{FakeBackend: session.NewFakeBackend()})
	archived := make(chan error, 1)
	go func() {
		_, _, err := manager.ArchiveSession(ArchiveSessionRequest{Title: "archived-during-cleanup", RepoID: repoID})
		archived <- err
	}()
	select {
	case err := <-archived:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("archiving waited on a running cleanup command")
	}

	start := time.Now()
	close(stopCh)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown waited on a running cleanup command")
	}
	assert.Less(t, time.Since(start), 10*time.Second)
	st, err := loadArchiveCleanupState()
	require.NoError(t, err)
	assert.Empty(t, st.Sessions, "the attempt shutdown interrupted is handed back")
}

// cleanupDone lists the sessions whose current archive the command finished.
func cleanupDone(st archiveCleanupState) []string {
	var ids []string
	for id, e := range st.Sessions {
		if e.Done {
			ids = append(ids, id)
		}
	}
	return ids
}

// cleanupAttempts maps each unfinished session to its failed-attempt count.
func cleanupAttempts(st archiveCleanupState) map[string]int {
	out := map[string]int{}
	for id, e := range st.Sessions {
		if !e.Done {
			out[id] = e.Attempts
		}
	}
	return out
}

// TestArchiveCleanupState_IsPerArchive is the independent review's first P3: a
// record covers the archive it judged. A session restored and archived again
// has a new archive time, so neither a finished run nor spent attempts carry
// over to the new archive.
func TestArchiveCleanupState_IsPerArchive(t *testing.T) {
	first := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	data := session.InstanceData{ID: "s", ArchivedAt: first}
	st := archiveCleanupState{Sessions: map[string]archiveCleanupEntry{"s": {Archive: archiveCleanupStamp(data), Done: true}}}
	assert.False(t, st.pending(data))
	st.Sessions["s"] = archiveCleanupEntry{Archive: archiveCleanupStamp(data), Attempts: archiveCleanupMaxAttempts}
	assert.False(t, st.pending(data))

	data.ArchivedAt = first.Add(48 * time.Hour)
	assert.True(t, st.pending(data), "a new archive of the same session is owed a run")
	assert.Zero(t, st.entry(data).Attempts)
}

// TestArchiveCleanupPass_DropsRecordsOfPrunedAndRestoredRows: the state holds
// only what is still owed or judged the current archive — an entry whose row
// was pruned, restored or archived again is dropped, so the file stops growing
// with every cleaned session.
func TestArchiveCleanupPass_DropsRecordsOfPrunedAndRestoredRows(t *testing.T) {
	manager, repoID, _ := archiveCleanupTestManager(t, "true")
	ids := seedArchivedRows(t, manager, repoID, 3)
	stubArchiveCleanupRun(t, func(context.Context, string, session.InstanceData, []string) error { return nil })
	manager.runArchiveCleanupPass(context.Background())
	st, err := loadArchiveCleanupState()
	require.NoError(t, err)
	require.Len(t, cleanupDone(st), 3)

	replace := func(id string, mutate func(*session.InstanceData)) {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		key := daemonInstanceKey(repoID, id)
		data := manager.instances[key].ToInstanceData()
		mutate(&data)
		inst, err := session.FromInstanceData(data)
		require.NoError(t, err)
		manager.instances[key] = inst
	}
	replace(ids[0], func(d *session.InstanceData) { d.PrunedAt = time.Now() })
	replace(ids[1], func(d *session.InstanceData) {
		d.Liveness, d.Status, d.ArchivedAt = session.LiveReady, session.Ready, time.Time{}
	})
	manager.runArchiveCleanupPass(context.Background())
	st, err = loadArchiveCleanupState()
	require.NoError(t, err)
	assert.Equal(t, []string{ids[2]}, cleanupDone(st), "only the untouched archive keeps its record")
}
