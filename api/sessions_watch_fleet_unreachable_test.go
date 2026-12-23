package api

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// #8672: the fleet form reports a confirmed outage as its own stop reason, on
// the same condition and with the same wording as the single-title form. An
// unconfirmed blip keeps the session working, and a session that answers again
// is watchable again: its next stop is a fresh edge.
func TestFleetWatcher_ConfirmedOutageIsReportedAsUnreachable(t *testing.T) {
	since := time.Date(2026, 12, 22, 23, 57, 43, 0, time.UTC)
	working := session.InstanceData{ID: "w", Title: "worker", Liveness: session.LiveRunning}

	blip := working
	blip.Unreachable = &session.UnreachableData{Since: since, Error: "connection reset"}

	confirmed := blip
	confirmed.UnreachableConfirmedAt = since.Add(time.Minute)

	recovered := working

	idle := working
	idle.Liveness = session.LiveReady

	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{working}), "baseline")
	require.Empty(t, w.observe([]session.InstanceData{blip}), "an unconfirmed blip must not stop the watch")

	events := w.observe([]session.InstanceData{confirmed})
	require.Len(t, events, 1)
	require.Equal(t, watchStopUnreachable, events[0].Reason)
	require.Equal(t, "unreachable", string(events[0].Reason), "the wire value is the contract")
	want, ok := unreachableDetail(confirmed)
	require.True(t, ok)
	require.Equal(t, want, events[0].Detail, "the fleet form uses the single-title wording")
	require.True(t, strings.Contains(events[0].Detail, "2026-12-22T23:57:43Z"), events[0].Detail)

	require.Empty(t, w.observe([]session.InstanceData{confirmed}), "the outage is one edge, not one per poll")
	require.Empty(t, w.observe([]session.InstanceData{recovered}), "answering again is not a stop")
	events = w.observe([]session.InstanceData{idle})
	require.Len(t, events, 1, "a recovered session is watchable again")
	require.Equal(t, watchStopIdle, events[0].Reason)

	// Kill intent still outranks the outage.
	killed := confirmed
	killed.UserKilled = true
	require.Equal(t, watchStopKilled, mustReason(classifyWatchStop(killed)))
}

// The single-title form keeps its exit on the same condition and wording.
func TestWatchForReady_ConfirmedOutageUsesTheSharedDetail(t *testing.T) {
	since := time.Date(2026, 12, 22, 23, 57, 43, 0, time.UTC)
	data := session.InstanceData{Title: "worker", Liveness: session.LiveRunning,
		Unreachable:            &session.UnreachableData{Since: since, Error: "connection reset"},
		UnreachableConfirmedAt: since.Add(time.Minute)}
	_, err := watchForReady(watchDeps{
		get:   func(string) (*session.InstanceData, error) { return &data, nil },
		now:   time.Now,
		sleep: func(time.Duration) {},
	}, "worker")
	detail, _ := unreachableDetail(data)
	require.EqualError(t, err, `session "worker" is unreachable: `+detail)
}

// A confirmation outlives a plain ClearUnreachable on purpose (the end mail
// waits for a real answer), so it counts only from its own outage onward. Drives
// the real session methods: confirmed, plain clear, a new blip (no stop),
// confirmed again (one stop, no second start mail), answered (one end mail).
func TestFleetWatcher_StaleConfirmationDoesNotStopANewBlip(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	inst, err := session.NewInstance(session.InstanceOptions{Title: "flappy", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.SetStartedForTest(true)
	require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveRunning)))
	single := func() error {
		_, err := watchForReady(watchDeps{
			get:     func(string) (*session.InstanceData, error) { d := inst.ToInstanceData(); return &d, nil },
			timeout: time.Nanosecond, now: time.Now, sleep: func(time.Duration) {},
		}, "flappy")
		return err
	}

	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{inst.ToInstanceData()}), "baseline")

	inst.SetUnreachable(errors.New("connection reset"))
	inst.ConfirmUnreachable()
	require.NotNil(t, inst.TakeOutageNotice(), "the start is mailed")
	events := w.observe([]session.InstanceData{inst.ToInstanceData()})
	require.Len(t, events, 1)
	require.Equal(t, watchStopUnreachable, events[0].Reason)

	// A skipped tick drops the flag but is no answer; a new blip follows.
	require.True(t, inst.ClearUnreachable())
	require.Empty(t, w.observe([]session.InstanceData{inst.ToInstanceData()}))
	time.Sleep(time.Millisecond)
	inst.SetUnreachable(errors.New("connection reset"))
	blip := inst.ToInstanceData()
	require.False(t, blip.UnreachableConfirmedAt.IsZero(), "fixture: the old confirmation is still on the row")
	require.Empty(t, w.observe([]session.InstanceData{blip}), "a new blip beside a stale confirmation does not stop the fleet watch")
	require.ErrorContains(t, single(), "timed out", "nor the single-title watch")

	inst.ConfirmUnreachable()
	require.Nil(t, inst.TakeOutageNotice(), "the re-confirmation owes no second start mail")
	events = w.observe([]session.InstanceData{inst.ToInstanceData()})
	require.Len(t, events, 1, "the confirmed outage is one stop")
	require.Equal(t, watchStopUnreachable, events[0].Reason)
	require.ErrorContains(t, single(), "is unreachable")

	_, gen := inst.AgentServerAtObservation()
	require.True(t, inst.ClearUnreachableAtObservation(gen))
	end := inst.TakeOutageNotice()
	require.NotNil(t, end)
	require.True(t, end.Ended, "the answer owes exactly one end mail")
	require.Nil(t, inst.TakeOutageNotice())
}

// Lost, Dead and Archived are af's own verdicts: a row carrying them beside a
// confirmed outage reports the verdict, in both forms, and --include-current
// keeps leaving archived rows out.
func TestConfirmedOutageNeverMasksAfsOwnVerdict(t *testing.T) {
	since := time.Date(2026, 12, 22, 23, 57, 43, 0, time.UTC)
	for _, tc := range []struct {
		liveness session.Liveness
		want     watchStopReason
	}{
		{session.LiveLost, watchStopLost},
		{session.LiveDead, watchStopDead},
		{session.LiveArchived, watchStopArchived},
	} {
		d := session.InstanceData{ID: "r", Title: "row", Liveness: tc.liveness,
			Unreachable:            &session.UnreachableData{Since: since, Error: "connection reset"},
			UnreachableConfirmedAt: since.Add(time.Minute)}
		require.Equal(t, tc.want, mustReason(classifyWatchStop(d)), session.LivenessName(tc.liveness))
		_, ok := unreachableDetail(d)
		require.False(t, ok, session.LivenessName(tc.liveness))
		if tc.liveness == session.LiveArchived {
			require.Empty(t, newFleetWatcher(true).observe([]session.InstanceData{d}),
				"--include-current still omits an archived row")
		}
	}
}
