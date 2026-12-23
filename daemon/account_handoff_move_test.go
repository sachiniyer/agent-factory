package daemon

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/session"
)

// An engine move is counted before teardown and keeps its credit when it is
// refused later; one that did not land is recorded on the rails: every
// candidate refused or a move that went back to its own account backs off, a
// failure before the move started records nothing, and any other failure
// halts under the default on_failure.
func TestHandoffMoveRailsWriters(t *testing.T) {
	m, repo, inst, _ := newAutoResumeManager(t, "", false, "continue", time.Now().Add(time.Hour))
	key := stableSessionKey(repo, inst)
	rails, err := handoff.DefaultRailsStore()
	require.NoError(t, err)
	state, err := handoff.DefaultStore()
	require.NoError(t, err)

	require.NoError(t, m.countHandoffMove(repo, inst, &autoAccountSwap{agent: "codex", to: "work"}))
	got, err := rails.Load()
	require.NoError(t, err)
	require.Empty(t, got.RecentMoves, "only an engine move is counted")
	swap := &autoAccountSwap{agent: "codex", to: "work", engine: true}
	require.NoError(t, m.countHandoffMove(repo, inst, swap))
	require.True(t, swap.counted)

	m.recordHandoffMoveOutcome(repo, inst, errors.New("the session is not blocked on a usage limit"), false)
	got, err = rails.Load()
	require.NoError(t, err)
	require.Len(t, got.RecentMoves, 1, "a move refused after its count keeps the credit")
	require.Equal(t, key, got.RecentMoves[0].SessionKey)
	require.Empty(t, got.RefusedUntil, "a move that never started records nothing")
	halted, err := state.HaltedAt()
	require.NoError(t, err)
	require.Nil(t, halted)

	for name, moveErr := range map[string]error{
		"every candidate refused": fmt.Errorf("admission: %w", &handoffRefusedError{errors.New("no carry")}),
		"went back to its own":    fmt.Errorf("did not move: %w", &carryRevertedError{err: errors.New("copy failed")}),
	} {
		_, err := rails.ClearRefused("")
		require.NoError(t, err)
		m.recordHandoffMoveOutcome(repo, inst, moveErr, true)
		got, err = rails.Load()
		require.NoError(t, err)
		require.True(t, got.RefusedUntil[key].After(time.Now().Add(time.Hour)), "%s: backoff %v", name, got.RefusedUntil)
	}

	m.recordHandoffMoveOutcome(repo, inst, errors.New("the replacement never became ready"), true)
	halted, err = state.HaltedAt()
	require.NoError(t, err)
	require.NotNil(t, halted)
	require.Equal(t, handoff.HaltMoveFailed, halted.Reason)
	require.Equal(t, key, halted.SessionKey, "the halt names the session to settle")
	require.Equal(t, inst.Title, halted.Title)
}

// Only an engine move, or the recovery of a swap that recorded require_carry,
// reaches the rails.
func TestHandoffMoveResumeIsOnlyAnEngineMove(t *testing.T) {
	_, _, inst, _ := newAutoResumeManager(t, "", false, "continue", time.Now().Add(time.Hour))
	require.False(t, handoffMoveResume(inst, nil))
	require.False(t, handoffMoveResume(inst, &autoAccountSwap{to: "work"}))
	require.True(t, handoffMoveResume(inst, &autoAccountSwap{to: "work", engine: true}))
	inst.ReconcileAccountHandoffSnapshot("work", "claude", true, &session.AccountSwapData{
		To: "work", RequireCarry: &session.AccountSwapOrigin{Auto: true},
	})
	require.True(t, handoffMoveResume(inst, committedAccountSwap(inst)), "a require_carry recovery")
}
