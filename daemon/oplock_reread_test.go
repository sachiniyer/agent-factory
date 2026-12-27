package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// swapOnOpLock replaces the tracked instance at key with next the first time
// a writer asks for that key's op lock — after it read the old instance and
// before it holds the lock, which is where a backend move that held the lock
// would have swapped it (hookMoveSteps.swap).
func swapOnOpLock(t *testing.T, m *Manager, key string, next *session.Instance) {
	t.Helper()
	done := false
	testHookOpLockFor = func(k string) {
		if k != key || done {
			return
		}
		done = true
		m.mu.Lock()
		if next == nil {
			delete(m.instances, key)
		} else {
			m.instances[key] = next
		}
		m.mu.Unlock()
	}
	t.Cleanup(func() { testHookOpLockFor = nil })
}

// movedTwin is the instance a backend move puts in the map: the same title
// and stable id, a different place (its Program tells the rows apart).
func movedTwin(t *testing.T, old *session.Instance, id, repoPath string) *session.Instance {
	t.Helper()
	twin, err := session.NewInstance(session.InstanceOptions{ID: id, Title: old.Title, Path: repoPath, Program: "codex"})
	require.NoError(t, err)
	twin.SetBackend(session.NewFakeBackend())
	twin.SetStartedForTest(true)
	twin.SetStatusForTest(session.Ready)
	return twin
}

// An attention set that waited for a backend move acts on and persists the
// moved session, never the instance it read before the lock (#8910).
func TestSetAttentionAfterAMoveWritesTheTrackedRow(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	old, _ := registerArchivable(t, m, repoID, repoPath, "mover")
	twin := movedTwin(t, old, old.ID, repoPath)
	swapOnOpLock(t, m, daemonInstanceKey(repoID, "mover"), twin)

	_, _, err := m.SetAttention(SetAttentionRequest{Title: "mover", RepoID: repoID, Reason: "pick one"})
	require.NoError(t, err)
	assert.NotNil(t, twin.Attention(), "the moved session carries the request")
	assert.Nil(t, old.Attention(), "the detached instance is not written")
	assert.Equal(t, "codex", storedProgram(t, repoID), "the stored row is the moved session's")
}

// The input-driven clear takes its instance from a pane's binding, which can
// outlive a move: it clears and persists the tracked row.
func TestAttentionClearAfterAMoveWritesTheTrackedRow(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	old, _ := registerArchivable(t, m, repoID, repoPath, "mover")
	twin := movedTwin(t, old, old.ID, repoPath)
	at := time.Unix(5_000, 0).UTC()
	_, err := old.SetAttention("ask", at)
	require.NoError(t, err)
	_, err = twin.SetAttention("ask", at)
	require.NoError(t, err)
	swapOnOpLock(t, m, daemonInstanceKey(repoID, "mover"), twin)

	m.clearAttentionNow(old, at)
	assert.Nil(t, twin.Attention(), "the moved session's request is cleared")
	assert.Equal(t, "codex", storedProgram(t, repoID), "the stored row is the moved session's")
}

// A session that another session replaced (a new id under the title), or
// that is gone, is refused rather than written.
func TestOpLockRereadRefusesAReplacedOrGoneSession(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	old, _ := registerArchivable(t, m, repoID, repoPath, "mover")
	other := movedTwin(t, old, session.NewInstanceID(), repoPath)
	swapOnOpLock(t, m, daemonInstanceKey(repoID, "mover"), other)

	_, _, err := m.SetAttention(SetAttentionRequest{Title: "mover", RepoID: repoID, Reason: "pick one"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "replaced by another session")
	assert.Nil(t, other.Attention())
	assert.NotEqual(t, "codex", storedProgram(t, repoID), "nothing was written")

	m.mu.Lock()
	delete(m.instances, daemonInstanceKey(repoID, "mover"))
	m.mu.Unlock()
	_, err = m.trackedUnderOpLock(repoID, old)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no longer tracked")
}

func storedProgram(t *testing.T, repoID string) string {
	t.Helper()
	row, ok := storedRowByTitle(t, repoID, "mover")
	require.True(t, ok)
	return row.Program
}

// A tab create that waited for a backend move is refused: its kind check and
// remote wake ran on the instance that left (#8912 review).
func TestCreateTabAfterAMoveIsRefused(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	old, _ := registerArchivable(t, m, repoID, repoPath, "mover")
	twin := movedTwin(t, old, old.ID, repoPath)
	swapOnOpLock(t, m, daemonInstanceKey(repoID, "mover"), twin)

	_, err := m.CreateTab(CreateTabRequest{Title: "mover", RepoID: repoID, Kind: "web", URL: "http://localhost:3000"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "moved while this tab waited")
	assert.NotEqual(t, "codex", storedProgram(t, repoID), "nothing was written")
}
