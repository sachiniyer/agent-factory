package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// shortHandoffVerifyWait makes the waiting check's bounds test-sized.
func shortHandoffVerifyWait(t *testing.T, wait time.Duration) {
	t.Helper()
	oldWait, oldPoll := handoffVerifyWait, handoffVerifyPoll
	handoffVerifyWait, handoffVerifyPoll = wait, 5*time.Millisecond
	t.Cleanup(func() { handoffVerifyWait, handoffVerifyPoll = oldWait, oldPoll })
}

func handoffVerifyFixture(t *testing.T) (*Manager, string, *session.Instance) {
	t.Helper()
	m, repoID, repoPath := newStatusTestManager(t)
	inst := registerStartedAgent(t, m, repoID, repoPath, "moved", tmux.ProgramCodex)
	return m, repoID, inst
}

// handoffResultRows is today's decision log, as the verify pass wrote it.
func handoffResultRows(t *testing.T) []handoff.EventRow {
	t.Helper()
	log, err := handoff.DefaultEventLog()
	require.NoError(t, err)
	rows, err := log.RowsOn(nowFunc())
	require.NoError(t, err)
	return rows
}

// shortHandoffBadFor sets how long a bad state must hold before it fails.
func shortHandoffBadFor(t *testing.T, d time.Duration) {
	t.Helper()
	old, oldGrowth := handoffVerifyBadFor, handoffVerifyGrowthEvery
	handoffVerifyBadFor, handoffVerifyGrowthEvery = d, 0
	t.Cleanup(func() { handoffVerifyBadFor, handoffVerifyGrowthEvery = old, oldGrowth })
}

// fakeTurnProbe answers held and grew from the test's own flags.
func fakeTurnProbe(inst *session.Instance, held, grew *atomic.Bool) handoffTurnProbe {
	return handoffTurnProbe{gen: agentTabGen(inst), held: held.Load, grew: grew.Load}
}

// The waiting check verifies a working or ready session only once the new
// account's copy of the conversation grew; a session that only reads as
// ready for the whole wait, as a login screen af cannot read does, fails.
func TestAwaitHandoffTurnOutcomes(t *testing.T) {
	shortHandoffVerifyWait(t, 50*time.Millisecond)
	shortHandoffBadFor(t, time.Hour)
	m, _, inst := handoffVerifyFixture(t)
	var held, grew atomic.Bool

	grew.Store(true)
	outcome, failure := m.awaitHandoffTurn(context.Background(), inst, fakeTurnProbe(inst, &held, &grew))
	require.Equal(t, handoffVerified, outcome, "a working session whose conversation grew: %v", failure)

	inst.SetStatusForTest(session.Ready)
	outcome, _ = m.awaitHandoffTurn(context.Background(), inst, fakeTurnProbe(inst, &held, &grew))
	require.Equal(t, handoffVerified, outcome, "a ready session whose conversation grew")

	grew.Store(false)
	start := time.Now()
	outcome, failure = m.awaitHandoffTurn(context.Background(), inst, fakeTurnProbe(inst, &held, &grew))
	require.Equal(t, handoffVerifyFailed, outcome, "ready for the whole wait with no turn on the new account")
	require.Equal(t, verifyNoTurn, failure.code)
	require.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond, "it fails only at the wait's end")
}

// The new account's pane at a login screen: the launch-dialog gate holds it
// (Claude's login picker is a first-run hold) and the daemon raises its
// dialog-hold attention request. The move fails at once with its own code.
func TestAwaitHandoffTurnFailsOnALoginScreen(t *testing.T) {
	shortHandoffVerifyWait(t, time.Hour)
	m, _, inst := handoffVerifyFixture(t)
	inst.SetStatusForTest(session.Ready) // a login screen can read as ready
	_, err := inst.SetOwnedAttention(tmux.DialogHoldReason(tmux.DialogHoldFirstRun, 0, 0),
		session.AttentionOriginDialogHold, time.Now())
	require.NoError(t, err)
	var grew atomic.Bool
	probe := handoffTurnProbe{gen: agentTabGen(inst), held: func() bool { return handoffDialogHeld(inst) }, grew: grew.Load}
	outcome, failure := m.awaitHandoffTurn(context.Background(), inst, probe)
	require.Equal(t, handoffVerifyFailed, outcome)
	require.Equal(t, verifyDialog, failure.code)
}

