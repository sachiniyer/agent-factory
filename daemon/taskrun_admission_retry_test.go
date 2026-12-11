package daemon

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// The task-fire retry of a worktree-admission timeout (#8342), end to end
// through RunTask over a real Manager, the same way the #7969 worktree-setup
// retry is exercised (taskrun_worktree_retry_test.go). The test itself holds
// the repository's worktree admission — the lock another create, restore or
// resume holds in production — so the fire's create times out exactly where
// the reported one did: in reserveCreateWithWorktreeAdmission, before it
// reserved or built anything.

// setupAdmissionRetryRun wires RunTask to a real manager over the in-process
// create seam, shrinks the admission wait and the retry backoff so the bound is
// observable without slowing the suite, and counts how many create attempts
// reached the backend factory — an attempt that timed out on admission never
// does.
func setupAdmissionRetryRun(t *testing.T) (*Manager, string, string, *atomic.Int32) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	if err != nil {
		t.Fatalf("RepoFromPath: %v", err)
	}

	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	origCreate := createSessionForTask
	createSessionForTask = func(req CreateSessionRequest) (*session.InstanceData, error) {
		data, err := manager.CreateSession(context.Background(), req)
		if err != nil {
			return nil, err
		}
		return &data, nil
	}
	origBackoff, origWait := taskFireWorktreeSetupBackoff, opLockTimeout
	taskFireWorktreeSetupBackoff = 20 * time.Millisecond
	opLockTimeout = 200 * time.Millisecond
	t.Cleanup(func() {
		createSessionForTask = origCreate
		taskFireWorktreeSetupBackoff = origBackoff
		opLockTimeout = origWait
	})

	var built atomic.Int32
	restoreFactory := session.SetBackendFactoryForTest(func(opts session.InstanceOptions, absPath string) (session.Backend, error) {
		built.Add(1)
		backend := session.NewFakeBackend()
		backend.CompleteStart()
		return readyFakeBackend{backend}, nil
	})
	t.Cleanup(restoreFactory)
	return manager, repoPath, repo.ID, &built
}

// holdWorktreeAdmission takes the repository's worktree admission the way a
// concurrent worktree operation does, and returns an idempotent release that
// is also registered as a cleanup.
func holdWorktreeAdmission(t *testing.T, manager *Manager, repoID string) func() {
	t.Helper()
	lock := manager.worktreeAdmissionLockForRepo(repoID)
	lock.Lock()
	var once sync.Once
	release := func() { once.Do(lock.Unlock) }
	t.Cleanup(release)
	return release
}

// countRetryParks counts the fire's backoff parks and runs onPark (if any) on
// the retrying goroutine each time it parks.
func countRetryParks(t *testing.T, onPark func(park int32)) *atomic.Int32 {
	t.Helper()
	var parks atomic.Int32
	prev := testHookWorktreeSetupRetryParked
	testHookWorktreeSetupRetryParked = func() {
		n := parks.Add(1)
		if onPark != nil {
			onPark(n)
		}
	}
	t.Cleanup(func() { testHookWorktreeSetupRetryParked = prev })
	return &parks
}

// TestRunTask_WorktreeAdmissionTimeoutRetries is the reported fire: another
// worktree operation holds the repository past the create's admission wait,
// then finishes. The fire must retry and deliver exactly one session, recorded
// as started — not lose the occurrence, as it did on 2026-12-11 00:35.
func TestRunTask_WorktreeAdmissionTimeoutRetries(t *testing.T) {
	manager, repoPath, repoID, built := setupAdmissionRetryRun(t)
	releaseAdmission := holdWorktreeAdmission(t, manager, repoID)
	// The other operation finishes while the fire is parked after its first
	// timeout, so the second attempt finds admission free.
	parks := countRetryParks(t, func(int32) { releaseAdmission() })
	seedWorktreeRetryTask(t, "adretry1", repoPath)

	if err := RunTask("adretry1", task.ProjectExpectation{}); err != nil {
		t.Fatalf("RunTask: %v — a fire that timed out on the worktree lock must be retried, not lost", err)
	}
	if got := parks.Load(); got != 1 {
		t.Fatalf("retry parks = %d, want 1 (one timeout, one retry)", got)
	}
	if got := built.Load(); got != 1 {
		t.Fatalf("backends built = %d, want 1 — the timed-out attempt must not have reached provisioning", got)
	}
	got, err := task.GetTask("adretry1")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.LastRunStatus != task.RunStartedStatus {
		t.Fatalf("LastRunStatus = %q, want started", got.LastRunStatus)
	}
	if got.LastFailedRunAt != nil || got.LastFailedRunStatus != "" {
		t.Fatalf("a retried fire that succeeded is not a failed run: last_failed_run = %v %q", got.LastFailedRunAt, got.LastFailedRunStatus)
	}
	if rows := persistedSessionRows(t, repoID); len(rows) != 1 {
		t.Fatalf("persisted sessions = %d, want exactly 1", len(rows))
	}
}

