package daemon

import (
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
)

// #8075 property 3 — the wiring is pinned. Each daemon entry point that can
// reach a worktree rebuild installs the durable branch-ownership writer BEFORE
// the runtime call it drives, and each install is pinned by a test that turns
// red the moment it is removed: a rebuild's `git branch` makes the ref durable
// and this callback is the only thing that makes the ownership fact durable
// before the unbounded `worktree add` opens the crash window (#8066). The
// headless agent-server is the deliberate exception — it owns no session row
// for a whole-row persist to write — and carries a tested nil waiver instead.

// ownershipWriterProbe records, inside the runtime call an entry point drives,
// whether that entry point armed the durable branch-ownership writer BEFORE
// the call. Asserting inside the call — not after it — pins the ordering, so
// an install moved behind the runtime boundary fails exactly as a missing one.
//
// alive feeds IsAlive: reported dead, the limit-resume liveness probe settles
// to probeAbsent and the resume takes its respawn arm — the arm whose install
// is under test. The recover entry points drive backend.Recover directly and
// never consult it.
type ownershipWriterProbe struct {
	*session.FakeBackend
	mu    sync.Mutex
	alive bool
	armed bool
}

func (b *ownershipWriterProbe) IsAlive(*session.Instance) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.alive, nil
}

func (b *ownershipWriterProbe) note(i *session.Instance) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if i.BranchOwnershipNotifyInstalledForTest() {
		b.armed = true
	}
}

func (b *ownershipWriterProbe) Recover(i *session.Instance) error {
	b.note(i)
	_ = i.Transition(session.ConfirmLive())
	return nil
}

func (b *ownershipWriterProbe) Respawn(i *session.Instance) error {
	b.note(i)
	// ConfirmLive, mirroring LocalBackend.respawn's live boundary — the resume
	// fence survives it through prompt delivery (#2997), which the repark below
	// requires. SetStatusForTest(Running) would drop the op axis instead.
	_ = i.Transition(session.ConfirmLive())
	return nil
}

// SendPromptCommandWithStatus answers PromptDelivered, mirroring a real send:
// the limit-resume success path continues past the repark only when the stored
// prompt lands, and a bare FakeBackend falls back to CouldNotConfirm.
func (b *ownershipWriterProbe) SendPromptCommandWithStatus(
	*session.Instance, string,
) (session.PromptDeliveryStatus, error) {
	return session.PromptDelivered, nil
}

func (b *ownershipWriterProbe) sawArmed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.armed
}

// armedWorktree gives the registered instance a real gitWorktree handle, so
// the entry point's SetBranchOwnershipNotify has something to install on.
// registerStarted's instance is gw-less, and a notify that early-returns on a
// nil worktree would make every pin below vacuously true.
func armedWorktree(t *testing.T, inst *session.Instance, repoPath, title string) {
	t.Helper()
	gw, err := sessiongit.NewGitWorktreeFromStorage(
		repoPath, filepath.Join(t.TempDir(), "wt"), title, "af/"+title, "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
}

// TestRestoreLostSessions_ArmsBranchOwnershipWriter pins the automatic
// lost-restore loop's install (lostrestore_attempt.go).
func TestRestoreLostSessions_ArmsBranchOwnershipWriter(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &ownershipWriterProbe{FakeBackend: session.NewFakeBackend()}
	inst := registerStarted(t, manager, repoID, repoPath, "lost-armed", backend, true, session.Lost)
	armedWorktree(t, inst, repoPath, "lost-armed")

	manager.RestoreLostSessions()

	require.True(t, backend.sawArmed(),
		"the automatic lost-restore loop must install the branch-ownership writer BEFORE Recover: "+
			"a rebuild inside it creates the ref whose ownership must be durable before the "+
			"unbounded worktree add (#8066/#8075)")
	assert.True(t, inst.BranchOwnershipNotifyInstalledForTest(),
		"and the writer stays installed on the instance after the attempt")
}

// TestRestoreSession_ArmsBranchOwnershipWriter pins the manual Lost/Dead
// restore RPC's install (restore.go).
func TestRestoreSession_ArmsBranchOwnershipWriter(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &ownershipWriterProbe{FakeBackend: session.NewFakeBackend()}
	inst := registerStarted(t, manager, repoID, repoPath, "manual-armed", backend, true, session.Lost)
	armedWorktree(t, inst, repoPath, "manual-armed")

	_, _, err := manager.RestoreSession(RestoreSessionRequest{Title: "manual-armed", RepoID: repoID})
	require.NoError(t, err)

	require.True(t, backend.sawArmed(),
		"the manual restore must install the branch-ownership writer BEFORE Recover: "+
			"a rebuild inside it creates the ref whose ownership must be durable before the "+
			"unbounded worktree add (#8066/#8075)")
}

// TestResumeFromLimit_ArmsBranchOwnershipWriter pins the limit-resume path's
// install (limit.go, resumeFromLimitLockedOutcome) — the scheduler, the manual
// RPC and account handoff all share it; the operator route is driven here.
func TestResumeFromLimit_ArmsBranchOwnershipWriter(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &ownershipWriterProbe{FakeBackend: session.NewFakeBackend()}
	inst := registerStarted(t, manager, repoID, repoPath, "limit-armed", backend, true, session.Running)
	armedWorktree(t, inst, repoPath, "limit-armed")
	inst.Prompt = "resume work"
	inst.SetLimitReached(time.Time{})

	// The exited-agent arm drives RespawnWithLiveBoundary — the respawn the
	// install precedes.
	if _, err := manager.resumeFromLimitOutcome(ResumeFromLimitRequest{Title: "limit-armed", RepoID: repoID}); err != nil {
		t.Fatalf("resumeFromLimitOutcome: %v", err)
	}

	require.True(t, backend.sawArmed(),
		"the limit-resume path must install the branch-ownership writer BEFORE Respawn: "+
			"its rebuild can create the ref whose ownership must be durable before the "+
			"unbounded worktree add (#8066/#8075)")
}

// TestRestoreArchived_ArmsBranchOwnershipWriter pins the archived restore's
// install (archive_restore.go): a restore whose worktree vanishes en route
// rebuilds it inside the respawn, and the arm must already be in place.
func TestRestoreArchived_ArmsBranchOwnershipWriter(t *testing.T) {
	manager, repoID, _, inst := seedArchivedForFence(t, "archived-armed")
	backend := &ownershipWriterProbe{FakeBackend: session.NewFakeBackend()}
	inst.SetBackend(backend)

	_, _, err := manager.RestoreArchived(RestoreArchivedRequest{Title: "archived-armed", RepoID: repoID})
	require.NoError(t, err)

	require.True(t, backend.sawArmed(),
		"the archived restore must install the branch-ownership writer BEFORE the re-spawn: "+
			"a rebuild inside it creates the ref whose ownership must be durable before the "+
			"unbounded worktree add (#8066/#8075)")
}

// TestAgentServerRebuildCallbacks_WaiveBranchOwnership pins the headless
// agent-server's explicit nil waiver (installAgentServerRebuildCallbacks): it
// persists no session row a whole-row callback could write — the driving
// daemon holds that row — so the waiver must be stated, not merely absent,
// and must leave the pre-add arm in-memory only rather than refusing.
func TestAgentServerRebuildCallbacks_WaiveBranchOwnership(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, "headless-waived", session.NewFakeBackend(), true, session.Running)
	armedWorktree(t, inst, repoPath, "headless-waived")

	require.NoError(t, installAgentServerRebuildCallbacks(inst, t.TempDir(), repoPath, "headless-waived"))

	assert.True(t, inst.BranchOwnershipNotifyWaivedForTest(),
		"the agent-server's nil waiver must be STATED — removing the SetBranchOwnershipNotify(nil) "+
			"line turns this red, which is what keeps the waiver a decision rather than a gap")
	assert.False(t, inst.BranchOwnershipNotifyInstalledForTest(),
		"the agent-server owns no session row: no whole-row writer may be installed")
}

