package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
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
	// conv is the row's recorded conversation (#8656 PR 6): the one carried
	// back, and carried is its transcript as fetched, for the recheck.
	conv      session.AgentConversationData
	carriedAt session.MoveConversationResponse
}

func newToLocalSteps(m *Manager, repoID, key string, source *session.Instance, brief string, admitted session.WorkspaceFacts, discard bool) *toLocalSteps {
	st := &toLocalSteps{hookMoveSteps: &hookMoveSteps{m: m, repoID: repoID, key: key, source: source, brief: brief},
		admitted: admitted, discardIgnored: discard}
	data := source.ToInstanceData()
	st.rec = &session.MoveRecord{StartedAt: time.Now(), Program: data.Program,
		Source:      session.MoveEndpoint{BackendType: data.BackendType, RuntimeCleanup: data.RuntimeCleanupForMove()},
		Destination: session.MoveEndpoint{BackendType: "local"}}
	st.rec.SetPhase(move.PhaseStopping)
	st.conv = source.AgentConversation()
	st.becomeDest = st.becomeLocal
	st.relaunchSrc = source.RelaunchInPlace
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
	if st.carriedAt.ID != "" {
		again, _, err := st.source.RemoteMoveConversation(st.conv.ID, "", true)
		if err != nil {
			return fmt.Errorf("rechecking the sandbox's conversation: %w", err)
		}
		if again.TranscriptSize != st.carriedAt.TranscriptSize || again.TranscriptBlob != st.carriedAt.TranscriptBlob {
			return fmt.Errorf("the sandbox's conversation changed after it was carried, so the move was rolled back; move again once it is quiet")
		}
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

// SyncAccount carries the conversation back, after the stop (so its last turn
// is in it) and before the local agent starts. The sandbox is released only
// after the commit, so the transcript is installed here, or saved in a named
// directory here, before anything can delete it there; failing both rolls the
// move back.
func (st *toLocalSteps) SyncAccount(_ context.Context, s move.Session, _ move.Host) error {
	if !st.conv.HasID() {
		// Asked again now the agent is stopped: only a confirmed "none" starts
		// fresh, since the sandbox and any copy there are deleted after.
		if _, _, err := st.source.RemoteMoveConversation("", "", true); err != nil {
			return fmt.Errorf("carrying the conversation back: %w", err)
		}
		// Nothing failed: the reply's carry_failure stays empty, and the CLI
		// says in its text that there was no conversation.
		return nil
	}
	resp, archive, err := st.source.RemoteMoveConversation(st.conv.ID, st.tmp, false)
	if err != nil {
		return fmt.Errorf("carrying the conversation back: %w", err)
	}
	store, err := st.source.MoveBackStore(st.workspace)
	if err != nil {
		return fmt.Errorf("carrying the conversation back: %w", err)
	}
	saveDir, err := movedConversationDir(s.ID)
	if err != nil {
		return err
	}
	saved, why, err := session.InstallMoveCarryBack(archive, st.conv, st.workspace, store, saveDir)
	if err != nil {
		return fmt.Errorf("carrying the conversation back: %w", err)
	}
	st.carriedAt = resp
	if saved != "" {
		st.carryReason = fmt.Sprintf("%s: the sandbox's conversation is saved in %s, and the agent starts a fresh conversation with the usual brief", why, saved)
		return nil
	}
	conv := st.conv
	st.carried = &conv
	return nil
}

// VerifyDestination answers with the tree verified before any setup hook ran:
// a hook may write the tree afterwards, as in any new worktree.
func (st *toLocalSteps) VerifyDestination(context.Context, move.Session, move.Host, *move.Snapshot) (string, error) {
	return st.tree, nil
}

// becomeLocal makes the row the local session's, in the local shape, before its
// agent starts.
func (st *toLocalSteps) becomeLocal() error {
	st.rec.SetPhase(move.PhaseStarting)
	// The local agent's tmux name is on disk before the agent can exist, so a
	// rollback — after a restart too — can stop it before relaunching the
	// sandbox's (session.MoveRecord.ReapDestination).
	src := st.source.ToInstanceData()
	st.rec.Destination.TmuxName = session.LocalTmuxName(src.Title, src.Program)
	data := session.MoveLocalData(src, *st.rec.Destination.Worktree, st.rec)
	if st.carried != nil {
		// Only a conversation proven installed here is resumed.
		data = session.WithMoveConversation(data, *st.carried)
	}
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
	if err := startLocalMoveAgent(st.dest); err != nil {
		return err
	}
	if st.carried != nil {
		if !st.dest.ResumeConversationOutcome().Carried {
			st.carryReason = fmt.Sprintf("the conversation was installed here, but the local agent did not resume it, so it starts a fresh conversation with the usual brief; the copy stays in the local store under conversation %s", st.carried.ID)
			st.carried = nil
		} else {
			st.mission = "This session moved back from its hook sandbox to its local worktree, and your conversation came with it. You now work in " +
				st.workspace + ", on the same branch, with the sandbox's work verified here."
			if strings.TrimSpace(st.brief) != "" {
				st.mission += "\n\n" + st.brief
			}
		}
	}
	return nil
}

// movedConversationDir is where a conversation a move back could not install
// is kept: <af home>/moved-conversations/<id>. Nothing removes it.
func movedConversationDir(id string) (string, error) {
	home, err := config.GetConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "moved-conversations", id), nil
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
	// Set before the teardown: the move has committed, so these go with the
	// sandbox even when delete_cmd fails now and is retried later.
	st.ignoredDeleted = st.admitted.Ignored
	if err := st.source.TeardownRemoteForMove(); err != nil {
		return fmt.Errorf("moved to local, but tearing the sandbox down failed (it is retried at the next daemon start): %w", err)
	}
	return nil
}
