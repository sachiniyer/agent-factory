package session

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/move"
)

// #8656: the move record survives a load and a save, so a restarted daemon can
// finish or undo the move it describes.
func TestMoveRecordRoundTripsThroughStorage(t *testing.T) {
	rec := &MoveRecord{To: "remote", Phase: move.PhaseStarting, StartedAt: time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)}
	data := InstanceData{
		ID: "s1", Title: "t", Path: t.TempDir(), Status: Archived, BackendType: "local",
		Worktree: GitWorktreeData{RepoPath: "/r", WorktreePath: "/r/wt"},
		Move:     rec,
	}
	raw, err := json.Marshal(data)
	require.NoError(t, err)
	var decoded InstanceData
	require.NoError(t, json.Unmarshal(raw, &decoded))
	inst, err := FromInstanceData(decoded)
	require.NoError(t, err)
	got := inst.ToInstanceData().Move
	require.Equal(t, rec, got)
	got.Phase = move.PhaseCommitted
	require.Equal(t, move.PhaseStarting, inst.ToInstanceData().Move.Phase, "the row hands out a copy")

	data.Move = nil
	raw, err = json.Marshal(data)
	require.NoError(t, err)
	require.NotContains(t, string(raw), `"move"`, "absent on every row that is not moving")
}
