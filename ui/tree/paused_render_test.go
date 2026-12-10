package tree

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// The pause markers (#5571 W11) follow the unreachable marker's discipline:
// STATIC text at full contrast — the sandbox is deliberately suspended, not
// gone — and the pause detail leads the row because it explains why nothing
// on it is moving. "resuming" wins the prefix while the wake is in flight so
// the row says which way the state is moving.
func TestInstanceRendererPausedMarkerAndDetail(t *testing.T) {
	inst, err := session.NewInstance(session.InstanceOptions{
		Title: "feature", Path: t.TempDir(), Program: "test",
	})
	require.NoError(t, err)
	inst.SetBackend(&session.HookBackend{})
	inst.SetStartedForTest(true)
	require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveReady)))

	r := NewInstanceRenderer()
	r.SetWidth(100)

	out := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.NotContains(t, out, "[paused]",
		"an unpaused remote row must not carry the marker")

	inst.ReconcilePaused(&session.PausedData{Since: time.Now().Add(-4 * time.Minute), Reason: "idle for 15m"})
	out = ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.Contains(t, out, "[paused] [remote] feature",
		"a paused row carries the static marker beside the [remote] badge")
	assert.Contains(t, out, "paused 4m ago",
		"the pause detail names how long the sandbox has slept")
	assert.Contains(t, out, "idle for 15m",
		"the detail carries the recorded reason")
	assert.NotRegexp(t, brailleFrame, out,
		"the marker is static text — no animated frame may appear (#1766 discipline)")
}

func TestInstanceRendererResumingMarkerWinsThePrefix(t *testing.T) {
	inst, err := session.NewInstance(session.InstanceOptions{
		Title: "feature", Path: t.TempDir(), Program: "test",
	})
	require.NoError(t, err)
	inst.SetBackend(&session.HookBackend{})
	inst.SetStartedForTest(true)
	require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveReady)))
	inst.ReconcilePaused(&session.PausedData{Since: time.Now().Add(-4 * time.Minute), Reason: "idle for 15m"})
	inst.ReconcileResuming(true)

	r := NewInstanceRenderer()
	r.SetWidth(100)
	out := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.Contains(t, out, "[resuming] [remote] feature",
		"the in-flight wake outranks the settled pause marker")
	assert.NotContains(t, out, "[paused]",
		"a resuming row never shows the stale marker beside it")
	assert.Contains(t, out, "resuming paused sandbox",
		"the detail names the transition, not the stale reason")
	assert.NotRegexp(t, brailleFrame, out,
		"even the transition marker is static text")
}

func TestInstanceRendererPausedDetailOutranksOutageAndIdle(t *testing.T) {
	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "paused-detail", Title: "feature", Branch: "af-feature",
		Status: session.Lost, Liveness: session.LiveLost,
		Program: "test", BackendType: "remote",
		Paused: &session.PausedData{
			Since:  time.Now().Add(-9 * time.Minute),
			Reason: "idle for 15m",
		},
	})
	require.NoError(t, err)

	r := NewInstanceRenderer()
	r.SetWidth(120)
	out := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.Contains(t, out, "[paused]",
		"the marker renders even on a row that cannot be re-confirmed now")
	assert.Contains(t, out, "paused 9m ago · idle for 15m · af-feature",
		"the pause detail leads and the branch trails it")
	assert.NotContains(t, out, "[unreachable]",
		"the deliberate pause replaces the outage story — they never both lead")
}
