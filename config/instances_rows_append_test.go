package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Appending a row writes exactly the bytes the whole-file writer writes for the
// same rows (#8861), for a small and a large file, and reports the write so a
// cache can follow it.
func TestAppendRepoInstanceRow_MatchesTheWholeFileWriter(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	for _, n := range []int{1, 5, 3000} {
		rows := rowsFixture(n)
		saveRows(t, "append", rows)
		newRow := map[string]any{"id": "id-new", "title": "new <row> & more", "status": 0, "tabs": []any{}}
		raw, err := json.Marshal(newRow)
		require.NoError(t, err)

		var seen []InstanceRowKey
		w, err := AppendRepoInstanceRow("append", func(keys []InstanceRowKey) (json.RawMessage, error) {
			seen = append([]InstanceRowKey(nil), keys...)
			return raw, nil
		})
		require.NoError(t, err)
		require.Len(t, seen, n)
		require.Equal(t, InstanceRowKey{ID: "id-0", Title: "row-0"}, seen[0])

		saveRows(t, "whole", append(rows, newRow))
		got := repoFileBytes(t, "append")
		require.Equal(t, string(repoFileBytes(t, "whole")), string(got), "%d rows: the append must write the whole-file writer's bytes", n)
		require.Equal(t, got, w.Data)
		require.Equal(t, json.RawMessage(raw), w.Appended)
		require.Empty(t, w.Replaced)
		require.True(t, w.Before.Known())
		require.Equal(t, statRepoFileSignature(mustRepoPath(t, "append")), w.After)
		array, err := instancesArrayInCurrentEnvelope(got)
		require.NoError(t, err)
		require.Equal(t, string(array), string(w.Instances))
	}
}

// A missing, empty, or older-format file is refused before fn runs, and left
// as it was: the caller writes it through the whole-file writer.
func TestAppendRepoInstanceRow_RefusesFilesItCannotProveCurrent(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	legacy, err := json.Marshal(rowsFixture(3))
	require.NoError(t, err)
	for name, content := range map[string][]byte{"missing": nil, "empty": {}, "legacy": legacy, "torn": []byte(`{"schema_version": 1, "instances": [{"title": `)} {
		path := mustRepoPath(t, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		if content != nil {
			require.NoError(t, os.WriteFile(path, content, 0o644))
		}
		called := false
		w, err := AppendRepoInstanceRow(name, func([]InstanceRowKey) (json.RawMessage, error) {
			called = true
			return json.RawMessage(`{"title":"x"}`), nil
		})
		require.True(t, errors.Is(err, ErrInstanceRowsNotCurrent), "%s: got %v", name, err)
		require.False(t, called, "%s: fn must not run", name)
		require.Equal(t, InstanceRowsWrite{}, w)
		after, rerr := os.ReadFile(path)
		if content == nil {
			require.True(t, os.IsNotExist(rerr), "%s: nothing may be created", name)
			continue
		}
		require.NoError(t, rerr)
		require.Equal(t, content, after, "%s: the file must be left as it was", name)
	}
}

// fn returning no row writes nothing.
func TestAppendRepoInstanceRow_NilRowWritesNothing(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	saveRows(t, "same", rowsFixture(3))
	before := repoFileBytes(t, "same")
	sig := statRepoFileSignature(mustRepoPath(t, "same"))
	w, err := AppendRepoInstanceRow("same", func([]InstanceRowKey) (json.RawMessage, error) { return nil, nil })
	require.NoError(t, err)
	require.Equal(t, InstanceRowsWrite{}, w)
	require.Equal(t, before, repoFileBytes(t, "same"))
	require.Equal(t, sig, statRepoFileSignature(mustRepoPath(t, "same")))
}

// ReplaceCurrentRepoInstanceRows refuses, untouched, every file
// AppendRepoInstanceRow refuses, so its caller's whole-file writer keeps them;
// a current file gets the replacement with the whole-file writer's bytes.
func TestReplaceCurrentRepoInstanceRows_RefusesWhatItCannotProveCurrent(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	legacy, err := json.Marshal(rowsFixture(3))
	require.NoError(t, err)
	for name, content := range map[string][]byte{"missing": nil, "empty": {}, "legacy": legacy, "torn": []byte(`{"schema_version": 1, "instances": [{"title": `)} {
		path := mustRepoPath(t, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		if content != nil {
			require.NoError(t, os.WriteFile(path, content, 0o644))
		}
		called := false
		_, err := ReplaceCurrentRepoInstanceRows(name, func([]InstanceRowKey) (map[int]json.RawMessage, error) {
			called = true
			return map[int]json.RawMessage{0: json.RawMessage(`{"title":"x"}`)}, nil
		})
		require.True(t, errors.Is(err, ErrInstanceRowsNotCurrent), "%s: got %v", name, err)
		require.False(t, called, "%s: fn must not run", name)
		after, rerr := os.ReadFile(path)
		if content == nil {
			require.True(t, os.IsNotExist(rerr), "%s: nothing may be created", name)
			continue
		}
		require.NoError(t, rerr)
		require.Equal(t, content, after, "%s: the file must be left as it was", name)
	}

	rows := rowsFixture(3000)
	saveRows(t, "current", rows)
	newRow := map[string]any{"id": "id-7", "title": "renamed <row>", "status": 0, "tabs": []any{}}
	raw, err := json.Marshal(newRow)
	require.NoError(t, err)
	w, err := ReplaceCurrentRepoInstanceRows("current", func([]InstanceRowKey) (map[int]json.RawMessage, error) {
		return map[int]json.RawMessage{7: raw}, nil
	})
	require.NoError(t, err)
	rows[7] = newRow
	saveRows(t, "whole", rows)
	require.Equal(t, string(repoFileBytes(t, "whole")), string(repoFileBytes(t, "current")))
	require.Equal(t, repoFileBytes(t, "current"), w.Data)
}
