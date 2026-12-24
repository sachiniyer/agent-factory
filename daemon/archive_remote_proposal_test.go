package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// #8654: an archive that removes the sandbox removes the proposal working copy
// in it. While that copy holds text that was never checkpointed, the archive
// is refused before anything is pushed or reaped, names the files, and leaves
// the session running; --force archives it anyway.
func TestArchiveRemoteSession_RefusesToDropUncheckpointedProposalEdits(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	srv := newSandboxProbeServer(t, "af/pushed-branch")
	inst, _, reap := registerStartedRemoteWithReap(t, manager, repoID, repoPath, "remote-worker", srv.url, session.Running)
	srv.uncheckpointed.Store([]string{"notes.md", "plan.md"})
	before := inst.GetLiveness()

	_, _, err := manager.ArchiveSession(ArchiveSessionRequest{Title: "remote-worker", RepoID: repoID})
	require.Error(t, err)
	for _, want := range []string{"notes.md, plan.md", "/sd/proposal/p", "af proposal checkpoint", "--force"} {
		assert.Contains(t, err.Error(), want)
	}
	assert.Equal(t, int32(0), srv.archiveCalls.Load(), "nothing is pushed before the refusal")
	assert.Equal(t, 0, reap.count(), "nothing is reaped")
	assert.Equal(t, before, inst.GetLiveness(), "the session keeps its liveness; a refusal is not a failure that sends it to Lost")

	_, _, err = manager.ArchiveSession(ArchiveSessionRequest{Title: "remote-worker", RepoID: repoID, Force: true})
	require.NoError(t, err)
	assert.Equal(t, session.LiveArchived, inst.GetLiveness())
	assert.Equal(t, 1, reap.count())
}

// A sandbox whose copy holds nothing uncheckpointed, or whose agent-server
// predates the route (every other probe-server test), archives as before.
func TestArchiveRemoteSession_CheckpointedProposalArchives(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	srv := newSandboxProbeServer(t, "af/pushed-branch")
	inst, _, _ := registerStartedRemoteWithReap(t, manager, repoID, repoPath, "remote-worker", srv.url, session.Running)
	srv.uncheckpointed.Store([]string(nil))

	_, _, err := manager.ArchiveSession(ArchiveSessionRequest{Title: "remote-worker", RepoID: repoID})
	require.NoError(t, err)
	assert.Equal(t, session.LiveArchived, inst.GetLiveness())
}
