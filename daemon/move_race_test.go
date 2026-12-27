package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// A kill that waited for its op lock while a backend move swapped the
// session's instance is refused before the tombstone (#8911): the instance it
// holds is the one that left, so nothing is torn down or recorded.
func TestKillAfterAMoveIsRefusedBeforeTheTombstone(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	old, _ := registerArchivable(t, m, repoID, repoPath, "mover")
	twin := movedTwin(t, old, old.ID, repoPath)
	swapOnOpLock(t, m, daemonInstanceKey(repoID, "mover"), twin)

	_, err := m.KillSession(KillSessionRequest{Title: "mover", RepoID: repoID})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "moved while the kill waited")
	row, ok := storedRowByTitle(t, repoID, "mover")
	require.True(t, ok, "the record stays")
	assert.False(t, row.UserKilled, "no tombstone was written")
	m.mu.Lock()
	assert.Same(t, twin, m.instances[daemonInstanceKey(repoID, "mover")], "the moved session is still tracked")
	m.mu.Unlock()
}

// kill --forget-record is refused the same way (#8911).
func TestForgetRecordAfterAMoveIsRefused(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	old, _ := registerArchivable(t, m, repoID, repoPath, "mover")
	twin := movedTwin(t, old, old.ID, repoPath)
	swapOnOpLock(t, m, daemonInstanceKey(repoID, "mover"), twin)

	_, _, err := m.ForgetSessionRecord(ForgetSessionRecordRequest{Title: "mover", RepoID: repoID})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "moved while the kill waited")
	_, ok := storedRowByTitle(t, repoID, "mover")
	assert.True(t, ok, "the record stays")
}

// A move carries the session's parent link over to the instance that comes
// in, and ResumeSource carries it back: a parent killed while its child was
// on the destination re-points the destination, and the source the move puts
// back takes that link, not the killed parent (#8911).
func TestMoveSwapCarriesTheParentLinkBothWays(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	g, _ := registerArchivable(t, m, repoID, repoPath, "tree-g")
	p, _ := registerArchivableChild(t, m, repoID, repoPath, "tree-p", g.ID)
	source, _ := registerArchivableChild(t, m, repoID, repoPath, "tree-s", p.ID)
	seedTreeRows(t, repoID, g, p, source)
	key := daemonInstanceKey(repoID, "tree-s")
	dest := movedTwin(t, source, source.ID, repoPath)
	st := &hookMoveSteps{m: m, repoID: repoID, key: key, source: source}

	require.NoError(t, st.swap(source, dest))
	assert.Equal(t, p.ID, dest.TreeNode().ParentID, "the destination keeps the session's parent")

	deleted, err := m.deleteSessionRecord(repoID, "tree-p", p.ID, nil, p.ToInstanceData())
	require.NoError(t, err)
	require.True(t, deleted)
	m.mu.Lock()
	delete(m.instances, daemonInstanceKey(repoID, "tree-p"))
	m.mu.Unlock()
	require.Equal(t, g.ID, dest.TreeNode().ParentID, "the kill moved the tracked destination up")

	require.NoError(t, st.swap(dest, source), "ResumeSource's swap back")
	assert.Equal(t, g.ID, source.TreeNode().ParentID, "the source put back names the survivor, not the killed parent")
}

