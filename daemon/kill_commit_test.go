package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/stretchr/testify/require"
)

// unsafeTeardownBackend starts fine but its teardown can never complete SAFELY: it
// reports the shape a wedged tmux produces, where the pane's liveness was never
// established and the workspace may still be live. That — not a generic failure —
// is what "unsafe" means to deleteSessionRecord (see session.TeardownStateUnknown),
// so a double that returns a plain error would no longer model this case at all.
type unsafeTeardownBackend struct{ readyFakeBackend }

func (b unsafeTeardownBackend) Kill(*session.Instance, bool) error {
	return fmt.Errorf("kill: tab %q: %w", "agent", session.ErrPaneMayBeLive)
}

// installFailKillTombstoned builds a session whose teardown always fails, then
// drives one KillSession over it — which durably tombstones the record and, since
// the teardown could not complete, leaves the record in place. That is exactly the
// state finishUserKill is meant to converge from.
func installFailKillTombstoned(t *testing.T, title string) (*Manager, string, *session.Instance) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	restore := session.SetBackendFactoryForTest(func(session.InstanceOptions, string) (session.Backend, error) {
		fake := session.NewFakeBackend()
		fake.CompleteStart()
		return unsafeTeardownBackend{readyFakeBackend{fake}}, nil
	})
	t.Cleanup(restore)

	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	if err != nil {
		t.Fatalf("RepoFromPath: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if _, err := manager.CreateSession(context.Background(), CreateSessionRequest{
		Title:    title,
		RepoPath: repoPath,
		Program:  "claude",
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := manager.KillSession(KillSessionRequest{Title: title, RepoID: repo.ID}); err == nil {
		t.Fatal("expected KillSession to surface the failing teardown")
	}
	manager.mu.Lock()
	inst := manager.instances[daemonInstanceKey(repo.ID, title)]
	manager.mu.Unlock()
	if inst == nil {
		t.Fatal("the instance must stay tracked after a teardown that could not complete")
	}
	return manager, repo.ID, inst
}

// The #1917 follow-up locks, daemon side. Shared principle with the session-side
// gate tests: a bound that TRIPS must stop the destructive step. These pin the
// two places a tripped bound must change control flow rather than be logged.

// TestKillSession_UnrecordableKill_AbortsBeforeTeardown: the tombstone is the
// kill's commit point, so a kill that cannot be RECORDED must not be PERFORMED.
//
// Bounding UpdateRepoInstances gave this write a new, realistic failure mode
// (another af process holding the instances flock), where before it could only
// fail on a disk fault. Tearing down anyway leaves no durable record that the
// user asked for the kill — so a daemon that then dies before the record delete
// reloads a non-tombstoned row whose tmux is gone, classifies it Lost, and
// RESTORES it: a session the user explicitly killed comes back, pointed at a
// worktree the teardown already deleted.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: persistKillTombstone returned nothing,
// KillSession logged the failure and tore the session down regardless (kills=1).
func TestKillSession_UnrecordableKill_AbortsBeforeTeardown(t *testing.T) {
	backend := &raceBackend{}
	manager, repoID, inst := installRaceBackend(t, backend, "unrecordable")

	// Force exactly the write that records the kill intent to fail, and nothing
	// else — the same isolation archivePersist gives the archive commit.
	prev := killTombstonePersist
	killTombstonePersist = func(string, session.InstanceData) error {
		return fmt.Errorf("instances lock is held by another process")
	}
	t.Cleanup(func() { killTombstonePersist = prev })

	_, err := manager.KillSession(KillSessionRequest{Title: "unrecordable", RepoID: repoID})
	if err == nil {
		t.Fatal("KillSession reported success though it could not record the kill intent")
	}
	if !strings.Contains(err.Error(), "retry") {
		t.Fatalf("the error must tell the user this is retryable: %v", err)
	}

	// NOTHING may have been destroyed: this is the last point at which the kill is
	// still free, and the whole value of aborting is that the retry is a true retry.
	if kills, _ := backend.counts(); kills != 0 {
		t.Fatalf("the session was torn down despite its kill never being recorded (kills=%d); "+
			"a crash before the record delete would then RESTORE a killed session (#1917)", kills)
	}

	// And no in-memory tombstone may linger: refreshInstanceStatus routes a
	// UserKilled instance to finishUserKill, which would complete on the next poll
	// exactly the kill this call just refused — defeating the abort.
	if inst.UserKilled() {
		t.Fatal("an aborted kill left an in-memory kill tombstone; the poll's finishUserKill " +
			"would tear the session down anyway, making the abort meaningless")
	}

	// The record must still be a live, killable session.
	rec := recordFor(t, repoID, "unrecordable")
	if rec == nil {
		t.Fatal("the record vanished after an aborted kill")
	}
	if rec.UserKilled {
		t.Fatal("an aborted kill left a durable tombstone on disk")
	}

	// The retry must work once the write can land again.
	killTombstonePersist = prev
	if _, err := manager.KillSession(KillSessionRequest{Title: "unrecordable", RepoID: repoID}); err != nil {
		t.Fatalf("retry after the write recovered must succeed, got: %v", err)
	}
}

// TestKillSession_TombstoneFailureRestoresDischargedRecovery: the destruction
// admission's DISCHARGE is an in-memory mutation that lands BEFORE the commit
// point — a cleanup_ready record whose only authorized directory is
// conclusively absent leaves the live worktree at admission, while the durable
// row still carries it until the tombstone persists the discharge. When the
// tombstone write fails the kill aborts — and the instance must reinstate the
// discharged record, or this process's instance sits record-free against a row
// that still guards the path by identity: a directory appearing there later
// would be adopted without the identity check the row would have imposed
// (Codex on #6333).
func TestKillSession_TombstoneFailureRestoresDischargedRecovery(t *testing.T) {
	manager, repoID, inst := installRaceBackend(t, &raceBackend{}, "discharge-abort")

	// A cleanup_ready record over an archived directory that is then deleted
	// outside af: the admission proves it conclusively absent and discharges it
	// from the live worktree before the tombstone.
	repoPath := inst.GetRepoPath()
	if repoPath == "" {
		repoPath = inst.Path
	}
	require.NotEmpty(t, repoPath)
	archive := filepath.Join(t.TempDir(), "archive")
	require.NoError(t, os.Mkdir(archive, 0o755))
	recovery := preparedCleanupRecovery(t, repoPath, archive, "discharge-abort")
	require.NoError(t, os.RemoveAll(archive))
	gw, err := git.NewGitWorktreeFromStorage(repoPath, archive, "discharge-abort", "af/discharge-abort", "", false, true)
	require.NoError(t, err)
	require.NoError(t, gw.RestoreRelocationRecovery(recovery))
	inst.SetGitWorktreeForTest(gw)

	prev := killTombstonePersist
	killTombstonePersist = func(string, session.InstanceData) error {
		return fmt.Errorf("instances lock is held by another process")
	}
	t.Cleanup(func() { killTombstonePersist = prev })

	_, err = manager.KillSession(KillSessionRequest{Title: "discharge-abort", RepoID: repoID})
	require.Error(t, err)
	require.Contains(t, err.Error(), "retry")

	// The aborted kill reinstates the discharged record: the durable row still
	// holds it, so the in-memory instance must too.
	got, held := inst.WorktreeRelocationRecovery()
	require.True(t, held, "an aborted kill must reinstate the recovery record its admission discharged")
	require.Equal(t, git.RelocationRecoveryCleanupReady, got.State)
	require.Equal(t, recovery.Device, got.Device)
	require.Equal(t, recovery.Inode, got.Inode)
	require.Equal(t, recovery.CleanupGeneration, got.CleanupGeneration,
		"the reinstated record must keep the identity fence the durable row still carries")
}

// TestFinishUserKill_UnsafeTeardown_KeepsTheRecordForRetry: the tombstone finisher
// is the retry path the bounded teardown depends on, so it must not do the very
// thing the bound exists to prevent.
//
// Instance.Kill already swallows every failure tmux or git ANSWERED with, so an
// error reaching here means the teardown could not complete SAFELY — a pane whose
// liveness is unknown, or a worktree whose removal was cut off mid-delete. In both
// cases the workspace is still on disk. Deleting the record anyway orphans it and
// takes away the user's only handle to retry through.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: finishUserKill logged the Kill error and
// deleted the record regardless.
func TestFinishUserKill_UnsafeTeardown_KeepsTheRecordForRetry(t *testing.T) {
	manager, repoID, inst := installFailKillTombstoned(t, "orphan-risk")

	manager.finishUserKill(repoID, inst)

	rec := recordFor(t, repoID, "orphan-risk")
	if rec == nil {
		t.Fatal("finishUserKill deleted the record even though the teardown could not complete " +
			"safely: the worktree is still registered on disk and the user has just lost the only " +
			"handle to retry the kill through (#1917)")
	}
	if !rec.UserKilled {
		t.Fatal("the retained record must keep its tombstone, or the next poll restores it")
	}
	manager.mu.Lock()
	_, tracked := manager.instances[daemonInstanceKey(repoID, "orphan-risk")]
	manager.mu.Unlock()
	if !tracked {
		t.Fatal("the instance was dropped from the manager, so no later poll can retry the kill")
	}
}

// TestRestoreLostSessions_ObservedAliveThenDied_StartsFreshEpisode: a runtime the
// daemon actually GOT AN ANSWER OUT OF, which only died later, is a genuinely new
// loss episode and must not inherit the previous one's failure history — it
// deserves a prompt restore, not a backoff.
//
// The test drives the confirmation by observation, never by a clock. That is the
// #1917 round-6 correction: the old version advanced confirmBy into the past, which
// asserted that ELAPSED TIME confirms a runtime — and time passing without anyone
// looking proves nothing.
func TestRestoreLostSessions_ObservedAliveThenDied_StartsFreshEpisode(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &recoverFakeBackend{FakeBackend: session.NewFakeBackend()}
	inst := registerStarted(t, manager, repoID, repoPath, "long-lived", backend, true, session.Lost)
	zeroRestoreBackoff(t)

	key := stableSessionKey(repoID, inst)
	manager.RestoreLostSessions() // recovers; arms the confirmation
	if got := backend.recoverCalls(); got != 1 {
		t.Fatalf("recover calls = %d, want 1", got)
	}

	// Polls ANSWER, sustained: the runtime is confirmed alive. It dies much later.
	confirmAlive(manager, repoID, inst)
	inst.SetStatusForTest(session.Lost)

	manager.RestoreLostSessions()

	manager.mu.Lock()
	st := manager.lostRestoreStates[key]
	failures := -1
	if st != nil {
		failures = st.consecutiveFailures
	}
	manager.mu.Unlock()

	if failures > 0 {
		t.Fatalf("a runtime that was OBSERVED alive was charged %d failure(s) from the PREVIOUS "+
			"episode; it was confirmed, so this loss must start fresh and be restored promptly "+
			"rather than backed off (#1910)", failures)
	}
	if got := backend.recoverCalls(); got != 2 {
		t.Fatalf("recover calls = %d, want 2: a fresh loss episode must attempt a restore, not back off", got)
	}
}

// TestRefreshInstanceStatus_TombstonedAfterTeardown_StillFinishesTheKill is
// review finding (5): the promise of an automatic retry has to be one the code
// keeps.
//
// When the record delete loses a bounded race for the instances lock, the kill
// returns an error saying it "will be retried automatically" — but Instance.Kill
// has already set started=false, and refreshInstanceStatus returned at its
// !Started() check BEFORE it looked for the tombstone. So finishUserKill never
// ran, the tombstone sat unprocessed for the daemon's whole life, and the session
// stayed on screen: the #1917 symptom, reached by a new route.
//
// This survived the first round because the DISK record still says started=true
// (the tombstone is written before teardown), so a daemon RESTART reloaded it and
// finished the kill — which is exactly the "only a restart can reap it" behavior
// this PR exists to remove.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: the record is never deleted (finishUserKill
// is unreachable for a torn-down instance).
func TestRefreshInstanceStatus_TombstonedAfterTeardown_StillFinishesTheKill(t *testing.T) {
	backend := &raceBackend{}
	manager, repoID, inst := installRaceBackend(t, backend, "stranded")

	// The exact post-teardown state a lock-timed-out kill leaves behind: the
	// teardown ran (started=false) and the kill intent is durable.
	if err := manager.persistKillTombstone(repoID, inst, nil); err != nil {
		t.Fatalf("persistKillTombstone: %v", err)
	}
	inst.SetStartedForTest(false)
	if rec := recordFor(t, repoID, "stranded"); rec == nil || !rec.UserKilled {
		t.Fatal("setup: the record must carry a durable tombstone")
	}

	// One poll, with the contention now gone.
	manager.refreshInstanceStatus(repoID, inst)

	if rec := recordFor(t, repoID, "stranded"); rec != nil {
		t.Fatal("the poll never finished the tombstoned kill, so the session stays on screen " +
			"undeletable until the daemon restarts — the very outcome this PR removes, and the " +
			"error told the user it would be retried automatically (#1917 review)")
	}
	manager.mu.Lock()
	_, tracked := manager.instances[daemonInstanceKey(repoID, "stranded")]
	manager.mu.Unlock()
	if tracked {
		t.Fatal("the finished kill left the instance tracked in the manager")
	}
}

// TestPersistKillTombstone_ConcurrentPollWrite_TombstoneSurvives is round-3
// finding (1): the commit point must not be silently roll-back-able.
//
// The tombstone write and the in-memory mark used to straddle a repoStartLock
// release. A status poll (which serializes instance.ToInstanceData() under that
// same lock) could land in the gap, read userKilled still false, and write the
// tombstone straight back out. A teardown timeout or crash afterwards then leaves
// a surviving NON-tombstoned record, which the next daemon reads as Lost and
// RESTORES — the killed session comes back. Same outcome as the round-2 finding,
// different route.
//
// killTombstonePersist is the exact gap: it runs INSIDE the lock, so a poll racing
// from here reproduces the real window rather than approximating it.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: the poll's write wins and the record ends up
// with UserKilled=false.
func TestPersistKillTombstone_ConcurrentPollWrite_TombstoneSurvives(t *testing.T) {
	backend := &raceBackend{}
	manager, repoID, inst := installRaceBackend(t, backend, "clobbered")

	// Race a poll persist at the precise moment the tombstone write completes —
	// i.e. while persistKillTombstone still holds (or has just held) the repo lock.
	prev := killTombstonePersist
	var once sync.Once
	killTombstonePersist = func(rid string, d session.InstanceData) error {
		err := prev(rid, d)
		once.Do(func() {
			done := make(chan struct{})
			go func() {
				defer close(done)
				// The poll's own persist: it takes repoStartLock and serializes the
				// instance under it, exactly as refreshInstanceStatus does.
				manager.persistInstance(rid, inst)
			}()
			// Give the racing writer time to block on (or take) the lock.
			time.Sleep(50 * time.Millisecond)
			t.Cleanup(func() { <-done })
		})
		return err
	}
	t.Cleanup(func() { killTombstonePersist = prev })

	if err := manager.persistKillTombstone(repoID, inst, nil); err != nil {
		t.Fatalf("persistKillTombstone: %v", err)
	}
	// Let the racing poll write land.
	time.Sleep(200 * time.Millisecond)

	rec := recordFor(t, repoID, "clobbered")
	if rec == nil {
		t.Fatal("the record vanished")
	}
	if !rec.UserKilled {
		t.Fatal("a concurrent poll write erased the kill tombstone: the kill is no longer durable, " +
			"so a teardown timeout or crash leaves a non-tombstoned record that the next daemon " +
			"treats as Lost and RESTORES — resurrecting a session the user explicitly killed (#1917). " +
			"A commit point another writer can roll back is not a commit point.")
	}
}

// TestPersistKillTombstone_SerializesWithTheRowWriteLock is the #5571 W11
// finding on the tombstone side: the pause/resume checkpoints snapshot and
// persist under the repo ROW-WRITE lock WITHOUT the start lock, so a
// tombstone written only under the start lock could be overtaken by a pause
// callback that snapshotted userKilled=false — erasing the commit on disk
// and leaving a paused, resumable row where a kill was committed.
//
// The fix must serialize the tombstone writer on that same row lock. The
// deterministic check is the blocking itself: hold the row lock and the
// tombstone write cannot complete until it is released.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: persistKillTombstone takes only the
// start lock, so it completes while the row lock is held.
func TestPersistKillTombstone_SerializesWithTheRowWriteLock(t *testing.T) {
	backend := &raceBackend{}
	manager, repoID, inst := installRaceBackend(t, backend, "rowlock")

	rowLock := manager.rowWriteLockForRepo(repoID)
	rowLock.Lock()

	done := make(chan error, 1)
	go func() { done <- manager.persistKillTombstone(repoID, inst, nil) }()

	select {
	case err := <-done:
		rowLock.Unlock()
		t.Fatalf("the tombstone write completed while a pause checkpoint held the row lock (err=%v): "+
			"its snapshot+write is not serialized against pause/resume persists, so a stale "+
			"userKilled=false row can land after the commit", err)
	case <-time.After(150 * time.Millisecond):
	}

	rowLock.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("persistKillTombstone: %v", err)
	}
	if rec := recordFor(t, repoID, "rowlock"); rec == nil || !rec.UserKilled {
		t.Fatal("the tombstone never committed")
	}
}

