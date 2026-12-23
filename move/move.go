package move

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Host is a move destination.
type Host struct {
	Name string
	// SSH is the ssh command af uses for the host WITHOUT the destination
	// (options only); SSHDest is the destination. Both are empty for a free-form
	// sandbox.ssh command that embeds the host, which sets SSHFullCmd instead.
	SSH, SSHDest string
	// SSHFullCmd is the complete command when it cannot be split; otherwise it is
	// derived as SSH + " " + SSHDest.
	SSHFullCmd string
	// MoveCmd is the operator's move script command line; empty falls back to
	// the global default, and empty again means no script.
	MoveCmd string
}

func (h Host) fullSSH() string {
	if h.SSHFullCmd != "" {
		return h.SSHFullCmd
	}
	return strings.TrimSpace(h.SSH + " " + h.SSHDest)
}

// Session is the part of a live local session a move needs.
type Session struct {
	ID, Title, Branch, Worktree, Account string
}

// Steps is every effect a move has. The orchestrator owns only ordering and
// abort; implementations own the daemon, storage and sandbox.
type Steps interface {
	// Record durably writes the move's phase on the session row before the
	// effect it guards (#8656). Recording PhaseStarting also stores the row in
	// the destination's shape, PhaseCommitted is the move's single commit point,
	// and PhaseNone clears the record. A daemon restart resumes from what was
	// recorded through Recover.
	Record(ctx context.Context, s Session, p Phase) error
	// StopSource waits for the source agent to go idle, stops it, and returns
	// only once its exit is confirmed. The source workspace is kept.
	StopSource(ctx context.Context, s Session) error
	// ResumeSource relaunches the source agent in its untouched workspace (with
	// its conversation), restores the row's source shape and clears the record.
	// Called only when no destination agent can be running; a source that is
	// still running (a StopSource that failed early) is left as it is.
	ResumeSource(ctx context.Context, s Session) error
	// Provision creates the sandbox workspace seeded from snap (not a fresh
	// clone) and returns its workspace dir plus a reap that removes the
	// half-built or unwanted sandbox, and its agent, by its persisted identity.
	Provision(ctx context.Context, s Session, h Host, snap *Snapshot) (workspace string, reap func() error, err error)
	// VerifyDestination runs snap.VerifyCommand in the destination workspace and
	// returns its output; the orchestrator compares it with the snapshot's tree
	// (Snapshot.CheckTree) before anything else happens to the move.
	VerifyDestination(ctx context.Context, s Session, h Host, snap *Snapshot) (string, error)
	// SyncAccount syncs the session's account into the destination.
	SyncAccount(ctx context.Context, s Session, h Host) error
	// StartAgent starts the agent in the sandbox and returns only when the agent
	// is confirmed up.
	StartAgent(ctx context.Context, s Session, h Host) error
	// ReleaseSource releases the stopped source workspace after the commit.
	ReleaseSource(ctx context.Context, s Session) error
}

// Options controls a move.
type Options struct {
	// DefaultMoveCmd is the global default script, used when the host has none.
	DefaultMoveCmd string
	// TempDir holds the snapshot bundle.
	TempDir string
}

// Outcome is where the session's agent runs after Run returns.
type Outcome int

const (
	// Moved: the move committed; the agent runs at the destination. A non-nil
	// error alongside it is a release failure, reported and never rolled back.
	Moved Outcome = iota
	// Resumed: the move was abandoned before the commit, the destination is
	// proven gone, and the source agent runs again where it was.
	Resumed
	// Held: the move was abandoned, but either the destination could not be
	// proven gone or the source could not be relaunched, so no agent runs. The
	// source workspace is untouched, and the record stays on the row so a
	// restart retries the rollback (Recover).
	Held
)

// abortTimeout bounds the rollback, which must run even when the move's own
// context is already cancelled.
const abortTimeout = 5 * time.Minute

