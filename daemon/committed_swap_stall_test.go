package daemon

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/require"
)

// lostCommittedManualSwapFixture stages the #8498 row: a committed MANUAL
// account swap whose replacement never delivered its mission (verdict
// positively not delivered, so a retry may resend it), recorded Lost because
// its runtime is provably gone. Before #8498 no automatic owner admitted this
// row: the Lost loop refuses every pending-swap row, and the scheduler only
// admitted a manual swap at Running/Ready.
func lostCommittedManualSwapFixture(t *testing.T) (*Manager, string, *session.Instance, *limitResumeBackend, func(time.Duration)) {
	t.Helper()
	advance := withFrozenClock(t)
	m, repo, inst, backend := pendingSwapReadyFixture(t, false)
	from, to, pending := inst.PendingAccountSwap()
	require.True(t, pending)
	require.NoError(t, inst.RecordPendingAccountSwapNoticeDelivery(from, to, session.PromptNotDelivered))
	inst.SetStatusForTest(session.Lost)
	require.Equal(t, session.LiveLost, inst.GetLiveness())
	require.NotNil(t, committedAccountSwap(inst), "the fixture must hold a committed swap")
	require.False(t, inst.PendingAccountSwapDeliveryUnconfirmed(),
		"the fixture's verdict must let an automatic retry resend the mission")
	return m, repo, inst, backend, advance
}

// TestResumeLimitedSessions_RetriesCommittedSwapOnLostRow is the #8498
// ownership fix: the scheduler admits a committed swap recorded Lost and
// finishes it — relaunch under the committed account, deliver the mission,
// retire the swap — instead of leaving the row silent until an operator
// restores it.
func TestResumeLimitedSessions_RetriesCommittedSwapOnLostRow(t *testing.T) {
	m, repo, inst, backend, _ := lostCommittedManualSwapFixture(t)
	require.True(t, accountSwapScheduledResumeEligible(inst),
		"a committed swap recorded Lost must be owned by the scheduler")
	_, respawnsBefore, promptsBefore := backend.snapshot()

	m.ResumeLimitedSessions()

	_, respawns, prompts := backend.snapshot()
	require.Equal(t, respawnsBefore+1, respawns, "the scheduler relaunched the committed replacement")
	require.Len(t, prompts, len(promptsBefore)+1, "the mission was delivered")
	if _, _, pending := inst.PendingAccountSwap(); pending {
		t.Fatal("a delivered committed swap must retire")
	}
	require.Equal(t, "personal", inst.Account, "the committed account stands")
	require.Equal(t, session.LiveRunning, inst.GetLiveness())
	require.Nil(t, persistedInstanceByTitle(t, repo, inst.Title).PendingAccountSwap)
}