// A prompt to a row recorded without a stable id is refused when another
// session took its place while the prompt waited: without an id the only
// proof of identity is the pointer (#8911, trackedUnderOpLock's rule).
func TestSendPromptToALegacyRowReplacedMeanwhileIsRefused(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	old, _ := registerArchivable(t, m, repoID, repoPath, "legacy")
	old.ID = ""
	successor := movedTwin(t, old, session.NewInstanceID(), repoPath)
	swapOnOpLock(t, m, daemonInstanceKey(repoID, "legacy"), successor)

	_, err := m.SendPromptWithStatus(SendPromptRequest{Title: "legacy", RepoID: repoID, Prompt: "hi"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "changed while preparing prompt")
}

// An idle suspend's checkpoint does not write the instance a backend move
// replaced (#8911): the suspend and the move share no lock, so a failed
// pause_cmd's recovery write could otherwise land the row the session moved
// away from. The refusal also stops a pause marker on a moved session.
func TestIdlePauseCheckpointRefusesAMovedInstance(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	old, _ := registerArchivable(t, m, repoID, repoPath, "mover")
	twin := movedTwin(t, old, old.ID, repoPath)
	m.mu.Lock()
	m.instances[daemonInstanceKey(repoID, "mover")] = twin
	m.mu.Unlock()

	err := m.idlePauseCheckpoint(repoID)(old)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "moved")
	require.NoError(t, m.idlePauseCheckpoint(repoID)(twin), "the tracked instance still checkpoints")
	assert.Equal(t, "codex", storedProgram(t, repoID), "the stored row is the moved session's")
}

// persistInstanceErr and persistAndPublishInstanceErr snapshot and write
// under the repo row-write lock (#8911): a kill re-points a child's parent
// link inside that lock, so a whole-row write that started before the
// re-point lands after it with the re-pointed link, never the old one.
func TestWholeRowPersistsWaitForTheRowLock(t *testing.T) {
	for name, persist := range map[string]func(*Manager, string, *session.Instance) error{
		"persistInstanceErr":           (*Manager).persistInstanceErr,
		"persistAndPublishInstanceErr": (*Manager).persistAndPublishInstanceErr,
	} {
		t.Run(name, func(t *testing.T) {
			m, repoID, repoPath := newStatusTestManager(t)
			g, _ := registerArchivable(t, m, repoID, repoPath, "tree-g")
			p, _ := registerArchivable(t, m, repoID, repoPath, "tree-p")
			c, _ := registerArchivableChild(t, m, repoID, repoPath, "tree-c", p.ID)
			seedTreeRows(t, repoID, g, p, c)

			rowLock := m.rowWriteLockForRepo(repoID)
			rowLock.Lock()
			done := make(chan error, 1)
			go func() { done <- persist(m, repoID, c) }()
			time.Sleep(150 * time.Millisecond)
			c.SetParentID(g.ID) // the kill's re-point, inside the row lock
			rowLock.Unlock()
			require.NoError(t, <-done)
			assert.Equal(t, g.ID, storedParentID(t, repoID, c.ID), "the write snapshotted after the re-point")
		})
	}
}

// A move's recovery puts the source row back carrying the tracked row's
// parent link as it is at the swap (#8913 review): a kill that re-points the
// tracked row while the source is rebuilt is not undone by the rebuild.
func TestMoveRecoverySourceRowCarriesTheParentLink(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	g, _ := registerArchivable(t, m, repoID, repoPath, "tree-g")
	p, _ := registerArchivable(t, m, repoID, repoPath, "tree-p")
	inst, _ := registerArchivableChild(t, m, repoID, repoPath, "tree-s", p.ID)
	rec := session.NewMoveRecord(inst.ToInstanceData(), "remote", time.Now())
	rec.Source.BackendType = "docker" // differs from the tracked row, so the source is rebuilt

	prev := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(d session.InstanceData, _ *session.RestoreContext) (*session.Instance, error) {
		built, err := session.NewInstance(session.InstanceOptions{ID: d.ID, Title: d.Title, Path: repoPath, Program: "claude", ParentID: d.ParentID})
		inst.SetParentID(g.ID) // a kill of p re-points the tracked row meanwhile
		return built, err
	}
	t.Cleanup(func() { fromInstanceDataForRefresh = prev })

	built, err := m.moveSourceRow(repoID, daemonInstanceKey(repoID, "tree-s"), inst, rec)
	require.NoError(t, err)
	assert.Equal(t, g.ID, built.TreeNode().ParentID, "the rebuilt source names the survivor")
}
