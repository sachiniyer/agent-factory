package daemon

import (
	"errors"
	"testing"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/require"
)

// unreachableTmuxBackend turns the local probe's "no answer" into probeUnknown:
// an unreachable agent server is an error, never an absence — the arm the fix
// must keep silent (an ambiguous probe keeps today's behaviour).
type unreachableTmuxBackend struct {
	*session.FakeBackend
}

func (unreachableTmuxBackend) IsAlive(*session.Instance) (bool, error) {
	return false, errors.New("agent server unreachable")
}

// TestRefreshStatuses_PausedDeathLeavesTheLiveProjection is the NOT-BLIND half
// of #8024: a conclusive absence answer is observed and recorded Lost by the
// same poll tick whose pause skip used to hide it — and the record lands
// durably so a restart converges to Lost instead of reloading the blind
// Ready.
func TestRefreshStatuses_PausedDeathLeavesTheLiveProjection(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, "attached-dead", deadTmuxBackend{session.NewFakeBackend()}, true, session.Running)
	manager.PauseStatusPollFor(repoID, "attached-dead", inst.ID, "tui")

	manager.RefreshStatuses()

	require.Equal(t, session.LiveLost, inst.GetLiveness(),
		"a conclusive absence must be recorded Lost under the pause")
	saved := persistedInstanceByTitle(t, repoID, "attached-dead")
	require.Equal(t, session.LiveLost, saved.Liveness,
		"the durable record must carry the death so a restart cannot reload the blind Ready")
}

// TestRefreshStatuses_PausedLiveInstanceUntouched is the no-regression half:
// an answered-alive probe leaves the paused row exactly where the skip kept
// it — the observation never rewrites what is still running.
func TestRefreshStatuses_PausedLiveInstanceUntouched(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, "attached-live", session.NewFakeBackend(), true, session.Running)
	manager.PauseStatusPollFor(repoID, "attached-live", inst.ID, "tui")

	manager.RefreshStatuses()

	require.Equal(t, session.LiveRunning, inst.GetLiveness(),
		"a live answer must not disturb the paused row's liveness")
}

// TestRefreshStatuses_PausedAmbiguousProbeKeepsBlindness pins the
// unanswered/ambiguous arm: probeUnknown leaves the row untouched — only a
// conclusive answer may move it, so a wedged transport never feeds
// RestoreLostSessions a session the user is attached to (#1794).
func TestRefreshStatuses_PausedAmbiguousProbeKeepsBlindness(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, "attached-wedged", unreachableTmuxBackend{session.NewFakeBackend()}, true, session.Running)
	manager.PauseStatusPollFor(repoID, "attached-wedged", inst.ID, "tui")

	manager.RefreshStatuses()

	require.Equal(t, session.LiveRunning, inst.GetLiveness(),
		"an ambiguous probe must keep the row — never guess a death")
}

// TestNotePausedRuntimeGoneYieldsToAFenceAndToItself pins the two cheap
// guards: a row under an in-flight op belongs to that op's writer, a
// not-started row is the wedge's own territory, and a row already recorded
// dead has nothing left to converge.
func TestNotePausedRuntimeGoneYieldsToAFenceAndToItself(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, "fenced", deadTmuxBackend{session.NewFakeBackend()}, true, session.Running)
	key := daemonInstanceKey(repoID, "fenced")
	inst.SetInFlightOpForTest(session.OpReplacing)
	require.False(t, manager.notePausedRuntimeGone(repoID, key, inst),
		"an in-flight op owns the row — the paused observation must not race it")
	require.Equal(t, session.LiveRunning, inst.GetLiveness())

	m2, repoID2, repoPath2 := newStatusTestManager(t)
	inst2 := registerStarted(t, m2, repoID2, repoPath2, "unstarted", deadTmuxBackend{session.NewFakeBackend()}, false, session.Running)
	require.False(t, m2.notePausedRuntimeGone(repoID2, daemonInstanceKey(repoID2, "unstarted"), inst2),
		"a not-started row is the wedge's own territory — untouched")
	require.Equal(t, session.LiveRunning, inst2.GetLiveness())

	m3, repoID3, repoPath3 := newStatusTestManager(t)
	inst3 := registerStarted(t, m3, repoID3, repoPath3, "converged", deadTmuxBackend{session.NewFakeBackend()}, true, session.Running)
	key3 := daemonInstanceKey(repoID3, "converged")
	require.True(t, m3.notePausedRuntimeGone(repoID3, key3, inst3))
	require.Equal(t, session.LiveLost, inst3.GetLiveness())
	before := persistedInstanceByTitle(t, repoID3, "converged")
	require.True(t, m3.notePausedRuntimeGone(repoID3, key3, inst3),
		"a second observation on a converged row is a no-op")
	require.Equal(t, before.UpdatedAt, persistedInstanceByTitle(t, repoID3, "converged").UpdatedAt,
		"the no-op arm must not rewrite the durable record")
}
