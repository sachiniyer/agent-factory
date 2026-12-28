package daemon

import (
	"bytes"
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

// An outside writer that rewrites the file in place, same size, inside the
// tick of an own write keeps the file's signature; the file cache tells the two
// apart only by bytes (#6976 review). The outcome carried across the own write
// must then not be replayed: the poll decodes the bytes the file holds.
func TestOwnRowWriteOutcomeIsNotReplayedOverDifferentBytes(t *testing.T) {
	_, repoID, repoPath := newStatusTestManager(t)
	rows := []session.InstanceData{
		{ID: session.NewInstanceID(), Title: "a", Path: repoPath, Status: session.Ready},
		{ID: session.NewInstanceID(), Title: "b", Path: repoPath, Status: session.Ready},
	}
	raw, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, raw))
	clock := time.Now().Add(time.Second)
	t.Cleanup(refreshRepoFileCache.SetRacyClockForTest(func() time.Time { return clock }))
	load, err := refreshRepoFileCache.LoadAll()
	require.NoError(t, err)
	firstSig := load.Signatures[repoID]
	var decoded []session.InstanceData
	require.NoError(t, json.Unmarshal(load.Instances[repoID], &decoded))
	refreshRowOutcomes.store(repoID, repoRowsOutcome{sig: firstSig, rows: decoded,
		keys: []string{daemonInstanceKey(repoID, "a"), daemonInstanceKey(repoID, "b")}})

	changed := rows[1]
	changed.Branch = "af/b-renamed"
	require.NoError(t, persistInstanceData(repoID, changed))
	clock = clock.Add(time.Second)
	load, err = refreshRepoFileCache.LoadAll()
	require.NoError(t, err)
	pinned := load.Signatures[repoID]
	_, ok := refreshRowOutcomes.get(repoID, pinned)
	require.True(t, ok, "premise: the own write's outcome is primed")

	// The same-size rewrite, served under the very same signature.
	foreign := bytes.Replace(load.Instances[repoID], []byte("af/b-renamed"), []byte("af/b-RENAMED"), 1)
	require.Len(t, foreign, len(load.Instances[repoID]))

	// A second own write that spliced into those foreign bytes before any poll
	// read them must not carry the first write's rows forward: they describe
	// bytes the file no longer holds.
	// (Row a is rewritten unchanged, so the spliced array is the foreign one.)
	refreshRowOutcomes.noteWrite(repoID, config.InstanceRowsWrite{
		Before: pinned, After: firstSig, Data: foreign, Instances: foreign, Read: foreign,
		Replaced: map[int]json.RawMessage{0: json.RawMessage(`{"id":"` + rows[0].ID + `","title":"a"}`)},
	})
	_, carried := refreshRowOutcomes.get(repoID, firstSig)
	require.False(t, carried, "an outcome is carried only over the bytes it describes")
	outcome, ok := refreshRowOutcomes.get(repoID, pinned)
	require.True(t, ok)
	require.True(t, outcome.replays(load.Instances[repoID]), "control: the first write's outcome is left as it was")
	prev := loadAllRepoInstancesForRefresh
	t.Cleanup(func() { loadAllRepoInstancesForRefresh = prev })
	loadAllRepoInstancesForRefresh = func() (config.RepoInstancesPollResult, error) {
		return config.RepoInstancesPollResult{
			Instances:  map[string]json.RawMessage{repoID: foreign},
			Missing:    map[string]bool{},
			Signatures: map[string]config.RepoFileSignature{repoID: pinned},
		}, nil
	}
	_, _, _, _, _, err = refreshDaemonInstances(map[string]*session.Instance{})
	require.NoError(t, err)

	outcome, ok = refreshRowOutcomes.get(repoID, pinned)
	require.True(t, ok)
	require.Nil(t, outcome.written, "the carried outcome was dropped for the file's own decode")
	require.Equal(t, "af/b-RENAMED", outcome.rows[1].Branch, "the poll sees the bytes the file holds")
}
