package daemon

import (
	"context"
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

// The waiting check verifies on a turn, or on a session ready for the whole
// wait, and fails a session that hit a limit on the new account.
func TestAwaitHandoffTurnOutcomes(t *testing.T) {
	shortHandoffVerifyWait(t, 50*time.Millisecond)
	m, _, inst := handoffVerifyFixture(t)
	gen := agentTabGen(inst)

	outcome, failure := m.awaitHandoffTurn(context.Background(), inst, gen)
	require.Equal(t, handoffVerified, outcome, "a working session took up its turn: %v", failure)

	inst.SetStatusForTest(session.Ready)
	start := time.Now()
	outcome, _ = m.awaitHandoffTurn(context.Background(), inst, gen)
	require.Equal(t, handoffVerified, outcome)
	require.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond, "a ready session verifies only at the wait's end")

	inst.SetLimitReached(time.Now().Add(time.Hour))
	outcome, failure = m.awaitHandoffTurn(context.Background(), inst, gen)
	require.Equal(t, handoffVerifyFailed, outcome)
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
		outcome, failure := m.awaitHandoffTurn(context.Background(), inst, agentTabGen(inst))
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

	m.settleHandoffWait(repoID, inst, swap, got.outcome, got.failure)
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
	outcome, _ := m.awaitHandoffTurn(ctx, inst, agentTabGen(inst))
	require.Equal(t, handoffVerifyEnded, outcome)
}

// The instant checks refuse a move whose swap is still pending or whose agent
// did not resume the carried conversation.
func TestHandoffInstantChecks(t *testing.T) {
	_, _, inst := handoffVerifyFixture(t)
	swap := &autoAccountSwap{agent: tmux.ProgramCodex, to: "work", previousAccount: "old", engine: true,
		previousConversation: session.AgentConversationData{Agent: tmux.ProgramCodex, ID: "0199a213-81c0-7800-8aa1-bbab2a035a53"}}
	failure := handoffInstantChecks(inst, swap, session.HandoffConversation{Carried: false})
	require.NotNil(t, failure)
	require.Equal(t, verifyNotCarried, failure.code, "a move that started fresh did not carry")
	failure = handoffInstantChecks(inst, swap, session.HandoffConversation{Carried: true})
	require.NotNil(t, failure)
	require.Equal(t, verifyNotCarried, failure.code, "the agent tab holds no carried conversation")

	inst.ReconcileAccountHandoffSnapshot("work", tmux.ProgramCodex, true, &session.AccountSwapData{To: "work"})
	failure = handoffInstantChecks(inst, swap, session.HandoffConversation{Carried: true})
	require.NotNil(t, failure)
	require.Equal(t, verifyPendingSwap, failure.code)
}

// A verified move writes moved and goal-not-copied; a failed one writes
// move-failed with its check's code and halts the mover under the default
// on_failure.
func TestFinishHandoffVerifyRows(t *testing.T) {
	m, repoID, inst := handoffVerifyFixture(t)
	swap := &autoAccountSwap{agent: tmux.ProgramCodex, to: "work", previousAccount: "old", engine: true}

	m.finishHandoffVerify(repoID, inst, swap, nil)
	rows := handoffResultRows(t)
	require.Len(t, rows, 2)
	require.Equal(t, handoff.EventMoved, rows[0].Kind)
	require.Equal(t, handoff.EventGoalNotCopied, rows[1].Kind)
	for _, r := range rows {
		require.Equal(t, "live", r.Mode)
		require.Equal(t, "old", r.From)
		require.Equal(t, "work", r.To)
	}

	m.finishHandoffVerify(repoID, inst, swap, &handoffVerifyError{verifyTranscript, "the new account's copy lacks part of the conversation"})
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