// TestKillSession_GhostWorktreeTimeout_RetainsTheRecord is round-3 finding (2):
// the third instance of the orphaning class.
//
// A ghost session's worktree removal hits the local-git deadline. The cleanup only
// LOGGED it, so ghostCleanup returned nil and KillSession deleted the tombstoned
// record — leaving a partially-removed workspace with no record and no retry path.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: ghostCleanup returns nil and the record is gone.
//
// It drives the real KillSession rather than ghostCleanup alone (#3078). The name
// has always promised the RECORD is retained, and the old body never looked at a
// record — it called ghostCleanup directly and asserted only the error's class, so
// the retention it is named for was checked nowhere. Whether a non-nil error from
// there actually stops the delete is a property of KillSession's branch and
// deleteSessionRecord's classifier, both of which this now exercises.
func TestKillSession_GhostWorktreeTimeout_RetainsTheRecord(t *testing.T) {
	manager, repoID := newGhostKillManager(t, "ghost-wt", "af_ghost-wt")

	// tmux CONFIRMS dead, so the gate opens and the worktree delete is reached —
	// which is the only way to test the worktree arm at all (see the tmux-wedged
	// test below, where ghostCleanup returns before ever getting here).
	tmuxKills := stubGhostTmux(t, tmux.PaneStateKnown, nil)
	worktrees := stubGhostWorktree(t, git.CleanupStateUnknown, context.DeadlineExceeded)

	_, err := manager.KillSession(KillSessionRequest{Title: "ghost-wt", RepoID: repoID})
	if err == nil {
		t.Fatal("the kill reported success though the worktree removal was cut off mid-delete: " +
			"KillSession then deletes the record, leaving a partially-removed workspace with NO " +
			"record and NO retry path — the exact orphaning the timeout work exists to prevent (#1917)")
	}
	if !errors.Is(err, session.ErrWorkspaceStateUnknown) {
		t.Fatalf("the error must identify an unknown workspace state so the record is kept, got: %v", err)
	}

	// THE EFFECT, through the seams production reaches for: it got as far as the
	// worktree, and it stopped there.
	if got := len(*tmuxKills); got != 1 {
		t.Fatalf("ghost tmux kills = %d, want 1 (the record's own name)", got)
	}
	if got := *worktrees; got != 1 {
		t.Fatalf("worktree cleanups = %d, want 1: tmux confirmed dead, so the delete must be attempted", got)
	}
	requireGhostRecordRetained(t, repoID, "ghost-wt",
		"its worktree may be half-deleted and this record is the only handle anything has on the leftovers")
}

