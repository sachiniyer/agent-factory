package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The kill tail's untrack guard must NOT treat an empty targetID as a wildcard
// that matches any tracked same-key occupant. A legacy ghost record persisted
// with no stable ID resolves to (instance==nil, targetID==""), and a live
// same-title successor that a racing title-reuse registered into m.instances
// mid-kill would be untracked by the old stableIDMatchesForDaemon wildcard —
// leaving a running session invisible and unmanaged. The narrowed guard mirrors
// the --forget-record path's P3-2 fix (#8286): only current==nil (the normal
// ghost kill, key unoccupied) and current==instance (the live kill) untrack
// unconditionally; a foreign same-key entry is untracked only when its stable ID
// equals the non-empty targetID.

// newLegacyEmptyIDGhostManager seeds a ghost row persisted with NO stable ID
// (the legacy shape: a Loading row older TUI binaries stranded on disk, which
// isLegacyTransientGhost excludes from the durable ID backfill). failLoadFor
// makes refresh refuse to materialize it, so KillSession reaches the untrack
// tail with instance==nil and targetID=="" — the exact shape the wildcard
// guard mishandled.
//
// The row is written via seedDiskInstanceData (raw, skipping ForStorage) so its
// transient Loading status survives on disk — appendInstanceData would recompute
// Status from Liveness and settle it to Lost, which the refresh would then
// backfill a stable ID onto.
func newLegacyEmptyIDGhostManager(t *testing.T, title string) (*Manager, string, string) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)
	seedDiskInstanceData(t, repo.ID, session.InstanceData{
		ID:          "", // legacy: no stable ID
		Title:       title,
		Path:        repoPath,
		TmuxName:    "af_" + title,
		Status:      session.Loading, // legacy transient ghost — excluded from ID backfill
		Liveness:    session.LiveLost,
		BackendType: "local",
		Worktree:    session.GitWorktreeData{RepoPath: repoPath, WorktreePath: repoPath + "/wt"},
	})
	failLoadFor(t, title)
	manager, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)
	manager.mu.Lock()
	_, live := manager.instances[daemonInstanceKey(repo.ID, title)]
	manager.mu.Unlock()
	require.False(t, live, "precondition: the row must fail to materialize, or this exercises the live branch")
	return manager, repo.ID, repoPath
}

// registerSuccessorUnderKey is the racing create's commit, simulated inside the
// kill's mid-flight window: it registers a live successor instance under the same
// repo+title key and persists its record to disk — exactly what the create family
// does under m.mu with no op-lock and no killsInFlight check.
//
// The successor's record is written via seedDiskInstanceData (raw) so it lands
// regardless of the tombstoned ghost's settled status — appendInstanceData would
// refuse a non-Loading same-title row.
func registerSuccessorUnderKey(t *testing.T, m *Manager, repoID, repoPath, title, successorID string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: repoPath, Program: "claude"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	seedDiskInstanceData(t, repoID, session.InstanceData{
		ID:          successorID,
		Title:       title,
		Path:        repoPath,
		Status:      session.Running,
		Liveness:    session.LiveRunning,
		BackendType: "local",
	})
	key := daemonInstanceKey(repoID, title)
	m.mu.Lock()
	m.instances[key] = inst
	m.mu.Unlock()
	return inst
}

// TestGhostKillLegacyEmptyID_MustNotUntrackRacingSuccessor is the deterministic
// reproduction. A legacy no-ID ghost is killed; while the kill is mid-flight
// (inside ghostCleanupWorktree, after the tombstone, before the record delete),
// a same-title create commits a live successor into m.instances and onto disk.
// With the wildcard guard the successor was untracked; with the narrowed guard
// it stays tracked.
func TestGhostKillLegacyEmptyID_MustNotUntrackRacingSuccessor(t *testing.T) {
	manager, repoID, repoPath := newLegacyEmptyIDGhostManager(t, "ghost")
	key := daemonInstanceKey(repoID, "ghost")

	// tmux confirms dead so ghostCleanup reaches the worktree arm.
	stubGhostTmux(t, tmux.PaneStateKnown, nil)

	// The racing create commits inside the kill's window: the hook fires after
	// the tombstone write and before the record delete, so the successor lands
	// in m.instances and on disk before the untrack tail runs.
	var successor *session.Instance
	prevWT := ghostCleanupWorktree
	ghostCleanupWorktree = func(data *session.InstanceData, title string, _ func(*session.InstanceData) error) (git.CleanupState, error, <-chan error) {
		successor = registerSuccessorUnderKey(t, manager, repoID, repoPath, "ghost", "successor-id")
		return git.CleanupSettled, nil, nil
	}
	t.Cleanup(func() { ghostCleanupWorktree = prevWT })

	_, err := manager.KillSession(KillSessionRequest{Title: "ghost", RepoID: repoID})
	require.NoError(t, err)
	require.NotNil(t, successor, "the hook ran and registered the successor")

	// THE FIX: the successor stays tracked. The empty targetID must NOT be a
	// wildcard that untracks a live same-key entry the kill did not resolve.
	manager.mu.Lock()
	tracked := manager.instances[key]
	manager.mu.Unlock()
	assert.Same(t, successor, tracked,
		"the racing successor must NOT be untracked by a legacy no-ID ghost kill — "+
			"a running session becoming invisible leaves it unmanaged (noteAliveObservationLocked / admitHostWake stop applying)")
}

// TestGhostKillLegacyEmptyID_NoSuccessorStillUntracks is the regression guard
// for the normal ghost kill: with no same-key successor registered mid-kill, the
// empty-ID ghost kill still untracks (current==nil arm). The narrow guard must
// not leave a stale entry behind when the key is genuinely unoccupied.
func TestGhostKillLegacyEmptyID_NoSuccessorStillUntracks(t *testing.T) {
	manager, repoID, _ := newLegacyEmptyIDGhostManager(t, "ghost")
	key := daemonInstanceKey(repoID, "ghost")

	stubGhostTmux(t, tmux.PaneStateKnown, nil)
	stubGhostWorktree(t, git.CleanupSettled, nil)

	_, err := manager.KillSession(KillSessionRequest{Title: "ghost", RepoID: repoID})
	require.NoError(t, err)

	manager.mu.Lock()
	_, tracked := manager.instances[key]
	manager.mu.Unlock()
	assert.False(t, tracked,
		"the empty-ID ghost kill must still untrack when the key is unoccupied (current==nil)")
	assert.True(t, diskRowGone(t, repoID, "ghost"), "the legacy ghost row's record is deleted")
}

// TestGhostKillNonEmptyID_LiveKillStillUntracks is the regression guard for the
// live-instance kill arm (current==instance): a non-empty targetID kill of a
// tracked live session must still untrack the entry it resolved.
func TestGhostKillNonEmptyID_LiveKillStillUntracks(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	key := daemonInstanceKey(repoID, "live")
	inst, err := session.NewInstance(session.InstanceOptions{Title: "live", Path: repoPath, Program: "claude"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	require.NotEmpty(t, inst.ID)
	require.NoError(t, appendInstanceData(repoID, inst.ToInstanceData()))
	manager.mu.Lock()
	manager.instances[key] = inst
	manager.mu.Unlock()

	_, err = manager.KillSession(KillSessionRequest{Title: "live", RepoID: repoID})
	require.NoError(t, err)

	manager.mu.Lock()
	_, tracked := manager.instances[key]
	manager.mu.Unlock()
	assert.False(t, tracked, "the live kill (current==instance) must still untrack its resolved entry")
	assert.True(t, diskRowGone(t, repoID, "live"), "the live session's record is deleted")
}
