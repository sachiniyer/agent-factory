package daemon

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/require"
)

// requireNoRestoredEvent drains what the handler published and fails on a
// session.restored: that event means the synchronous restore completed.
func requireNoRestoredEvent(t *testing.T, ch <-chan agentproto.Event) {
	t.Helper()
	for {
		select {
		case ev := <-ch:
			require.NotEqual(t, agentproto.EventSessionRestored, ev.Type,
				"a restore that did not land published session.restored")
		default:
			return
		}
	}
}

// TestControlRestoreSession_TeardownRecoveryFailureIsNotOK is #8073 R1 at the
// layer that decides ok. The stacked row's binding answers alive, the routed
// recovery's teardown fails, and that failure is classified the way production
// classifies it: LocalBackend.respawn marks every teardown failure on a row
// that owes one with RecoverRebuiltWorkspaceError. On be08edfe9 restore.go
// wrapped that in a mutationCommittedError, MutationOutcome.record answered
// ok, and the handler returned nil with resp.OK=true while the row was Lost —
// so `af sessions restore` printed ok and exited 0. A restore whose recovery
// did not land is a failure on every transport; what committed is in its text.
func TestControlRestoreSession_TeardownRecoveryFailureIsNotOK(t *testing.T) {
	manager, repoID, inst, backend := stackedTeardownFixture(t)
	setLimitBackendAlive(backend, true)
	cause := "recover: stale sessions closed blind; a process still has its cwd in the worktree"
	backend.mu.Lock()
	backend.recoverErr = committedTeardownFailure(cause)
	backend.mu.Unlock()
	cs := &controlServer{manager: manager}
	_, ch := manager.events.subscribe()
	req := RestoreSessionRequest{Title: inst.Title, RepoID: repoID, ID: inst.ID}

	var resp RestoreSessionResponse
	err := cs.RestoreSession(req, &resp)
	require.Error(t, err, "the handler must fail a restore whose recovery did not land, not answer it in the envelope")
	require.False(t, resp.OK)
	require.Empty(t, resp.MutationOutcome.Code)
	require.Empty(t, resp.MutationOutcome.Warning)
	requireNotCommitted(t, err)
	require.Contains(t, err.Error(), cause, "the recovery's own cause survives")
	require.Contains(t, err.Error(), "worktree-rebuild teardown")
	require.NotContains(t, err.Error(), "rebuilt", "this attempt stopped at the teardown and rebuilt nothing")
	require.Contains(t, err.Error(), shellsuggest.PositionalCommand("af", []string{"sessions", "restore"}, inst.Title))
	require.Equal(t, session.LiveLost, inst.GetLiveness())
	require.True(t, inst.RebuildTeardownPending())
	requireNoRestoredEvent(t, ch)

	// The retry the failure names lands once the teardown can discharge.
	var seen recoverObservation
	dischargeTeardownOnRecover(backend, &seen)
	var retry RestoreSessionResponse
	require.NoError(t, cs.RestoreSession(req, &retry))
	require.True(t, retry.OK)
	require.Empty(t, retry.MutationOutcome.Code)
	require.True(t, seen.called)
	require.Equal(t, session.LiveRunning, inst.GetLiveness())
	require.False(t, inst.RebuildTeardownPending())
}

