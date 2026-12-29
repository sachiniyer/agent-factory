package daemon

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// TestRefreshLoadsAProjectsRowsThroughOneContext pins #6976: a refresh pass —
// the daemon's start above all — loads every row of one project through ONE
// restore context, so the project's repository and config are resolved once
// (#6446's batch), not once per live session. Another project gets its own.
func TestRefreshLoadsAProjectsRowsThroughOneContext(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	seen := map[string][]*session.RestoreContext{}
	prev := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(d session.InstanceData, rc *session.RestoreContext) (*session.Instance, error) {
		seen[d.Path] = append(seen[d.Path], rc)
		return &session.Instance{ID: d.ID, Title: d.Title}, nil
	}
	t.Cleanup(func() { fromInstanceDataForRefresh = prev })

	for repoID, path := range map[string]string{"repo-a": "/proj/a", "repo-b": "/proj/b"} {
		rows := []session.InstanceData{
			{ID: repoID + "-1", Title: "one", Path: path},
			{ID: repoID + "-2", Title: "two", Path: path},
			{ID: repoID + "-3", Title: "three", Path: path},
		}
		raw, err := json.Marshal(rows)
		require.NoError(t, err)
		require.NoError(t, config.SaveRepoInstances(repoID, raw))
	}

	_, _, _, _, _, err := refreshDaemonInstances(nil)
	require.NoError(t, err)
	require.Len(t, seen["/proj/a"], 3)
	require.Len(t, seen["/proj/b"], 3)
	for path, contexts := range seen {
		require.NotNil(t, contexts[0])
		for _, rc := range contexts[1:] {
			require.Same(t, contexts[0], rc, "every row of %s must load through one context", path)
		}
	}
	require.NotSame(t, seen["/proj/a"][0], seen["/proj/b"][0], "each project has its own context")
}