func TestKillSession_GhostDeletionRetainsLegacyAccountLimitEvidence(t *testing.T) {
	manager, repoID := newGhostKillManager(t, "legacy-limit", "af_legacy-limit")
	resetAt := time.Now().Add(time.Hour).UTC().Round(0)
	record := recordFor(t, repoID, "legacy-limit")
	if record == nil {
		t.Fatal("setup: legacy ghost record is missing")
	}
	record.Program = tmux.ProgramClaude
	record.Account = "work"
	record.AccountAutoSelected = false
	record.Liveness = session.LiveLimitReached
	record.LimitResetAt = resetAt
	record.AccountLimitObservations = nil
	raw, err := json.Marshal([]session.InstanceData{*record})
	if err != nil {
		t.Fatal(err)
	}
	if err := config.SaveRepoInstances(repoID, raw); err != nil {
		t.Fatalf("persist legacy ghost row: %v", err)
	}

	stubGhostTmux(t, tmux.PaneStateKnown, nil)
	stubGhostWorktree(t, git.CleanupSettled, nil)
	if _, err := manager.KillSession(KillSessionRequest{Title: "legacy-limit", RepoID: repoID}); err != nil {
		t.Fatalf("KillSession: %v", err)
	}
	evidence, err := loadAccountLimitLedger()
	if err != nil {
		t.Fatalf("load retained account-limit evidence: %v", err)
	}
	observations := evidence.Observations
	if len(observations) != 1 || observations[0].Agent != tmux.ProgramClaude ||
		observations[0].Account != "work" || !observations[0].ResetAt.Equal(resetAt) {
		t.Fatalf("retained observations = %+v, want legacy claude/work limit through %v", observations, resetAt)
	}
}