// TestControlRestoreSession_PendingSwapRespawnFailureIsNotOK is #8073 R1 on
// the other Lost/Dead arm. A row whose runtime died under a committed account
// swap restores through the swap's own retry (#8022). When that retry's
// respawn fails after rebuilding the worktree, the limit path reports it as a
// committed mutation with resumeNotPerformed. On be08edfe9 the restore turned
// any committed error into restoredArchiveResult, so the handler answered
// ok:true for a row still Lost.
func TestControlRestoreSession_PendingSwapRespawnFailureIsNotOK(t *testing.T) {
	manager, repoID, inst, backend := deadCommittedSwapFixture(t)
	cause := errors.New("tmux spawn failed after rebuild")
	backend.mu.Lock()
	backend.respawnErr = &session.RecoverRebuiltWorkspaceError{Err: cause}
	backend.mu.Unlock()
	cs := &controlServer{manager: manager}
	_, ch := manager.events.subscribe()

	var resp RestoreSessionResponse
	err := cs.RestoreSession(RestoreSessionRequest{Title: inst.Title, RepoID: repoID, ID: inst.ID}, &resp)
	require.Error(t, err)
	require.False(t, resp.OK)
	require.Empty(t, resp.MutationOutcome.Code)
	requireNotCommitted(t, err)
	require.ErrorIs(t, err, cause, "the cause beneath the dropped marker stays in the chain")
	require.Contains(t, err.Error(), "did not complete")
	require.Contains(t, err.Error(), "was rebuilt before the failure", "what committed annotates the failure")
	require.Equal(t, session.LiveLost, inst.GetLiveness())
	_, _, pending := inst.PendingAccountSwap()
	require.True(t, pending, "the committed swap still owns the row's retry")
	requireNoRestoredEvent(t, ch)
}

// TestControlRestoreSession_PendingSwapRetryWithTeardownOwedIsNotOK covers a
// local pending-swap row that already owes a worktree-rebuild teardown when
// the restore starts and whose replacement answers alive. This PR leaves that
// row's routing as master has it, and its missing exit is carried as #8115.
// The test asserts only what this PR owns for the row (#8073 R1): a restore
// that fails is not ok, is not marked committed, and publishes no restored
// event. It pins nothing about why the restore fails or what the row holds
// afterwards. A #8115 fix that makes this restore land should replace the
// error assertions with one that the row is Running.
func TestControlRestoreSession_PendingSwapRetryWithTeardownOwedIsNotOK(t *testing.T) {
	manager, repoID, inst, backend := deadCommittedSwapFixture(t)
	inst.SetRebuildTeardownNotify(manager.rebuildTeardownNotify(repoID))
	require.NoError(t, inst.SetRebuildTeardownPending(true))
	setLimitBackendAlive(backend, true)
	cs := &controlServer{manager: manager}
	_, ch := manager.events.subscribe()

	var resp RestoreSessionResponse
	err := cs.RestoreSession(RestoreSessionRequest{Title: inst.Title, RepoID: repoID, ID: inst.ID}, &resp)
	require.Error(t, err)
	require.False(t, resp.OK)
	requireNotCommitted(t, err)
	requireNoRestoredEvent(t, ch)
}

// TestControlRestoreSession_PendingSwapRetryHeldLostIsNotOK pins the
// pending-swap arm's backstop, swapRetryHeldLostFailure (#8073 R1). The
// restore answers for the row, not for the retry: a retry that performs but
// leaves the row Lost is not a restore. Here the teardown is armed during the
// notice's send, after the input fence has passed it. The retry delivers,
// retires the swap and reports performed, and #5371 holds its own
// ObserveLiveness(LiveRunning) at LiveLost. Without the backstop, the restore
// returned restoredArchiveResult and the handler answered ok over a Lost row.
// The hook stands in for any route that leaves the row gone after delivery.
// The named retry then takes the ordinary recovery, which discharges the
// teardown, as the failure says.
func TestControlRestoreSession_PendingSwapRetryHeldLostIsNotOK(t *testing.T) {
	manager, repoID, inst, backend := deadCommittedSwapFixture(t)
	inst.SetRebuildTeardownNotify(manager.rebuildTeardownNotify(repoID))
	require.False(t, inst.RebuildTeardownPending())
	setLimitBackendAlive(backend, true)
	var armErr error
	backend.mu.Lock()
	backend.onPrompt = func(i *session.Instance, _ string) { armErr = i.SetRebuildTeardownPending(true) }
	backend.mu.Unlock()
	cs := &controlServer{manager: manager}
	_, ch := manager.events.subscribe()
	req := RestoreSessionRequest{Title: inst.Title, RepoID: repoID, ID: inst.ID}

	var resp RestoreSessionResponse
	err := cs.RestoreSession(req, &resp)
	require.NoError(t, armErr)
	require.Error(t, err, "a retry the teardown held Lost is not a restore")
	require.False(t, resp.OK)
	requireNotCommitted(t, err)
	require.Contains(t, err.Error(), "worktree-rebuild teardown")
	require.Contains(t, err.Error(), shellsuggest.PositionalCommand("af", []string{"sessions", "restore"}, inst.Title))
	require.Equal(t, session.LiveLost, inst.GetLiveness())
	require.True(t, inst.RebuildTeardownPending())
	_, _, pending := inst.PendingAccountSwap()
	require.False(t, pending, "the delivered retry retired the swap, as the failure says")
	requireNoRestoredEvent(t, ch)

	backend.mu.Lock()
	backend.onPrompt = nil
	backend.mu.Unlock()
	var seen recoverObservation
	dischargeTeardownOnRecover(backend, &seen)
	var retry RestoreSessionResponse
	require.NoError(t, cs.RestoreSession(req, &retry))
	require.True(t, retry.OK)
	require.True(t, seen.called, "the retry ran the recovery that owns the teardown")
	require.True(t, seen.teardown)
	require.Equal(t, session.LiveRunning, inst.GetLiveness())
	require.False(t, inst.RebuildTeardownPending())
}

