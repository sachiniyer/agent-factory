package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// TestPruneSessions_IDScopesToOneSession: `prune --id` (#6316) lists, sizes and
// deletes only the named session; its sibling in the same project is not even
// evaluated, and an unknown id is a skip rather than an empty success.
func TestPruneSessions_IDScopesToOneSession(t *testing.T) {
	manager, repoID, repoPath, _, keptPath := seedPrunableArchive(t, "kept-row")
	target, wtPath := registerArchivable(t, manager, repoID, repoPath, "target-row")
	commitFixtureDirty(t, wtPath)
	target.SetBackend(&recoverFakeBackend{FakeBackend: session.NewFakeBackend()})
	targetPath, _, err := manager.ArchiveSession(ArchiveSessionRequest{Title: "target-row", RepoID: repoID})
	require.NoError(t, err)
	time.Sleep(5 * time.Millisecond)

	req := PruneSessionsRequest{ID: target.ID, OlderThan: "1ms"}
	resp, err := manager.PruneSessions(req)
	require.NoError(t, err)
	require.Len(t, resp.Candidates, 1)
	assert.Equal(t, "target-row", resp.Candidates[0].Title)
	assert.Empty(t, resp.Skipped, "the sibling is out of scope, not skipped")

	req.Apply, req.Only = true, []string{target.ID}
	resp, err = manager.PruneSessions(req)
	require.NoError(t, err)
	require.Len(t, resp.Pruned, 1)
	assert.False(t, exists(targetPath))
	assert.True(t, exists(keptPath), "a session outside --id must be untouched")

	resp, err = manager.PruneSessions(PruneSessionsRequest{ID: "no-such-id", OlderThan: "1ms"})
	require.NoError(t, err)
	require.Len(t, resp.Skipped, 1)
	assert.Equal(t, "no-such-id", resp.Skipped[0].ID)

	_, err = manager.PruneSessions(PruneSessionsRequest{ID: target.ID, All: true, OlderThan: "1ms"})
	require.Error(t, err)
}
