package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/sachiniyer/agent-factory/log"
)

// Resume requires the positive random identity recorded in the original
// checkout's Git administrative directory. Registration and bidirectional
// linkage prove that the current occupant belongs to the repository; they
// cannot distinguish a newly created worktree at the same path on their own.
func verifyHookResumeWorktree(ctx context.Context, repoPath, worktreePath, branchName string, expected *hookWorktreeIdentity) error {
	if expected == nil {
		return fmt.Errorf("hook journal has no recorded checkout identity")
	}
	current, err := readHookWorktreeIdentity(worktreePath)
	if err != nil {
		// Missing or unreadable identity is unknown. Recovery may make the path
		// authoritative again, so only a successful, unequal read is mismatch proof.
		return fmt.Errorf("cannot read checkout identity: %w", err)
	}
	if !expected.same(current) {
		return worktreeIdentityMismatchf("a different linked worktree occupies the recorded path")
	}
	ctx, cancel := context.WithTimeout(ctx, localGitTimeout)
	defer cancel()
	g := &GitWorktree{}
	output, err := g.runGitCommandContext(ctx, repoPath, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return fmt.Errorf("cannot read worktree registration: %w", err)
	}
	branch, listed, err := worktreeListedBranchBounded(output, worktreePath)
	if err != nil {
		return err
	}
	if !listed {
		return worktreeIdentityMismatchf("path is not registered in the owning repository")
	}
	err = VerifyRegisteredWorktreeOccupant(worktreePath, repoPath)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
		return worktreeIdentityMismatchf("worktree identity no longer exists at the recorded path: %v", err)
	}
	if err != nil {
		return err
	}
	if branchName != "" && branch != "refs/heads/"+branchName {
		log.InfoLog.Printf("post-worktree hook branch drift in verified worktree %s: registered branch %q, session branch %q; continuing saved hooks", worktreePath, branch, branchName)
	}
	return nil
}

// Positive mismatch evidence refuses authorization to resume in the current
// checkout. It does not prove the saved list complete: the adoption watcher
// remains pending so worktree recovery can restore the original occupant.
// Timeouts, filesystem I/O errors and all other unknown failures are retryable too.
//
// The sentinel also marks the kill-side "not provably this session's" refusals
// (#8265): an occupant at a recorded path that cannot be proven this session's
// cannot become provable on any retry cadence, so the daemon's paced kill retry
// classifies it needs-operator instead of re-litigating it forever.
var errWorktreeIdentityMismatch = errors.New("worktree identity mismatch")

// worktreeIdentityRefusal carries an identity mismatch with the occupant it
// was observed against — the registered branch (or occupant kind) a caller
// already proved — so surfaces like `af doctor` can name WHO was found without
// re-parsing the refusal text (#8265).
type worktreeIdentityRefusal struct {
	msg      string
	occupant string
}

func (e *worktreeIdentityRefusal) Error() string { return e.msg }

func (e *worktreeIdentityRefusal) Is(target error) bool {
	return target == errWorktreeIdentityMismatch
}

func worktreeIdentityMismatchf(format string, args ...any) error {
	return &worktreeIdentityRefusal{msg: fmt.Sprintf(format, args...)}
}

func worktreeIdentityMismatchOccupantf(occupant, format string, args ...any) error {
	return &worktreeIdentityRefusal{msg: fmt.Sprintf(format, args...), occupant: occupant}
}

// IsWorktreeIdentityMismatch reports whether err carries the identity-refusal
// sentinel: positive evidence that the occupant at a recorded worktree path is
// not provably this session's. Callers outside this package (the kill retry)
// use it to tell a refusal that cannot heal from one that might — probe
// failures deliberately do NOT carry it.
func IsWorktreeIdentityMismatch(err error) bool {
	return errors.Is(err, errWorktreeIdentityMismatch)
}

// WorktreeIdentityOccupant returns the occupant detail an identity refusal was
// stamped with — the registered branch ref or occupant kind the refusing code
// already observed — or "" when it recorded none.
func WorktreeIdentityOccupant(err error) string {
	var refusal *worktreeIdentityRefusal
	if errors.As(err, &refusal) {
		return refusal.occupant
	}
	return ""
}

// WorktreeIdentityMismatchf wraps worktreeIdentityMismatchf for packages that
// must mark their own not-provably-this-session's refusals (the session-side
// deletion-boundary probe) with the same classification.
func WorktreeIdentityMismatchf(format string, args ...any) error {
	return worktreeIdentityMismatchf(format, args...)
}

// WorktreeIdentityMismatchOccupantf is WorktreeIdentityMismatchf with the
// occupant detail attached for later surfacing.
func WorktreeIdentityMismatchOccupantf(occupant, format string, args ...any) error {
	return worktreeIdentityMismatchOccupantf(occupant, format, args...)
}
