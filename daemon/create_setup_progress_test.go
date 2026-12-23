package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

func pendingRow(t *testing.T, m *Manager, repoID, title string) session.InstanceData {
	t.Helper()
	for _, d := range m.Snapshot(repoID) {
		if d.Title == title {
			return d
		}
	}
	t.Fatalf("no row %q in the snapshot", title)
	return session.InstanceData{}
}

// #5571 W2.6: while a create waits on readiness its row is only the pending
// projection, so the off-box setup running behind that wait has to show
// there — the case setup_running exists for. Once the create stops the
// mirror, nothing more is written over the projection it is about to settle.
func TestPendingCreateShowsSetupWhileTheCreateWaits(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst, err := session.NewInstance(session.InstanceOptions{Title: "slow", Path: repoPath, Program: "claude"})
	require.NoError(t, err)
	key := daemonInstanceKey(repoID, "slow")
	manager.mu.Lock()
	manager.pendingCreates[key] = session.InstanceData{ID: session.NewInstanceID(), Title: "slow", InFlightOp: session.OpCreating}
	manager.mu.Unlock()

	stop := manager.mirrorSetupIntoPendingCreate(key, inst)
	assert.Nil(t, pendingRow(t, manager, repoID, "slow").SetupRunning)

	end := inst.BeginSetupRunningForTest([]string{"npm ci"})
	running := pendingRow(t, manager, repoID, "slow").SetupRunning
	require.NotNil(t, running, "the snapshot shows the setup while the create still waits")
	assert.Equal(t, []string{"npm ci"}, running.Output)
	assert.Equal(t, session.OpCreating, pendingRow(t, manager, repoID, "slow").InFlightOp, "the row is still the pending create")

	end()
	assert.Nil(t, pendingRow(t, manager, repoID, "slow").SetupRunning, "a setup that ends before readiness stops showing")

	stop()
	inst.BeginSetupRunningForTest([]string{"after the create settled"})
	assert.Nil(t, pendingRow(t, manager, repoID, "slow").SetupRunning, "a stopped mirror writes nothing")
}