// TestRunTask_WorktreeAdmissionTimeoutBoundedAndStaysVisible covers a lock that
// never frees within the bound: the fire stops after the bounded attempts,
// records the same errored status a single-shot timeout writes, and leaves no
// session behind. The miss must then survive the NEXT run — the second half of
// #8342: the next tick's "started" used to overwrite the only trace of it.
func TestRunTask_WorktreeAdmissionTimeoutBoundedAndStaysVisible(t *testing.T) {
	manager, repoPath, repoID, built := setupAdmissionRetryRun(t)
	releaseAdmission := holdWorktreeAdmission(t, manager, repoID)
	parks := countRetryParks(t, nil)
	seedWorktreeRetryTask(t, "adretry2", repoPath)

	err := RunTask("adretry2", task.ProjectExpectation{})
	if err == nil {
		t.Fatal("RunTask: want the worktree-lock timeout")
	}
	if got, want := parks.Load(), int32(taskFireWorktreeSetupAttempts-1); got != want {
		t.Fatalf("retry parks = %d, want %d — the attempts are bounded at %d", got, want, taskFireWorktreeSetupAttempts)
	}
	if got := built.Load(); got != 0 {
		t.Fatalf("backends built = %d, want 0 — no attempt got past the lock", got)
	}
	for _, want := range []string{
		"failed to start task session",
		"cannot create session: timed out after",
		"waiting for another worktree operation in this repository; retry after that operation finishes",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("final error %q must carry %q, the single-shot timeout's own text", err.Error(), want)
		}
	}
	if rows := persistedSessionRows(t, repoID); len(rows) != 0 {
		t.Fatalf("persisted sessions = %d, want 0", len(rows))
	}
	missed, terr := task.GetTask("adretry2")
	if terr != nil {
		t.Fatalf("GetTask: %v", terr)
	}
	if !strings.HasPrefix(missed.LastRunStatus, "errored:") || !strings.Contains(missed.LastRunStatus, "waiting for another worktree operation") {
		t.Fatalf("LastRunStatus = %q, want the errored timeout", missed.LastRunStatus)
	}
	if missed.LastFailedRunAt == nil || missed.LastFailedRunStatus != missed.LastRunStatus {
		t.Fatalf("last_failed_run = %v %q, want the failed run itself (%q)", missed.LastFailedRunAt, missed.LastFailedRunStatus, missed.LastRunStatus)
	}

	// The next tick: the lock is free and the run starts.
	releaseAdmission()
	if err := RunTask("adretry2", task.ProjectExpectation{}); err != nil {
		t.Fatalf("next RunTask: %v", err)
	}
	next, terr := task.GetTask("adretry2")
	if terr != nil {
		t.Fatalf("GetTask: %v", terr)
	}
	if next.LastRunStatus != task.RunStartedStatus {
		t.Fatalf("next LastRunStatus = %q, want started", next.LastRunStatus)
	}
	if next.LastFailedRunStatus != missed.LastRunStatus || next.LastFailedRunAt == nil || !next.LastFailedRunAt.Equal(*missed.LastFailedRunAt) {
		t.Fatalf("after the next run, last_failed_run = %v %q; want the missed fire (%v %q) still visible",
			next.LastFailedRunAt, next.LastFailedRunStatus, missed.LastFailedRunAt, missed.LastRunStatus)
	}
}

// TestCreateSession_NonTaskOriginAdmissionTimeoutNotRetried: the retry is a
// task-fire privilege. An ordinary client create that times out on the lock
// returns the timeout after one wait, as it always has — the caller is there
// to read it and retry.
func TestCreateSession_NonTaskOriginAdmissionTimeoutNotRetried(t *testing.T) {
	manager, repoPath, repoID, built := setupAdmissionRetryRun(t)
	holdWorktreeAdmission(t, manager, repoID)
	parks := countRetryParks(t, nil)

	_, err := manager.CreateSession(context.Background(), CreateSessionRequest{
		TitleBase: "plain-create",
		RepoPath:  repoPath,
		Program:   "claude",
	})
	if err == nil || !strings.Contains(err.Error(), "waiting for another worktree operation") {
		t.Fatalf("CreateSession error = %v, want the worktree-lock timeout", err)
	}
	if got := parks.Load(); got != 0 {
		t.Fatalf("retry parks = %d, want 0 — an ordinary create is single-shot", got)
	}
	if got := built.Load(); got != 0 {
		t.Fatalf("backends built = %d, want 0", got)
	}
}
