package tree

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// An off-box session's running setup (#5571 W2.6) leads the row detail, even
// unselected: how long it has run, the branch, then the last output line. It
// is static text, and it goes once the daemon reports the run over.
func TestInstanceRendererSetupRunningDetail(t *testing.T) {
	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "setup", Title: "feature", Branch: "af-feature",
		Status: session.Running, Liveness: session.LiveRunning,
		Program: "test", BackendType: "remote",
		SetupRunning: &session.SetupRunningData{
			Since:  time.Now().Add(-7 * time.Minute),
			Output: []string{"resolving deps", "compiling crate 12/40"},
		},
	})
	require.NoError(t, err)

	r := NewInstanceRenderer()
	r.SetWidth(120)
	out := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.Regexp(t, `setup running 7m · af-feature .*· compiling crate 12/40`, out)
	assert.NotRegexp(t, brailleFrame, out, "the detail is static text (#1766 discipline)")

	require.True(t, inst.ReconcileSetupRunning(nil))
	out = ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.NotContains(t, out, "setup running")
}
