package git

import (
	"context"
	"errors"
	"fmt"
	"os"
)

// cleanupWorktreeStat is a seam for proving that a known-stalled workspace is
// rejected before Cleanup touches its path. Production uses a bounded Lstat so
// a final-component symlink is inspected, never followed onto a stalled mount.
var cleanupWorktreeStat = BoundedLstat

// probeCleanupWorktreePath makes Cleanup's initial existence check three-valued
// and no-follow. An unresponsive FUSE/NFS target behind a final-component
// symlink must not wedge Cleanup while the caller holds the session operation
// lock, and an inconclusive deadline is not absence.
func (r *cleanupRun) probeCleanupWorktreePath() (bool, error) {
	// Stat the daemonLaunchCwd-resolved spelling, not the raw persisted one.
	// chdirToNeutralHome moves the daemon onto the AF home after capturing the
	// pre-chdir cwd, so a raw relative worktreePath resolves against the AF home
	// here (the process cwd) rather than the launch cwd where Setup's
	// `worktree add` actually placed the checkout — answering a false ENOENT for
	// a worktree that still exists, skipping the removal branch entirely and
	// leaving the directory, registration and branch orphaned. Setup/rebuild's
	// gates and the `worktree add` positional resolve the same way
	// (resolvedWorktreePath, #8136/#8159); cleanup must agree. Empty
	// daemonLaunchCwd (tests, non-daemon callers) leaves the path untouched so
	// it resolves against the current cwd as before. The persisted spelling
	// stays on r.g.worktreePath for the identity/refusal messages below.
	info, statErr := cleanupWorktreeStat(r.g.resolvedWorktreePath())
	if statErr == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return true, nil
		}
		r.unknown = true
		refusal := fmt.Errorf(
			"refusing to inspect or clean up worktree %s: the final path component is a symbolic link; leaving it and the session record in place",
			r.g.worktreePath,
		)
		r.errs = append(r.errs, refusal)
		return false, errors.Join(r.errs...)
	}

	if errors.Is(statErr, context.DeadlineExceeded) {
		r.unknown = true
		refusal := fmt.Errorf(
			"cannot establish whether worktree path %s exists: %w",
			r.g.worktreePath, statErr,
		)
		r.errs = append(r.errs, refusal)
		return false, errors.Join(r.errs...)
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		// An answered-but-unprovable stat error (EACCES, EIO, ESTALE, ELOOP, …)
		// is not absence. Production uses a no-follow bounded lstat, so these
		// surface instantaneously (a worktree ancestor made unsearchable by
		// permission churn, a uid remap after restore, NFS root-squash or a FUSE
		// flap) — the very "instant answered error" shape the deadline arm
		// distinguishes from a stall. Treating it as confirmed absence authorizes
		// `git worktree prune` (git's own prunability check is errno-blind, so
		// EACCES reads like "gone") and then `git branch -D` against a state the
		// probe never established, orphaning a still-present checkout. Latch
		// unknown exactly like the deadline arm so the existing destructive gates
		// refuse and the caller retains the record for retry. Mirrors the
		// worktree_presence.go doctrine ("a stat error other than ENOENT …
		// Unknown, never Absent") and the #3423 handling of an unreadable
		// `worktree list` as an unknown registration, not an absent one.
		r.unknown = true
		refusal := fmt.Errorf(
			"cannot establish whether worktree path %s exists: %w",
			r.g.worktreePath, statErr,
		)
		r.errs = append(r.errs, refusal)
		return false, errors.Join(r.errs...)
	}
	return false, nil
}