// One bad sample right after the swap does not fail a good move: the old
// wall can still read from the resumed history, or the pane be mid-start. A
// bad state fails the move only once it has held for handoffVerifyBadFor.
func TestAwaitHandoffTurnNeedsABadStateToPersist(t *testing.T) {
	shortHandoffVerifyWait(t, time.Hour)
	shortHandoffBadFor(t, time.Hour)
	m, _, inst := handoffVerifyFixture(t)
	var held, grew atomic.Bool
	inst.SetLimitReached(time.Now().Add(time.Hour)) // the first sample sees the old wall
	done := make(chan handoffVerifyOutcome, 1)
	go func() {
		outcome, _ := m.awaitHandoffTurn(context.Background(), inst, fakeTurnProbe(inst, &held, &grew))
		done <- outcome
	}()
	time.Sleep(30 * time.Millisecond)
	grew.Store(true)
	inst.SetStatusForTest(session.Running)
	select {
	case outcome := <-done:
		require.Equal(t, handoffVerified, outcome, "a passing limit sample must not fail the move")
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not verify once the session worked")
	}

	shortHandoffBadFor(t, 30*time.Millisecond)
	grew.Store(false)
	inst.SetLimitReached(time.Now().Add(time.Hour))
	outcome, failure := m.awaitHandoffTurn(context.Background(), inst, fakeTurnProbe(inst, &held, &grew))
	require.Equal(t, handoffVerifyFailed, outcome, "a limit that persists fails the move")
	require.Equal(t, verifyNoTurn, failure.code)
}

// A kill during the wait ends it at once as not verified: no move-failed row,
// no halt and no backoff, because the operator ended it (#6776 PR 6).
func TestAwaitHandoffTurnEndsAtOnceOnAKill(t *testing.T) {
	shortHandoffVerifyWait(t, time.Hour) // only the kill can end it in time
	m, repoID, inst := handoffVerifyFixture(t)
	inst.SetStatusForTest(session.Ready)
	swap := &autoAccountSwap{agent: tmux.ProgramCodex, to: "work", previousAccount: "old", engine: true}

	type result struct {
		outcome handoffVerifyOutcome
		failure *handoffVerifyError
	}
	done := make(chan result, 1)
	go func() {
		var held, grew atomic.Bool
		outcome, failure := m.awaitHandoffTurn(context.Background(), inst, fakeTurnProbe(inst, &held, &grew))
		done <- result{outcome, failure}
	}()
	time.Sleep(20 * time.Millisecond)
	inst.MarkUserKilled()
	var got result
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a kill did not end the wait")
	}
	require.Equal(t, handoffVerifyEnded, got.outcome)

	m.settleHandoffWait(repoID, inst, swap, handoffMoveResult{conversation: "carried"}, got.outcome, got.failure)
	require.Empty(t, handoffResultRows(t), "an ended wait writes no row")
	rails, err := handoff.DefaultRailsStore()
	require.NoError(t, err)
	r, err := rails.Load()
	require.NoError(t, err)
	require.Empty(t, r.RefusedUntil, "an ended wait backs nothing off")
	state, err := handoff.DefaultStore()
	require.NoError(t, err)
	halted, err := state.HaltedAt()
	require.NoError(t, err)
	require.Nil(t, halted, "an ended wait halts nothing")
}

// A daemon shutdown ends the wait the same way.
func TestAwaitHandoffTurnEndsOnShutdown(t *testing.T) {
	shortHandoffVerifyWait(t, time.Hour)
	m, _, inst := handoffVerifyFixture(t)
	inst.SetStatusForTest(session.Ready)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var held, grew atomic.Bool
	outcome, _ := m.awaitHandoffTurn(ctx, inst, fakeTurnProbe(inst, &held, &grew))
	require.Equal(t, handoffVerifyEnded, outcome)
}

// The instant checks follow the move's stated outcome: a fresh start passes
// when the policy allows one and fails under require_carry; a move that says
// it carried fails when its tab doesn't show it; a pending swap fails first.
func TestHandoffInstantChecks(t *testing.T) {
	_, _, inst := handoffVerifyFixture(t)
	swap := &autoAccountSwap{agent: tmux.ProgramCodex, to: "work", previousAccount: "old", engine: true,
		previousConversation: session.AgentConversationData{Agent: tmux.ProgramCodex, ID: "0199a213-81c0-7800-8aa1-bbab2a035a53"}}
	fresh := session.HandoffConversation{CarryFailure: "af has no record of this session's conversation"}
	require.Nil(t, handoffInstantChecks(inst, swap, fresh, false), "a fresh start the policy allows")
	failure := handoffInstantChecks(inst, swap, fresh, true)
	require.NotNil(t, failure)
	require.Equal(t, verifyNotCarried, failure.code, "require_carry never accepts a fresh start")

	failure = handoffInstantChecks(inst, swap, session.HandoffConversation{Carried: true}, true)
	require.NotNil(t, failure)
	require.Equal(t, verifyNotCarried, failure.code, "the agent tab holds no carried conversation")

	inst.ReconcileAccountHandoffSnapshot("work", tmux.ProgramCodex, true, &session.AccountSwapData{To: "work"})
	failure = handoffInstantChecks(inst, swap, fresh, false)
	require.NotNil(t, failure)
	require.Equal(t, verifyPendingSwap, failure.code)
}

