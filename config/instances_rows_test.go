package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func rowsFixture(n int) []map[string]any {
	rows := make([]map[string]any, n)
	for i := range rows {
		rows[i] = map[string]any{"id": fmt.Sprintf("id-%d", i), "title": fmt.Sprintf("row-%d", i), "status": 1, "tabs": []any{map[string]any{"name": "agent"}}}
	}
	return rows
}

func saveRows(t *testing.T, repoID string, rows []map[string]any) {
	t.Helper()
	raw, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NoError(t, SaveRepoInstances(repoID, raw))
}

func repoFileBytes(t *testing.T, repoID string) []byte {
	t.Helper()
	path, err := repoInstancesPath(repoID)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

// Replacing rows in place writes exactly the bytes the whole-file writer would
// have written for the same array, so the format, its schema version and every
// older reader see no difference (#6976).
func TestUpdateRepoInstanceRows_MatchesTheWholeFileWriter(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	rows := rowsFixture(5)
	saveRows(t, "splice", rows)

	var seen []InstanceRowKey
	require.NoError(t, UpdateRepoInstanceRows("splice", func(keys []InstanceRowKey) (map[int]json.RawMessage, error) {
		seen = keys
		return map[int]json.RawMessage{1: json.RawMessage(`{"id":"id-1","status":2,"title":"row-1"}`), 4: json.RawMessage(`{"id":"id-4","status":3,"title":"row-4"}`)}, nil
	}))
	require.Len(t, seen, 5)
	require.Equal(t, InstanceRowKey{Title: "row-3", ID: "id-3"}, seen[3])
	spliced := repoFileBytes(t, "splice")

	rows[1] = map[string]any{"id": "id-1", "title": "row-1", "status": 2}
	rows[4] = map[string]any{"id": "id-4", "title": "row-4", "status": 3}
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	saveRows(t, "splice", rows)
	require.Equal(t, string(repoFileBytes(t, "splice")), string(spliced))

	got, err := LoadRepoInstances("splice")
	require.NoError(t, err)
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(got, &decoded))
	require.EqualValues(t, 3, decoded[4]["status"])
}

// Rows the caller does not replace keep their stored bytes, fields this build
// does not know included; returning nothing leaves the file untouched.
func TestUpdateRepoInstanceRows_LeavesOtherRowsAlone(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	rows := rowsFixture(3)
	rows[2]["from_a_newer_af"] = map[string]any{"kept": true}
	saveRows(t, "alone", rows)
	before := repoFileBytes(t, "alone")

	require.NoError(t, UpdateRepoInstanceRows("alone", func([]InstanceRowKey) (map[int]json.RawMessage, error) { return nil, nil }))
	require.Equal(t, before, repoFileBytes(t, "alone"), "no replacement, no write")

	require.NoError(t, UpdateRepoInstanceRows("alone", func([]InstanceRowKey) (map[int]json.RawMessage, error) {
		return map[int]json.RawMessage{0: json.RawMessage(`{"id":"id-0","title":"row-0"}`)}, nil
	}))
	require.Contains(t, string(repoFileBytes(t, "alone")), `"from_a_newer_af": {`)

	require.Error(t, UpdateRepoInstanceRows("alone", func([]InstanceRowKey) (map[int]json.RawMessage, error) {
		return map[int]json.RawMessage{3: json.RawMessage(`{}`)}, nil
	}), "an index past the stored rows is refused")
}

// A legacy array-root file takes the migrating read and is written back as the
// current envelope, as the whole-file writer does; a missing file has no rows.
func TestUpdateRepoInstanceRows_LegacyAndMissingFiles(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	path, err := repoInstancesPath("legacy")
	require.NoError(t, err)
	legacy, err := json.Marshal(rowsFixture(2))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, legacy, 0o644))

	require.NoError(t, UpdateRepoInstanceRows("legacy", func(keys []InstanceRowKey) (map[int]json.RawMessage, error) {
		require.Len(t, keys, 2)
		return map[int]json.RawMessage{1: json.RawMessage(`{"id":"id-1","title":"row-1","status":9}`)}, nil
	}))
	require.True(t, ProveJSONSchemaVersion(repoFileBytes(t, "legacy"), InstancesSchemaVersion))
	got, err := LoadRepoInstances("legacy")
	require.NoError(t, err)
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(got, &decoded))
	require.EqualValues(t, 9, decoded[1]["status"])

	require.NoError(t, UpdateRepoInstanceRows("missing", func(keys []InstanceRowKey) (map[int]json.RawMessage, error) {
		require.Empty(t, keys)
		return nil, nil
	}))
	missing, err := repoInstancesPath("missing")
	require.NoError(t, err)
	_, err = os.Stat(missing)
	require.True(t, os.IsNotExist(err), "nothing to write, nothing created")
}