// unsafeKillBackend fails to START and cannot clean up safely afterwards: its Kill
// reports the shape a wedged tmux / cut-off worktree removal produces, so the
// create's cleanup leaves the workspace on disk.
type unsafeKillBackend struct{ readyFakeBackend }

func (b unsafeKillBackend) Start(*session.Instance, bool) error {
	return fmt.Errorf("agent program exited immediately")
}

func (b unsafeKillBackend) Kill(*session.Instance, bool) error {
	return fmt.Errorf("%w: leaving the workspace untouched", session.ErrPaneMayBeLive)
}

// retryFailedCreateBackend models a known startup failure whose first cleanup
// cannot prove the workspace safe, followed by the successful retry
// finishUserKill performs on a later status poll.
type retryFailedCreateBackend struct {
	readyFakeBackend
	mu        sync.Mutex
	killCalls int
}

func (b *retryFailedCreateBackend) Start(*session.Instance, bool) error {
	return fmt.Errorf("agent program exited immediately")
}

func (b *retryFailedCreateBackend) Kill(instance *session.Instance, trustLiveGeneration bool) error {
	b.mu.Lock()
	b.killCalls++
	call := b.killCalls
	b.mu.Unlock()
	if call == 1 {
		return fmt.Errorf("%w: leaving the workspace untouched", session.ErrPaneMayBeLive)
	}
	return b.readyFakeBackend.Kill(instance, trustLiveGeneration)
}

