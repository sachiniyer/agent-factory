package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReconcileArchivedWorkspace is the focused unit guard for the mirror the
// in-place snapshot reconcile (app/sync_update.go) applies so the kill
// confirmation can re-derive the W8.5 "archived without pushing" warning for a
// row archived by ANOTHER client mid-dialog (#5571 W8.5). FromInstanceData
// applies the field on cold start / project switch; this method is the reachable
// leg for a row already open in the running client — its set, idempotent,
// push-retire, and nil-clear behaviors.
func TestReconcileArchivedWorkspace(t *testing.T) {
	inst, err := NewInstance(InstanceOptions{Title: "worker", Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)

	// nil -> nil: no change (a live row carries no preserved-workspace record).
	require.False(t, inst.ReconcileArchivedWorkspace(nil), "nil -> nil is a no-op")
	require.Nil(t, inst.ArchivedWorkspace())

	// A preserved, unpushed workspace record is mirrored in place.
	w := &ArchivedWorkspaceData{Host: "box1", Dir: "/remote/af-sessions/worker", Pushed: false}
	require.True(t, inst.ReconcileArchivedWorkspace(w), "nil -> record is a change")
	got := inst.ArchivedWorkspace()
	require.NotNil(t, got)
	assert.Equal(t, "box1", got.Host)
	assert.Equal(t, "/remote/af-sessions/worker", got.Dir)
	assert.False(t, got.Pushed)

	// The mirror hands out a clone: mutating the snapshot arg or the read-back
	// copy must not rewrite the row.
	w.Dir = "elsewhere"
	assert.Equal(t, "/remote/af-sessions/worker", inst.ArchivedWorkspace().Dir,
		"the row does not alias the snapshot slice it was handed")
	inst.ArchivedWorkspace().Dir = "tampered"
	assert.Equal(t, "/remote/af-sessions/worker", inst.ArchivedWorkspace().Dir,
		"the accessor hands out a copy")

	// An identical record is idempotent (no spurious change / churn on a repeat
	// snapshot carrying the same data).
	again := &ArchivedWorkspaceData{Host: "box1", Dir: "/remote/af-sessions/worker", Pushed: false}
	require.False(t, inst.ReconcileArchivedWorkspace(again), "an identical record is a no-op")

	// A push retire (the daemon reports the branch was pushed) updates in place
	// so the W8.5 warning correctly no longer applies after a push.
	pushed := &ArchivedWorkspaceData{Pushed: true, Branch: "af/worker"}
	require.True(t, inst.ReconcileArchivedWorkspace(pushed), "a push retire is a change")
	got = inst.ArchivedWorkspace()
	require.NotNil(t, got)
	assert.True(t, got.Pushed, "the push retire is mirrored in place")
	assert.Equal(t, "af/worker", got.Branch)
	assert.Empty(t, got.Dir, "the pushed record names no preserved dir")

	// nil clears a stale record, matching the daemon's own clear on push/restore.
	require.True(t, inst.ReconcileArchivedWorkspace(nil), "record -> nil is a change (clear)")
	require.Nil(t, inst.ArchivedWorkspace())
}
