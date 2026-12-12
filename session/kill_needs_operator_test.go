package session

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #8265, #8381: a refusal is reported when its cause first appears, not on every
// attempt and not at every backoff step. Simulate thirty minutes of one-second
// polls against one stuck kill.
func TestCleanupRetryReportsEachCauseOnce(t *testing.T) {
	var retry CleanupRetry
	now := time.Unix(1_800_000_000, 0)

	attempts, reports := 0, 0
	for i := 0; i < 1800; i++ {
		if retry.Due(now) {
			attempts++
			// A nonce, a duration and a local port differ on every attempt.
			err := fmt.Errorf("reap af-sandbox-reaped-%032x: dial 10.0.0.1:%d->10.0.0.2:22 timed out after %ds", i, 40000+i, i+1)
			if _, report := retry.RecordFailure(now, err); report {
				reports++
			}
		}
		now = now.Add(time.Second)
	}
	require.Greater(t, attempts, 6, "the schedule must still attempt while it backs off")
	assert.Equal(t, 1, reports)

	_, report := retry.RecordFailure(now, errors.New("exit status 1"))
	assert.True(t, report, "a changed cause is heard")
	_, report = retry.RecordFailure(now, errors.New("exit status 2"))
	assert.True(t, report, "a status is the cause itself, not noise in it")
	_, report = retry.RecordFailure(now, errors.New("exit status 1"))
	assert.False(t, report, "alternating between known causes stays quiet")

	retry.Restart()
	require.True(t, retry.Due(now))
	assert.Zero(t, retry.Failures())
	_, report = retry.RecordFailure(now, errors.New("exit status 2"))
	assert.False(t, report, "a restarted schedule keeps what it already said")
}

func TestCauseLogIsBoundedAndForgetsOnReset(t *testing.T) {
	var logged causeLog
	for i := range causeLogMax + 1 {
		assert.True(t, logged.first(fmt.Sprintf("exit status %d", i)))
	}
	assert.Len(t, logged.seen, causeLogMax)
	assert.True(t, logged.first("exit status 0"), "the oldest cause made room")
	logged.reset()
	assert.True(t, logged.first("exit status 0"))
}

// KillCleanupNeedsOperator admits exactly the refusal classes that cannot heal:
// an unbuildable cleanup handle and a worktree-identity refusal. Everything
// else — the transient causes a retry exists for — must NOT mark.
func TestKillCleanupNeedsOperatorClassifies(t *testing.T) {
	assert.False(t, KillCleanupNeedsOperator(nil))
	assert.False(t, KillCleanupNeedsOperator(errors.New("host unreachable")))
	assert.False(t, KillCleanupNeedsOperator(fmt.Errorf("%w: dir removal failed", ErrWorkspaceStateUnknown)),
		"an unknown workspace state is retried, not marked")

	assert.True(t, KillCleanupNeedsOperator(fmt.Errorf("%w: no posture recorded", ErrCleanupHandleUnusable)))
	assert.True(t, KillCleanupNeedsOperator(
		git.WorktreeIdentityMismatchf("git registers it with branch %q", "refs/heads/other")))
	assert.True(t, KillCleanupNeedsOperator(
		fmt.Errorf("leaving the record in place: %w",
			git.WorktreeIdentityMismatchf("not provably this session's"))),
		"the sentinel must survive a wrap to be classified")
}

// The needs-operator mark round-trips through the durable record and is a
// copy-on-read field: mutating a returned mark must not touch the instance's.
func TestKillNeedsOperatorMarkRoundTripsThroughInstanceData(t *testing.T) {
	inst := &Instance{ID: "rec-1", Title: "stuck-kill"}

	require.Nil(t, inst.KillNeedsOperator(), "no mark before a needs-operator refusal")
	assert.False(t, inst.ClearKillNeedsOperator(), "nothing to clear")

	mark := NewKillNeedsOperatorData(
		git.WorktreeIdentityMismatchOccupantf("refs/heads/agent/other", "occupant refuses"),
		"/archived/path", time.Unix(1_800_000_000, 0))
	inst.SetKillNeedsOperator(mark)

	got := inst.KillNeedsOperator()
	require.NotNil(t, got)
	assert.Equal(t, KillNeedsOperatorIdentity, got.Kind)
	assert.Equal(t, "/archived/path", got.Path)
	assert.Equal(t, "refs/heads/agent/other", got.Occupant)
	assert.Equal(t, "occupant refuses", got.Refusal)

	// The durable copy carries it and restores it. A sandbox backend type
	// keeps FromInstanceData off the local-worktree restore path, which a
	// bare test row cannot satisfy.
	data := inst.ToInstanceData()
	require.NotNil(t, data.KillNeedsOperator)
	got.Refusal = "mutated copy"
	assert.NotEqual(t, "mutated copy", inst.KillNeedsOperator().Refusal,
		"the getter hands out a clone")
	restored, err := FromInstanceData(InstanceData{
		ID:                data.ID,
		Title:             data.Title,
		BackendType:       "docker",
		KillNeedsOperator: data.KillNeedsOperator,
	})
	require.NoError(t, err)
	require.NotNil(t, restored.KillNeedsOperator())
	assert.Equal(t, "occupant refuses", restored.KillNeedsOperator().Refusal)

	assert.True(t, inst.ClearKillNeedsOperator())
	assert.Nil(t, inst.KillNeedsOperator())
	assert.Nil(t, inst.ToInstanceData().KillNeedsOperator,
		"a cleared mark leaves no durable residue")
}

// A handle-class refusal marks Kind accordingly and carries no occupant.
func TestKillNeedsOperatorDataHandleKind(t *testing.T) {
	mark := NewKillNeedsOperatorData(
		fmt.Errorf("%w: reconnecting failed", ErrCleanupHandleUnusable), "", time.Now())
	assert.Equal(t, KillNeedsOperatorHandle, mark.Kind)
	assert.Empty(t, mark.Occupant)
}

// The stored refusal is rune-bounded so an absurd path cannot grow the row.
func TestKillNeedsOperatorDataBoundsTheRefusalText(t *testing.T) {
	long := make([]rune, killNeedsOperatorRefusalMaxRunes+500)
	for i := range long {
		long[i] = 'é'
	}
	mark := NewKillNeedsOperatorData(
		git.WorktreeIdentityMismatchf("%s", string(long)), "", time.Now())
	assert.Equal(t, killNeedsOperatorRefusalMaxRunes, len([]rune(mark.Refusal)))
}
