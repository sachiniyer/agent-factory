package ui

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// The rail truncates a pending kill's detail, so the tab carries all of it
// (#8381), whatever the row's liveness would have put there.
func TestTabPaneExplainsAPendingKill(t *testing.T) {
	log.Initialize(false)
	defer log.Close()

	inst, err := session.NewInstance(session.InstanceOptions{Title: "stuck", Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveLost)))
	assert.Empty(t, teardownFallback(inst))

	p := NewTabPane(previewFromInstance)
	p.SetSize(120, 30)
	show := func(tab int) string {
		require.NoError(t, p.UpdateContent(inst, tab))
		return p.String()
	}
	inst.MarkUserKilled()
	assert.Contains(t, show(0), "Tearing down session…", "nothing has failed yet")

	inst.ReconcileKillPending(&session.KillPendingData{
		Since: time.Now().Add(-12 * time.Hour), State: session.KillPendingFailing, Failures: 118,
		LastCause: "timed out", Remedy: "once you have confirmed its sandbox is gone, run `af x`",
	})
	for tab := range 2 {
		got := show(tab)
		assert.Contains(t, got, "Kill keeps failing · 118 failed attempts in 12h")
		assert.Contains(t, got, "Once you have confirmed its sandbox is gone, run `af x`.")
		assert.Contains(t, got, "Last failure: timed out")
	}
}