// Run moves s to h (#8656). The order is what guarantees that no failure
// leaves two live agents, or none with the work gone:
//
//  1. The source agent is stopped, and confirmed stopped, before anything is
//     snapshotted — so the snapshot is final and only one agent can ever run.
//  2. The destination is provisioned, verified against the snapshot, and its
//     agent started and confirmed, while the source workspace is only read.
//  3. The source tree is compared with the snapshot once more: a process other
//     than the agent may have written to it since step 1.
//  4. PhaseCommitted is recorded: the single commit point. Only then is the
//     source released.
//
// Any failure before the commit reaps the destination and, only once the reap
// is confirmed, relaunches the source (Resumed). A reap that fails leaves the
// source stopped rather than risk two agents (Held).
func Run(ctx context.Context, st Steps, s Session, h Host, opt Options) (Outcome, error) {
	if err := st.Record(ctx, s, PhaseStopping); err != nil {
		return Resumed, fmt.Errorf("record the move: %w", err)
	}
	var reap func() error
	committed, err := runMove(ctx, st, s, h, opt, &reap)
	if committed {
		return Moved, err
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
	defer cancel()
	if reap != nil {
		if rerr := reap(); rerr != nil {
			return Held, fmt.Errorf("%w; the sandbox could not be confirmed gone, so the session was not relaunched where it was (its work there is untouched): %v", err, rerr)
		}
	}
	if rerr := st.ResumeSource(actx, s); rerr != nil {
		return Held, fmt.Errorf("%w; relaunching the session where it was failed (its work there is untouched): %v", err, rerr)
	}
	return Resumed, err
}

// runMove is Run up to and including the release; committed reports whether the
// commit point was recorded. *reap is set as soon as a destination may exist.
func runMove(ctx context.Context, st Steps, s Session, h Host, opt Options, reap *func() error) (committed bool, err error) {
	if err := st.StopSource(ctx, s); err != nil {
		return false, fmt.Errorf("stop the agent: %w", err)
	}
	snap, err := TakeSnapshot(ctx, s.Worktree, s.Branch, s.ID, opt.TempDir)
	if err != nil {
		return false, err
	}
	defer snap.Cleanup()

	if err := st.Record(ctx, s, PhaseProvisioning); err != nil {
		return false, fmt.Errorf("record the move: %w", err)
	}
	workspace, r, err := st.Provision(ctx, s, h, snap)
	*reap = r
	if err != nil {
		return false, fmt.Errorf("provision: %w", err)
	}
	spec := ScriptSpec{SessionID: s.ID, Title: s.Title, Branch: s.Branch, SourceWorktree: s.Worktree, Host: h.Name, DestWorkspace: workspace, Account: s.Account}
	if err := RunScript(ctx, firstNonEmpty(h.MoveCmd, opt.DefaultMoveCmd), spec, h); err != nil {
		return false, err
	}
	// The destination must hold exactly what was snapshotted before the agent
	// starts there or the source is released.
	got, err := st.VerifyDestination(ctx, s, h, snap)
	if err != nil {
		return false, fmt.Errorf("verify destination: %w", err)
	}
	if err := snap.CheckTree(got); err != nil {
		return false, err
	}
	if err := st.SyncAccount(ctx, s, h); err != nil {
		return false, fmt.Errorf("account sync: %w", err)
	}
	if err := st.Record(ctx, s, PhaseStarting); err != nil {
		return false, fmt.Errorf("record the move: %w", err)
	}
	if err := st.StartAgent(ctx, s, h); err != nil {
		return false, fmt.Errorf("start agent on %s: %w", h.Name, err)
	}
	if err := sourceUnchanged(ctx, s.Worktree, snap); err != nil {
		return false, err
	}
	if err := st.Record(ctx, s, PhaseCommitted); err != nil {
		return false, fmt.Errorf("record the move: %w", err)
	}
	if err := st.ReleaseSource(ctx, s); err != nil {
		// The session already runs on the sandbox; a failed release is reported,
		// never rolled back, and the record keeps it owed (Recover: Release).
		return true, fmt.Errorf("moved to %s, but releasing the local worktree failed (it is retried at the next daemon start): %w", h.Name, err)
	}
	if err := st.Record(ctx, s, PhaseNone); err != nil {
		return true, fmt.Errorf("moved to %s, but clearing the move record failed: %w", h.Name, err)
	}
	return true, nil
}

// sourceUnchanged proves the source worktree still holds exactly the snapshot.
// The agent was stopped before the snapshot, but another process (an editor, a
// watcher) may have written to the worktree since; committing then would leave
// that edit behind, so the move rolls back instead.
func sourceUnchanged(ctx context.Context, worktree string, snap *Snapshot) error {
	cmd := exec.CommandContext(ctx, "sh", "-c", snap.VerifyCommand())
	cmd.Dir = worktree
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("recheck the local worktree: %w", err)
	}
	if got := strings.TrimSpace(string(out)); got != snap.Tree {
		return fmt.Errorf("the local worktree changed after the snapshot (something other than the agent wrote to it), so the move was rolled back; move again once it is quiet")
	}
	return nil
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
