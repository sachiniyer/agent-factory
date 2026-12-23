package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// #8672: a hook row already marked Lost whose probe goes unanswered no longer
// refuses outright. Restore runs the in-place recovery under the fence its Lost
// arm raised; only an answer heals the row, and nothing is ever replaced
// without --force-reap. The proven-dead restart itself is pinned in session
// (restart_agent_server_fence_test.go); these pin the daemon's door to it.

func (fx *hostWakeFixture) trackLost(t *testing.T, title string) *session.Instance {
	t.Helper()
	inst, reaps := fx.track(t, title)
	require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveLost)))
	t.Cleanup(func() {
		assert.Zero(t, reaps.Load(), "a Lost hook row is never reaped without --force-reap")
	})
	return inst
}

func TestRestoreOfALostHookRowRecoversItInPlaceOnceTheHostAnswers(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst := fx.trackLost(t, "lost-asleep")
	fx.allow(t)

	_, _, err := fx.m.RestoreSession(RestoreSessionRequest{Title: "lost-asleep", RepoID: fx.repoID})

	require.NoError(t, err)
	assert.Equal(t, 1, fx.resumes(t), "resume_cmd ran, as for any unexplained outage")
	assert.Equal(t, session.LiveRunning, inst.GetLiveness(), "the answer heals the Lost mark")
	assert.Equal(t, session.OpNone, inst.GetInFlightOp(), "the restore's fence is released")
	assert.False(t, inst.IsPaused())
	assert.False(t, fx.ran(t, "delete-ran.log"), "nothing is replaced")
	assert.Equal(t, session.LiveRunning, fx.storedRow(t, "lost-asleep").Liveness, "and the healed row is persisted")
}

func TestRestoreOfALostHookRowThatCannotBeRecoveredInPlaceRefusesAndKeepsIt(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst := fx.trackLost(t, "lost-asleep")

	_, _, err := fx.m.RestoreSession(RestoreSessionRequest{Title: "lost-asleep", RepoID: fx.repoID})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "af could not recover session \"lost-asleep\" in place")
	assert.Contains(t, err.Error(), "resume_cmd failed")
	assert.Contains(t, err.Error(), "replacing it would discard anything it has not pushed")
	assert.Contains(t, err.Error(), "Recovery guidance:", "the indeterminate arm's own guidance follows")
	assert.Equal(t, 1, fx.resumes(t))
	assert.Equal(t, session.LiveLost, inst.GetLiveness())
	assert.Equal(t, session.OpNone, inst.GetInFlightOp(), "the restore's fence is released")
	assert.False(t, fx.ran(t, "delete-ran.log"))
}

// --force-reap keeps its meaning: the in-place door is skipped and the
// indeterminate arm (behind the durable-branch guard) decides, as before.
func TestForceReapOfALostHookRowSkipsTheInPlaceDoor(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "lost-forced")
	require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveLost)))

	_, _, err := fx.m.RestoreSession(RestoreSessionRequest{Title: "lost-forced", RepoID: fx.repoID, ForceReap: true})

	if err != nil {
		assert.NotContains(t, err.Error(), "in place")
	}
	assert.Zero(t, fx.resumes(t), "no in-place recovery ran under --force-reap")
	assert.Equal(t, session.OpNone, inst.GetInFlightOp())
}
