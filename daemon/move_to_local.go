package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/move"
	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
)

// toLocalSteps is move.Steps for provision_cmd hook → local (#8656 PR 5a). It
// shares hookMoveSteps' record, fence, row swap and rollback, and replaces the
// effects that face the other way: the sandbox agent is stopped and relaunched
// through its agent-server, the snapshot is the sandbox's own (fetched and
// rechecked), and the destination is a local worktree made by the local create's
// code. The sandbox is released through its own teardown once the move commits.
type toLocalSteps struct {
	*hookMoveSteps
	admitted       session.WorkspaceFacts
	discardIgnored bool
	gw             *sessiongit.GitWorktree
	tree           string
}

func newToLocalSteps(m *Manager, repoID, key string, source *session.Instance, brief string, admitted session.WorkspaceFacts, discard bool) *toLocalSteps {
	st := &toLocalSteps{hookMoveSteps: &hookMoveSteps{m: m, repoID: repoID, key: key, source: source, brief: brief},
		admitted: admitted, discardIgnored: discard}
	data := source.ToInstanceData()
	st.rec = &session.MoveRecord{Phase: move.PhaseStopping, StartedAt: time.Now(), Program: data.Program,
		Source:      session.MoveEndpoint{BackendType: data.BackendType, RuntimeCleanup: data.RuntimeCleanupForMove()},
		Destination: session.MoveEndpoint{BackendType: "local"}}
	st.becomeDest = st.becomeLocal
	st.relaunchSrc = source.RelaunchRemoteAfterMove
	return st
}

func (st *toLocalSteps) StopSource(context.Context, move.Session) error {
	if err := st.source.StopRemoteAgentForMove(); err != nil {
		return err
	}
	st.stopped = true
	return nil
}

// Snapshot fetches the sandbox's snapshot and rechecks, now that its agent has
// stopped, everything admission checked: a refusal that is new rolls back.
func (st *toLocalSteps) Snapshot(_ context.Context, _ move.Session, dir string) (*move.Snapshot, error) {
	snap, facts, err := st.source.RemoteMoveSnapshot(dir)
	if err != nil {
		return nil, err
	}
	if err := session.MoveBackRefusal(facts, st.discardIgnored, &st.admitted); err != nil {
		snap.Cleanup()
		return nil, fmt.Errorf("after the sandbox's agent stopped: %w", err)
	}
	st.headSHA = snap.Head
	return snap, nil
}

// SourceUnchanged describes the sandbox again, writing nothing: the same branch,
// head and tree, and nothing new to refuse.
func (st *toLocalSteps) SourceUnchanged(_ context.Context, _ move.Session, snap *move.Snapshot) error {
	now, facts, err := st.source.RemoteMoveRecheck()
	if err != nil {
		return fmt.Errorf("rechecking the sandbox: %w", err)
	}
	if now.Branch != snap.Branch || now.Head != snap.Head || now.Tree != snap.Tree {
		return fmt.Errorf("the sandbox's workspace changed after the snapshot, so the move was rolled back; move again once it is quiet")
	}
	return session.MoveBackRefusal(facts, st.discardIgnored, &st.admitted)
}

// Provision sets the local branch and makes the worktree. Its identity — the
// worktree's path and the branch tip it replaces — is recorded before either
// is changed, so a rollback or a restart removes exactly what the move made.
func (st *toLocalSteps) Provision(ctx context.Context, s move.Session, _ move.Host, snap *move.Snapshot) (string, func(context.Context) error, error) {
	reap := func(ctx context.Context) error { return st.rec.ReapDestination(ctx, s.Title) }
	tip, err := session.PrepareLocalMoveBranch(st.source.Path, s.ID, snap)
	if err != nil {
		return "", nil, err
	}
	gw, data, err := st.source.LocalMoveWorktree(snap.Branch)
	if err != nil {
		return "", nil, err
	}
	st.rec.Destination.Worktree, st.rec.Branch, st.gw = &data, tip, gw
	if err := st.Record(ctx, s, move.PhaseProvisioning); err != nil {
		return "", nil, err
	}
	if err := session.ApplyLocalMoveBranch(st.source.Path, tip); err != nil {
		return "", reap, err
	}
	if st.tree, err = session.SetupLocalMoveWorktree(gw, snap); err != nil {
		return "", reap, err
	}
	st.workspace = data.WorktreePath
	return data.WorktreePath, reap, nil
}

// VerifyDestination answers with the tree verified before any setup hook ran:
// a hook may write the tree afterwards, as in any new worktree.
func (st *toLocalSteps) VerifyDestination(context.Context, move.Session, move.Host, *move.Snapshot) (string, error) {
	return st.tree, nil
}

// becomeLocal makes the row the local session's, in the local shape, before its
// agent starts.
func (st *toLocalSteps) becomeLocal() error {
	st.rec.Phase = move.PhaseStarting
	// The local agent's tmux name is on disk before the agent can exist, so a
	// rollback — after a restart too — can stop it before relaunching the
	// sandbox's (session.MoveRecord.ReapDestination).
	src := st.source.ToInstanceData()
	st.rec.Destination.TmuxName = session.MoveLocalData(src, *st.rec.Destination.Worktree, nil).TmuxName
	data := session.MoveLocalData(src, *st.rec.Destination.Worktree, st.rec)
	dest, err := fromInstanceDataForRefresh(data, loadRestoreContext(st.repoID, nil))
	if err != nil {
		return fmt.Errorf("building the local session's row: %w", err)
	}
	attachSandboxCredentials(st.m, dest)
	if err := st.swap(st.source, dest); err != nil {
		return err
	}
	st.dest = dest
	if err := st.persist(dest); err != nil {
		_ = st.swap(dest, st.source)
		st.dest = nil
		return err
	}
	return nil
}

// StartAgent starts the local agent, fresh, in the new worktree; its brief is
// read there and delivered once the move commits.
func (st *toLocalSteps) StartAgent(context.Context, move.Session, move.Host) error {
	agent := st.dest.CurrentAgentName()
	brief := st.dest.BuildMissionBrief(agent, st.brief, session.HandoffReasonManual)
	brief.From, brief.CrossAgent = agent+" in this session's sandbox", true
	st.mission = brief.Render()
	return startLocalMoveAgent(st.dest)
}

// startLocalMoveAgent starts the local agent fresh in the new worktree and
// confirms it runs. A var for tests.
var startLocalMoveAgent = func(dest *session.Instance) error {
	if err := dest.ResumeAgentAfterMove(); err != nil {
		return err
	}
	if alive, err := dest.AgentServer().Alive(); err != nil || !alive {
		return fmt.Errorf("cannot confirm the local agent started: %v", err)
	}
	return nil
}

// ReleaseSource tears the sandbox down through its own teardown: the synced
// account written back and released, the callback credential revoked, then
// delete_cmd. A failure is retried from the record at the next daemon start.
func (st *toLocalSteps) ReleaseSource(ctx context.Context, s move.Session) error {
	if err := st.source.TeardownRemoteForMove(); err != nil {
		return fmt.Errorf("moved to local, but tearing the sandbox down failed (it is retried at the next daemon start): %w", err)
	}
	st.leftBehind = session.MoveSafeList(st.admitted.Ignored)
	return nil
}
