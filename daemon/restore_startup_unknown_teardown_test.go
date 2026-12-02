package daemon

import (
	"errors"
	"testing"

	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/require"
)

// stackedTeardownFixture builds the row #8073 names: the #8022 dead committed
// swap, fenced startup-unknown (the blind-teardown marker daemon/limit.go
// stacks), its delivery retired the way --delivered does so restore routes
// past the swap's own retry, and a committed worktree-rebuild teardown still
// owed. The session layer holds every live observation of this row at LiveLost
// (#5371), so an in-place heal cannot land on it.
func stackedTeardownFixture(t *testing.T) (*Manager, string, *session.Instance, *limitResumeBackend) {
	t.Helper()
	manager, repoID, inst, backend := startupUnknownLostFixture(t)
	require.NoError(t, inst.SetRebuildTeardownPending(true))
	require.True(t, inst.StartupStateUnknown())
	require.Equal(t, session.LiveLost, inst.GetLiveness())
	return manager, repoID, inst, backend
}

// startupUnknownLostFixture is stackedTeardownFixture before the teardown is
// armed: the dead committed swap, fenced startup-unknown, its delivery retired
// so restore takes the startup-unknown arm, and the teardown's durable
// checkpoint installed so a test can arm the obligation where it needs it.
func startupUnknownLostFixture(t *testing.T) (*Manager, string, *session.Instance, *limitResumeBackend) {
	t.Helper()
	manager, repoID, inst, backend := deadCommittedSwapFixture(t)
	inst.MarkStartupStateUnknown()
	performed, err := manager.confirmHandoffDelivery(ConfirmHandoffDeliveryRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.NoError(t, err)
	require.True(t, performed)
	inst.SetRebuildTeardownNotify(manager.rebuildTeardownNotify(repoID))
	_, _, pending := inst.PendingAccountSwap()
	require.False(t, pending, "the fixture must reach the startup-unknown arm, not the swap's retry")
	return manager, repoID, inst, backend
}

// committedTeardownFailure is a teardown failure classified the way production
// classifies it: LocalBackend.respawn passes committed = rebuilt ||
// teardownPending to teardownStalePanesForRebuild, so every teardown failure
// on a row that owes one is a RecoverRebuiltWorkspaceError, even though the
// attempt rebuilt nothing.
func committedTeardownFailure(cause string) error {
	return &session.RecoverRebuiltWorkspaceError{Err: errors.New(cause)}
}

// requireNotCommitted asserts err reaches neither probe a transport turns into
// ok:true: MutationOutcome.record answers ok for MutationCommitted, and
// writeHTTPError sends any APIErrorCode, which apiclient rebuilds into the
// committed marker.
func requireNotCommitted(t *testing.T, err error) {
	t.Helper()
	require.False(t, isMutationCommitted(err), "a restore that did not land is not a committed success: %v", err)
	var coded interface{ APIErrorCode() string }
	require.False(t, errors.As(err, &coded), "no outcome code may ride a failed restore onto the HTTP envelope: %v", err)
}

func setLimitBackendAlive(backend *limitResumeBackend, alive bool) {
	backend.mu.Lock()
	backend.alive = alive
	backend.mu.Unlock()
}

// recoverObservation is what the fake Recover saw on entry.
type recoverObservation struct {
	called       bool
	marker       bool
	teardown     bool
	op           session.InFlightOp
	dischargeErr error
}

// dischargeTeardownOnRecover makes the fake Recover do what LocalBackend.respawn
// does once every bound name is confirmed gone: checkpoint the teardown's
// discharge before anything spawns. Without it ConfirmLive is held Lost.
func dischargeTeardownOnRecover(backend *limitResumeBackend, seen *recoverObservation) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.recoverErr = nil
	backend.onRecover = func(i *session.Instance) {
		seen.called = true
		seen.marker = i.StartupStateUnknown()
		seen.teardown = i.RebuildTeardownPending()
		seen.op = i.GetInFlightOp()
		seen.dischargeErr = i.SetRebuildTeardownPending(false)
	}
}

func recoverCallCount(backend *limitResumeBackend) int {
	n, _, _ := backend.snapshot()
	return n
}

