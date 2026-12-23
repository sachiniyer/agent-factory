package config

import (
	"bytes"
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

func mustRepoPath(t *testing.T, repoID string) string {
	t.Helper()
	path, err := repoInstancesPath(repoID)
	require.NoError(t, err)
	return path
}

func repoFileBytes(t *testing.T, repoID string) []byte {
	t.Helper()
	data, err := os.ReadFile(mustRepoPath(t, repoID))
	require.NoError(t, err)
	return data
}

func replaceRows(t *testing.T, repoID string, fn func([]InstanceRowKey) (map[int]json.RawMessage, error)) InstanceRowsWrite {
	t.Helper()
	w, err := UpdateRepoInstanceRows(repoID, fn)
	require.NoError(t, err)
	return w
}

// Replacing rows in place writes exactly the bytes the whole-file writer would
// have written for the same array, so the format, its schema version and every
// older reader see no difference (#6976).
func TestUpdateRepoInstanceRows_MatchesTheWholeFileWriter(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	rows := rowsFixture(5)
	saveRows(t, "splice", rows)
	before := statRepoFileSignature(mustRepoPath(t, "splice"))

	var seen []InstanceRowKey
	w := replaceRows(t, "splice", func(keys []InstanceRowKey) (map[int]json.RawMessage, error) {
		seen = keys
		return map[int]json.RawMessage{1: json.RawMessage(`{"id":"id-1","status":2,"title":"row-1"}`), 4: json.RawMessage(`{"id":"id-4","status":3,"title":"row-4"}`)}, nil
	})
	require.Len(t, seen, 5)
	require.Equal(t, InstanceRowKey{Title: "row-3", ID: "id-3"}, seen[3])
	spliced := repoFileBytes(t, "splice")
	require.Equal(t, spliced, w.Data, "the write reports the bytes it wrote")
	require.Equal(t, before, w.Before)
	require.Equal(t, statRepoFileSignature(mustRepoPath(t, "splice")), w.After)
	require.Len(t, w.Replaced, 2)
	require.Contains(t, string(w.Read), `"status": 1,`, "Read is the array the write spliced into")
	require.NotContains(t, string(w.Read), `"status": 3`)

	rows[1] = map[string]any{"id": "id-1", "title": "row-1", "status": 2}
	rows[4] = map[string]any{"id": "id-4", "title": "row-4", "status": 3}
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	saveRows(t, "splice", rows)
	require.Equal(t, string(repoFileBytes(t, "splice")), string(spliced))
}

// Rows the caller does not replace keep their stored bytes, fields this build
// does not know included; returning nothing leaves the file untouched.
func TestUpdateRepoInstanceRows_LeavesOtherRowsAlone(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	rows := rowsFixture(3)
	rows[2]["from_a_newer_af"] = map[string]any{"kept": true}
	saveRows(t, "alone", rows)
	before := repoFileBytes(t, "alone")

	w := replaceRows(t, "alone", func([]InstanceRowKey) (map[int]json.RawMessage, error) { return nil, nil })
	require.Nil(t, w.Data)
	require.Equal(t, before, repoFileBytes(t, "alone"), "no replacement, no write")

	replaceRows(t, "alone", func([]InstanceRowKey) (map[int]json.RawMessage, error) {
		return map[int]json.RawMessage{0: json.RawMessage(`{"id":"id-0","title":"row-0"}`)}, nil
	})
	require.Contains(t, string(repoFileBytes(t, "alone")), `"from_a_newer_af": {`)

	_, err := UpdateRepoInstanceRows("alone", func([]InstanceRowKey) (map[int]json.RawMessage, error) {
		return map[int]json.RawMessage{3: json.RawMessage(`{}`)}, nil
	})
	require.Error(t, err, "an index past the stored rows is refused")
}

// A legacy array-root file takes the migrating read and is written back as the
// current envelope, as the whole-file writer does; a missing file has no rows.
func TestUpdateRepoInstanceRows_LegacyAndMissingFiles(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	path := mustRepoPath(t, "legacy")
	legacy, err := json.Marshal(rowsFixture(2))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, legacy, 0o644))

	w := replaceRows(t, "legacy", func(keys []InstanceRowKey) (map[int]json.RawMessage, error) {
		require.Len(t, keys, 2)
		return map[int]json.RawMessage{1: json.RawMessage(`{"id":"id-1","title":"row-1","status":9}`)}, nil
	})
	require.Nil(t, w.Data, "a migrated write is not an in-place one")
	require.True(t, ProveJSONSchemaVersion(repoFileBytes(t, "legacy"), InstancesSchemaVersion))
	got, err := LoadRepoInstances("legacy")
	require.NoError(t, err)
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(got, &decoded))
	require.EqualValues(t, 9, decoded[1]["status"])

	replaceRows(t, "missing", func(keys []InstanceRowKey) (map[int]json.RawMessage, error) {
		require.Empty(t, keys)
		return nil, nil
	})
	_, err = os.Stat(mustRepoPath(t, "missing"))
	require.True(t, os.IsNotExist(err), "nothing to write, nothing created")
}

