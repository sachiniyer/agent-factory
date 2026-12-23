package session

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/move"
)

func fullMoveRecord(p move.Phase) *MoveRecord {
	return &MoveRecord{
		Phase:     p,
		StartedAt: time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC),
		Source: MoveEndpoint{
			BackendType: "local",
			Worktree:    &GitWorktreeData{RepoPath: "/r", WorktreePath: "/r/wt", SessionName: "t", BranchName: "feat", BaseCommitSHA: "abc"},
		},
		Destination: MoveEndpoint{
			BackendType:    "remote",
			RuntimeCleanup: &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{DeleteCmd: "./delete.sh", Slug: "t-1"}},
		},
		Program:      "claude",
		Conversation: &AgentConversationData{Agent: "claude", ID: "conv-1"},
	}
}

// #8656: the record survives a load and a save in every phase, with everything
// a restart needs to undo or finish the move — the destination's cleanup
// identity and the source's worktree, backend, program and conversation.
func TestMoveRecordRoundTripsThroughStorage(t *testing.T) {
	for _, p := range []move.Phase{move.PhaseStopping, move.PhaseProvisioning, move.PhaseStarting, move.PhaseCommitted} {
		rec := fullMoveRecord(p)
		data := InstanceData{
			ID: "s1", Title: "t", Path: t.TempDir(), Status: Archived, BackendType: "local",
			Worktree: *rec.Source.Worktree,
			Move:     rec,
		}
		raw, err := json.Marshal(data)
		require.NoError(t, err)
		var decoded InstanceData
		require.NoError(t, json.Unmarshal(raw, &decoded))
		inst, err := FromInstanceData(decoded)
		require.NoError(t, err)
		got := inst.ToInstanceData().Move
		require.Equal(t, rec, got, p)
		a, err := got.Recovery()
		require.NoError(t, err, p)
		require.Equal(t, move.Recover(p), a, p)

		got.Source.Worktree.WorktreePath = "elsewhere"
		got.Destination.RuntimeCleanup.Hook.Slug = "other"
		again := inst.ToInstanceData().Move
		require.Equal(t, "/r/wt", again.Source.Worktree.WorktreePath, "the row hands out a copy")
		require.Equal(t, "t-1", again.Destination.RuntimeCleanup.Hook.Slug, "the row hands out a copy")
	}

	raw, err := json.Marshal(InstanceData{ID: "s1", Title: "t"})
	require.NoError(t, err)
	require.NotContains(t, string(raw), `"move"`, "absent on every row that is not moving")
}

// #8656: a restart acts only on a record that holds what the action needs, and
// checks the source before anything is reaped.
func TestMoveRecordRecoveryHoldsWhatItCannotAct(t *testing.T) {
	for name, tc := range map[string]struct {
		phase  move.Phase
		mutate func(*MoveRecord)
		want   string
	}{
		"no source worktree": {move.PhaseStarting, func(r *MoveRecord) { r.Source.Worktree = nil }, "cannot be restored where it was"},
		"no source branch":   {move.PhaseStopping, func(r *MoveRecord) { r.Source.Worktree.BranchName = "" }, "cannot be restored where it was"},
		"no cleanup identity": {move.PhaseProvisioning, func(r *MoveRecord) {
			r.Destination.RuntimeCleanup = nil
		}, "destination cannot be reaped"},
		"unknown backend":   {move.PhaseStarting, func(r *MoveRecord) { r.Source.BackendType = "" }, "no known backend"},
		"release no source": {move.PhaseCommitted, func(r *MoveRecord) { r.Source.Worktree = nil }, "cannot be released"},
		"newer phase":       {"verifying", func(*MoveRecord) {}, "newer af"},
	} {
		r := fullMoveRecord(tc.phase)
		tc.mutate(r)
		a, err := r.Recovery()
		require.Equal(t, move.ActionHold, a, name)
		require.ErrorContains(t, err, tc.want, name)
	}

	// A hook source is restored by its cleanup identity, a local destination
	// reaped by its worktree.
	r := fullMoveRecord(move.PhaseStarting)
	r.Source, r.Destination = r.Destination, r.Source
	a, err := r.Recovery()
	require.NoError(t, err)
	require.Equal(t, move.ActionReapThenResume, a)
}
