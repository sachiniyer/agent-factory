package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/afhome"
	"github.com/sachiniyer/agent-factory/move"
	"github.com/sachiniyer/agent-factory/session"
)

// hookMoveSteps is move.Steps for local → provision_cmd hook (#8656). The order
// and the rollback are move.Run's; each step here is an existing path: the
// relaunch's confirmed stop, the hook runtime's provision, the adopted launch,
// the handoff's mission delivery.
//
// Two instances take turns in the manager's map under one key: the local source
// until move.PhaseStarting, and from then the destination built from
// session.MoveDestinationData. A rollback puts the source back.
type hookMoveSteps struct {
	m           *Manager
	repoID, key string
	brief       string

	source  *session.Instance
	dest    *session.Instance
	rec     *session.MoveRecord
	sandbox *session.MoveSandbox
	stopped bool
	mission string
	// The conversation carry (see SyncAccount and settleCarry); tmp is the scratch dir.
	tmp         string
	carry       *session.MoveCarry
	carried     *session.AgentConversationData
	carryReason string
	ledgered    bool

	workspace, leftBehind, headSHA string
	ignoredDeleted                 []string // a move back's discarded ignored files

	// The hook → local move (toLocalSteps) builds its own record before Run,
	// its own destination row at move.PhaseStarting, and relaunches a sandbox
	// on a rollback; nil means this type's own local → hook behaviour.
	becomeDest  func() error
	relaunchSrc func() error
}

// current is the instance that owns the row right now.
func (st *hookMoveSteps) current() *session.Instance {
	if st.dest != nil {
		return st.dest
	}
	return st.source
}

func (st *hookMoveSteps) persist(inst *session.Instance) error {
	return st.m.persistAndPublishInstanceErr(st.repoID, inst)
}

// swap moves the row from one instance to the other in the manager's map.
// The parent link moves with it, under m.mu (#8911): a kill re-points the
// tracked instance's link, so a parent killed while the session moved has
// re-pointed from, and the instance coming in must not name the killed one —
// in either direction, the move's commit or ResumeSource putting the source
// back.
func (st *hookMoveSteps) swap(from, to *session.Instance) error {
	st.m.mu.Lock()
	defer st.m.mu.Unlock()
	if st.m.instances[st.key] != from {
		return fmt.Errorf("session %q was replaced during the move", from.Title)
	}
	to.SetParentID(from.TreeNode().ParentID)
	st.m.instances[st.key] = to
	return nil
}

func (st *hookMoveSteps) Record(_ context.Context, s move.Session, p move.Phase) error {
	switch p {
	case move.PhaseStopping:
		if st.rec == nil {
			st.rec = session.NewMoveRecord(st.source.ToInstanceData(), "remote", time.Now())
		}
		if err := st.source.Transition(session.BeginMove()); err != nil {
			return err
		}
		st.source.SetMove(st.rec)
		if err := st.persist(st.source); err != nil {
			st.source.SetMove(nil)
			_ = st.source.Transition(session.EndMove())
			return err
		}
		return nil
	case move.PhaseStarting:
		if st.dest != nil {
			// The take-back of a commit write that failed (move.Run).
			st.rec.SetPhase(p)
			st.dest.SetMove(st.rec)
			return st.persist(st.dest)
		}
		if st.becomeDest != nil {
			return st.becomeDest()
		}
		return st.becomeDestination()
	case move.PhaseNone:
		cur := st.current()
		cur.SetMove(nil)
		_ = cur.Transition(session.EndMove())
		return st.persist(cur)
	default:
		cur := st.current()
		st.rec.SetPhase(p)
		if p == move.PhaseCommitted && st.mission != "" {
			// The brief becomes an obligation in the commit's own write, so a crash
			// after the commit cannot lose it; nothing delivers it before then.
			cur.SetPendingHandoffMission(st.mission)
		}
		if p == move.PhaseCommitted && !st.ledgered {
			cur.RecordMoveHandoff(st.rec, backendName(st.rec.Destination.BackendType), st.headSHA, st.conversation())
			st.ledgered = true
		}
		cur.SetMove(st.rec)
		return st.persist(cur)
	}
}