// TestCreateSession_UnsafeCleanup_KeepsTheRecordAndTheTitle is round-3 finding (3).
//
// A failed create discards its instance and releases the title — correct, because
// the cleanup removed what the create built. When the cleanup could NOT complete,
// that same release puts the title back in circulation on top of live leftovers no
// record points at, so the next create under that name collides with or removes
// them.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: `_ = instance.Kill()` discarded the error, no
// record was kept, and the title was free.
func TestCreateSession_UnsafeCleanup_KeepsTheRecordAndTheTitle(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	restore := session.SetBackendFactoryForTest(func(session.InstanceOptions, string) (session.Backend, error) {
		fake := session.NewFakeBackend()
		fake.CompleteStart()
		return unsafeKillBackend{readyFakeBackend{fake}}, nil
	})
	t.Cleanup(restore)

	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	if err != nil {
		t.Fatalf("RepoFromPath: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	_, events := manager.events.subscribe()

	_, cerr := manager.CreateSession(context.Background(), CreateSessionRequest{
		Title: "leftover", RepoPath: repoPath, Program: "claude",
	})
	if cerr == nil {
		t.Fatal("CreateSession reported success though its start failed")
	}
	if !strings.Contains(cerr.Error(), "recorded") {
		t.Fatalf("the error must tell the user the session was preserved so they can act on it: %v", cerr)
	}
	pendingType, pending := nextCreateLifecycleEvent(t, events)
	if pendingType != agentproto.EventSessionUpdated || pending.InFlightOp != session.OpCreating {
		t.Fatalf("first create event = (%s, %+v), want pending session.updated", pendingType, pending)
	}
	settledType, settled := nextCreateLifecycleEvent(t, events)
	if settledType != agentproto.EventSessionUpdated {
		t.Fatalf("retained failed create event = %s, want session.updated; session.killed hides the cleanup tombstone from live clients", settledType)
	}
	if settled.ID != pending.ID || !settled.UserKilled || settled.InFlightOp != session.OpNone {
		t.Fatalf("retained failed create did not settle the pending identity: pending=%+v settled=%+v", pending, settled)
	}

	// The leftovers must be addressable: a record holds the title, so the next
	// create with this name collides loudly instead of landing on top of them.
	if rec := recordFor(t, repo.ID, "leftover"); rec == nil {
		t.Fatal("a create whose cleanup could not complete safely released its title and kept NO " +
			"record: its tmux/worktree are still on disk with nothing pointing at them, and the " +
			"next create under this title collides with or deletes them (#1917)")
	}
	manager.mu.Lock()
	_, tracked := manager.instances[daemonInstanceKey(repo.ID, "leftover")]
	manager.mu.Unlock()
	if !tracked {
		t.Fatal("the preserved session is not tracked, so the user cannot kill it through the product")
	}
}

func TestFailedCreateCleanupRetryPublishesRemoval(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	backend := &retryFailedCreateBackend{readyFakeBackend: readyFakeBackend{session.NewFakeBackend()}}
	restore := session.SetBackendFactoryForTest(func(session.InstanceOptions, string) (session.Backend, error) {
		return backend, nil
	})
	t.Cleanup(restore)

	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	if err != nil {
		t.Fatalf("RepoFromPath: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	_, events := manager.events.subscribe()

	_, createErr := manager.CreateSession(context.Background(), CreateSessionRequest{
		Title: "retry-cleanup", RepoPath: repoPath, Program: "claude",
	})
	if createErr == nil {
		t.Fatal("CreateSession reported success though startup failed")
	}
	pendingType, pending := nextCreateLifecycleEvent(t, events)
	settledType, settled := nextCreateLifecycleEvent(t, events)
	if pendingType != agentproto.EventSessionUpdated || settledType != agentproto.EventSessionUpdated ||
		settled.ID != pending.ID || !settled.UserKilled {
		t.Fatalf("failed create did not publish one stable retained tombstone: pending=(%s, %+v) settled=(%s, %+v)", pendingType, pending, settledType, settled)
	}

	manager.mu.Lock()
	inst := manager.instances[daemonInstanceKey(repo.ID, "retry-cleanup")]
	manager.mu.Unlock()
	if inst == nil {
		t.Fatal("failed create was not retained for its cleanup retry")
	}
	manager.refreshInstanceStatus(repo.ID, inst)

	removedType, removed := nextCreateLifecycleEvent(t, events)
	if removedType != agentproto.EventSessionKilled || removed.ID != pending.ID || removed.Title != pending.Title {
		t.Fatalf("cleanup retry removal event = (%s, %+v), want stable session.killed for %+v", removedType, removed, pending)
	}
	if rec := recordFor(t, repo.ID, "retry-cleanup"); rec != nil {
		t.Fatalf("successful cleanup retry left storage row: %+v", rec)
	}
	manager.mu.Lock()
	_, tracked := manager.instances[daemonInstanceKey(repo.ID, "retry-cleanup")]
	manager.mu.Unlock()
	if tracked {
		t.Fatal("successful cleanup retry left the failed create tracked")
	}
}

// TestDeleteSessionRecord_EndpointDeadButWorkspaceGone_ClearsTheTombstone is
// round-5 finding (2), and it is an inversion of this PR's own goal.
//
// Blocking the record delete on ANY teardown error turns safe-by-default into
// STUCK-by-default: the sandbox is reaped, the workspace no longer exists, and yet
// the tombstone can never clear — finishUserKill retries a dead endpoint on every
// poll, forever, and not even an explicit retry helps until a daemon restart
// reloads an inert backend.
//
// Only an error that says the teardown STATE IS UNKNOWN may block. "The endpoint
// didn't answer" is not "we don't know if it's destroyed".
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: deleteSessionRecord refuses and the record
// survives forever.
func TestDeleteSessionRecord_EndpointDeadButWorkspaceGone_ClearsTheTombstone(t *testing.T) {
	manager, repoID, inst := installRaceBackend(t, &raceBackend{}, "remote-ish")

	// The record must EXIST first, or "it is gone" below passes vacuously and this
	// test would keep reporting success against a fixture that stopped writing one.
	if rec := recordFor(t, repoID, "remote-ish"); rec == nil {
		t.Fatal("precondition: there must be a record on disk for the delete to clear")
	}

	endpointDead := fmt.Errorf("kill agent: dial tcp: connection refused")
	deleted, err := manager.deleteSessionRecord(repoID, "remote-ish", inst.ID, endpointDead, session.InstanceData{})

	if err != nil {
		t.Fatalf("a teardown error that is NOT about workspace state must not block the delete: the "+
			"sandbox is already reaped, so refusing here makes finishUserKill retry a dead endpoint "+
			"forever and the tombstone never clears — safe-by-default became stuck-by-default "+
			"(#1917 round 5): %v", err)
	}
	if !deleted {
		t.Fatal("the record was not deleted despite the workspace being gone")
	}
	// THE EFFECT, not the report (#3078). `deleted` is deleteSessionRecord's own
	// account of what it did; the tombstone clearing is a fact about STORAGE. A
	// delete that returned true while its write was lost leaves finishUserKill
	// retrying a dead endpoint on every poll forever — the exact stuck-by-default
	// this test is named for — and the boolean cannot see it.
	//
	// Its sibling below already reads the record to prove a refused delete RETAINED
	// it. The two halves of one guard have to be observed the same way, or the
	// direction that matters more here is the one taken on trust.
	if rec := recordFor(t, repoID, "remote-ish"); rec != nil {
		t.Fatalf("deleteSessionRecord reported success but the record is still on disk: %+v", rec)
	}
}

// TestDeleteSessionRecord_UnknownState_StillBlocks is the guard in the other
// direction: narrowing the taxonomy must not let a genuinely-unknown teardown
// through. This is the case where the workspace may still be on disk.
func TestDeleteSessionRecord_UnknownState_StillBlocks(t *testing.T) {
	manager, repoID, inst := installRaceBackend(t, &raceBackend{}, "unknown-state")

	unknown := fmt.Errorf("kill %q: tab %q: %w", "unknown-state", "agent", session.ErrPaneMayBeLive)
	deleted, err := manager.deleteSessionRecord(repoID, "unknown-state", inst.ID, unknown, session.InstanceData{})

	if err == nil {
		t.Fatal("an unknown-STATE teardown must still block the record delete: the workspace may " +
			"still be on disk and this record is its only handle")
	}
	if deleted {
		t.Fatal("the record was deleted despite the teardown state being unknown")
	}
	if rec := recordFor(t, repoID, "unknown-state"); rec == nil {
		t.Fatal("the record must survive a refused delete")
	}
}

func TestDeleteSessionRecord_DiscardsUnkeyedLimitEvidence(t *testing.T) {
	manager, repoID, inst := installRaceBackend(t, &raceBackend{}, "malformed-evidence")
	evidence := session.InstanceData{AccountLimitObservations: []session.AccountLimitObservationData{
		{Agent: "", Account: "work", ResetAt: time.Now().Add(time.Hour)},
		{Agent: "claude", Account: "", ResetAt: time.Now().Add(time.Hour)},
	}}

	deleted, err := manager.deleteSessionRecord(repoID, "malformed-evidence", inst.ID, nil, evidence)
	require.NoError(t, err,
		"evidence without a complete agent/account key cannot exclude an identity and must not retain a completed teardown forever")
	require.True(t, deleted)
	require.Nil(t, recordFor(t, repoID, "malformed-evidence"),
		"discarding unusable evidence must let the completed session deletion settle")
}

// TestKillSession_GhostUnsafeTeardown_DoesNotPromiseAnAutomaticRetry is round-5
// finding (3): a promise the code cannot keep is worse than no promise.
//
// finishUserKill is reached ONLY from refreshInstanceStatus, which iterates
// m.instances. A ghost is by definition a record that could NOT be reconstructed
// into an instance, so it never enters that map and no poll will ever visit it.
// The record and tombstone are still retained — that keeps the workspace
// addressable — but the next attempt has to come from the user, and the message
// must say so.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: the error claims it "will be retried
// automatically".
//
// #3078: this test used to build production's message ITSELF with fmt.Sprintf and
// then assert strings.Contains over its own literal, so it consulted no production
// code and could not fail. It could not even catch the defect it names: the OTHER
// arm of this same function (manager_sessions.go:189) genuinely does say "will be
// retried automatically", so swapping the two branches — the #1917 round-5 bug —
// left the hand-written copy unchanged and the test green. It now drives the real
// KillSession, so the assertion reads the string production built AND exercises
// which of the two branches was selected.
func TestKillSession_GhostUnsafeTeardown_DoesNotPromiseAnAutomaticRetry(t *testing.T) {
	manager, repoID := newGhostKillManager(t, "ghost", "af_ghost")

	// tmux never confirmed the pane dead: PaneStateUnknown is the shape that means
	// "something may still be writing into this workspace".
	tmuxKills := stubGhostTmux(t, tmux.PaneStateUnknown, fmt.Errorf("%w: wedged", tmux.ErrTmuxTimeout))
	worktrees := stubGhostWorktree(t, git.CleanupSettled, nil)

	_, err := manager.KillSession(KillSessionRequest{Title: "ghost", RepoID: repoID})
	if err == nil {
		t.Fatal("a ghost whose tmux never confirmed dead must report an unsafe teardown")
	}

	// EFFECT 1 — the destructive step was NOT taken. tmux gates the worktree delete
	// (#802/#1917): a pane that may still be live could be writing into the directory
	// git is about to remove recursively, so ghostCleanup returns before reaching it.
	// This is the assertion a message check cannot make, and it is the one that says
	// the user's files are still there.
	if got := len(*tmuxKills); got != 1 {
		t.Fatalf("ghost tmux kills = %d, want 1: the record's tmux name must be attempted", got)
	}
	if got := *worktrees; got != 0 {
		t.Fatalf("worktree cleanups = %d, want 0: tmux never confirmed the pane dead, so the workspace "+
			"must be left untouched — a recursive delete under a live pane is #802", got)
	}

	// EFFECT 2 — the record and its tombstone survive, which is what keeps the
	// workspace addressable and stops the next daemon calling it Lost and RESTORING
	// a session the user explicitly killed.
	requireGhostRecordRetained(t, repoID, "ghost",
		"its tmux may still be live, so this record is the only handle on the workspace")

	// AND the message, read from what production actually returned rather than from a
	// copy of it. Both halves matter: the promise must be absent, and the honest
	// alternative must be present.
	if strings.Contains(err.Error(), "will be retried automatically") {
		t.Fatalf("the ghost path promises an automatic retry that cannot happen: finishUserKill only "+
			"visits instances in m.instances, and a ghost never enters that map (#1917 round 5). This is "+
			"also what a swap of the two branches in KillSession looks like, got: %v", err)
	}
	if !strings.Contains(err.Error(), "run the kill again") {
		t.Fatalf("the ghost path must tell the user the retry is theirs to make, got: %v", err)
	}
}

// newGhostKillManager builds a manager holding a GHOST: a record on disk that
// cannot be reconstructed into an instance, which is the one shape that reaches
// KillSession's ghost branch. failLoadFor is the same seam the refresh loop fails
// through, so this is a ghost for the same reason a real one is.
func newGhostKillManager(t *testing.T, title, tmuxName string) (*Manager, string) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	if err != nil {
		t.Fatalf("RepoFromPath: %v", err)
	}
	if err := appendInstanceData(repo.ID, session.InstanceData{
		ID:          title + "-id",
		Title:       title,
		Path:        repoPath,
		TmuxName:    tmuxName,
		Status:      session.Lost,
		Liveness:    session.LiveLost,
		BackendType: "local",
		Worktree:    session.GitWorktreeData{RepoPath: repoPath, WorktreePath: repoPath + "/wt"},
	}); err != nil {
		t.Fatalf("append ghost row: %v", err)
	}
	failLoadFor(t, title)
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	manager.mu.Lock()
	_, live := manager.instances[daemonInstanceKey(repo.ID, title)]
	manager.mu.Unlock()
	if live {
		t.Fatal("precondition: the row must fail to materialize, or this exercises the live-instance " +
			"branch and says nothing about ghosts")
	}
	return manager, repo.ID
}

// stubGhostTmux installs the tmux seam ghostCleanup calls and returns the names it
// was asked to kill, so a test can assert WHICH sessions were targeted rather than
// just how many.
func stubGhostTmux(t *testing.T, state tmux.PaneState, err error) *[]string {
	t.Helper()
	killed := &[]string{}
	prev := ghostKillTmuxByName
	ghostKillTmuxByName = func(name string) (tmux.PaneState, bool, error) {
		*killed = append(*killed, name)
		return state, false, err
	}
	t.Cleanup(func() { ghostKillTmuxByName = prev })
	return killed
}

// stubGhostWorktree installs the worktree seam and counts the attempts. Zero is a
// meaningful answer here, not an absence of coverage: it is how "the delete was
// gated" is observed.
func stubGhostWorktree(t *testing.T, state git.CleanupState, err error) *int {
	t.Helper()
	calls := 0
	prev := ghostCleanupWorktree
	ghostCleanupWorktree = func(*session.InstanceData, string, func(*session.InstanceData) error) (git.CleanupState, error, <-chan error) {
		calls++
		return state, err, nil
	}
	t.Cleanup(func() { ghostCleanupWorktree = prev })
	return &calls
}

// requireGhostRecordRetained asserts the two durable effects a refused ghost
// teardown must leave behind: the record itself, and its kill tombstone.
//
// Both, not either. The record is the only handle on a workspace that may be
// half-removed. The tombstone is what stops the next daemon reading that surviving
// record as Lost and RESTORING the session the user explicitly killed (#1917) —
// keeping the row without it trades an orphaned workspace for a resurrected session.
func requireGhostRecordRetained(t *testing.T, repoID, title, why string) {
	t.Helper()
	rec := recordFor(t, repoID, title)
	if rec == nil {
		t.Fatalf("the ghost's record was DELETED after a teardown that could not complete — %s. "+
			"Nothing points at the leftovers now and no retry is possible: af has forgotten it exists", why)
	}
	if !rec.UserKilled {
		t.Fatal("the kill tombstone did not survive: a retained record with no tombstone is read as Lost " +
			"by the next daemon, which RESTORES a session the user explicitly killed, into a workspace " +
			"the teardown may have already started deleting (#1917)")
	}
}
