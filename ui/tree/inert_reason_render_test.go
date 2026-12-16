package tree

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

func inertRow(t *testing.T, mutate func(*session.InstanceData)) *session.Instance {
	t.Helper()
	data := session.InstanceData{
		ID: "inert", Title: "feature", Branch: "af-feature",
		Status: session.Running, Liveness: session.LiveRunning,
		Program: "claude", BackendType: "ssh",
	}
	mutate(&data)
	inst, err := session.FromInstanceData(data)
	require.NoError(t, err)
	return inst
}

// An inert row says why Enter will refuse it, in the web hover title's words,
// before the keystroke (#8449 TP-10): on the selected row, and on the expanded
// row whose tab child holds the cursor (j/k stop on tabs, not titles). A
// collapsed unselected row shows no detail line at all, as before.
func TestInstanceRendererNamesInertReasonOnDetailLine(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*session.InstanceData)
		want   string
	}{
		{"startup unknown", func(d *session.InstanceData) { d.StartupStateUnknown = true },
			"cannot be opened · startup could not be confirmed"},
		{"account swap", func(d *session.InstanceData) {
			d.PendingAccountSwap = &session.AccountSwapData{From: "work", To: "home"}
		}, "cannot be opened · account swap in progress"},
	}
	r := NewInstanceRenderer()
	r.SetWidth(120)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst := inertRow(t, tc.mutate)
			require.Equal(t, session.LifecycleActionNone, inst.LifecycleAction())
			require.True(t, inst.CanKill())
			assert.Equal(t, tc.want, inst.InertReason())

			selected := ansiEscape.ReplaceAllString(r.Render(inst, 1, true, false, false), "")
			assert.Contains(t, selected, tc.want+" · af-feature", "the reason leads and the branch trails")
			assert.NotContains(t, selected, branchIcon+"-"+session.InertRowPrefix, "the ⎇ labels branches, not the reason")
			expanded := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, true), "")
			assert.Contains(t, expanded, tc.want, "the expanded row's detail line carries it too")
			collapsed := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
			assert.NotContains(t, collapsed, session.InertRowPrefix)
		})
	}
}

// An openable row says nothing of the kind.
func TestInstanceRendererOmitsInertReasonOnOpenableRow(t *testing.T) {
	inst := inertRow(t, func(*session.InstanceData) {})
	require.NotEqual(t, session.LifecycleActionNone, inst.LifecycleAction())
	assert.Empty(t, inst.InertReason())
	r := NewInstanceRenderer()
	r.SetWidth(120)
	out := ansiEscape.ReplaceAllString(r.Render(inst, 1, true, false, false), "")
	assert.False(t, strings.Contains(out, session.InertRowPrefix), out)
}