// TestResumeLimitedSessions_CommittedSwapOnLostRowFailsTerminally pins the
// other terminal outcome (#8498): a replacement that keeps dying draws down
// a durable budget, and at the budget the swap is retired with a visible
// reason. The row stays Lost, fenced from the automatic restore loop, and
// restorable through the ordinary restore.
func TestResumeLimitedSessions_CommittedSwapOnLostRowFailsTerminally(t *testing.T) {
	m, repo, inst, backend, advance := lostCommittedManualSwapFixture(t)
	backend.mu.Lock()
	backend.respawnErr = errors.New("replacement exited before it was ready")
	backend.mu.Unlock()
	_, respawnsBefore, _ := backend.snapshot()

	for attempt := 1; attempt < committedSwapRecoveryBudget; attempt++ {
		m.ResumeLimitedSessions()
		_, respawns, _ := backend.snapshot()
		require.Equal(t, respawnsBefore+attempt, respawns, "attempt %d relaunched the replacement", attempt)
		_, _, pending := inst.PendingAccountSwap()
		require.True(t, pending, "below the budget the committed swap keeps owning the row")
		require.Equal(t, session.LiveLost, inst.GetLiveness())
		require.Nil(t, inst.LostRestoreFailureSnapshot())
		saved := persistedInstanceByTitle(t, repo, inst.Title)
		require.NotNil(t, saved.PendingAccountSwap)
		require.Equal(t, attempt, saved.PendingAccountSwap.RecoveryFailures,
			"each failure is durable, so a restart cannot grant a fresh budget")
		advance(10 * time.Minute)
	}

	m.ResumeLimitedSessions()

	if _, _, pending := inst.PendingAccountSwap(); pending {
		t.Fatal("at the budget the committed swap must fail terminally, not keep the row")
	}
	require.Equal(t, session.LiveLost, inst.GetLiveness(), "the runtime is still gone")
	require.Equal(t, "personal", inst.Account, "the committed account selection stands")
	failure := inst.LostRestoreFailureSnapshot()
	require.NotNil(t, failure, "the terminal outcome is visible on the row")
	require.Equal(t, session.LostRestoreFailureAccountSwapDidNotFinish, failure.Kind)
	require.Equal(t, committedSwapRecoveryBudget, failure.Attempts)
	require.Contains(t, failure.Error, "did not finish")
	require.Contains(t, failure.Error, "af sessions restore")
	require.Contains(t, failure.Error, "replacement exited before it was ready")
	require.Equal(t, failure.Error, failure.Detail(), "the row shows the sentence itself")
	handoff, ok := inst.LastHandoff()
	require.True(t, ok)
	require.Contains(t, handoff.Failed, "before its mission was delivered",
		"the handoff ledger must not read as a completed handoff once the row heals")
	require.False(t, lostSessionWantsRestore(inst.LifecycleView()),
		"the automatic Lost loop must not restart the agent without its mission")

	saved := persistedInstanceByTitle(t, repo, inst.Title)
	require.Nil(t, saved.PendingAccountSwap, "the retired swap is durable")
	require.NotNil(t, saved.LostRestoreFailure)
	require.Equal(t, session.LostRestoreFailureAccountSwapDidNotFinish, saved.LostRestoreFailure.Kind)

	// Nothing retries a retired swap.
	_, respawnsAtFailure, _ := backend.snapshot()
	advance(10 * time.Minute)
	m.ResumeLimitedSessions()
	_, respawns, _ := backend.snapshot()
	require.Equal(t, respawnsAtFailure, respawns)

	// The ordinary restore is the way out, under the committed account.
	_, _, err := m.RestoreSession(RestoreSessionRequest{Title: inst.Title, RepoID: repo, ID: inst.ID})
	require.NoError(t, err)
	backend.mu.Lock()
	recovers := backend.recoverCalls
	backend.mu.Unlock()
	require.Equal(t, 1, recovers, "restore ran the ordinary recovery")
	require.Equal(t, "personal", inst.Account)
	require.NotEqual(t, session.LiveLost, inst.GetLiveness())
}

// TestResumeLimitedSessions_LostRowWithAmbiguousSwapVerdictStaysOperatorOwned
// keeps the #8022 boundary: a committed swap whose notice may already have
// landed is never retried or failed automatically — resending could deliver
// it twice — so its operator exits stay the only owners.
func TestResumeLimitedSessions_LostRowWithAmbiguousSwapVerdictStaysOperatorOwned(t *testing.T) {
	m, _, inst, backend := deadCommittedSwapFixture(t)
	require.True(t, inst.PendingAccountSwapDeliveryUnconfirmed())
	require.False(t, accountSwapScheduledResumeEligible(inst))
	_, respawnsBefore, _ := backend.snapshot()

	m.ResumeLimitedSessions()

	_, respawns, _ := backend.snapshot()
	require.Equal(t, respawnsBefore, respawns)
	_, _, pending := inst.PendingAccountSwap()
	require.True(t, pending)
	require.Nil(t, inst.LostRestoreFailureSnapshot())
}

// TestSettleDeadOriginSwapRetry_BlindTeardownFencesInsteadOfCharging pins the
// Codex review finding on #8511: a teardown that could not be observed
// conclusively launched no replacement and may leave a detached writer, so it
// raises the startup-unknown inspection fence and never draws down the
// budget — even when an early return skipped the respawn arm that fences it.
func TestSettleDeadOriginSwapRetry_BlindTeardownFencesInsteadOfCharging(t *testing.T) {
	m, repo, inst, _, _ := lostCommittedManualSwapFixture(t)
	swap := committedAccountSwap(inst)
	require.NotNil(t, swap)
	resultErr := fmt.Errorf("stop remaining panes: %w", session.ErrAccountSwapAgentTeardownBlind)

	m.settleDeadOriginSwapRetry(repo, daemonInstanceKey(repo, inst.Title), inst, inst.Title,
		swap, session.LiveLost, true, &resultErr)

	require.True(t, inst.StartupStateUnknown(), "a blind teardown is fenced for inspection")
	require.False(t, accountSwapScheduledResumeEligible(inst), "the scheduler must leave the fenced row alone")
	_, _, pending := inst.PendingAccountSwap()
	require.True(t, pending, "the committed swap keeps owning the row")
	saved := persistedInstanceByTitle(t, repo, inst.Title)
	require.True(t, saved.StartupStateUnknown, "the fence is durable")
	require.NotNil(t, saved.PendingAccountSwap)
	require.Zero(t, saved.PendingAccountSwap.RecoveryFailures, "a blind teardown is not a failed relaunch")
}