// TestRebuildTeardownNotify_CheckpointIsSerializedUnderRowLock is property 2
// asserted where it reproduces: the notify's whole-row checkpoint — the same
// write the branch-ownership arm reuses — must snapshot AND write inside the
// repo's row-write lock, the way persistUnderAdmission does. A poll that
// passed its OpNone gate under the start lock must not be able to land an
// older snapshot AFTER this write and regress the flag it armed (#6210).
//
// The harness is TestPollSnapshotCannotRegressAnAdmissionWrite's: the poll's
// write is held open at testHookPersistInstanceData while the notify fires,
// and the outcome is read through signals, never a delay — with the lock in
// place the notify parks on the row mutex; without it the notify's write
// lands inside the poll's held window and gets overwritten.
func TestRebuildTeardownNotify_CheckpointIsSerializedUnderRowLock(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, "notify-rowlock", session.NewFakeBackend(), true, session.Running)

	require.True(t, inst.SetLostRestoreFailure(3, errors.New("agent exited at startup")))
	manager.persistInstance(repoID, inst)
	require.NotNil(t, recordFor(t, repoID, "notify-rowlock").LostRestoreFailure)

	var (
		pollClaimed atomic.Bool
		pollAtHook  = make(chan struct{})
		releasePoll = make(chan struct{})
		notifyWrote = make(chan struct{})
		notifyOnce  sync.Once
	)
	prev := testHookPersistInstanceData
	t.Cleanup(func() { testHookPersistInstanceData = prev })
	testHookPersistInstanceData = func(id string, data session.InstanceData) error {
		if id != repoID || data.Title != "notify-rowlock" {
			return nil
		}
		if data.LostRestoreFailure != nil && pollClaimed.CompareAndSwap(false, true) {
			// The POLL's write: snapshot taken, fence check passed — held here.
			close(pollAtHook)
			<-releasePoll
			return nil
		}
		// The notify's write (its snapshot has the record cleared).
		notifyOnce.Do(func() { close(notifyWrote) })
		return nil
	}

	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		manager.persistPollChangeWithIdleEvidence(repoID, inst, inst.GetLiveness(), time.Time{}, "", true, true)
	}()
	waitSignal(t, pollAtHook, "the poll never reached its write")

	inst.ClearLostRestoreFailure()
	notifyDone := make(chan error, 1)
	go func() { notifyDone <- manager.rebuildTeardownNotify(repoID)(inst) }()

	// Whichever the code under test produces: the notify's write landing (no
	// lock held it behind the poll — the regression shape) or the notify
	// parked on the row-write mutex.
	waitUntilTrue(t, "the notify neither wrote nor blocked on a lock", func() bool {
		select {
		case <-notifyWrote:
			return true
		default:
		}
		return goroutineBlockedOnMutex("rebuildTeardownNotify")
	})
	select {
	case <-notifyWrote:
		t.Errorf("the notify's whole-row checkpoint landed while an already-admitted poll snapshot " +
			"was still to be written; the poll will now overwrite it (#6210)")
	default:
	}

	close(releasePoll)
	waitSignal(t, pollDone, "the poll never finished")
	require.NoError(t, <-notifyDone, "the notify checkpoint must complete once the poll releases")
	require.Nil(t, recordFor(t, repoID, "notify-rowlock").LostRestoreFailure,
		"the poll's older whole-row snapshot must not regress the notify's checkpoint")
}
