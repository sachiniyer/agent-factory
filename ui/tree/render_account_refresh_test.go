package tree

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// An off-box session whose claude or codex account the daemon cannot refresh
// carries the broker's verdict on its row (#8340), under the same cross-surface
// prefix the web banner uses: "af account login required: …".
func TestInstanceRendererShowsAccountRefresh(t *testing.T) {
	const verdict = "login required: the provider no longer accepts the refresh token (HTTP 400, invalid_grant); log in again with af accounts login claude work"
	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "account-refresh", Title: "feature", Branch: "af-feature",
		Status: session.Running, Liveness: session.LiveRunning,
		Program: "claude", BackendType: "ssh", Account: "work",
		SetupHookFailed: "entry 1 failed: exit status 3",
		AccountRefresh:  verdict,
	})
	require.NoError(t, err)
	assert.Equal(t, verdict, inst.AccountRefresh())

	r := NewInstanceRenderer()
	r.SetWidth(260)
	out := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.Contains(t, out, "af account login required: the provider no longer accepts the refresh token",
		"the verdict renders under the cross-surface prefix")
	assert.Contains(t, out, session.SetupHookFailedPrefix+"entry 1 failed", "and stacks with the other notices")

	// A row the broker has nothing to say about shows nothing.
	require.True(t, inst.ReconcileAccountRefresh(""))
	out = ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.NotContains(t, out, session.AccountRefreshPrefix)
}
