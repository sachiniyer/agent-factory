package daemon

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/require"
)

// TestSwapUndeliveredDecide pins each rule of the #8999 notice as a pure
// decision.
func TestSwapUndeliveredDecide(t *testing.T) {
	start := time.Date(2027, 1, 2, 11, 29, 41, 0, time.UTC)
	swap := session.UndeliveredAccountSwap{From: "work", To: "personal", StartedAt: start}
	due := start.Add(swapUndeliveredNoticeAfter)
	raised := swap
	raised.NoticeRaised = true
	ours := &session.Attention{Reason: "x", SetAt: due, Origin: session.AttentionOriginSwapUndelivered}
	agents := &session.Attention{Reason: "the agent asks"}

	cases := []struct {
		name      string
		swap      session.UndeliveredAccountSwap
		pending   bool
		limited   bool
		dead      bool
		attention *session.Attention
		now       time.Time
		want      swapUndeliveredAction
	}{
		{"no swap, nothing of ours", session.UndeliveredAccountSwap{}, false, false, false, nil, due, swapUndeliveredNone},
		{"not yet due", swap, true, false, false, nil, due.Add(-time.Second), swapUndeliveredNone},
		{"due raises", swap, true, false, false, nil, due, swapUndeliveredRaise},
		{"raised once, dismissed: never again", raised, true, false, false, nil, due.Add(time.Hour), swapUndeliveredNone},
		{"raised and still up", raised, true, false, false, ours, due.Add(time.Hour), swapUndeliveredNone},
		{"waiting at a usage limit never raises", swap, true, true, false, nil, due.Add(time.Hour), swapUndeliveredNone},
		{"a limit after the raise clears it", raised, true, true, false, ours, due.Add(time.Hour), swapUndeliveredClear},
		{"delivered or retired swap clears it", session.UndeliveredAccountSwap{}, false, false, false, ours, due, swapUndeliveredClear},
		{"a new swap clears the last one's notice", swap, true, false, false, ours, due.Add(-time.Minute), swapUndeliveredClear},
		{"another request on the row is left alone", swap, true, false, false, agents, due, swapUndeliveredNone},
		{"a row that can't take attention: nothing", swap, true, false, true, nil, due, swapUndeliveredNone},
		{"nor is a notice cleared there", raised, false, false, true, ours, due, swapUndeliveredNone},
		{"another request is never cleared", session.UndeliveredAccountSwap{}, false, false, false, agents, due, swapUndeliveredNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, swapUndeliveredDecide(tc.swap, tc.pending, tc.limited, !tc.dead, tc.attention, tc.now))
		})
	}
}

// undeliveredSwapClock pins nowFunc relative to the swap's real start stamp
// and returns a setter for the offset from it.
func undeliveredSwapClock(t *testing.T, inst *session.Instance) func(time.Duration) {
	t.Helper()
	swap, ok := inst.PendingUndeliveredAccountSwap(time.Now())
	require.True(t, ok, "the fixture must hold a committed, undelivered swap")
	cur := swap.StartedAt
	prev := nowFunc
	nowFunc = func() time.Time { return cur }
	t.Cleanup(func() { nowFunc = prev })
	return func(d time.Duration) { cur = swap.StartedAt.Add(d) }
}