// becomeDestination builds the row in the destination's shape over the live
// sandbox and makes it the session's row, before the destination agent starts.
func (st *hookMoveSteps) becomeDestination() error {
	st.rec.SetPhase(move.PhaseStarting)
	st.rec.Destination.RuntimeCleanup = st.sandbox.Cleanup()
	data := session.MoveDestinationData(st.source.ToInstanceData(), st.rec.Destination.RuntimeCleanup, st.rec)
	if st.carried != nil {
		data = session.WithMoveConversation(data, *st.carried)
	}
	dest, err := fromInstanceDataForRefresh(data, loadRestoreContext(st.repoID, nil))
	if err != nil {
		return fmt.Errorf("building the hook session's row: %w", err)
	}
	pinRowToFile(dest, st.repoID)
	attachSandboxCredentials(st.m, dest)
	if err := dest.BindMoveSandbox(st.sandbox); err != nil {
		return fmt.Errorf("binding the hook sandbox: %w", err)
	}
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

func (st *hookMoveSteps) StopSource(context.Context, move.Session) error {
	if err := st.source.StopAgentForMove(); err != nil {
		return err
	}
	st.stopped = true
	// The brief is read from the local worktree while it is still the session's.
	brief := st.source.BuildMissionBrief(st.source.CurrentAgentName(), st.brief, session.HandoffReasonManual)
	brief.From = st.source.CurrentAgentName() + " on this session's local worktree"
	brief.CrossAgent = true
	st.mission, st.headSHA = brief.Render(), brief.Work.HeadSHA
	// Located now that the agent is stopped: nothing appends to it any more.
	st.carry, st.carryReason = st.source.PlanMoveCarry()
	return nil
}

// Snapshot and SourceUnchanged read the local worktree, the source here.
func (st *hookMoveSteps) Snapshot(ctx context.Context, s move.Session, dir string) (*move.Snapshot, error) {
	return move.LocalSnapshot(ctx, s, dir)
}

func (st *hookMoveSteps) SourceUnchanged(ctx context.Context, s move.Session, snap *move.Snapshot) error {
	return move.SourceUnchanged(ctx, s.Worktree, snap)
}

func (st *hookMoveSteps) SourceRestorable(context.Context, move.Session) error {
	if st.rec == nil {
		return fmt.Errorf("the move has no record")
	}
	if a, err := st.rec.Recovery(); a == move.ActionHold {
		return err
	}
	return nil
}

// ResumeSource puts the source back as the session's row and relaunches its
// agent. The record is written back to PhaseStopping first — the destination is
// confirmed gone, so a restart only resumes the source — and cleared once the
// agent runs.
func (st *hookMoveSteps) ResumeSource(context.Context, move.Session) error {
	if st.dest != nil {
		if err := st.swap(st.dest, st.source); err != nil {
			return err
		}
		// Only its attach resources: the sandbox itself is already reaped.
		_ = st.dest.CloseAttachOnly()
		st.dest = nil
	}
	st.rec.SetPhase(move.PhaseStopping)
	st.rec.Destination.RuntimeCleanup = nil
	st.source.SetMove(st.rec)
	if err := st.persist(st.source); err != nil {
		return err
	}
	if !st.stopped {
		alive, err := st.source.AgentServer().Alive()
		if err != nil || !alive {
			which := "local" // v1.0.388's wording
			if st.relaunchSrc != nil {
				which = "sandbox's"
			}
			return fmt.Errorf("the %s agent's stop was never confirmed and it is not confirmed running either, so it was not relaunched: %v", which, err)
		}
	} else {
		relaunch := st.source.ResumeAgentAfterMove
		if st.relaunchSrc != nil {
			relaunch = st.relaunchSrc
		}
		if err := relaunch(); err != nil {
			return err
		}
	}
	st.source.SetMove(nil)
	_ = st.source.Transition(session.EndMove())
	return st.persist(st.source)
}

func (st *hookMoveSteps) Provision(_ context.Context, s move.Session, _ move.Host, snap *move.Snapshot) (string, func(context.Context) error, error) {
	reap := func(context.Context) error {
		if st.sandbox != nil {
			return st.sandbox.Reap()
		}
		return session.ReapMoveDestination(context.Background(), s.Title, st.rec.Destination)
	}
	sb, err := st.source.ProvisionMoveSandbox(session.MoveProvision{
		Snapshot: snap,
		RecordCleanup: func(c *session.RuntimeCleanupData) error {
			if c != nil && c.Hook != nil {
				// An af older than this one drops the move record and, with it, the
				// only pointer to this sandbox — which may hold the session's synced
				// account and its uncommitted work. Name it where an operator looks.
				st.m.info().Printf("move: session %q: provisioning hook sandbox %q; if it outlives the move, reap it with: %s --name %s",
					s.Title, c.Hook.Slug, c.Hook.DeleteCmd, c.Hook.Slug)
			}
			st.rec.Destination.RuntimeCleanup = c
			st.source.SetMove(st.rec)
			return st.persist(st.source)
		},
	})
	if err != nil {
		return "", reap, err
	}
	st.sandbox = sb
	st.workspace = sb.Worktree()
	return sb.Worktree(), reap, nil
}

func (st *hookMoveSteps) VerifyDestination(_ context.Context, _ move.Session, _ move.Host, snap *move.Snapshot) (string, error) {
	return st.sandbox.RunInWorktree(snap.VerifyCommand())
}

// SyncAccount carries the conversation; the account itself is part of the
// provision (hook_credentials.agent, before the agent-server starts). A carry
// that fails never fails the move: the agent starts fresh with the brief, and
// the response and the ledger say why. A rollback reaps the session dir; a copy
// in the sandbox user's own store stays there.
func (st *hookMoveSteps) SyncAccount(context.Context, move.Session, move.Host) error {
	if st.carry == nil {
		return nil
	}
	conv, err := st.sandbox.CarryConversation(st.carry, filepath.Join(st.tmp, "carry"))
	if err != nil {
		st.carryReason = "the conversation could not be carried to the sandbox, so the agent starts a fresh conversation with the usual brief: " + err.Error()
		return nil
	}
	st.carried = &conv
	return nil
}

// settleCarry counts the carry only when the launch states it resumed the
// carried conversation — silence, or any other id, is a fresh start — and picks
// the mission to match: a short notice, or the full brief.
func (st *hookMoveSteps) settleCarry(resumed string) {
	if st.carried == nil {
		return
	}
	if resumed != st.carried.ID {
		st.carryReason = fmt.Sprintf("the conversation was copied to the sandbox, but the sandbox's agent did not resume it, so the agent starts a fresh conversation with the usual brief; the copy stays in the sandbox user's store under conversation %s", st.carried.ID)
		st.carried = nil
		return
	}
	st.mission = "This session moved from its local worktree to a hook sandbox, and your conversation came with it. " +
		"You now work in " + st.workspace + ", on the same branch, with the uncommitted work verified there. " +
		"The local worktree was moved aside; leave it alone."
	if strings.TrimSpace(st.brief) != "" {
		st.mission += "\n\n" + st.brief
	}
}

// conversation is what the moved agent can read of its conversation.
func (st *hookMoveSteps) conversation() session.HandoffConversation {
	if st.carried != nil {
		return session.HandoffConversation{Carried: true}
	}
	return session.HandoffConversation{CarryFailure: st.carryReason}
}

// StartAgent launches the agent in the adopted worktree — not a first-time
// setup, and with no conversation, so it starts fresh — and confirms it runs.
func (st *hookMoveSteps) StartAgent(context.Context, move.Session, move.Host) error {
	if err := st.dest.Start(false); err != nil {
		return err
	}
	alive, err := st.dest.AgentServer().Alive()
	if err != nil {
		return fmt.Errorf("cannot confirm the sandbox's agent started: %w", err)
	}
	if !alive {
		return fmt.Errorf("the sandbox's agent is not running after its launch")
	}
	st.settleCarry(st.dest.LaunchResumedConversation())
	return nil
}

// ReleaseSource moves the local worktree aside and detaches it. It never fails
// the move and is never retried forever: a worktree git will not move (one with
// submodules) is detached where it is, and the path it is left at is reported.
func (st *hookMoveSteps) ReleaseSource(_ context.Context, s move.Session) error {
	if st.rec.Source.Worktree == nil {
		return nil
	}
	// The source instance no longer owns the row; its agent is already stopped.
	_ = st.source.CloseAttachOnly()
	path, err := session.ReleaseMovedWorktree(*st.rec.Source.Worktree, s.Title, s.ID)
	st.leftBehind = path
	if err != nil {
		st.m.warn().Printf("move: session %q: %v; the branch stays checked out there", s.Title, err)
	}
	return nil
}

// moveTempDirPath is where a move's snapshot bundle is written: <af home>/moves/<id>.
func moveTempDirPath(id string) (string, error) {
	home, err := config.GetConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "moves", id), nil
}

func moveTempDir(id string) (string, error) {
	dir, err := moveTempDirPath(id)
	if err != nil {
		return "", err
	}
	if err := afhome.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}