// A write this process made is read back as a cache hit: the next poll
// compares the file with the bytes it wrote rather than migrating and
// extracting it again, and still catches a rewrite it did not make.
func TestRepoInstancesFileCache_NoteWriteMakesTheReadBackAHit(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	saveRows(t, "own", rowsFixture(3))
	cache := NewRepoInstancesFileCache()
	_, err := cache.LoadAll()
	require.NoError(t, err)

	w := replaceRows(t, "own", func([]InstanceRowKey) (map[int]json.RawMessage, error) {
		return map[int]json.RawMessage{2: json.RawMessage(`{"id":"id-2","title":"row-2","status":7}`)}, nil
	})
	cache.NoteWrite("own", w)
	hits, _ := cache.Stats()
	got, err := cache.LoadAll()
	require.NoError(t, err)
	after, _ := cache.Stats()
	require.Equal(t, hits+1, after, "the read-back of an own write is a hit")
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(got.Instances["own"], &decoded))
	require.EqualValues(t, 7, decoded[2]["status"])

	// A rewrite this process did not note is read and extracted afresh.
	saveRows(t, "own", rowsFixture(1))
	got, err = cache.LoadAll()
	require.NoError(t, err)
	decoded = nil
	require.NoError(t, json.Unmarshal(got.Instances["own"], &decoded))
	require.Len(t, decoded, 1)
}

// Only the exact bytes this writer last produced skip the whole-file proof
// (#6976). Anything else — a torn write, a hand edit, valid or not — is proved
// afresh: a file that fails is refused and left as it was, and a valid edit is
// spliced like any other file, keeping what the hand put there.
func TestUpdateRepoInstanceRows_ForeignRewriteIsProvedAgain(t *testing.T) {
	replace := func([]InstanceRowKey) (map[int]json.RawMessage, error) {
		return map[int]json.RawMessage{0: json.RawMessage(`{"id":"id-0","title":"row-0","status":4}`)}, nil
	}
	for name, mangle := range map[string]func([]byte) []byte{
		"torn":                func(b []byte) []byte { return b[:len(b)/2] },
		"hand-edited, broken": func(b []byte) []byte { c := append([]byte(nil), b...); c[len(c)-1] = ','; return c },
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
			saveRows(t, "foreign", rowsFixture(2))
			w := replaceRows(t, "foreign", replace)
			require.NotNil(t, w.Data)

			bad := mangle(w.Data)
			require.NoError(t, os.WriteFile(mustRepoPath(t, "foreign"), bad, 0o644))
			_, err := UpdateRepoInstanceRows("foreign", replace)
			require.Error(t, err, "a file this writer did not produce is validated before it is spliced")
			require.Equal(t, bad, repoFileBytes(t, "foreign"), "and left as it was")
		})
	}

	t.Run("hand-edited, valid", func(t *testing.T) {
		t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
		saveRows(t, "foreign", rowsFixture(2))
		w := replaceRows(t, "foreign", replace)
		edited := bytes.Replace(w.Data, []byte(`"title": "row-1"`), []byte(`"title": "row-1", "note": "by hand"`), 1)
		require.NotEqual(t, w.Data, edited)
		require.NoError(t, os.WriteFile(mustRepoPath(t, "foreign"), edited, 0o644))
		replaceRows(t, "foreign", replace)
		require.Contains(t, string(repoFileBytes(t, "foreign")), `"note": "by hand"`)
	})
}

// The bytes remembered from the last in-place write go when the file does: a
// repo whose instances file vanished does not keep a whole file in memory.
func TestUpdateRepoInstanceRows_ForgetsAVanishedFile(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	saveRows(t, "gone", rowsFixture(2))
	replaceRows(t, "gone", func([]InstanceRowKey) (map[int]json.RawMessage, error) {
		return map[int]json.RawMessage{0: json.RawMessage(`{"id":"id-0","title":"row-0","status":4}`)}, nil
	})
	path := mustRepoPath(t, "gone")
	_, held := lastInstanceRowsWrite.Load(path)
	require.True(t, held, "premise: the write is remembered")

	require.NoError(t, os.Remove(path))
	replaceRows(t, "gone", func([]InstanceRowKey) (map[int]json.RawMessage, error) { return nil, nil })
	_, held = lastInstanceRowsWrite.Load(path)
	require.False(t, held)
}