// TestNoteSwapUndelivered_RaisesOnceAndClearsWhenSwapEnds walks the #8999 row:
// a committed manual swap whose message never landed sits ready. The notice
// goes up once at the bound, names both accounts and the command that
// finishes the switch, is durable, is not raised again after a dismissal or a
// restart, and comes down by itself when the swap ends.
func TestNoteSwapUndelivered_RaisesOnceAndClearsWhenSwapEnds(t *testing.T) {
	m, repo, inst, _ := pendingSwapReadyFixture(t, true)
	at := undeliveredSwapClock(t, inst)

	at(swapUndeliveredNoticeAfter - time.Second)
	m.noteSwapUndelivered(repo, inst)
	require.Nil(t, inst.Attention(), "a swap still inside its bound is not flagged")

	at(swapUndeliveredNoticeAfter)
	m.noteSwapUndelivered(repo, inst)
	a := inst.Attention()
	require.NotNil(t, a, "an undelivered swap past its bound raises a notice")
	require.Equal(t, session.AttentionOriginSwapUndelivered, a.Origin)
	require.Contains(t, a.Reason, `"work"`)
	require.Contains(t, a.Reason, `"personal"`)
	require.Contains(t, a.Reason, "af sessions handoff --account personal")
	saved := persistedInstanceByTitle(t, repo, inst.Title)
	require.NotNil(t, saved.Attention, "the notice is persisted")
	require.NotNil(t, saved.PendingAccountSwap)
	require.True(t, saved.PendingAccountSwap.UndeliveredNoticeRaised, "the once-mark is persisted with it")

	// The user dismisses it: it stays down.
	_, cleared := inst.ClearAttention(a.SetAt)
	require.True(t, cleared)
	at(swapUndeliveredNoticeAfter + time.Hour)
	m.noteSwapUndelivered(repo, inst)
	require.Nil(t, inst.Attention(), "a dismissed notice is not raised again for the same swap")

	// A restarted daemon reads the swap back with its mark: still no repeat.
	swap, ok := inst.PendingUndeliveredAccountSwap(nowFunc())
	require.True(t, ok)
	require.True(t, swap.NoticeRaised)
	require.Equal(t, swapUndeliveredNone,
		swapUndeliveredDecide(swap, true, false, true, nil, nowFunc()),
		"the durable mark, not daemon memory, keeps it to one notice")

	// Raise it again by hand (as if never dismissed), then end the swap.
	require.True(t, inst.SetAccountSwapUndeliveredNoticeRaised(swap.From, swap.To, false))
	m.noteSwapUndelivered(repo, inst)
	require.NotNil(t, inst.Attention())
	require.True(t, inst.ClearPendingAccountSwap(swap.From, swap.To))
	m.noteSwapUndelivered(repo, inst)
	require.Nil(t, inst.Attention(), "the notice clears by itself once the swap ends")
	require.Nil(t, persistedInstanceByTitle(t, repo, inst.Title).Attention)
}

// TestNoteSwapUndelivered_LeavesAgentRequestAlone: a request the agent raised
// is never replaced or cleared by the notice.
func TestNoteSwapUndelivered_LeavesAgentRequestAlone(t *testing.T) {
	m, repo, inst, _ := pendingSwapReadyFixture(t, true)
	at := undeliveredSwapClock(t, inst)
	_, err := inst.SetAttention("the agent asks", nowFunc())
	require.NoError(t, err)

	at(swapUndeliveredNoticeAfter + time.Minute)
	m.noteSwapUndelivered(repo, inst)
	a := inst.Attention()
	require.NotNil(t, a)
	require.Empty(t, a.Origin, "the agent's own request stays on the row")
	swap, _ := inst.PendingUndeliveredAccountSwap(nowFunc())
	require.False(t, swap.NoticeRaised, "the notice is still owed once the row is free")
}

// TestRefreshStatus_RaisesSwapUndelivered pins the wiring: the ordinary poll
// of a row with a committed, undelivered swap raises the notice.
func TestRefreshStatus_RaisesSwapUndelivered(t *testing.T) {
	m, repo, inst, _ := pendingSwapReadyFixture(t, true)
	at := undeliveredSwapClock(t, inst)
	at(swapUndeliveredNoticeAfter)

	m.refreshInstanceStatus(repo, inst)

	a := inst.Attention()
	require.NotNil(t, a)
	require.Equal(t, session.AttentionOriginSwapUndelivered, a.Origin)
}

// TestSwapUndeliveredReason offers marking the message delivered only for an
// ambiguous verdict, the one af accepts that attestation for.
func TestSwapUndeliveredReason(t *testing.T) {
	swap := session.UndeliveredAccountSwap{From: "work", To: "personal"}
	for _, status := range []session.PromptDeliveryStatus{"", session.PromptNotDelivered} {
		swap.DeliveryStatus = status
		reason := swapUndeliveredReason("lane", "claude", swap)
		require.Contains(t, reason, "af sessions handoff --account personal")
		require.NotContains(t, reason, "--delivered", "verdict %q: af would refuse the attestation", status)
	}
	swap.DeliveryStatus = session.PromptCouldNotConfirm
	reason := swapUndeliveredReason("lane", "claude", swap)
	require.Contains(t, reason, "--delivered")
	require.Contains(t, reason, "af sessions handoff --account personal")
	require.LessOrEqual(t, len([]rune(reason)), session.MaxAttentionReasonLen)
}
