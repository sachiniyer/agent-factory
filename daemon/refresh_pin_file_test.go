package daemon

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// TestRowsSharingAPrimedContextStayInTheirOwnFiles (#8861 review): a probe's
// primed context is shared by every deferred row with the same workspace
// path, whichever instances file each came from. Each row is pinned to its
// own file right after it is built, never through that shared context, so a
// checkpoint writes each back to the file it was read from. Both rows use a
// path outside any repository, whose path-derived key names a third file.
func TestRowsSharingAPrimedContextStayInTheirOwnFiles(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	isolateDeferredConfigRows(t)
	workspace := t.TempDir()
	derived := session.RepoIDForStoragePath(workspace)
	require.NotContains(t, []string{"repo-a", "repo-b"}, derived, "anti-vacuous: re-deriving the key would name a third file")

	primed := session.NewRestoreContext()
	const tick = uint64(1)
	row := func(repoID, title string) (string, session.InstanceData) {
		key := daemonInstanceKey(repoID, title)
		deferredConfigRows.Lock()
		deferredConfigRows.rows[key] = &deferredConfigRow{
			repoID: repoID, path: workspace, title: title,
			primed: primed, primedTick: tick, seen: tick, seenAt: time.Now(),
		}
		deferredConfigRows.Unlock()
		return key, session.InstanceData{
			ID: session.NewInstanceID(), Title: title, Path: workspace, Program: "claude",
			Status: session.Archived, Liveness: session.LiveArchived, BackendType: "docker",
			Branch: "af/" + title, CreatedAt: time.Now(),
		}
	}

	var built []*session.Instance
	var shared []*session.RestoreContext
	fromInstanceDataWithContextForRefresh = func(d session.InstanceData, rc *session.RestoreContext) (*session.Instance, error) {
		shared = append(shared, rc)
		return session.FromInstanceDataWithContext(d, rc)
	}
	for _, repoID := range []string{"repo-a", "repo-b"} {
		key, data := row(repoID, "from-"+repoID)
		inst, err := materializeRefreshRow(tick, repoID, key, data, nil)
		require.NoError(t, err)
		require.NotNil(t, inst)
		built = append(built, inst)
	}
	require.Len(t, shared, 2)
	require.Same(t, shared[0], shared[1], "anti-vacuous: both rows were built through the one primed context")

	storage, err := session.NewStorage(config.LoadState(), "")
	require.NoError(t, err)
	require.NoError(t, storage.SaveInstances(built))

	for _, repoID := range []string{"repo-a", "repo-b"} {
		raw, err := config.LoadRepoInstances(repoID)
		require.NoError(t, err)
		var rows []session.InstanceData
		require.NoError(t, json.Unmarshal(raw, &rows))
		require.Len(t, rows, 1, "%s holds exactly its own row", repoID)
		require.Equal(t, "from-"+repoID, rows[0].Title)
	}
	raw, err := config.LoadRepoInstances(derived)
	require.NoError(t, err)
	var stray []session.InstanceData
	if len(raw) > 0 {
		require.NoError(t, json.Unmarshal(raw, &stray))
	}
	require.Empty(t, stray, "no row moved into the file its path derives")
}
