package session

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func newTerminalSwapInstance(t *testing.T) *Instance {
	t.Helper()
	inst, err := NewInstance(InstanceOptions{Title: "swap", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.Account = "work"
	inst.pendingAccountSwap = &AccountSwapData{Manual: true, Mission: "finish it", From: "old", To: "work"}
	return inst
}

// TestNoteCommittedAccountSwapRecoveryFailureCountsOnlyTheNamedSwap pins the
// #8498 budget's bookkeeping: each failure is charged to the exact pending
// transaction, a stale caller naming another swap charges nothing, and the
// count is part of the durable record.
func TestNoteCommittedAccountSwapRecoveryFailureCountsOnlyTheNamedSwap(t *testing.T) {
	inst := newTerminalSwapInstance(t)

	n, ok := inst.NoteCommittedAccountSwapRecoveryFailure("old", "work")
	require.True(t, ok)
	require.Equal(t, 1, n)
	n, ok = inst.NoteCommittedAccountSwapRecoveryFailure("old", "work")
	require.True(t, ok)
	require.Equal(t, 2, n)

	_, ok = inst.NoteCommittedAccountSwapRecoveryFailure("old", "elsewhere")
	require.False(t, ok, "a stale retry must not charge a different swap")
	require.Equal(t, 2, inst.pendingAccountSwap.RecoveryFailures)

	raw, err := json.Marshal(cloneAccountSwapData(inst.pendingAccountSwap))
	require.NoError(t, err)
	require.Contains(t, string(raw), `"recovery_failures":2`)

	require.True(t, inst.FailCommittedAccountSwap("old", "work"))
	_, ok = inst.NoteCommittedAccountSwapRecoveryFailure("old", "work")
	require.False(t, ok, "a retired swap has nothing left to charge")
}

// TestFailCommittedAccountSwapRetiresOnlyTheNamedSwap pins the terminal
// retirement (#8498): the pending record and its launch plan go, the
// committed account stands, held task-run edges are released, and a stale
// caller cannot erase a later transaction.
func TestFailCommittedAccountSwapRetiresOnlyTheNamedSwap(t *testing.T) {
	inst := newTerminalSwapInstance(t)
	inst.accountSwapLaunch = &accountSwapLaunchPlan{}
	inst.taskRunIdleEdgeHeld = true
	inst.taskRunTurnGateHeld = true

	require.False(t, inst.FailCommittedAccountSwap("old", "elsewhere"))
	_, _, pending := inst.PendingAccountSwap()
	require.True(t, pending, "a stale caller must not retire a different swap")

	require.True(t, inst.FailCommittedAccountSwap("old", "work"))
	_, _, pending = inst.PendingAccountSwap()
	require.False(t, pending)
	require.Nil(t, inst.accountSwapLaunch, "the launch plan retires with the record")
	require.Equal(t, "work", inst.Account, "the committed account selection stands")
	require.False(t, inst.taskRunIdleEdgeHeld)
	require.False(t, inst.taskRunTurnGateHeld)
	require.False(t, inst.FailCommittedAccountSwap("old", "work"), "retiring twice is a no-op")
}

// TestLostRestoreFailureAccountSwapDidNotFinishDetail pins the #8498 kind:
// the row shows the sentence itself, not a restore give-up that never ran,
// and the kind is still the same restore-loop fence.
func TestLostRestoreFailureAccountSwapDidNotFinishDetail(t *testing.T) {
	inst, err := NewInstance(InstanceOptions{Title: "lost", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	msg := `account swap from claude account "old" to claude account "work" did not finish — its replacement failed 3 times`
	require.True(t, inst.SetLostRestoreFailureKind(3, errors.New(msg), LostRestoreFailureAccountSwapDidNotFinish))

	failure := inst.LostRestoreFailureSnapshot()
	require.NotNil(t, failure)
	require.Equal(t, LostRestoreFailureAccountSwapDidNotFinish, failure.Kind)
	require.Equal(t, msg, failure.Detail())
	require.True(t, inst.LifecycleView().LostRestoreGaveUp)
}
