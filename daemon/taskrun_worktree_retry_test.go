package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/task"
)

// The task-fire worktree-setup retry (#7969) is exercised end to end through
// RunTask: a real Manager answers createSessionForTask in-process (the RPC
// adapter flattens InstanceData to a pointer the same way), the backend
// factory hands each create attempt its backend, and
// SetWorktreeSetupFuncForTest injects the transient `git worktree add`
// failure the retry classifies.
//
// A FAILING attempt gets a REAL LocalBackend: its Provision binds the real
// tmux handle and builds a real GitWorktree, the injected setup error lands
// exactly where `git worktree add`'s failure does, and CleanupFailedCreate
// runs the production teardown — prepareKillTeardown + teardownTabs +
// gw.Cleanup against the fixture repo — which is the code the debris proof
// must exercise. Nothing below the setup boundary is spawned: the injected
// failure lands before tmuxSession.Start, so no tmux session is created.
// A SUCCEEDING attempt gets a pre-completed FakeBackend, which needs no tmux.

var errInjectedWorktreeSetup = errors.New("injected transient worktree setup failure")

// setupWorktreeRetryRun wires RunTask to a real manager over the in-process
// create seam, and shrinks the retry backoff so the bound stays observable
// without slowing the suite.
func setupWorktreeRetryRun(t *testing.T) string {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)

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
	origBackoff := taskFireWorktreeSetupBackoff
	taskFireWorktreeSetupBackoff = 20 * time.Millisecond
	t.Cleanup(func() {
		createSessionForTask = origCreate
		taskFireWorktreeSetupBackoff = origBackoff
	})
	return repoPath
}

// backendForAttempts installs the backend factory and worktree-setup seam the
// retry tests share. Attempts are counted through factory calls; each
// createSession call constructs its backend exactly once. failSetup controls
// the injected worktree-setup answer: return errInjectedWorktreeSetup when
// failSetup(attempt) is true, else delegate to the real gw.Setup (only
// reached by real LocalBackend attempts). succeed marks which attempts get a
// pre-completed FakeBackend instead of the real local one.
func backendForAttempts(t *testing.T, attempts *atomic.Int32, failSetup func(attempt int32) bool, succeed func(attempt int32) bool) {
	t.Helper()
	restoreSetup := session.SetWorktreeSetupFuncForTest(func(gw *sessiongit.GitWorktree) error {
		if failSetup(attempts.Load()) {
			return errInjectedWorktreeSetup
		}
		return gw.Setup()
	})
	restoreFactory := session.SetBackendFactoryForTest(func(opts session.InstanceOptions, absPath string) (session.Backend, error) {
		attempt := attempts.Add(1)
		if succeed(attempt) {
			backend := session.NewFakeBackend()
			backend.CompleteStart()
			return readyFakeBackend{backend}, nil
		}
		return &session.LocalBackend{}, nil
	})
	t.Cleanup(func() {
		restoreSetup()
		restoreFactory()
	})
}

func seedWorktreeRetryTask(t *testing.T, id, repoPath string) {
	t.Helper()
	if err := task.AddTask(task.Task{
		ID:          id,
		Name:        "sweep",
		Prompt:      "run the sweep",
		CronExpr:    "0 3 * * *",
		ProjectPath: repoPath,
		Program:     "claude",
		Enabled:     true,
		CreatedAt:   time.Now(),
	}); err != nil {
		t.Fatalf("seed task %s: %v", id, err)
	}
}

// persistedSessionRows counts the repo's durable session rows. The repo id is
// a sha256 of the fixture repo's unique t.TempDir root (RepoIDFromRoot), so
// the count can only ever be this test's own sessions. LoadRepoInstances
// returns the raw envelope — it must be decoded before counting: len() on the
// RawMessage measures bytes, not records (an empty store is the two bytes of
// "[]").
func persistedSessionRows(t *testing.T, repoID string) []map[string]json.RawMessage {
	t.Helper()
	raw, err := config.LoadRepoInstances(repoID)
	if err != nil {
		t.Fatalf("LoadRepoInstances: %v", err)
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("decode instances file: %v", err)
	}
	return rows
}

