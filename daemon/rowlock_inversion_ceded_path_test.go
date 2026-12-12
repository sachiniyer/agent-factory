package daemon

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// TestPersistPollChange_CededPathReleasesRowLockBeforeRecordSettlement is the
// regression for the lock-order inversion introduced by #6211 (PR #6211), which
// wrapped persistPollChangeWithIdleEvidence's fence re-check/persist region with
// the per-repo row-write leaf lock without moving the ceded-path
// recordSettlementWrite call (which takes the global manager lock m.mu) out of
// the now row-locked region.
//
// rowWriteLockForRepo documents its lock as the innermost leaf — "never held
// while acquiring another daemon lock" — so holding it across m.mu (a lock to its
// LEFT in the documented order) inverts the contract: it stalls every other
// writer for that repo behind a poll that is not even writing, and risks an ABBA
// deadlock against any future m.mu holder that takes the row lock without the
// same per-repo start-lock coincidence that today's single m.mu -> row site
// (outage_publish.go) happens to rely on.
//
// Deterministic via the testHookPollBeforePersistLock seam (the handoff is
// raised inside the poll goroutine after the lock-free OpNone gate passes but
// before repoStartLock is taken, exactly as
// TestPersistPollChange_SettlementCheckpointCededToInFlightOpIsRetried) plus the
// testHookRecordSettlementWrite seam, which pins the poll goroutine at the top
// of recordSettlementWrite — right before it would take m.mu — for the probe.
func TestPersistPollChange_CededPathReleasesRowLockBeforeRecordSettlement(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, "ceded-rowlock", session.NewFakeBackend(), true, session.Running)

	// Arm the one-shot settlement checkpoint so the ceded branch records an
	// obligation (the only call to recordSettlementWrite from this poll).
	if !inst.SetLostRestoreFailure(3, errors.New("agent exited at startup")) {
		t.Fatal("SetLostRestoreFailure rejected: precondition failed")
	}
	manager.persistInstance(repoID, inst)
	if rec := recordFor(t, repoID, "ceded-rowlock"); rec == nil || rec.LostRestoreFailure == nil {
		t.Fatalf("seed record = %+v, want LostRestoreFailure set", rec)
	}

	// Resolve the locks the probe inspects BEFORE installing the hook, so the
	// poll goroutine is never waiting on a lookup that takes m.mu while the
	// probe is mid-sample. Both return the same *sync.Mutex the poll uses.
	rowLock := manager.rowWriteLockForRepo(repoID)
	startLock := manager.startLockForRepo(repoID)

	// Raise OpReplacing in the poll's pre-lock window so the under-lock
	// re-check cedes to the in-flight op (the branch that calls
	// recordSettlementWrite). Mirrors the existing ceded-path regression test.
	prevPoll := testHookPollBeforePersistLock
	t.Cleanup(func() { testHookPollBeforePersistLock = prevPoll })
	once := false
	testHookPollBeforePersistLock = func() {
		if once {
			return
		}
		once = true
		if err := inst.Transition(session.BeginHandoff()); err != nil {
			t.Errorf("BeginHandoff: %v", err)
		}
	}

	// Pin the poll goroutine at the top of recordSettlementWrite, before it
	// takes m.mu. The poll sits here holding whatever locks it entered
	// recordSettlementWrite with (buggy: start + row; fixed: start only), so the
	// probe samples the exact state the leaf contract governs.
	arrived := make(chan struct{})
	proceed := make(chan struct{})
	var signaled sync.Once
	prevRecord := testHookRecordSettlementWrite
	t.Cleanup(func() { testHookRecordSettlementWrite = prevRecord })
	testHookRecordSettlementWrite = func() {
		// One-shot: only the first (ceded-path) call is pinned. proceed is
		// closed by the prober, so any later call reads it immediately.
		signaled.Do(func() { close(arrived) })
		<-proceed
	}

	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		manager.refreshInstanceStatus(repoID, inst)
	}()

	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for recordSettlementWrite: the ceded branch was not exercised")
	}

	// Sanity: the start lock must be held — recordSettlementWrite's contract is
	// that every production caller invokes it before releasing the repo start
	// lock. This also confirms the probe pinned the ceded-path call (under the
	// start lock), not the early pre-lock cede (which records with no locks).
	if !lockBusy(startLock) {
		t.Error("repo start lock must be held while recordSettlementWrite runs (its ordering convention)")
	}

	// The actual fix: the row-write leaf lock MUST be free. rowWriteLockForRepo
	// documents it as "never held while acquiring another daemon lock", and
	// recordSettlementWrite is about to take m.mu — a lock to the row lock's
	// LEFT. Holding row across that wait is the inversion.
	if lockBusy(rowLock) {
		t.Errorf("row-write lock is held while recordSettlementWrite is about to take m.mu: " +
			"the ceded path must release the row-write leaf before acquiring another daemon lock " +
			"(rowWriteLockForRepo contract), matching the success path and writeSettlement")
	}

	// Release the pinned goroutine and assert it completes.
	close(proceed)
	select {
	case <-pollDone:
	case <-time.After(10 * time.Second):
		t.Fatal("poll goroutine did not complete after releasing the recordSettlementWrite probe")
	}

	// Precondition: the ceded branch actually ran and recorded the obligation
	// (the write was skipped, not made).
	manager.mu.Lock()
	_, owed := manager.settleOwed[stableSessionKey(repoID, inst)]
	manager.mu.Unlock()
	if !owed {
		t.Fatal("settleOwed must contain the session after the ceded path: the ceded branch was not taken")
	}
	if rec := recordFor(t, repoID, "ceded-rowlock"); rec == nil || rec.LostRestoreFailure == nil {
		t.Fatalf("on-disk record = %+v, want LostRestoreFailure still set: the ceded path must skip the write", rec)
	}
}

// TestPersistPollChange_CededPathRowLockFreeProbe_Control is the control for the
// inversion regression above: the lockBusy probe must report the row-write lock
// free when nothing is inside the row region, ruling out a TryLock false positive.
// It drives the same poll WITHOUT raising the ceded-path handoff, so the poll
// takes and releases the row lock in its success path and is fully idle by the
// time the probe runs.
func TestPersistPollChange_CededPathRowLockFreeProbe_Control(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, "rowlock-control", session.NewFakeBackend(), true, session.Running)

	// Park the session at the limit so the poll has a durable change to persist
	// (exercising the row-lock acquire/release on the success path), then drive a
	// full status refresh to completion with no hook pinning anything.
	before := inst.GetLiveness()
	beforeReset, _ := inst.LimitResetAt()
	inst.SetLimitReached(time.Date(2026, 7, 20, 18, 0, 0, 0, time.UTC))
	manager.persistPollChange(repoID, inst, before, beforeReset, "", false)

	// The poll has returned; the row-write lock must be free.
	rowLock := manager.rowWriteLockForRepo(repoID)
	startLock := manager.startLockForRepo(repoID)
	if lockBusy(rowLock) {
		t.Error("row-write lock reported busy after the poll returned with nothing inside the row region")
	}
	if lockBusy(startLock) {
		t.Error("start lock reported busy after the poll returned with nothing inside the row region")
	}
}
