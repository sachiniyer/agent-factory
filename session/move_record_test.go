package session

import (
	"encoding/json"
	"reflect"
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
			TmuxName:    "af_t",
		},
		Destination: MoveEndpoint{
			BackendType:    "remote",
			RuntimeCleanup: &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{DeleteCmd: "./delete.sh", Slug: "t-1"}},
		},
		Program:      "claude",
		Conversation: &AgentConversationData{Agent: "claude", ID: "conv-1"},
		Held:         true,
		Branch:       &MoveBranchTip{Name: "feat", Before: "abc", Set: "def"},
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
		"no cleanup identity": {move.PhaseStarting, func(r *MoveRecord) {
			r.Destination.RuntimeCleanup, r.Branch = nil, nil
		}, "destination cannot be reaped"},
		"a branch tip but no worktree": {move.PhaseProvisioning.Back(), func(r *MoveRecord) {
			r.Source, r.Destination = r.Destination, MoveEndpoint{BackendType: "local"}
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

// #8656: a move refused after its provisioning phase was recorded but before the
// destination's identity was has made nothing, in either direction: the source
// resumes, and is never held with its agent stopped.
func TestMoveRecordResumesWhenNothingWasMade(t *testing.T) {
	out := fullMoveRecord(move.PhaseProvisioning)
	out.Destination.RuntimeCleanup, out.Branch = nil, nil
	back := fullMoveRecord(move.PhaseProvisioning.Back())
	back.Source, back.Destination, back.Branch = back.Destination, MoveEndpoint{BackendType: "local"}, nil
	for name, r := range map[string]*MoveRecord{"to a sandbox": out, "back to local": back} {
		a, err := r.Recovery()
		require.NoError(t, err, name)
		require.Equal(t, move.ActionResumeSource, a, name)
	}
	back.Source.RuntimeCleanup = nil
	a, err := back.Recovery()
	require.Equal(t, move.ActionHold, a, "a source that cannot be restored still holds")
	require.ErrorContains(t, err, "cannot be restored where it was")
}

// moveRecordClientFields is the decision, per field of the move record, on
// whether clients may see it (#8656). Everything else stays in storage: a field
// added to MoveRecord or MoveEndpoint fails TestMoveRecordForClients until it is
// listed here as shown or withheld.
var moveRecordClientFields = map[string]bool{
	"MoveRecord.Phase":            true,
	"MoveRecord.StartedAt":        true,
	"MoveRecord.Source":           true,
	"MoveRecord.Destination":      true,
	"MoveRecord.Program":          false,
	"MoveRecord.Conversation":     false,
	"MoveEndpoint.BackendType":    true,
	"MoveEndpoint.Worktree":       false,
	"MoveEndpoint.RuntimeCleanup": false,
	"MoveEndpoint.TmuxName":       false,
	"MoveRecord.Held":             true,
	"MoveRecord.Branch":           false,
}

// #8656 (Codex on 0ff0b16a): every client projection — the snapshot and events
// (ForClients), the disk fallback (ForClientRead) — shows that a move is in
// progress and its phase, and none of the worktrees, cleanup identities,
// program or conversation the record keeps in storage.
func TestMoveRecordForClients(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeOf(MoveRecord{}), reflect.TypeOf(MoveEndpoint{})} {
		for i := 0; i < typ.NumField(); i++ {
			name := typ.Name() + "." + typ.Field(i).Name
			_, decided := moveRecordClientFields[name]
			require.True(t, decided, "%s has no client-visibility decision in moveRecordClientFields", name)
		}
	}
	// Both endpoints filled completely, so every field is present to leak.
	full := fullMoveRecord(move.PhaseStarting)
	full.Source.RuntimeCleanup = &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{DeleteCmd: "./delete.sh", Slug: "src"}}
	full.Destination.Worktree = &GitWorktreeData{RepoPath: "/r", WorktreePath: "/private/dest"}
	full.Destination.TmuxName = "af_dest"
	requireAllSet(t, reflect.ValueOf(*full))

	data := InstanceData{ID: "s1", Title: "t", BackendType: "remote", Move: full}
	for name, got := range map[string]*MoveRecord{
		"ForClients":    data.ForClients().Move,
		"ForClientRead": data.ForClientRead().Move,
	} {
		require.NotNil(t, got, name)
		checkProjected(t, name, reflect.ValueOf(*got))
		require.Equal(t, move.PhaseStarting, got.Phase, name)
		require.Equal(t, "local", got.Source.BackendType, name)
		require.Equal(t, "remote", got.Destination.BackendType, name)
	}
	require.NotNil(t, full.Destination.RuntimeCleanup, "storage keeps the full record")
	require.Nil(t, InstanceData{}.ForClients().Move)
}

// requireAllSet fails when the fixture leaves a field zero, so a new field is
// populated (and therefore checked) rather than passing by being empty.
func requireAllSet(t *testing.T, v reflect.Value) {
	t.Helper()
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		require.False(t, f.IsZero(), "fullMoveRecord leaves %s.%s zero", v.Type().Name(), v.Type().Field(i).Name)
		if f.Type() == reflect.TypeOf(MoveEndpoint{}) {
			requireAllSet(t, f)
		}
	}
}

// checkProjected fails when a withheld field survives the projection.
func checkProjected(t *testing.T, proj string, v reflect.Value) {
	t.Helper()
	for i := 0; i < v.NumField(); i++ {
		name := v.Type().Name() + "." + v.Type().Field(i).Name
		f := v.Field(i)
		if !moveRecordClientFields[name] {
			require.True(t, f.IsZero(), "%s leaks %s", proj, name)
		} else if f.Type() == reflect.TypeOf(MoveEndpoint{}) {
			checkProjected(t, proj, f)
		}
	}
}
