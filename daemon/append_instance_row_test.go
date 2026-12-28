package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// A create's commit appends its row through the row writer (#8861): it used to
// decode and re-encode every stored row under m.mu, about a third of a second
// for a 10 MB file, and leave the next poll to decode the file again.

func appendTestRows(repoPath string, n int) []session.InstanceData {
	rows := make([]session.InstanceData, n)
	at := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for i := range rows {
		title := fmt.Sprintf("archived-%d", i)
		rows[i] = session.InstanceData{
			ID: fmt.Sprintf("id-%d", i), Title: title, Path: repoPath, Branch: "af/" + title, Program: "claude",
			Status: session.Archived, Liveness: session.LiveArchived, CreatedAt: at, UpdatedAt: at, ArchivedAt: at,
			Prompt: "fix <the> & test",
			Tabs:   []session.TabData{{ID: "tab-" + title, Name: "agent", Kind: session.TabKindAgent, Command: "claude"}},
		}
	}
	return rows
}

func appendTestNewRow(repoPath, title string) session.InstanceData {
	at := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	return session.InstanceData{ID: "id-" + title, Title: title, Path: repoPath, Branch: "af/" + title, Program: "claude",
		Status: session.Running, CreatedAt: at, UpdatedAt: at}
}

// The bytes on disk are what today's whole-file append writes, for every file
// state: missing, empty, older format, small and large current files, a
// Loading ghost to replace, and the conflict error.
func TestAppendInstanceDataWritesTheWholeFileWritersBytes(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	const repoPath = "/work/project"
	current := func(rows []session.InstanceData) []byte {
		raw, err := json.Marshal(rows)
		require.NoError(t, err)
		require.NoError(t, config.SaveRepoInstances("scratch", raw))
		data, err := os.ReadFile(instancesPathFor(t, "scratch"))
		require.NoError(t, err)
		return data
	}
	legacy, err := json.Marshal(appendTestRows(repoPath, 4))
	require.NoError(t, err)
	ghost := appendTestRows(repoPath, 3)
	ghost = append(ghost, session.InstanceData{Title: "new", Path: repoPath, Status: session.Loading})
	cases := map[string][]byte{
		"missing": nil,
		"empty":   {},
		"legacy":  legacy,
		"small":   current(appendTestRows(repoPath, 3)),
		"large":   current(appendTestRows(repoPath, 3000)),
		"ghost":   current(ghost),
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			for _, id := range []string{"row-" + name, "whole-" + name} {
				path := instancesPathFor(t, id)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				if content != nil {
					require.NoError(t, os.WriteFile(path, content, 0o644))
				}
			}
			row := appendTestNewRow(repoPath, "new")
			require.NoError(t, appendInstanceData("row-"+name, row))
			require.NoError(t, appendInstanceDataWholeFile("whole-"+name, row.ForStorage()))
			got, err := os.ReadFile(instancesPathFor(t, "row-"+name))
			require.NoError(t, err)
			want, err := os.ReadFile(instancesPathFor(t, "whole-"+name))
			require.NoError(t, err)
			require.Equal(t, string(want), string(got))

			// A second create under the same title is the same conflict either way.
			errRow := appendInstanceData("row-"+name, row)
			errWhole := appendInstanceDataWholeFile("whole-"+name, row.ForStorage())
			require.Error(t, errRow)
			require.True(t, errors.Is(errRow, errConcurrentCreate))
			require.EqualError(t, errRow, errWhole.Error())
		})
	}
}

func instancesPathFor(t *testing.T, repoID string) string {
	t.Helper()
	path, err := config.RepoInstancesPath(repoID)
	require.NoError(t, err)
	return path
}

// primeRowOutcome loads repoID through the poll's file cache and stores the
// outcome a refresh would, returning the file's signature.
func primeRowOutcome(t *testing.T, repoID string) config.RepoFileSignature {
	t.Helper()
	load, err := refreshRepoFileCache.LoadAll()
	require.NoError(t, err)
	sig := load.Signatures[repoID]
	require.True(t, sig.Known())
	var decoded []session.InstanceData
	require.NoError(t, json.Unmarshal(load.Instances[repoID], &decoded))
	keys := make([]string, len(decoded))
	for i := range decoded {
		keys[i] = daemonInstanceKey(repoID, decoded[i].Title)
	}
	refreshRowOutcomes.store(repoID, repoRowsOutcome{sig: sig, rows: decoded, keys: keys})
	return sig
}

