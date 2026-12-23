package session

import (
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/move"
)

// MoveRecord is the durable state of a backend move (`af sessions handoff
// --backend`, #8656). It is written before each effect it guards and holds
// everything a restarted daemon needs to finish or undo the move without the
// process that began it: once the row is stored in the destination's shape
// (move.PhaseStarting), nothing else on disk points at the source. It is
// cleared once the move has committed and released its source.
type MoveRecord struct {
	// Phase is how far the move got.
	Phase move.Phase `json:"phase"`
	// StartedAt is when the move began.
	StartedAt time.Time `json:"started_at"`
	// Source is where the session ran before the move: what restores it.
	Source MoveEndpoint `json:"source"`
	// Destination is where the session is moving. Its backend is set when the
	// move begins; its identity is recorded with move.PhaseProvisioning, before
	// anything created there can outlive the process, and completed as soon as
	// provisioning learns more.
	Destination MoveEndpoint `json:"destination"`
	// Program is the agent command the source ran, relaunched on a rollback.
	Program string `json:"program,omitempty"`
	// Conversation is the source agent's conversation, resumed on a rollback.
	Conversation *AgentConversationData `json:"conversation,omitempty"`
	// Branch is the local branch a move back to local set (#8656), so a
	// rollback restores it — only while it still points where the move set it.
	Branch *MoveBranchTip `json:"branch,omitempty"`
	// Held marks a rollback that could not confirm the destination gone: no
	// agent runs, and the daemon retries the reap at its next start. Clients
	// see it; the reason is in the daemon log and the caller's error.
	Held bool `json:"held,omitempty"`
}

// MoveEndpoint is one side of a move: a local worktree, or an off-box runtime
// identified by its cleanup handle.
type MoveEndpoint struct {
	// BackendType is the side's backend, as InstanceData.BackendType spells it.
	BackendType string `json:"backend_type"`
	// Worktree is a local side's worktree.
	Worktree *GitWorktreeData `json:"worktree,omitempty"`
	// TmuxName is a local side's agent tmux session, rebound on a rollback.
	TmuxName string `json:"tmux_name,omitempty"`
	// RuntimeCleanup is an off-box side's cleanup identity: what reaps it, and
	// what reattaches it.
	RuntimeCleanup *RuntimeCleanupData `json:"runtime_cleanup,omitempty"`
}

// SetPhase records p, under the move-back name when the destination is local
// (move.Phase.Back), so an af that predates the move back holds the record.
func (r *MoveRecord) SetPhase(p move.Phase) {
	if r.Destination.BackendType == "local" {
		p = p.Back()
	}
	r.Phase = p
}

// identified reports why e cannot be acted on — restored as a source or reaped
// as a destination — or nil when it can.
func (e MoveEndpoint) identified() error {
	switch {
	case e.BackendType == "local":
		if w := e.Worktree; w == nil || w.RepoPath == "" || w.WorktreePath == "" || w.BranchName == "" {
			return fmt.Errorf("the record has no local worktree")
		}
	case isSandboxBackendType(e.BackendType):
		if e.RuntimeCleanup == nil {
			return fmt.Errorf("the record has no %s cleanup identity", e.BackendType)
		}
	default:
		return fmt.Errorf("the record names no known backend (%q)", e.BackendType)
	}
	return nil
}

// nothingMade reports a move that stopped before its destination: Provision
// records what identifies the destination before it makes anything, so a
// provisioning record with no identity at all has nothing to reap. A move
// refused there (a local branch that diverged, say) resumes its source.
func (r *MoveRecord) nothingMade() bool {
	d := r.Destination
	return r.Phase.Base() == move.PhaseProvisioning && (d.BackendType == "local" || isSandboxBackendType(d.BackendType)) &&
		d.Worktree == nil && d.RuntimeCleanup == nil && d.TmuxName == "" && r.Branch == nil
}

// Recovery is the action a restarted daemon takes for the move, checked against
// what the record holds. Every check runs before any effect: a rollback whose
// source cannot be restored is held before the destination is reaped, since the
// destination may then hold the only running copy of the session. A held move
// returns move.ActionHold with the reason.
func (r *MoveRecord) Recovery() (move.Action, error) {
	a := move.Recover(r.Phase)
	switch a {
	case move.ActionHold:
		return a, fmt.Errorf("move phase %q was written by a newer af; upgrade af to finish it", r.Phase)
	case move.ActionResumeSource, move.ActionReapThenResume:
		if err := r.Source.identified(); err != nil {
			return move.ActionHold, fmt.Errorf("the session cannot be restored where it was: %w", err)
		}
		if a == move.ActionReapThenResume && r.nothingMade() {
			return move.ActionResumeSource, nil
		}
		if a == move.ActionReapThenResume {
			if err := r.Destination.identified(); err != nil {
				return move.ActionHold, fmt.Errorf("the destination cannot be reaped: %w", err)
			}
		}
	case move.ActionRelease:
		if err := r.Source.identified(); err != nil {
			return move.ActionHold, fmt.Errorf("the source cannot be released: %w", err)
		}
	}
	return a, nil
}

// ForClients is the record as clients may see it (#8656): that a move is in
// progress, how far it got, and between which backends. The worktrees, cleanup
// identities (ssh commands, key paths, hook handles), program and conversation
// stay in storage, like InstanceData.RuntimeCleanup.
func (r *MoveRecord) ForClients() *MoveRecord {
	if r == nil {
		return nil
	}
	return &MoveRecord{
		Phase: r.Phase, StartedAt: r.StartedAt, Held: r.Held,
		Source:      MoveEndpoint{BackendType: r.Source.BackendType},
		Destination: MoveEndpoint{BackendType: r.Destination.BackendType},
	}
}

// MoveBranchTip is a local branch a move set: its tip before (empty when the
// move created it) and the tip the move set.
type MoveBranchTip struct {
	Name   string `json:"name"`
	Before string `json:"before,omitempty"`
	Set    string `json:"set"`
}

func cloneMoveEndpoint(e MoveEndpoint) MoveEndpoint {
	if e.Worktree != nil {
		w := *e.Worktree
		if w.BranchCreatedByUs != nil {
			v := *w.BranchCreatedByUs
			w.BranchCreatedByUs = &v
		}
		if w.RelocationRecovery != nil {
			v := *w.RelocationRecovery
			w.RelocationRecovery = &v
		}
		e.Worktree = &w
	}
	e.RuntimeCleanup = e.RuntimeCleanup.clone()
	return e
}

func cloneMoveRecord(r *MoveRecord) *MoveRecord {
	if r == nil {
		return nil
	}
	c := *r
	c.Source = cloneMoveEndpoint(r.Source)
	c.Destination = cloneMoveEndpoint(r.Destination)
	if r.Conversation != nil {
		v := *r.Conversation
		c.Conversation = &v
	}
	if r.Branch != nil {
		v := *r.Branch
		c.Branch = &v
	}
	return &c
}
