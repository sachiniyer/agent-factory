package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func loadRowMaps(t *testing.T, repoID string) []map[string]any {
	t.Helper()
	raw, err := LoadRepoInstances(repoID)
	require.NoError(t, err)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(raw, &rows))
	return rows
}

// A kill moves its children up one layer (#8899): only rows whose parent_id
// named the deleted session change, each keeps every other member — one this
// binary does not know included — and the rest keep their bytes.
func TestRepointRepoInstanceParents_MovesOnlyTheChildren(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	saveRows(t, "tree", []map[string]any{
		{"id": "gp", "title": "grandparent", "status": 1},
		{"id": "dead", "title": "dead", "status": 1, "parent_id": "gp"},
		{"id": "c1", "title": "child-1", "status": 1, "parent_id": "dead", "future_field": map[string]any{"k": "v"}},
		{"id": "c2", "title": "child-2", "status": 5, "parent_id": "dead"},
		{"id": "other", "title": "other", "status": 1, "parent_id": "gp"},
	})

	w, err := RepointRepoInstanceParents("tree", "dead", "gp")
	require.NoError(t, err)
	require.Len(t, w.Replaced, 2)

	rows := loadRowMaps(t, "tree")
	require.Equal(t, "gp", rows[2]["parent_id"])
	require.Equal(t, map[string]any{"k": "v"}, rows[2]["future_field"], "an unknown member survives the patch")
	require.Equal(t, "gp", rows[3]["parent_id"])
	require.Equal(t, "gp", rows[1]["parent_id"], "the deleted row's own link is untouched")
	require.Equal(t, "gp", rows[4]["parent_id"])
}

// Re-pointing to the top layer removes the key, the pre-field reading of a
// top-level session; an empty from id changes nothing.
func TestRepointRepoInstanceParents_TopLayerDropsTheKey(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	saveRows(t, "tree", []map[string]any{
		{"id": "c1", "title": "child-1", "status": 1, "parent_id": "dead"},
		{"id": "lone", "title": "lone", "status": 1},
	})

	w, err := RepointRepoInstanceParents("tree", "", "x")
	require.NoError(t, err)
	require.Empty(t, w.Replaced)

	_, err = RepointRepoInstanceParents("tree", "dead", "")
	require.NoError(t, err)
	rows := loadRowMaps(t, "tree")
	_, has := rows[0]["parent_id"]
	require.False(t, has)
	require.Equal(t, "child-1", rows[0]["title"])
}
