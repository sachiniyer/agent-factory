package tree

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// A pending kill replaces what its out-of-date liveness says, on an unselected
// row too (#8381).
func TestInstanceRendererShowsAPendingKillInsteadOfItsLiveness(t *testing.T) {
	render := func(t *testing.T, liveness session.Liveness, pending *session.KillPendingData) string {
		t.Helper()
		inst, err := session.FromInstanceData(session.InstanceData{
			ID: "stuck", Title: "feature", Branch: "af-feature", BackendType: "remote", Program: "test",
			Liveness: liveness, UserKilled: true, KillPending: pending,
		})
		require.NoError(t, err)
		r := NewInstanceRenderer()
		r.SetWidth(240)
		return ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	}
	failing := &session.KillPendingData{
		Since: time.Now().Add(-12 * time.Hour), State: session.KillPendingFailing, Failures: 118,
		LastCause: "timed out", Remedy: "run `af x`",
	}

	for _, liveness := range []session.Liveness{session.LiveReady, session.LiveLost, session.LiveLimitReached} {
		out := render(t, liveness, failing)
		title := strings.TrimRight(strings.Split(out, "\n")[0], " ")
		assert.Contains(t, title, "[kill pending] [remote] feature")
		assert.True(t, strings.HasSuffix(title, strings.TrimSpace(deadIcon)), title)
		assert.Contains(t, out, "kill keeps failing · 118 failed attempts in 12h · run `af x` · timed out")
		assert.NotRegexp(t, brailleFrame, out)
	}
	assert.Contains(t, render(t, session.LiveLost, nil), "kill pending", "a tombstone from before the field still says so")

	archived := strings.TrimRight(strings.Split(render(t, session.LiveArchived, failing), "\n")[0], " ")
	assert.True(t, strings.HasSuffix(archived, strings.TrimSpace(archivedIcon)), "an archived row stays in its section")
}
