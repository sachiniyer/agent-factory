package daemon

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// A row write this daemon makes is read back without a decode of every stored
// row (#6976): the poll's file cache verifies the bytes it wrote, and the row
// outcome carries the written row over the rows decoded before. What the poll
// then sees is exactly what a full decode of the file gives. A write it did
// not make is decoded as before.
func TestOwnRowWriteIsReadBackWithoutADecode(t *testing.T) {
	_, repoID, repoPath := newStatusTestManager(t)
	rows := []session.InstanceData{
		{ID: session.NewInstanceID(), Title: "a", Path: repoPath, Status: session.Ready},
		{ID: session.NewInstanceID(), Title: "b", Path: repoPath, Status: session.Ready},
		{ID: session.NewInstanceID(), Title: "c", Path: repoPath, Status: session.Ready},
	}
	raw, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, raw))

	// Every observation lands well past the racy margin of the write before it.
	clock := time.Now().Add(time.Second)
	t.Cleanup(refreshRepoFileCache.SetRacyClockForTest(func() time.Time { return clock }))
	load, err := refreshRepoFileCache.LoadAll()
	require.NoError(t, err)
	before := load.Signatures[repoID]
	require.True(t, before.Known())
	var decoded []session.InstanceData
	require.NoError(t, json.Unmarshal(load.Instances[repoID], &decoded))
	keys := make([]string, len(decoded))
	for i := range decoded {
		keys[i] = daemonInstanceKey(repoID, decoded[i].Title)
	}
	refreshRowOutcomes.store(repoID, repoRowsOutcome{sig: before, rows: decoded, keys: keys})

	changed := rows[1]
	changed.Branch = "af/b-renamed"
	require.NoError(t, persistInstanceData(repoID, changed))

	clock = clock.Add(time.Second)
	hits, _ := refreshRepoFileCache.Stats()
	load, err = refreshRepoFileCache.LoadAll()
	require.NoError(t, err)
	gotHits, _ := refreshRepoFileCache.Stats()
	require.Equal(t, hits+1, gotHits, "the read-back of an own write is a cache hit, not a parse")
	after := load.Signatures[repoID]
	require.True(t, after.Known())
	require.NotEqual(t, before, after)

	outcome, ok := refreshRowOutcomes.get(repoID, after)
	require.True(t, ok, "the outcome follows the own write")
	var full []session.InstanceData
	require.NoError(t, json.Unmarshal(load.Instances[repoID], &full))
	require.Len(t, outcome.rows, len(full))
	for i := range full {
		got := outcome.rows[i]
		if row, ok := outcome.written[i]; ok {
			got = row
		}
		require.Equal(t, full[i], got, "row %d: the carried outcome must equal a full decode", i)
	}
	require.Equal(t, "af/b-renamed", outcome.written[1].Branch)

	// A write this daemon did not make leaves no outcome to replay.
	require.NoError(t, config.LoadState().SaveInstances(repoID, raw))
	clock = clock.Add(time.Second)
	load, err = refreshRepoFileCache.LoadAll()
	require.NoError(t, err)
	_, ok = refreshRowOutcomes.get(repoID, load.Signatures[repoID])
	require.False(t, ok)
}
