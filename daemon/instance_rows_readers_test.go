package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// TestAccountLimitEvidenceReusesThePollsParse pins #6976: the account loops
// read every instances.json on their own timers and decoded every row each
// time. After a refresh has parsed the files, a pass over unchanged files
// decodes nothing; a changed file is decoded once; and the answer and errors
// are what a fresh decode gives.
func TestAccountLimitEvidenceReusesThePollsParse(t *testing.T) {
	_, repoID, repoPath := newStatusTestManager(t)
	rows := make([]session.InstanceData, 0, 501)
	for i := range 500 {
		rows = append(rows, session.InstanceData{ID: session.NewInstanceID(), Title: fmt.Sprintf("archived-%d", i),
			Path: repoPath, Status: session.Archived, Liveness: session.LiveArchived})
	}
	rows = append(rows, session.InstanceData{ID: session.NewInstanceID(), Title: "walled", Path: repoPath, Status: session.Ready,
		AccountLimitObservations: []session.AccountLimitObservationData{{Agent: "codex", Account: "work", ResetAt: time.Now().Add(time.Hour)}}})
	write := func(rows []session.InstanceData) {
		raw, err := json.Marshal(rows)
		require.NoError(t, err)
		require.NoError(t, config.LoadState().SaveInstances(repoID, raw))
	}
	write(rows)

	clock := time.Now().Add(time.Second)
	t.Cleanup(refreshRepoFileCache.SetRacyClockForTest(func() time.Time { return clock }))
	prev := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(d session.InstanceData, _ *session.RestoreContext) (*session.Instance, error) {
		return &session.Instance{ID: d.ID, Title: d.Title}, nil
	}
	t.Cleanup(func() { fromInstanceDataForRefresh = prev })
	_, _, _, _, _, err := refreshDaemonInstances(nil)
	require.NoError(t, err)

	freshInstanceRowDecodes.Store(0)
	for range 3 {
		got, err := loadPersistedAccountLimitObservations()
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, "work", got[0].Account)
	}
	require.Zero(t, freshInstanceRowDecodes.Load(), "unchanged files were decoded again")

	// A changed file is read and decoded afresh, once per pass.
	rows[len(rows)-1].AccountLimitObservations[0].Account = "personal"
	write(rows)
	clock = clock.Add(time.Second)
	got, err := loadPersistedAccountLimitObservations()
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "personal", got[0].Account, "a changed file must be read as it is now")
	require.Equal(t, int64(1), freshInstanceRowDecodes.Load())

	// A corrupt file fails the reader exactly as a fresh decode does.
	path, err := config.RepoInstancesPath(repoID)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(`[{"title": "torn`), 0o600))
	clock = clock.Add(time.Second)
	_, err = loadPersistedAccountLimitObservations()
	require.ErrorContains(t, err, "decode account-limit observations for repo "+repoID)
}
