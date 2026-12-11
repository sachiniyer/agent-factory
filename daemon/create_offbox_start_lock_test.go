package daemon

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// An off-box create must not hold the repository start lock across its remote
// work (#8342). On 2026-12-11 a sandbox create held it for four minutes across
// its provision-time clone; a local create in the same repository took its
// worktree admission and queued on the start lock behind it; and an hourly task
// fire then timed out waiting for that admission and was lost. These tests park
// an off-box create inside its remote work and ask, from another goroutine,
// whether the start lock is free and whether a local create still completes.
// Each is written to fail rather than hang: every wait has a deadline.

const offBoxLockWait = 30 * time.Second

// offBoxCreateFixture is a manager over a fixture repo whose provisioning is
// stubbed: placement planning answers "not off-box to record", and the backend
// factory is the caller's.
func offBoxCreateFixture(t *testing.T, factory func(opts session.InstanceOptions, kind session.BackendKind) (session.ProvisionResult, error)) (*Manager, string, string) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	if err != nil {
		t.Fatalf("RepoFromPath: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	restorePlan := session.SetPlannedRuntimeMachineForTest(func(session.InstanceOptions, string) (session.RuntimeMachine, bool, error) {
		return session.RuntimeMachine{}, false, nil
	})
	restoreFactory := session.SetProvisionResultFactoryForTest(func(opts session.InstanceOptions, _ string, kind session.BackendKind) (session.ProvisionResult, error) {
		return factory(opts, kind)
	})
	t.Cleanup(func() {
		restoreFactory()
		restorePlan()
	})
	return manager, repoPath, repo.ID
}

func readyFakeProvision() session.ProvisionResult {
	backend := session.NewFakeBackend()
	backend.CompleteStart()
	return session.ProvisionResult{Backend: readyFakeBackend{backend}}
}

// requireStartLockFree fails unless the repository start lock can be taken
// right now. TryLock, not Lock: the claim is about this instant, and a held
// lock must be a red test, not a wedged one.
func requireStartLockFree(t *testing.T, manager *Manager, repoID, while string, cleanup func()) {
	t.Helper()
	lock := manager.startLockForRepo(repoID)
	if !lock.TryLock() {
		cleanup()
		t.Fatalf("the repository start lock was held while %s: every local create and every persist in the repository waits behind that remote work (#8342)", while)
	}
	lock.Unlock()
}

// TestCreateSession_OffBoxProvisionDoesNotHoldTheRepoStartLock parks a hook
// create inside its provision — where a sandbox's provision-time clone runs —
// and requires the start lock to be free and a local create in the same
// repository to complete meanwhile.
func TestCreateSession_OffBoxProvisionDoesNotHoldTheRepoStartLock(t *testing.T) {
	inProvision := make(chan struct{})
	releaseProvision := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseProvision) }) }
	t.Cleanup(release)

	manager, repoPath, repoID := offBoxCreateFixture(t, func(opts session.InstanceOptions, kind session.BackendKind) (session.ProvisionResult, error) {
		if kind == session.BackendHook {
			close(inProvision)
			<-releaseProvision
		}
		return readyFakeProvision(), nil
	})

	remoteDone := make(chan error, 1)
	go func() {
		_, err := manager.CreateSession(context.Background(), CreateSessionRequest{
			Title: "sandbox-lane", RepoPath: repoPath, Program: "claude", ForceRemote: true,
		})
		remoteDone <- err
	}()
	select {
	case <-inProvision:
	case err := <-remoteDone:
		t.Fatalf("the off-box create returned before it provisioned: %v", err)
	case <-time.After(offBoxLockWait):
		t.Fatal("the off-box create never reached its provision")
	}

	requireStartLockFree(t, manager, repoID, "an off-box create was provisioning", release)

	// The incident's chain, end to end: a local create in the same repository
	// takes its admission and the start lock, and finishes, while the remote
	// provision is still parked.
	localDone := make(chan error, 1)
	go func() {
		_, err := manager.CreateSession(context.Background(), CreateSessionRequest{
			Title: "local-lane", RepoPath: repoPath, Program: "claude",
		})
		localDone <- err
	}()
	select {
	case err := <-localDone:
		if err != nil {
			release()
			t.Fatalf("the local create failed while an off-box create was provisioning: %v", err)
		}
	case <-time.After(offBoxLockWait):
		release()
		t.Fatal("a local create waited on an off-box create's provision: the start lock was held across remote work (#8342)")
	}

	release()
	select {
	case err := <-remoteDone:
		if err != nil {
			t.Fatalf("the off-box create failed once its provision returned: %v", err)
		}
	case <-time.After(offBoxLockWait):
		t.Fatal("the off-box create never finished after its provision returned")
	}
	for _, title := range []string{"sandbox-lane", "local-lane"} {
		if recordFor(t, repoID, title) == nil {
			t.Fatalf("session %q has no durable record: the off-box create's bookkeeping must still commit", title)
		}
	}
	requireStartLockFree(t, manager, repoID, "nothing was running", func() {})
}