// TestRunTask_WorktreeSetupTransientFailureRetries covers the reported fire:
// `git worktree add` fails transiently once, then succeeds. The bounded retry
// must deliver exactly one session and record the run started — the bug this
// fixes, where the single failure lost the fire outright.
func TestRunTask_WorktreeSetupTransientFailureRetries(t *testing.T) {
	repoPath := setupWorktreeRetryRun(t)
	var attempts atomic.Int32
	backendForAttempts(t, &attempts,
		func(attempt int32) bool { return attempt == 1 }, // fail setup once
		func(attempt int32) bool { return attempt > 1 },  // then a working backend
	)
	seedWorktreeRetryTask(t, "wretry01", repoPath)

	if err := RunTask("wretry01", task.ProjectExpectation{}); err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("create attempts = %d, want 2 (the transient failure plus its retry)", got)
	}
	got, err := task.GetTask("wretry01")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.LastRunStatus != "started" {
		t.Fatalf("LastRunStatus = %q, want started", got.LastRunStatus)
	}
	repo, err := config.RepoFromPath(repoPath)
	if err != nil {
		t.Fatalf("RepoFromPath: %v", err)
	}
	if rows := persistedSessionRows(t, repo.ID); len(rows) != 1 {
		t.Fatalf("persisted sessions = %d, want exactly 1 — no session per failed attempt", len(rows))
	}
}

// TestRunTask_WorktreeSetupPersistentFailureBounded covers the failure that
// never clears: every attempt dies inside worktree setup, the bound is hit,
// and the final error is recorded exactly as today's single-shot failure is —
// with no session record anywhere.
func TestRunTask_WorktreeSetupPersistentFailureBounded(t *testing.T) {
	repoPath := setupWorktreeRetryRun(t)
	var attempts atomic.Int32
	backendForAttempts(t, &attempts,
		func(attempt int32) bool { return true },  // setup fails every time
		func(attempt int32) bool { return false }, // never a working backend
	)
	seedWorktreeRetryTask(t, "wretry02", repoPath)

	err := RunTask("wretry02", task.ProjectExpectation{})
	if err == nil {
		t.Fatal("RunTask: want the worktree-setup failure")
	}
	if got := attempts.Load(); got != int32(taskFireWorktreeSetupAttempts) {
		t.Fatalf("create attempts = %d, want the bounded %d", got, taskFireWorktreeSetupAttempts)
	}
	// The final error must read exactly like the pre-retry single-shot
	// failure — the retriable mark is daemon-internal and never escapes.
	for _, want := range []string{
		"failed to start task session",
		"failed to start instance",
		"failed to setup git worktree",
		errInjectedWorktreeSetup.Error(),
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("final error %q must carry %q, identical to today's chain", err.Error(), want)
		}
	}
	got, terr := task.GetTask("wretry02")
	if terr != nil {
		t.Fatalf("GetTask: %v", terr)
	}
	if !strings.HasPrefix(got.LastRunStatus, "errored:") ||
		!strings.Contains(got.LastRunStatus, "failed to setup git worktree") {
		t.Fatalf("LastRunStatus = %q, want the same errored record a single-shot failure writes", got.LastRunStatus)
	}
	repo, rerr := config.RepoFromPath(repoPath)
	if rerr != nil {
		t.Fatalf("RepoFromPath: %v", rerr)
	}
	if rows := persistedSessionRows(t, repo.ID); len(rows) != 0 {
		t.Fatalf("persisted sessions = %d, want 0 — every attempt's cleanup proved no debris", len(rows))
	}
}

