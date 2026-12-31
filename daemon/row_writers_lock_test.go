package daemon

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// A kill re-points its children's parent links under the repo's row-write
// lock, so a whole-row writer that snapshots and writes outside that lock can
// put the old link back on disk (#8914). These tests read which lock is held
// at the write itself, so they fail on structure, not on a lost race.

// rowLockHeldAtWrite installs a persist hook that records, for every write
// of title, whether the repo's row-write lock was held at that moment.
func rowLockHeldAtWrite(t *testing.T, m *Manager, repoID, title string) *[]bool {
	t.Helper()
	held := &[]bool{}
	prev := testHookPersistInstanceData
	t.Cleanup(func() { testHookPersistInstanceData = prev })
	testHookPersistInstanceData = func(id string, data session.InstanceData) error {
		if id == repoID && data.Title == title {
			lock := m.rowWriteLockForRepo(repoID)
			free := lock.TryLock()
			if free {
				lock.Unlock()
			}
			*held = append(*held, !free)
		}
		return nil
	}
	return held
}

// The first group only needed the lock: CreateTab, RenameTab and ReorderTab
// each snapshot and write their row under it.
func TestTabWritesPersistUnderLock(t *testing.T) {
	const title = "tabrowlock"
	manager, repo := tabEventSession(t, title)
	// The fixture seeds a row with no stable id, which the first refresh
	// backfills through persistLegacyInstanceID, a write outside this PR. Seed
	// the id the session already has, so every recorded write is a tab write.
	manager.mu.Lock()
	inst := manager.instances[daemonInstanceKey(repo.ID, title)]
	manager.mu.Unlock()
	seedDiskInstanceWithID(t, repo.ID, inst.ID, title, inst.Path)
	held := rowLockHeldAtWrite(t, manager, repo.ID, title)

	for _, name := range []string{"one", "two"} {
		_, err := manager.CreateTab(CreateTabRequest{Title: title, RepoID: repo.ID, Kind: "web", URL: "http://localhost:5173", Name: name})
		require.NoError(t, err)
	}
	_, err := manager.RenameTab(RenameTabRequest{Title: title, RepoID: repo.ID, TabName: "one", NewName: "renamed"})
	require.NoError(t, err)
	_, _, err = manager.ReorderTab(ReorderTabRequest{Title: title, RepoID: repo.ID, TabName: "two", NewIndex: 1})
	require.NoError(t, err)

	require.Equal(t, []bool{true, true, true, true}, *held, "every tab write must hold the row-write lock")
}

// The second group writes a row the caller built earlier, so the link is read
// again under the lock: the handoff checkpoint keeps the parent a kill moved
// the session to after the checkpoint was built.
func TestHandoffCheckpointRereadsParentUnderLock(t *testing.T) {
	const title = "handoffrowlock"
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, title, session.NewFakeBackend(), true, session.Running)
	inst.SetParentID("killed-parent")
	checkpoint := inst.ToInstanceData()
	// A kill of the parent lands between the checkpoint and its write.
	inst.SetParentID("grandparent")
	held := rowLockHeldAtWrite(t, manager, repoID, title)

	require.NoError(t, manager.persistHandoffCheckpointErr(repoID, inst, checkpoint))

	require.Equal(t, []bool{true}, *held, "the checkpoint must be written under the row-write lock")
	raw, err := config.LoadRepoInstances(repoID)
	require.NoError(t, err)
	var rows []session.InstanceData
	require.NoError(t, json.Unmarshal(raw, &rows))
	require.Len(t, rows, 1)
	require.Equal(t, "grandparent", rows[0].ParentID, "the write must carry the link read under the lock")
}

// CloseTab's settled write is the other link read again under the lock. The
// kill's re-point lands during the teardown, after the commit, and the settled
// write must hold the lock and keep it.
func TestCloseTabSettledWriteUnderLock(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)
	manager, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)

	const title = "closerowlock"
	agentName := "af_" + title + "_agent"
	mockExec, _ := unkillableTabExec(map[string]bool{agentName: true}, nil)
	var inst *session.Instance
	run := mockExec.RunFunc
	mockExec.RunFunc = func(cmd *exec.Cmd) error {
		if strings.Contains(cmd.String(), "kill-session") && strings.Contains(cmd.String(), agentName+"__btop") {
			inst.SetParentID("grandparent")
		}
		return run(cmd)
	}
	inst = startedLocalTabInstanceWithExec(t, manager, repo.ID, repoPath, title, agentName, mockExec)
	inst.SetParentID("killed-parent")
	created, err := manager.CreateTab(CreateTabRequest{Title: title, RepoID: repo.ID, Command: "btop -t"})
	require.NoError(t, err)
	held := rowLockHeldAtWrite(t, manager, repo.ID, title)

	_, err = manager.closeTabRequestedBy(CloseTabRequest{Title: title, RepoID: repo.ID, TabID: created.ID}, "internal daemon caller")
	require.NoError(t, err)

	// The staged write runs under instance.mu, so it stays outside the lock;
	// the settled write is the second and last.
	require.Len(t, *held, 2, "a confirmed close writes the staged and the settled row")
	require.True(t, (*held)[1], "the settled write must hold the row-write lock")
	data := persistedInstance(t, repo.ID)
	require.Empty(t, data.PendingTabCleanup, "precondition: the settled write landed")
	require.Equal(t, "grandparent", data.ParentID, "the settled write must keep the re-pointed link")
}
