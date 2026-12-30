package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// The archived-name reuse rewrites the archived row's title through the row
// writer (#8861): it ran under m.mu in a create's reservation and decoded and
// re-encoded every stored row, about 0.3 s for a 10 MB file.

func renamedTestRow(repoPath string) session.InstanceData {
	row := appendTestRows(repoPath, 3)[1]
	row.Title = "archived-1 (archived)"
	row.Branch = "af/archived-1-archived"
	row.Worktree.WorktreePath = "/af/archived/archived-1-archived"
	return row
}

// The bytes on disk, and the error when there is one, are today's whole-file
// rename's, for every file state.
func TestRenameInstanceDataTitleWritesTheWholeFileWritersBytes(t *testing.T) {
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
	ghost := append(appendTestRows(repoPath, 3), session.InstanceData{Title: "archived-1 (archived)", Path: repoPath, Status: session.Loading})
	conflict := append(appendTestRows(repoPath, 3), session.InstanceData{ID: "other", Title: "archived-1 (archived)", Path: repoPath, Status: session.Archived})
	foreignID := appendTestRows(repoPath, 3)
	foreignID[1].ID = "someone-else"
	cases := map[string][]byte{
		"missing":   nil,
		"legacy":    legacy,
		"small":     current(appendTestRows(repoPath, 3)),
		"large":     current(appendTestRows(repoPath, 3000)),
		"ghost":     current(ghost),
		"conflict":  current(conflict),
		"foreignID": current(foreignID),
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
			row := renamedTestRow(repoPath)
			errRow := renameInstanceDataTitle("row-"+name, "archived-1", row)
			errWhole := renameInstanceDataTitleWholeFile("whole-"+name, "archived-1", row.ForStorage())
			if errWhole != nil {
				require.EqualError(t, errRow, errWhole.Error())
			} else {
				require.NoError(t, errRow)
			}
			got, gerr := os.ReadFile(instancesPathFor(t, "row-"+name))
			want, werr := os.ReadFile(instancesPathFor(t, "whole-"+name))
			require.Equal(t, os.IsNotExist(werr), os.IsNotExist(gerr))
			require.Equal(t, string(want), string(got))
		})
	}
}

// After the rename, the next poll reads the file back as a cache hit and
// replays an outcome equal to a full decode: the next holder of m.mu does not
// decode the file again.
func TestRenamedRowIsReadBackWithoutADecode(t *testing.T) {
	_, repoID, repoPath := newStatusTestManager(t)
	raw, err := json.Marshal(appendTestRows(repoPath, 50))
	require.NoError(t, err)
	require.NoError(t, config.SaveRepoInstances(repoID, raw))
	clock := time.Now().Add(time.Second)
	t.Cleanup(refreshRepoFileCache.SetRacyClockForTest(func() time.Time { return clock }))
	before := primeRowOutcome(t, repoID)
	prior, ok := refreshRowOutcomes.get(repoID, before)
	require.True(t, ok)
	priorKey := prior.keys[1]

	require.NoError(t, renameInstanceDataTitle(repoID, "archived-1", renamedTestRow(repoPath)))

	clock = clock.Add(time.Second)
	hits, _ := refreshRepoFileCache.Stats()
	load, err := refreshRepoFileCache.LoadAll()
	require.NoError(t, err)
	gotHits, _ := refreshRepoFileCache.Stats()
	require.Equal(t, hits+1, gotHits, "the read-back of the rename is a cache hit, not a parse")
	after := load.Signatures[repoID]
	require.NotEqual(t, before, after)
	outcome, ok := refreshRowOutcomes.get(repoID, after)
	require.True(t, ok, "the outcome follows the rename")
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
		require.Equal(t, daemonInstanceKey(repoID, full[i].Title), outcome.keys[i], "row %d: keyed by its title, as a full decode keys it", i)
	}
	require.Equal(t, "archived-1 (archived)", full[1].Title)
	require.Equal(t, priorKey, prior.keys[1], "the earlier outcome's keys, shared with its readers, are not changed in place")
}