// TestRunTask_NonWorktreeStartFailureNotRetried is the classification guard:
// a start failure that is NOT the worktree-setup step — here, the pane
// bring-up failing after provisioning — is attempted exactly once, as today.
func TestRunTask_NonWorktreeStartFailureNotRetried(t *testing.T) {
	repoPath := setupWorktreeRetryRun(t)
	var attempts atomic.Int32
	// Every attempt gets a FakeBackend whose Start fails — a start failure the
	// worktree-setup mark never covers.
	restoreFactory := session.SetBackendFactoryForTest(func(opts session.InstanceOptions, absPath string) (session.Backend, error) {
		attempts.Add(1)
		backend := session.NewFakeBackend()
		backend.FailStart(errors.New("pane bring-up refused"))
		return readyFakeBackend{backend}, nil
	})
	t.Cleanup(restoreFactory)
	seedWorktreeRetryTask(t, "wretry03", repoPath)

	err := RunTask("wretry03", task.ProjectExpectation{})
	if err == nil {
		t.Fatal("RunTask: want the start failure")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("create attempts = %d, want exactly 1 — a non-worktree start failure is not retried", got)
	}
	if !strings.Contains(err.Error(), "pane bring-up refused") {
		t.Fatalf("final error = %v, want the start failure verbatim", err)
	}
}

// TestCreateSession_NonTaskOriginWorktreeFailureNotRetried guards the
// TaskOrigin gate from the other side: the very same worktree-setup failure
// on an ordinary client create is attempted exactly once.
func TestCreateSession_NonTaskOriginWorktreeFailureNotRetried(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	var attempts atomic.Int32
	restoreSetup := session.SetWorktreeSetupFuncForTest(func(gw *sessiongit.GitWorktree) error {
		return errInjectedWorktreeSetup
	})
	restoreFactory := session.SetBackendFactoryForTest(func(opts session.InstanceOptions, absPath string) (session.Backend, error) {
		attempts.Add(1)
		return &session.LocalBackend{}, nil
	})
	t.Cleanup(func() {
		restoreSetup()
		restoreFactory()
	})
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	_, err = manager.CreateSession(context.Background(), CreateSessionRequest{
		TitleBase: "plain-create",
		RepoPath:  repoPath,
		Program:   "claude",
	})
	if err == nil {
		t.Fatal("CreateSession: want the worktree-setup failure")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("create attempts = %d, want exactly 1 — the retry is a task-fire privilege", got)
	}
}

// TestRunTask_WorktreeSetupRetryAbortsOnDrain covers the shutdown property:
// a drain that begins while the fire is parked in its backoff stops the retry
// promptly — no second attempt, no fire after shutdown, and the run records
// the aborted verdict that keeps the fire's marker for replay.
func TestRunTask_WorktreeSetupRetryAbortsOnDrain(t *testing.T) {
	repoPath := setupWorktreeRetryRun(t)
	var draining atomic.Bool
	restoreDrain := setDaemonDraining(func() bool { return draining.Load() })
	t.Cleanup(func() { setDaemonDraining(restoreDrain) })

	var attempts atomic.Int32
	restoreSetup := session.SetWorktreeSetupFuncForTest(func(gw *sessiongit.GitWorktree) error {
		// The daemon begins draining as the first attempt fails; the backoff
		// must notice before a second attempt fires.
		draining.Store(true)
		return errInjectedWorktreeSetup
	})
	restoreFactory := session.SetBackendFactoryForTest(func(opts session.InstanceOptions, absPath string) (session.Backend, error) {
		attempts.Add(1)
		return &session.LocalBackend{}, nil
	})
	t.Cleanup(func() {
		restoreSetup()
		restoreFactory()
	})
	seedWorktreeRetryTask(t, "wretry04", repoPath)

	err := RunTask("wretry04", task.ProjectExpectation{})
	if err == nil {
		t.Fatal("RunTask: want the shutdown abort")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("create attempts = %d, want exactly 1 — no attempt may fire after the daemon starts to stop", got)
	}
	if !IsDaemonStoppingErr(err) {
		t.Fatalf("RunTask error = %v, want the shutdown abort the fire keeps for replay", err)
	}
	got, terr := task.GetTask("wretry04")
	if terr != nil {
		t.Fatalf("GetTask: %v", terr)
	}
	if !strings.HasPrefix(got.LastRunStatus, "aborted:") {
		t.Fatalf("LastRunStatus = %q, want the aborted verdict a kept marker records", got.LastRunStatus)
	}
}