// TestRestoreSession_StartupUnknownTeardownArmedBeforeHealTransitionRecovers
// pins the LiveLost backstop in the in-place heal (#8073, #8087 review). The
// arm reads RebuildTeardownPending from the resolved row, but an obligation
// armed after that read still coerces the heal's ObserveLiveness(LiveRunning)
// to LiveLost, silently and with a nil error (#5371). Without the backstop the
// heal cleared the loss bookkeeping and reported success over a Lost row. With
// it the row goes to the recovery that owns the teardown.
func TestRestoreSession_StartupUnknownTeardownArmedBeforeHealTransitionRecovers(t *testing.T) {
	manager, repoID, inst, backend := startupUnknownLostFixture(t)
	var seen recoverObservation
	dischargeTeardownOnRecover(backend, &seen)
	setLimitBackendAlive(backend, true)

	var armErr error
	previous := beforeStartupUnknownHealTransition
	beforeStartupUnknownHealTransition = func() { armErr = inst.SetRebuildTeardownPending(true) }
	t.Cleanup(func() { beforeStartupUnknownHealTransition = previous })

	_, _, err := manager.RestoreSession(RestoreSessionRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.NoError(t, armErr)
	require.NoError(t, err)
	require.True(t, seen.called, "the coerced heal routed the row to recovery instead of reporting success over a Lost row")
	require.True(t, seen.teardown)
	require.Equal(t, session.LiveRunning, inst.GetLiveness())
	require.False(t, inst.RebuildTeardownPending())
}

// TestRestoreSession_StartupUnknownOffBoxSwapInFlightRefusesHeal pins the
// #7793 re-ask after the marker resolves. ResolveStartupState is a no-op while
// an off-box swap record is in flight, because the record is the marker's
// reason until the host's verdict clears it. The pre-check validated the row
// as it would be once resolved, so only the re-ask sees that the resolution
// did not take. Without it the heal marked the row running and cleared its
// loss bookkeeping under an unreconciled swap. The binding answered alive, so
// the refusal is the swap fence's (#7799), not the silent-probe one.
func TestRestoreSession_StartupUnknownOffBoxSwapInFlightRefusesHeal(t *testing.T) {
	manager, repoID, inst, backend := startupUnknownLostFixture(t)
	inst.SetOffBoxSwapInFlightForTest(&session.InFlightOffBoxSwapData{SwapID: "swap-1", From: "work", To: "alt"})
	require.True(t, inst.SetLostRestoreFailure(3, errors.New("agent exited at startup")))
	setLimitBackendAlive(backend, true)
	before := recoverCallCount(backend)

	_, _, err := manager.RestoreSession(RestoreSessionRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "daemon restart", "the swap fence names its own exits")
	require.NotContains(t, err.Error(), "did not answer alive", "the probe answered; the swap record refused")

	require.Equal(t, before, recoverCallCount(backend))
	require.Equal(t, session.LiveLost, inst.GetLiveness())
	require.True(t, inst.StartupStateUnknown())
	require.NotNil(t, inst.InFlightOffBoxSwap())
	failure := inst.LostRestoreFailureSnapshot()
	require.NotNil(t, failure, "a refused restore erases no recorded failure")
	require.Equal(t, 3, failure.Attempts)
}

// TestRestoreSession_AliveSandboxHeldLostClearsNothing pins
// sandboxAliveHealOutcome (#8073). When the sandbox answers alive, the manual
// restore heals the Lost mark instead of re-provisioning. A pending teardown
// holds that observation at LiveLost (#5371), and master discarded the
// transition's outcome, cleared the failure record and the wait, and reported
// success over a row still Lost. The gate refuses first, clears nothing, and
// re-provisions nothing over the live sandbox.
func TestRestoreSession_AliveSandboxHeldLostClearsNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/agent/alive" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"alive": true}})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	manager, repoID, repoPath := newStatusTestManager(t)
	inst, backend := registerStartedRemote(t, manager, repoID, repoPath, "sandbox-held-lost", srv.URL, session.Lost)
	inst.SetRebuildTeardownNotify(manager.rebuildTeardownNotify(repoID))
	require.NoError(t, inst.SetRebuildTeardownPending(true))
	require.True(t, inst.SetLostRestoreFailure(2, errors.New("sandbox transport failed")))

	_, _, err := manager.RestoreSession(RestoreSessionRequest{Title: inst.Title, RepoID: repoID})
	require.Error(t, err, "a heal the session layer held Lost is not a restore")
	require.Contains(t, err.Error(), "worktree-rebuild teardown")
	require.Contains(t, err.Error(), "nothing was cleared")

	require.Zero(t, backend.recoverCalls(), "a sandbox that answers alive is never re-provisioned")
	require.Equal(t, session.LiveLost, inst.GetLiveness())
	require.True(t, inst.RebuildTeardownPending())
	failure := inst.LostRestoreFailureSnapshot()
	require.NotNil(t, failure, "the refused heal erases no recorded failure")
	require.Equal(t, 2, failure.Attempts)
}

