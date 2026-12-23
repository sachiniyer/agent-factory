package daemon

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/move"
	"github.com/sachiniyer/agent-factory/session"
)

// registerBack puts a row mid-way through a move back to local at phase p: the
// sandbox's shape before move.PhaseStarting, the local one from it on. The
// fixture's worktree plays the one the move created, on the branch it set from
// a tip it recorded.
func (f moveFixture) registerBack(t *testing.T, m *Manager, repoID, title string, p move.Phase) *session.Instance {
	t.Helper()
	tip := strings.TrimSpace(gitOut(t, f.repo, "rev-parse", "moving"))
	cleanup := &session.RuntimeCleanupData{Hook: &session.HookRuntimeCleanupData{
		DeleteCmd: f.deleteCmd, Slug: title, AgentResolved: true, AuthSelectorsResolved: true, HasKnownHostsDir: true}}
	src := session.InstanceData{ID: title + "-id", Title: title, Path: f.repo, Status: session.Running, BackendType: "remote",
		Program: "claude", RuntimeCleanup: cleanup, Branch: "moving"}
	w := session.GitWorktreeData{RepoPath: f.repo, WorktreePath: f.wt, SessionName: title, BranchName: "moving"}
	rec := &session.MoveRecord{StartedAt: time.Now(), Program: "claude",
		Source:      session.MoveEndpoint{BackendType: "remote", RuntimeCleanup: cleanup},
		Destination: session.MoveEndpoint{BackendType: "local"}}
	rec.SetPhase(p)
	data := src
	if p != move.PhaseStopping {
		rec.Destination.Worktree = &w
		rec.Branch = &session.MoveBranchTip{Name: "moving", Before: tip, Set: tip}
	}
	if p == move.PhaseStarting || p == move.PhaseCommitted {
		data = session.MoveLocalData(src, w, rec)
	}
	data.Move = rec
	inst, err := session.FromInstanceData(data)
	require.NoError(t, err)
	seedDiskInstanceData(t, repoID, data)
	m.mu.Lock()
	m.instances[daemonInstanceKey(repoID, title)] = inst
	m.mu.Unlock()
	return inst
}

// #8656 PR 5a: a restart at every phase of a move back to local. The sandbox is
// the source here, so delete_cmd runs only once the move committed (its
// release); before that, the local worktree the move made is removed and the
// session goes back to its sandbox row, Lost, for the in-place relaunch.
func TestRecoverMovesBackAtEveryPhase(t *testing.T) {
	for _, tc := range []struct {
		phase    move.Phase
		reaps    int
		wantType string
		wtKept   bool
	}{
		{phase: move.PhaseStopping, reaps: 0, wantType: "remote", wtKept: true},
		{phase: move.PhaseProvisioning, reaps: 0, wantType: "remote", wtKept: false},
		{phase: move.PhaseStarting, reaps: 0, wantType: "remote", wtKept: false},
		{phase: move.PhaseCommitted, reaps: 1, wantType: "local", wtKept: true},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			manager, repoID, repoPath := newStatusTestManager(t)
			f := newMoveFixture(t, repoPath, 0)
			f.registerBack(t, manager, repoID, "back", tc.phase)

			recoverMovesNow(t, manager)

			got := current(manager, repoID, "back")
			require.Nil(t, got.Move())
			require.Equal(t, tc.reaps, f.reaps(t), "delete_cmd releases the sandbox only after the commit")
			require.Equal(t, tc.wantType, got.ToInstanceData().BackendType)
			if tc.wtKept {
				require.FileExists(t, filepath.Join(f.wt, "work.txt"))
			} else {
				require.NoDirExists(t, f.wt, "the worktree the move made is removed")
			}
			if tc.wantType == "remote" {
				require.Equal(t, session.LiveLost, got.GetLiveness(), "the Lost restore relaunches the sandbox agent in place")
				require.False(t, got.MoveOwnsDestination())
			}
		})
	}
}

// Kill during a move back: before the commit it removes the local worktree the
// move made and then kills the sandbox session as usual; after it, the session
// is local and the sandbox it left is reaped first.
func TestKillSettlesAMoveBack(t *testing.T) {
	for _, tc := range []struct {
		phase    move.Phase
		reaps    int
		wantType string
	}{
		{phase: move.PhaseStarting, reaps: 0, wantType: "remote"},
		{phase: move.PhaseCommitted, reaps: 1, wantType: "local"},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			manager, repoID, repoPath := newStatusTestManager(t)
			f := newMoveFixture(t, repoPath, 0)
			inst := f.registerBack(t, manager, repoID, "back", tc.phase)
			got, err := manager.settleMoveBeforeKill(repoID, daemonInstanceKey(repoID, "back"), inst)
			require.NoError(t, err)
			require.Nil(t, got.Move())
			require.Equal(t, tc.reaps, f.reaps(t))
			require.Equal(t, tc.wantType, got.ToInstanceData().BackendType)
		})
	}
}

// The move back is built but not reachable: --backend local stays refused
// until the conversation can come back too (PR 6).
func TestMoveBackStaysRefusedForClients(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	registerHandoffSubject(t, manager, repoID, repoPath, "mover", &handoffBackend{FakeBackend: session.NewFakeBackend()})
	_, err := manager.MoveSessionBackend(HandoffSessionRequest{Title: "mover", RepoID: repoID, Backend: "local"})
	require.ErrorContains(t, err, "not available yet")
}