// TestRestoreSession_StartupUnknownTeardownPendingAliveRecovers pins #8073
// properties 1 and 2 on the live-answer branch. The answer under the recorded
// name resolves the marker (it proves the binding the marker doubted), but it
// cannot heal a teardown-pending row in place. The restore therefore runs the
// fenced Recover, which owns the teardown, and reports success only once the
// row is actually running. On master the heal discarded the coerced transition
// and returned ok over a row that was still Lost.
func TestRestoreSession_StartupUnknownTeardownPendingAliveRecovers(t *testing.T) {
	manager, repoID, inst, backend := stackedTeardownFixture(t)
	var seen recoverObservation
	dischargeTeardownOnRecover(backend, &seen)
	setLimitBackendAlive(backend, true)
	before := recoverCallCount(backend)

	_, _, err := manager.RestoreSession(RestoreSessionRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.NoError(t, err)

	require.Equal(t, before+1, recoverCallCount(backend),
		"a teardown-pending row is recovered, not healed in place")
	require.True(t, seen.called)
	require.False(t, seen.marker, "the live answer resolved the marker before recovery ran")
	require.True(t, seen.teardown, "recovery inherited the teardown it owns")
	require.Equal(t, session.OpRestoring, seen.op, "recovery ran under the restore fence")
	require.NoError(t, seen.dischargeErr)

	require.Equal(t, session.LiveRunning, inst.GetLiveness())
	require.False(t, inst.RebuildTeardownPending())
	require.False(t, inst.StartupStateUnknown())
	saved := persistedInstanceByTitle(t, repoID, inst.Title)
	require.Equal(t, session.LiveRunning, saved.Liveness)
	require.False(t, saved.StartupStateUnknown)
	require.False(t, saved.RebuildTeardownPending)
}

// TestRestoreSession_StartupUnknownTeardownPendingRecoveryFailureKeepsAPath
// pins #8073 properties 1 to 3 when the routed recovery fails: no success is
// reported, the teardown stays owed, the error names the exact retry, and both
// the automatic loop and a repeat restore still admit the row. The repeat
// restore then lands once the teardown can discharge. The failure is
// classified as production classifies it (committedTeardownFailure).
func TestRestoreSession_StartupUnknownTeardownPendingRecoveryFailureKeepsAPath(t *testing.T) {
	manager, repoID, inst, backend := stackedTeardownFixture(t)
	setLimitBackendAlive(backend, true)
	backend.mu.Lock()
	backend.recoverErr = committedTeardownFailure("recover: stale sessions closed blind; a process still has its cwd in the worktree")
	backend.mu.Unlock()

	path, _, err := manager.RestoreSession(RestoreSessionRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.Error(t, err, "a recovery that did not land is not a restore")
	requireNotCommitted(t, err)
	require.Empty(t, path, "a failed restore reports no restored worktree")
	restore := shellsuggest.PositionalCommand("af", []string{"sessions", "restore"}, inst.Title)
	require.Contains(t, err.Error(), restore, "the failure names the exact retry")
	require.Contains(t, err.Error(), "worktree-rebuild teardown")
	require.Contains(t, err.Error(), "stays owed")
	require.NotContains(t, err.Error(), "rebuilt", "this attempt stopped at the teardown and rebuilt nothing")
	require.Contains(t, err.Error(), "stale sessions closed blind", "the recovery's own cause survives")

	require.Equal(t, session.LiveLost, inst.GetLiveness())
	require.True(t, inst.RebuildTeardownPending(), "the undischarged teardown stays owed")
	require.False(t, inst.StartupStateUnknown(), "the live answer's proof of the binding stands")
	view := inst.LifecycleView()
	require.True(t, lostSessionWantsRestore(view), "the automatic loop can now discharge the teardown")
	require.True(t, view.AdmitsRuntimeAction(session.RuntimeActionRestoreLostOrDead),
		"and an explicit restore is admitted")
	saved := persistedInstanceByTitle(t, repoID, inst.Title)
	require.Equal(t, session.LiveLost, saved.Liveness)
	require.True(t, saved.RebuildTeardownPending)
	// On disk a pending teardown projects the marker for a rollback binary
	// (session/rebuild_teardown_storage.go) and saves the real verdict beside
	// it. A previous release stays fenced off the row, and a current reader
	// sees the resolution.
	require.True(t, saved.StartupStateUnknown, "a rollback binary stays fenced while the teardown is owed")
	require.False(t, saved.ForClientRead().StartupStateUnknown,
		"a current reader loads the row with the marker resolved")

	var seen recoverObservation
	dischargeTeardownOnRecover(backend, &seen)
	_, _, err = manager.RestoreSession(RestoreSessionRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.NoError(t, err, "the retry the failure named recovers the row")
	require.True(t, seen.called)
	require.Equal(t, session.LiveRunning, inst.GetLiveness())
	require.False(t, inst.RebuildTeardownPending())
}

// TestRestoreSession_StartupUnknownTeardownPendingGaveUpHistorySurvives pins
// #8073 property 4 on the live-answer branch, and the impact the report
// names: master's heal erased a committed give-up on a row that was still
// Lost. The give-up record must survive a restore whose recovery fails, and
// with automatic recovery stopped the error must say the explicit restore is
// the retry.
func TestRestoreSession_StartupUnknownTeardownPendingGaveUpHistorySurvives(t *testing.T) {
	manager, repoID, inst, backend := stackedTeardownFixture(t)
	require.True(t, inst.SetLostRestoreFailure(3, errors.New("agent exited at startup")))
	setLimitBackendAlive(backend, true)
	backend.mu.Lock()
	backend.recoverErr = committedTeardownFailure("recover: could not stop the pane surviving in the deleted worktree")
	backend.mu.Unlock()

	_, _, err := manager.RestoreSession(RestoreSessionRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	// The record first: it is what master's heal erased. Its attempt count is
	// not pinned, because the failed recovery rewrites the record.
	require.NotNil(t, inst.LostRestoreFailureSnapshot(),
		"a restore that did not land erases no recorded give-up")
	require.Error(t, err)
	requireNotCommitted(t, err)
	restore := shellsuggest.PositionalCommand("af", []string{"sessions", "restore"}, inst.Title)
	require.Contains(t, err.Error(), "given up")
	require.Contains(t, err.Error(), restore, "with automatic recovery stopped, the restore is the named retry")

	require.Equal(t, session.LiveLost, inst.GetLiveness())
	require.True(t, inst.RebuildTeardownPending())
	view := inst.LifecycleView()
	require.False(t, lostSessionWantsRestore(view), "the give-up keeps the automatic loop off the row")
	require.True(t, view.AdmitsRuntimeAction(session.RuntimeActionRestoreLostOrDead),
		"an explicit restore is still admitted")
	require.NotNil(t, persistedInstanceByTitle(t, repoID, inst.Title).LostRestoreFailure)
}

// TestRestoreSession_StartupUnknownTeardownPendingSilentRefuses pins #8073
// properties 3 and 4 on the no-answer branch. Nothing respawns on a name the
// marker still doubts. The refusal names both exits as commands, and it
// erases neither the marker, the owed teardown, nor the recorded failure.
func TestRestoreSession_StartupUnknownTeardownPendingSilentRefuses(t *testing.T) {
	manager, repoID, inst, backend := stackedTeardownFixture(t)
	require.True(t, inst.SetLostRestoreFailure(3, errors.New("agent exited at startup")))
	before := recoverCallCount(backend)

	_, _, err := manager.RestoreSession(RestoreSessionRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.Error(t, err)
	kill := shellsuggest.PositionalCommand("af", []string{"sessions", "kill"}, inst.Title)
	restore := shellsuggest.PositionalCommand("af", []string{"sessions", "restore"}, inst.Title)
	require.Contains(t, err.Error(), kill)
	require.Contains(t, err.Error(), restore)
	require.Contains(t, err.Error(), "worktree-rebuild teardown")

	require.Equal(t, before, recoverCallCount(backend), "nothing respawns on an unconfirmed name")
	require.Equal(t, session.LiveLost, inst.GetLiveness())
	require.True(t, inst.StartupStateUnknown())
	require.True(t, inst.RebuildTeardownPending())
	failure := inst.LostRestoreFailureSnapshot()
	require.NotNil(t, failure, "a refused restore erases no recorded failure")
	require.Equal(t, 3, failure.Attempts)
}

// TestRestoreSession_StartupUnknownTeardownArmedAfterSnapshotRecovers pins
// that the heal decides on the row it is about to change, not on the
// restore's first liveness snapshot: a teardown armed after that snapshot
// still routes the row to the recovery that owns it.
func TestRestoreSession_StartupUnknownTeardownArmedAfterSnapshotRecovers(t *testing.T) {
	manager, repoID, inst, backend := startupUnknownLostFixture(t)
	var seen recoverObservation
	dischargeTeardownOnRecover(backend, &seen)
	setLimitBackendAlive(backend, true)

	var armErr error
	previous := afterRestoreLivenessSnapshot
	afterRestoreLivenessSnapshot = func() { armErr = inst.SetRebuildTeardownPending(true) }
	t.Cleanup(func() { afterRestoreLivenessSnapshot = previous })

	_, _, err := manager.RestoreSession(RestoreSessionRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.NoError(t, armErr)
	require.NoError(t, err)
	require.True(t, seen.called, "the late obligation routed the row to recovery")
	require.True(t, seen.teardown)
	require.Equal(t, session.LiveRunning, inst.GetLiveness())
	require.False(t, inst.RebuildTeardownPending())
}