// TestRestoreLostSessions_AliveSandboxHeldLostKeepsLossBookkeeping is the
// automatic loop's half of the same gate (#8109 item 2). The loop's
// sandbox-alive heal discarded the transition's outcome just as the manual
// restore did before #8105, then cleared the durable wait, the in-memory
// episode and the remote-loss count over a row the session layer held Lost.
// With the gate the loop keeps all of it and re-provisions nothing.
func TestRestoreLostSessions_AliveSandboxHeldLostKeepsLossBookkeeping(t *testing.T) {
	withRemoteLossThresholds(t, 3, time.Minute, time.Second)
	zeroRestoreBackoff(t)
	var probes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/agent/alive" {
			probes.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"alive": true}})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	manager, repoID, repoPath := newStatusTestManager(t)
	inst, backend := registerStartedRemote(t, manager, repoID, repoPath, "loop-sandbox-held-lost", srv.URL, session.Lost)
	inst.SetRebuildTeardownNotify(manager.rebuildTeardownNotify(repoID))
	require.NoError(t, inst.SetRebuildTeardownPending(true))
	require.True(t, inst.SetLostRestoreWait(2, errors.New("no space left on device")))
	stateKey := stableSessionKey(repoID, inst)
	manager.mu.Lock()
	manager.lostRestoreStates[stateKey] = &lostRestoreState{environmentalFailures: 2, totalAttempts: 2}
	manager.mu.Unlock()

	manager.RestoreLostSessions()

	require.NotZero(t, probes.Load(), "the loop must reach the sandbox-alive arm")
	require.Zero(t, backend.recoverCalls(), "a sandbox that answers alive is never re-provisioned")
	require.Equal(t, session.LiveLost, inst.GetLiveness())
	require.True(t, inst.RebuildTeardownPending())
	wait := inst.LostRestoreWaitSnapshot()
	require.NotNil(t, wait, "a heal held Lost erases no environmental wait")
	require.Equal(t, 2, wait.Attempts)
	manager.mu.Lock()
	st := manager.lostRestoreStates[stateKey]
	manager.mu.Unlock()
	require.NotNil(t, st, "a heal held Lost ends no loss episode")
	require.Equal(t, 2, st.totalAttempts)
}