// TestRunTask_WorktreeSetupRetryDoesNotDelayOtherTaskFires is the isolation
// property: each fire is its own scheduler goroutine, so one task's retrying
// fire cannot delay another task's. The proof is causal, not timed: the seam
// in parkForCreateRetry reports the moment the retrying fire enters its
// backoff, and the test holds that park open until a second task's whole
// RunTask has returned inside it. Nothing here compares an elapsed duration —
// a retrying fire that blocks other fires never lets the second run return,
// which lands on the hang guard instead of a timing verdict.
func TestRunTask_WorktreeSetupRetryDoesNotDelayOtherTaskFires(t *testing.T) {
	repoPath := setupWorktreeRetryRun(t)

	var attempts atomic.Int32
	restoreSetup := session.SetWorktreeSetupFuncForTest(func(gw *sessiongit.GitWorktree) error {
		return errInjectedWorktreeSetup
	})
	restoreFactory := session.SetBackendFactoryForTest(func(opts session.InstanceOptions, absPath string) (session.Backend, error) {
		attempts.Add(1)
		if opts.TaskID == "wretry05" {
			return &session.LocalBackend{}, nil // the retrying task keeps failing
		}
		backend := session.NewFakeBackend()
		backend.CompleteStart()
		return readyFakeBackend{backend}, nil // the other task succeeds instantly
	})
	t.Cleanup(func() {
		restoreSetup()
		restoreFactory()
	})

	// The parked signal IS the synchronization point the old sleep stood in
	// for: the hook runs inside parkForCreateRetry on the retrying fire's own
	// goroutine, so close(parked) proves that fire is in its backoff, and
	// blocking on release keeps it there. Every later park of the same fire
	// re-enters the hook and must pass through once released. Releasing is a
	// cleanup so no failure path can leave the fire's goroutine held.
	parked := make(chan struct{})
	release := make(chan struct{})
	var parkOnce sync.Once
	prevParkHook := testHookWorktreeSetupRetryParked
	testHookWorktreeSetupRetryParked = func() {
		parkOnce.Do(func() { close(parked) })
		<-release
	}
	t.Cleanup(func() { testHookWorktreeSetupRetryParked = prevParkHook })
	var releaseOnce sync.Once
	releasePark := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releasePark)

	seedWorktreeRetryTask(t, "wretry05", repoPath)
	seedWorktreeRetryTask(t, "wretry06", repoPath)

	slowDone := make(chan error, 1)
	go func() { slowDone <- RunTask("wretry05", task.ProjectExpectation{}) }()
	select {
	case <-parked:
	case <-time.After(30 * time.Second):
		t.Fatal("the retrying fire never reached its backoff park")
	}

	// RunTask runs in a goroutine so a fire that cannot proceed while another
	// is parked — the regression this test exists to catch — surfaces as the
	// hang guard expiring, not as a wedged test.
	otherDone := make(chan error, 1)
	go func() { otherDone <- RunTask("wretry06", task.ProjectExpectation{}) }()
	select {
	case err := <-otherDone:
		if err != nil {
			t.Fatalf("other task's RunTask: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the other task's fire did not complete while a retrying fire sat parked in its backoff — a retrying fire blocked it")
	}
	releasePark()

	select {
	case err := <-slowDone:
		if err == nil {
			t.Fatal("retrying task: want its bounded failure")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("retrying task never returned — the bound did not hold")
	}
	got, err := task.GetTask("wretry06")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.LastRunStatus != "started" {
		t.Fatalf("other task's LastRunStatus = %q, want started", got.LastRunStatus)
	}
	if got := attempts.Load(); got != int32(taskFireWorktreeSetupAttempts)+1 {
		t.Fatalf("create attempts = %d, want %d (the retrying task's bound plus the other task's one)", got, taskFireWorktreeSetupAttempts+1)
	}
}