// Under the default require_carry = false, an engine move that started fresh
// verifies on a working pane: moved says it was fresh, and nothing halts
// (#8758 review P2).
func TestVerifyHandoffMoveAcceptsAnAllowedFreshStart(t *testing.T) {
	shortHandoffVerifyWait(t, time.Hour)
	m, repoID, inst := handoffVerifyFixture(t) // a working pane, default policy
	swap := &autoAccountSwap{agent: tmux.ProgramCodex, to: "work", previousAccount: "old", engine: true}
	m.verifyHandoffMove(repoID, inst, swap,
		session.HandoffConversation{CarryFailure: "af has no record of this session's conversation"})
	require.Eventually(t, func() bool { return len(handoffResultRows(t)) > 0 }, 5*time.Second, 10*time.Millisecond)
	rows := handoffResultRows(t)
	require.Equal(t, handoff.EventMoved, rows[0].Kind, "rows %+v", rows)
	require.Equal(t, "fresh", rows[0].Params["conversation"])
	require.NotEmpty(t, rows[0].Params["carry"], "the carry failure, as its code")
	state, err := handoff.DefaultStore()
	require.NoError(t, err)
	halted, err := state.HaltedAt()
	require.NoError(t, err)
	require.Nil(t, halted, "an allowed fresh start halts nothing")
}

// A fresh start has no carried copy to grow: a working sample is its turn,
// and a pane that only reads ready for the whole wait fails.
func TestAwaitHandoffTurnForAFreshStart(t *testing.T) {
	shortHandoffVerifyWait(t, 50*time.Millisecond)
	shortHandoffBadFor(t, time.Hour)
	m, _, inst := handoffVerifyFixture(t)
	var held atomic.Bool
	probe := handoffTurnProbe{gen: agentTabGen(inst), held: held.Load}
	outcome, _ := m.awaitHandoffTurn(context.Background(), inst, probe)
	require.Equal(t, handoffVerified, outcome, "a working pane")
	inst.SetStatusForTest(session.Ready)
	outcome, failure := m.awaitHandoffTurn(context.Background(), inst, probe)
	require.Equal(t, handoffVerifyFailed, outcome, "ready for the whole wait, no turn")
	require.Equal(t, verifyNoTurn, failure.code)
}

// A verified move writes moved and goal-not-copied; a failed one writes
// move-failed with its check's code and halts the mover under the default
// on_failure.
func TestFinishHandoffVerifyRows(t *testing.T) {
	m, repoID, inst := handoffVerifyFixture(t)
	swap := &autoAccountSwap{agent: tmux.ProgramCodex, to: "work", previousAccount: "old", engine: true}

	m.finishHandoffVerify(repoID, inst, swap, handoffMoveResult{conversation: "carried"}, nil)
	rows := handoffResultRows(t)
	require.Len(t, rows, 2)
	require.Equal(t, handoff.EventMoved, rows[0].Kind)
	require.Equal(t, "carried", rows[0].Params["conversation"])
	require.Equal(t, handoff.EventGoalNotCopied, rows[1].Kind)
	for _, r := range rows {
		require.Equal(t, "live", r.Mode)
		require.Equal(t, "old", r.From)
		require.Equal(t, "work", r.To)
	}

	m.finishHandoffVerify(repoID, inst, swap, handoffMoveResult{conversation: "carried"}, &handoffVerifyError{verifyTranscript, "the new account's copy lacks part of the conversation"})
	rows = handoffResultRows(t)
	require.Len(t, rows, 3)
	require.Equal(t, handoff.EventMoveFailed, rows[2].Kind)
	require.Equal(t, verifyTranscript, rows[2].ReasonCode)
	state, err := handoff.DefaultStore()
	require.NoError(t, err)
	halted, err := state.HaltedAt()
	require.NoError(t, err)
	require.NotNil(t, halted, "a move that did not verify halts the mover")
	require.Equal(t, handoff.HaltMoveFailed, halted.Reason)
}
