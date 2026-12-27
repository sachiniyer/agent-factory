package session

// Tests for the read-time `parent` projection and the tree's durable fields
// (#8235 PR 3): ParentID/ReportTo persist, Parent is resolved on each read
// and never stored, a record written before the fields existed loads
// unchanged, and such a record still reads its EFFECTIVE report_to — the
// resolved parent's title, else "human" — on the projection (#8253 F4).

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFillTreeFieldsResolvesAndLeavesMisses(t *testing.T) {
	rows := []InstanceData{
		{ID: "child-id", Title: "child", ParentID: "parent-id"},
		{ID: "lone-id", Title: "lone"},
		{ID: "orphan-id", Title: "orphan", ParentID: "gone-id"},
	}
	idx := ParentTitleIndex([]InstanceData{{ID: "parent-id", Title: "caller"}})
	FillTreeFields(rows, idx)
	assert.Equal(t, "caller", rows[0].Parent, "a stored parent_id resolves to the title")
	assert.Empty(t, rows[1].Parent)
	assert.Empty(t, rows[2].Parent, "a parent the read cannot find stays empty")
}

// A read whose index cannot see the id keeps the row's existing projection —
// the case the daemon snapshot relies on when a pending row's dispatch stamp
// names a parent only the persisted records know.
func TestFillTreeFieldsKeepsExistingValueOnMiss(t *testing.T) {
	rows := []InstanceData{{ID: "child-id", Title: "child", ParentID: "parent-id", Parent: "caller", ReportTo: "caller"}}
	FillTreeFields(rows, ParentTitleIndex())
	assert.Equal(t, "caller", rows[0].Parent)
	assert.Equal(t, "caller", rows[0].ReportTo)
}

// The effective report_to at read time: a row that never stored one gets
// the resolved parent's title, else "human" — so a pre-field record reads
// exactly like a row create wrote today. A stored value (a --report-to
// override included) always wins; the fill never shadows it.
func TestFillTreeFieldsStampsEffectiveReportTo(t *testing.T) {
	idx := ParentTitleIndex([]InstanceData{{ID: "parent-id", Title: "caller"}})
	rows := []InstanceData{
		// An old record — neither tree field stored — reads "human".
		{ID: "lone-id", Title: "lone"},
		// parent_id without a stored report_to (a partially old write)
		// resolves to the live parent's title.
		{ID: "child-id", Title: "child", ParentID: "parent-id"},
		// A stored override is never shadowed.
		{ID: "overridden-id", Title: "overridden", ParentID: "parent-id", ReportTo: "other"},
		// A dead parent leaves no one to report to: "human".
		{ID: "orphan-id", Title: "orphan", ParentID: "gone-id"},
	}
	FillTreeFields(rows, idx)
	assert.Equal(t, "human", rows[0].ReportTo)
	assert.Equal(t, "caller", rows[1].ReportTo)
	assert.Equal(t, "other", rows[2].ReportTo)
	assert.Equal(t, "human", rows[3].ReportTo)
}

func TestParentTitleIndexSkipsIdlessRows(t *testing.T) {
	idx := ParentTitleIndex(
		[]InstanceData{{Title: "idless"}},
		[]InstanceData{{ID: "a", Title: "one"}, {ID: "a", Title: "shadowed"}},
	)
	_, ok := idx[""]
	assert.False(t, ok, "a row with no stable id indexes nothing")
	assert.Equal(t, "shadowed", idx["a"].Title, "later row sets win, matching map-write order")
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

// shown_under (#8899): the nearest ancestor that is not archived, walked
// through archived rows; a dangling link, a loop, or an over-deep chain reads
// as the top layer.
func TestShownUnderWalksThroughArchivedAncestors(t *testing.T) {
	idx := TreeIndex{
		"root":   {Title: "root"},
		"mid":    {Title: "mid", ParentID: "root", Archived: true},
		"low":    {Title: "low", ParentID: "mid", Archived: true},
		"live":   {Title: "live", ParentID: "low"},
		"loopA":  {Title: "a", ParentID: "loopB", Archived: true},
		"loopB":  {Title: "b", ParentID: "loopA", Archived: true},
		"orphan": {Title: "orphan", ParentID: "gone", Archived: true},
	}
	assert.Equal(t, "root", ShownUnder("x", "low", idx.Lookup), "two archived ancestors are skipped")
	assert.Equal(t, "live", ShownUnder("x", "live", idx.Lookup), "a live parent is the answer")
	assert.Equal(t, "", ShownUnder("x", "", idx.Lookup), "no parent is the top layer")
	assert.Equal(t, "", ShownUnder("x", "gone", idx.Lookup), "a killed parent reads as top layer")
	assert.Equal(t, "", ShownUnder("x", "orphan", idx.Lookup), "an archived chain ending nowhere reads as top layer")
	assert.Equal(t, "", ShownUnder("x", "loopA", idx.Lookup), "a corrupt loop terminates at the top layer")
	assert.Equal(t, "", ShownUnder("mid", "low", TreeIndex{"low": {ParentID: "mid", Archived: true}, "mid": {Archived: true}}.Lookup), "a loop back to the row itself is the top layer")

	deep := TreeIndex{}
	for i := 0; i < 100; i++ {
		deep[fmt.Sprint(i)] = TreeNode{ParentID: fmt.Sprint(i + 1), Archived: true}
	}
	deep["100"] = TreeNode{}
	assert.Equal(t, "", ShownUnder("x", "0", deep.Lookup), "the walk is bounded")
}

func TestFillTreeFieldsStampsShownUnder(t *testing.T) {
	rows := []InstanceData{
		{ID: "p", Title: "parent", Liveness: LiveArchived},
		{ID: "gp", Title: "grandparent"},
		{ID: "c", Title: "child", ParentID: "p"},
	}
	rows[0].ParentID = "gp"
	FillTreeFields(rows, ParentTitleIndex(rows))
	assert.Equal(t, "parent", rows[2].Parent, "parent keeps naming the archived parent")
	assert.Equal(t, "gp", rows[2].ShownUnder, "the child shows under the archived parent's live parent")
	assert.Equal(t, "gp", rows[0].ShownUnder)
	assert.Equal(t, "", rows[1].ShownUnder)
	assert.Empty(t, rows[2].ForStorage().ShownUnder, "shown_under never persists")
}
