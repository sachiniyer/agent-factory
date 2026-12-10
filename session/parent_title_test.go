package session

// Tests for the read-time `parent` projection and the tree's durable fields
// (#8235 PR 3): ParentID/ReportTo persist, Parent is resolved on each read
// and never stored, and a record written before the fields existed loads
// unchanged.

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFillParentTitlesResolvesAndLeavesMisses(t *testing.T) {
	rows := []InstanceData{
		{ID: "child-id", Title: "child", ParentID: "parent-id"},
		{ID: "lone-id", Title: "lone"},
		{ID: "orphan-id", Title: "orphan", ParentID: "gone-id"},
	}
	idx := ParentTitleIndex([]InstanceData{{ID: "parent-id", Title: "caller"}})
	FillParentTitles(rows, idx)
	assert.Equal(t, "caller", rows[0].Parent, "a stored parent_id resolves to the title")
	assert.Empty(t, rows[1].Parent)
	assert.Empty(t, rows[2].Parent, "a parent the read cannot find stays empty")
}

// A read whose index cannot see the id keeps the row's existing projection —
// the case the daemon snapshot relies on when a pending row's dispatch stamp
// names a parent only the persisted records know.
func TestFillParentTitlesKeepsExistingValueOnMiss(t *testing.T) {
	rows := []InstanceData{{ID: "child-id", Title: "child", ParentID: "parent-id", Parent: "caller"}}
	FillParentTitles(rows, ParentTitleIndex())
	assert.Equal(t, "caller", rows[0].Parent)
}

func TestParentTitleIndexSkipsIdlessRows(t *testing.T) {
	idx := ParentTitleIndex(
		[]InstanceData{{Title: "idless"}},
		[]InstanceData{{ID: "a", Title: "one"}, {ID: "a", Title: "shadowed"}},
	)
	_, ok := idx[""]
	assert.False(t, ok, "a row with no stable id indexes nothing")
	assert.Equal(t, "shadowed", idx["a"], "later row sets win, matching map-write order")
}

// A record written before parent_id/report_to existed decodes unchanged —
// both fields empty, the pre-field reading of a top-level session — and the
// daemon-side ignore of the unknown keys works the same direction: the
// re-marshalled row carries no tree keys for an old reader to trip on.
func TestInstanceDataOldRecordRoundTrips(t *testing.T) {
	// status is an int enum on disk — this is the exact shape a record
	// written before the tree fields existed takes in instances.json.
	legacy := `{"id":"i1","title":"lone","path":"/repo","status":1}`
	var data InstanceData
	require.NoError(t, json.Unmarshal([]byte(legacy), &data))
	assert.Empty(t, data.ParentID)
	assert.Empty(t, data.ReportTo)
	assert.Empty(t, data.Parent)

	out, err := json.Marshal(data)
	require.NoError(t, err)
	var keys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(out, &keys))
	_, hasParentID := keys["parent_id"]
	_, hasReportTo := keys["report_to"]
	_, hasParent := keys["parent"]
	assert.False(t, hasParentID, "empty parent_id stays out of the wire form (omitempty)")
	assert.False(t, hasReportTo)
	assert.False(t, hasParent)
}

// Parent is projection-only like IsRoot: ForStorage scrubs it so a stale
// resolved title can never persist, while the durable fields ride through.
func TestForStorageScrubsParentKeepsDurableFields(t *testing.T) {
	data := InstanceData{
		ID: "child-id", Title: "child",
		ParentID: "parent-id", ReportTo: "caller", Parent: "caller",
	}
	stored := data.ForStorage()
	assert.Empty(t, stored.Parent, "the resolved title never persists")
	assert.Equal(t, "parent-id", stored.ParentID)
	assert.Equal(t, "caller", stored.ReportTo)

	// And a stale projection on the disk form is gone from the bytes.
	raw, err := json.Marshal(stored)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"parent"`)
}
