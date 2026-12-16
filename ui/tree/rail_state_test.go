package tree

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func railStateInstance(t *testing.T, live session.Liveness) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{
		Title: "worker", Path: t.TempDir(), Program: "claude",
	})
	require.NoError(t, err)
	require.NoError(t, inst.Transition(session.ObserveLiveness(live)))
	return inst
}

// TestRailStateOfMirrorsOperatorKind pins the filter's classifier to the
// web's operatorKind precedence (#8449 TP-2): attention, then any in-flight
// op, then the archive, the limit, broken, and idle for the rest — the same
// bucket the row's status glyph puts it in.
func TestRailStateOfMirrorsOperatorKind(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		live   session.Liveness
		mutate func(*testing.T, *session.Instance)
		want   RailState
	}{
		{name: "ready", live: session.LiveReady, want: RailStateIdle},
		{name: "running", live: session.LiveRunning, want: RailStateWorking},
		{name: "lost", live: session.LiveLost, want: RailStateBroken},
		{name: "dead", live: session.LiveDead, want: RailStateBroken},
		{name: "limit", live: session.LiveLimitReached, want: RailStateWaitingLimit},
		{name: "archived", live: session.LiveArchived, want: RailStateArchived},
		{name: "ready with an undelivered prompt", live: session.LiveReady,
			mutate: func(t *testing.T, i *session.Instance) {
				require.True(t, i.RecordPromptAttempt(session.PromptNotDelivered, time.Now().Add(-time.Hour)))
			}, want: RailStateBroken},
		{name: "ready asking for attention", live: session.LiveReady,
			mutate: func(t *testing.T, i *session.Instance) {
				_, err := i.SetAttention("which file?", time.Now())
				require.NoError(t, err)
			}, want: RailStateAttention},
		{name: "attention outranks working", live: session.LiveRunning,
			mutate: func(t *testing.T, i *session.Instance) {
				_, err := i.SetAttention("which file?", time.Now())
				require.NoError(t, err)
			}, want: RailStateAttention},
		{name: "an in-flight op reads working over a dead liveness", live: session.LiveDead,
			mutate: func(_ *testing.T, i *session.Instance) { i.SetInFlightOpForTest(session.OpRestoring) },
			want:   RailStateWorking},
		{name: "a pending kill reads broken", live: session.LiveRunning,
			mutate: func(_ *testing.T, i *session.Instance) { i.MarkUserKilled(); i.StampKillPending(time.Now()) },
			want:   RailStateBroken},
		{name: "a pending kill on an archived row stays archived", live: session.LiveArchived,
			mutate: func(_ *testing.T, i *session.Instance) { i.MarkUserKilled(); i.StampKillPending(time.Now()) },
			want:   RailStateArchived},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inst := railStateInstance(t, tc.live)
			if tc.mutate != nil {
				tc.mutate(t, inst)
			}
			assert.Equal(t, tc.want, RailStateOf(inst))
		})
	}
	assert.Equal(t, RailStateIdle, RailStateOf(nil))
}

// TestRailStatesAreLabelledInSentenceCase pins every state to a label of its
// own — the overlay row — so a state added to RailStates without one falls
// through to its raw key and fails here, not on screen.
func TestRailStatesAreLabelledInSentenceCase(t *testing.T) {
	t.Parallel()

	seen := map[string]bool{}
	for _, k := range RailStates() {
		label := k.Label()
		assert.NotEqual(t, string(k), label, "state %q has no label", k)
		assert.False(t, seen[label], "label %q is used twice", label)
		seen[label] = true
	}
	assert.Len(t, RailStates(), 6)
}
