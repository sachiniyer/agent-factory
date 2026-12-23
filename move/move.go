package move

import (
	"context"
	"fmt"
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
	// Snapshot snapshots the stopped source into a bundle under dir: the local
	// worktree (LocalSnapshot), or a sandbox's own snapshot fetched here. An
	// error rolls the move back.
	Snapshot(ctx context.Context, s Session, dir string) (*Snapshot, error)
	// SourceUnchanged reports whether the source is still exactly what was
	// snapshotted (SourceUnchanged for a local worktree); it runs before the
	// destination agent starts and again just before the commit.
	SourceUnchanged(ctx context.Context, s Session, snap *Snapshot) error
	// SourceRestorable reports whether ResumeSource has what it needs to
	// relaunch the source (its workspace, backend, program and conversation, as
	// recorded). Run asks before reaping anything: a rollback that could not
	// restore the source must not first destroy the destination.
	SourceRestorable(ctx context.Context, s Session) error
	// ResumeSource restores the row's source shape, clears the record, and
	// leaves the source agent running in its untouched workspace (with its
	// conversation). It launches only on a source confirmed stopped; a source
	// confirmed still running (a StopSource that failed early) is left as it is.
	// A source in neither state is an error, which Run reports as Held. Called
	// only when no destination agent can be running.
	ResumeSource(ctx context.Context, s Session) error
	// Provision creates the sandbox workspace seeded from snap (not a fresh
	// clone) and returns its workspace dir plus a reap that removes the
	// half-built or unwanted sandbox, and its agent, by its persisted identity.
	// reap must be non-nil whenever anything may have been created, including
	// alongside an error. It must honour its context; Run treats a reap that
	// outlives it as not confirmed gone.
	Provision(ctx context.Context, s Session, h Host, snap *Snapshot) (workspace string, reap func(context.Context) error, err error)
	// VerifyDestination runs snap.VerifyCommand in the destination workspace and
	// returns its output; the orchestrator compares it with the snapshot's tree
	// (Snapshot.CheckTree) before anything else happens to the move.
	VerifyDestination(ctx context.Context, s Session, h Host, snap *Snapshot) (string, error)
	// SyncAccount syncs the session's account into the destination.
	SyncAccount(ctx context.Context, s Session, h Host) error
	// StartAgent starts the agent in the sandbox and returns only when the agent
	// is confirmed up. Nothing may prompt that agent before the commit — the
	// takeover brief included, which is held until Record(PhaseCommitted)
	// returns: a rollback reaps the destination, and with it anything the agent
	// did there.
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
var abortTimeout = 5 * time.Minute

// Run moves s to h (#8656). The order is what guarantees that no failure
// leaves two live agents, or none with the work gone:
//
//  1. The source agent is stopped, and confirmed stopped, before anything is
//     snapshotted — so the snapshot is final and only one agent can ever run.
//  2. The destination is provisioned and verified against the snapshot while
//     the source workspace is only read.
//  3. The source tree is compared with the snapshot — a process other than the
//     agent may have written to it since step 1 — before the destination agent
//     starts, so the common case fails before that agent exists, and again
//     after it is confirmed up, just before the commit.
//  4. PhaseCommitted is recorded: the single commit point. Only then is the
//     source released.
//
// Any failure before the commit reaps the destination and, only once the reap
// is confirmed, relaunches the source (Resumed). A reap that fails or does not
// finish within abortTimeout leaves the source stopped rather than risk two
// agents (Held). So does a commit write that failed and could not be taken
// back: the stored phase may then say committed, and a reap would leave the
// session with no workspace at all.
func Run(ctx context.Context, st Steps, s Session, h Host, opt Options) (Outcome, error) {
	if err := st.Record(ctx, s, PhaseStopping); err != nil {
		return Resumed, fmt.Errorf("record the move: %w", err)
	}
	var reap func(context.Context) error
	committed, commitTried, err := runMove(ctx, st, s, h, opt, &reap)
	if committed {
		return Moved, err
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
	defer cancel()
	// A failed commit write may still have reached disk. Take it back before
	// anything is reaped; if that fails too, the destination keeps the work.
	if commitTried {
		if rerr := st.Record(actx, s, PhaseStarting); rerr != nil {
			return Held, fmt.Errorf("%w; the commit could not be confirmed or taken back, so the sandbox was kept and the session was not relaunched where it was (the work is in both places): %v", err, rerr)
		}
	}
	if rerr := st.SourceRestorable(actx, s); rerr != nil {
		return Held, fmt.Errorf("%w; the session cannot be restored where it was, so the sandbox was kept and nothing was relaunched: %v", err, rerr)
	}
	if reap != nil {
		if rerr := reapWithin(actx, reap); rerr != nil {
			return Held, fmt.Errorf("%w; the sandbox could not be confirmed gone, so the session was not relaunched where it was (its work there is untouched): %v", err, rerr)
		}
	}
	if rerr := st.ResumeSource(actx, s); rerr != nil {
		return Held, fmt.Errorf("%w; relaunching the session where it was failed (its work there is untouched): %v", err, rerr)
	}
	return Resumed, err
}

// reapWithin runs reap bounded by ctx. A reap that is still running when ctx
// ends is not confirmed, whether or not it honours ctx itself.
func reapWithin(ctx context.Context, reap func(context.Context) error) error {
	done := make(chan error, 1)
	go func() { done <- reap(ctx) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("the reap did not finish in time: %w", ctx.Err())
	}
}

// runMove is Run up to and including the release; committed reports whether the
// commit point was recorded, and commitTried whether its write was attempted
// and failed. *reap is set as soon as a destination may exist.
func runMove(ctx context.Context, st Steps, s Session, h Host, opt Options, reap *func(context.Context) error) (committed, commitTried bool, err error) {
	if err := st.StopSource(ctx, s); err != nil {
		return false, false, fmt.Errorf("stop the agent: %w", err)
	}
	snap, err := st.Snapshot(ctx, s, opt.TempDir)
	if err != nil {
		return false, false, err
	}
	defer snap.Cleanup()

	if err := st.Record(ctx, s, PhaseProvisioning); err != nil {
		return false, false, fmt.Errorf("record the move: %w", err)
	}
	workspace, r, err := st.Provision(ctx, s, h, snap)
	*reap = r
	if err != nil {
		return false, false, fmt.Errorf("provision: %w", err)
	}
	spec := ScriptSpec{SessionID: s.ID, Title: s.Title, Branch: s.Branch, SourceWorktree: s.Worktree, Host: h.Name, DestWorkspace: workspace, Account: s.Account}
	if err := RunScript(ctx, firstNonEmpty(h.MoveCmd, opt.DefaultMoveCmd), spec, h); err != nil {
		return false, false, err
	}
	// The destination must hold exactly what was snapshotted before the agent
	// starts there or the source is released.
	got, err := st.VerifyDestination(ctx, s, h, snap)
	if err != nil {
		return false, false, fmt.Errorf("verify destination: %w", err)
	}
	if err := snap.CheckTree(got); err != nil {
		return false, false, err
	}
	if err := st.SyncAccount(ctx, s, h); err != nil {
		return false, false, fmt.Errorf("account sync: %w", err)
	}
	if err := st.SourceUnchanged(ctx, s, snap); err != nil {
		return false, false, err
	}
	if err := st.Record(ctx, s, PhaseStarting); err != nil {
		return false, false, fmt.Errorf("record the move: %w", err)
	}
	if err := st.StartAgent(ctx, s, h); err != nil {
		return false, false, fmt.Errorf("start agent on %s: %w", h.Name, err)
	}
	if err := st.SourceUnchanged(ctx, s, snap); err != nil {
		return false, false, err
	}
	if err := st.Record(ctx, s, PhaseCommitted); err != nil {
		return false, true, fmt.Errorf("record the move: %w", err)
	}
	if err := st.ReleaseSource(ctx, s); err != nil {
		// The session already runs on the destination; a failed release is
		// reported, never rolled back, and the record keeps it owed (Recover:
		// Release), which the daemon retries with backoff. The step's error
		// names what it could not release.
		return true, false, fmt.Errorf("moved to %s, but %w; af retries it in the background", h.Name, err)
	}
	if err := st.Record(ctx, s, PhaseNone); err != nil {
		return true, false, fmt.Errorf("moved to %s, but clearing the move record failed: %w", h.Name, err)
	}
	return true, false, nil
}

// LocalSnapshot is Steps.Snapshot for a local worktree source.
func LocalSnapshot(ctx context.Context, s Session, dir string) (*Snapshot, error) {
	return TakeSnapshot(ctx, s.Worktree, s.Branch, s.ID, dir)
}

// SourceUnchanged answers, in one place, whether the source is still exactly
// what was snapshotted: the same branch checked out, at the same tip, no dirty
// submodule (whose edits the parent tree hash cannot see), and the same working
// tree. The agent was stopped before the snapshot, but another process (an
// editor, a watcher, a user's own commit) may have changed any of these since;
// committing then would leave that work behind, so the move rolls back instead.
func SourceUnchanged(ctx context.Context, worktree string, snap *Snapshot) error {
	changed := func(what string) error {
		return fmt.Errorf("the local worktree changed after the snapshot (%s), so the move was rolled back; move again once it is quiet", what)
	}
	if refuseOffBranch(ctx, worktree, snap.Branch) != nil {
		return changed(fmt.Sprintf("%s is no longer checked out", snap.Branch))
	}
	if tip, err := git(ctx, worktree, nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+snap.Branch+"^{commit}"); err != nil || tip != snap.Head {
		return changed(fmt.Sprintf("%s moved from %.12s", snap.Branch, snap.Head))
	}
	if err := refuseDirtySubmodules(ctx, worktree); err != nil {
		return changed("a submodule has uncommitted changes")
	}
	tree, err := workingTree(ctx, worktree)
	if err != nil {
		return fmt.Errorf("recheck the local worktree: %w", err)
	}
	if tree != snap.Tree {
		return changed("something other than the agent wrote to it")
	}
	return nil
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