// After an append, the next poll reads the file back as a cache hit and
// replays an outcome equal to a full decode, the new row last: no decode of
// the file.
func TestAppendedRowIsReadBackWithoutADecode(t *testing.T) {
	_, repoID, repoPath := newStatusTestManager(t)
	raw, err := json.Marshal(appendTestRows(repoPath, 50))
	require.NoError(t, err)
	require.NoError(t, config.SaveRepoInstances(repoID, raw))
	clock := time.Now().Add(time.Second)
	t.Cleanup(refreshRepoFileCache.SetRacyClockForTest(func() time.Time { return clock }))
	before := primeRowOutcome(t, repoID)
	prior, ok := refreshRowOutcomes.get(repoID, before)
	require.True(t, ok)

	require.NoError(t, appendInstanceData(repoID, appendTestNewRow(repoPath, "appended")))

	clock = clock.Add(time.Second)
	hits, _ := refreshRepoFileCache.Stats()
	load, err := refreshRepoFileCache.LoadAll()
	require.NoError(t, err)
	gotHits, _ := refreshRepoFileCache.Stats()
	require.Equal(t, hits+1, gotHits, "the read-back of the append is a cache hit, not a parse")
	after := load.Signatures[repoID]
	require.True(t, after.Known())
	require.NotEqual(t, before, after)

	outcome, ok := refreshRowOutcomes.get(repoID, after)
	require.True(t, ok, "the outcome follows the append")
	require.True(t, outcome.replays(load.Instances[repoID]))
	var full []session.InstanceData
	require.NoError(t, json.Unmarshal(load.Instances[repoID], &full))
	require.Len(t, outcome.rows, len(full))
	require.Len(t, outcome.keys, len(full))
	for i := range full {
		got := outcome.rows[i]
		if row, ok := outcome.written[i]; ok {
			got = row
		}
		require.Equal(t, full[i], got, "row %d: the carried outcome must equal a full decode", i)
		require.Equal(t, daemonInstanceKey(repoID, full[i].Title), outcome.keys[i])
	}
	require.Equal(t, "appended", full[len(full)-1].Title)
	require.Len(t, prior.rows, 50)
	require.NotSame(t, &prior.rows[0], &outcome.rows[0], "the earlier outcome's rows, shared with its readers, are not grown in place")
}

// A failed append — the file lock not acquired, or a conflict — writes
// nothing, and the caches still describe the file: the next poll hits and
// replays the rows the file holds, with no phantom row.
func TestFailedAppendLeavesTheCachesTruthful(t *testing.T) {
	_, repoID, repoPath := newStatusTestManager(t)
	raw, err := json.Marshal(appendTestRows(repoPath, 20))
	require.NoError(t, err)
	require.NoError(t, config.SaveRepoInstances(repoID, raw))
	clock := time.Now().Add(time.Second)
	t.Cleanup(refreshRepoFileCache.SetRacyClockForTest(func() time.Time { return clock }))
	sig := primeRowOutcome(t, repoID)
	path := instancesPathFor(t, repoID)
	onDisk, err := os.ReadFile(path)
	require.NoError(t, err)

	check := func(why string) {
		t.Helper()
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, onDisk, got, "%s: nothing may be written", why)
		clock = clock.Add(time.Second)
		load, err := refreshRepoFileCache.LoadAll()
		require.NoError(t, err)
		require.Equal(t, sig, load.Signatures[repoID], why)
		outcome, ok := refreshRowOutcomes.get(repoID, sig)
		require.True(t, ok, why)
		require.True(t, outcome.replays(load.Instances[repoID]), why)
		require.Len(t, outcome.rows, 20, "%s: no phantom row", why)
	}

	prevTimeout := config.RepoInstancesLockTimeout
	config.RepoInstancesLockTimeout = 25 * time.Millisecond
	t.Cleanup(func() { config.RepoInstancesLockTimeout = prevTimeout })
	release := holdFileLock(t, path)
	err = appendInstanceData(repoID, appendTestNewRow(repoPath, "blocked"))
	release()
	require.Error(t, err)
	require.True(t, errors.Is(err, config.ErrLockTimeout), "got %v", err)
	check("lock timeout")

	err = appendInstanceData(repoID, appendTestNewRow(repoPath, "archived-3"))
	require.ErrorContains(t, err, "already exists")
	check("conflict")
}