// TestCreateSession_OffBoxAgentStartDoesNotHoldTheRepoStartLock parks an
// off-box create inside its agent start, after provisioning, and requires the
// start lock to be free there too; then fails that start, and requires the
// failed create to give the lock back.
func TestCreateSession_OffBoxAgentStartDoesNotHoldTheRepoStartLock(t *testing.T) {
	backend := session.NewFakeBackend() // Start blocks until FailStart
	var failOnce sync.Once
	failStart := func() { failOnce.Do(func() { backend.FailStart(errors.New("remote agent bring-up refused")) }) }
	t.Cleanup(failStart)

	manager, repoPath, repoID := offBoxCreateFixture(t, func(opts session.InstanceOptions, kind session.BackendKind) (session.ProvisionResult, error) {
		if kind == session.BackendHook {
			return session.ProvisionResult{Backend: remoteTypeBackend{backend}}, nil
		}
		return readyFakeProvision(), nil
	})

	remoteDone := make(chan error, 1)
	go func() {
		_, err := manager.CreateSession(context.Background(), CreateSessionRequest{
			Title: "sandbox-start", RepoPath: repoPath, Program: "claude", ForceRemote: true,
		})
		remoteDone <- err
	}()
	select {
	case <-backend.StartCalled():
	case err := <-remoteDone:
		t.Fatalf("the off-box create returned before its agent start: %v", err)
	case <-time.After(offBoxLockWait):
		t.Fatal("the off-box create never reached its agent start")
	}

	requireStartLockFree(t, manager, repoID, "an off-box create was starting its remote agent", failStart)

	failStart()
	select {
	case err := <-remoteDone:
		if err == nil {
			t.Fatal("the off-box create succeeded though its agent start failed")
		}
	case <-time.After(offBoxLockWait):
		t.Fatal("the failed off-box create never returned")
	}
	requireStartLockFree(t, manager, repoID, "a failed off-box create had returned", func() {})
}

// TestSandboxSafeTask_ProjectsTheLastFailedRunToItsHead: the last failed run
// (#8342) reaches a sandbox the way last_run_status does — its time intact and
// its status cut to the closed head, because the tail is daemon text that can
// carry a host path.
func TestSandboxSafeTask_ProjectsTheLastFailedRunToItsHead(t *testing.T) {
	at := time.Now()
	got := sandboxSafeTask(task.Task{
		ID: "t", LastFailedRunAt: &at,
		LastFailedRunStatus: "errored: project path /home/someone/secret is not a valid git repository",
	})
	if got.LastFailedRunStatus != "errored" {
		t.Errorf("sandboxSafeTask LastFailedRunStatus = %q, want the head %q", got.LastFailedRunStatus, "errored")
	}
	if got.LastFailedRunAt == nil || !got.LastFailedRunAt.Equal(at) {
		t.Errorf("sandboxSafeTask LastFailedRunAt = %v, want %v", got.LastFailedRunAt, at)
	}
}
