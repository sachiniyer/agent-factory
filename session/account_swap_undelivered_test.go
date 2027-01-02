package session

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func undeliveredSwapTestInstance(t *testing.T) *Instance {
	t.Helper()
	inst := accountSwapTestInstance("claude")
	_, err := inst.SelectAccountForHandoff("ambient", "work", "claude", "claude", false, HandoffReasonManual, "", "continue the mission")
	require.NoError(t, err)
	inst.inFlightOp = OpNone
	return inst
}

// TestPendingUndeliveredAccountSwap pins what the #8999 notice reads: nothing
// before the replacement started, nothing once delivery is proved, and a
// clock for a record written before ReplacementStartedAt existed.
func TestPendingUndeliveredAccountSwap(t *testing.T) {
	inst := undeliveredSwapTestInstance(t)
	now := time.Date(2027, 1, 2, 11, 29, 41, 0, time.UTC)

	_, ok := inst.PendingUndeliveredAccountSwap(now)
	require.False(t, ok, "a swap whose replacement has not started has no message to owe yet")

	inst.pendingAccountSwap.ReplacementPanesStarted = true
	swap, ok := inst.PendingUndeliveredAccountSwap(now)
	require.True(t, ok)
	require.Equal(t, "ambient", swap.From)
	require.Equal(t, "work", swap.To)
	require.True(t, swap.StartedAt.Equal(now), "an older record's clock starts the first time it is read")
	again, _ := inst.PendingUndeliveredAccountSwap(now.Add(time.Minute))
	require.True(t, again.StartedAt.Equal(now), "the clock is stamped once")
	require.False(t, again.NoticeRaised)

	inst.pendingAccountSwap.MissionDeliveryStatus = PromptDelivered
	_, ok = inst.PendingUndeliveredAccountSwap(now)
	require.False(t, ok, "a delivered message owes no notice")
}

// TestAccountSwapUndeliveredNoticeRaisedIsDurable pins the once-per-swap mark:
// it binds to the exact swap, and it rides the row to disk, so a restarted
// daemon reads it back and does not raise the notice again.
func TestAccountSwapUndeliveredNoticeRaisedIsDurable(t *testing.T) {
	inst := undeliveredSwapTestInstance(t)
	inst.pendingAccountSwap.ReplacementPanesStarted = true
	started := time.Date(2027, 1, 2, 11, 29, 41, 0, time.UTC)
	_, _ = inst.PendingUndeliveredAccountSwap(started)

	require.False(t, inst.SetAccountSwapUndeliveredNoticeRaised("ambient", "other", true),
		"the mark binds to the pending swap only")
	require.True(t, inst.SetAccountSwapUndeliveredNoticeRaised("ambient", "work", true))

	raw, err := json.Marshal(inst.ToInstanceData())
	require.NoError(t, err)
	var loaded InstanceData
	require.NoError(t, json.Unmarshal(raw, &loaded))
	require.NotNil(t, loaded.PendingAccountSwap)
	require.True(t, loaded.PendingAccountSwap.UndeliveredNoticeRaised)
	require.True(t, loaded.PendingAccountSwap.ReplacementStartedAt.Equal(started))

	require.True(t, inst.SetAccountSwapUndeliveredNoticeRaised("ambient", "work", false), "a failed persist takes the mark back")
	swap, ok := inst.PendingUndeliveredAccountSwap(started)
	require.True(t, ok)
	require.False(t, swap.NoticeRaised)
}

// TestSwapUndeliveredAttentionSurvivesWork: the undelivered-handoff notice
// (#8999) is not settled by the agent working — a Running edge after a long
// idle spell, then Ready again — because work is no proof the message landed.
// Only the swap ending, a limit, or the user dismissing it takes it down.
func TestSwapUndeliveredAttentionSurvivesWork(t *testing.T) {
	advance := fakeAttentionClock(t)
	i := &Instance{Title: "w", liveness: LiveReady}
	_, err := i.SetOwnedAttention("switch not finished", AttentionOriginSwapUndelivered, time.Unix(1_000, 0))
	require.NoError(t, err)

	advance(attentionAnswerIdle)
	_, ok := i.AttentionAnsweredByWork(i.stateEpoch)
	require.False(t, ok, "work evidence does not settle an undelivered switch")
	moveLiveness(i, LiveRunning)
	require.True(t, i.HasAttention(), "nor does the Running edge")
	moveLiveness(i, LiveReady)
	a := i.Attention()
	require.NotNil(t, a, "the notice is still there once the agent is back at Ready")
	require.Equal(t, AttentionOriginSwapUndelivered, a.Origin)
}
