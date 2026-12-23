package api

import (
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
