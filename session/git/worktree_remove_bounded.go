package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/execgroup"
	"github.com/sachiniyer/agent-factory/internal/pathutil"
)

// Bounding the factory reset's worktree removal (#3096).
//
// WHY THIS EXISTS SEPARATELY FROM runGitLocalCommand. Cleanup() already runs the
// same three git operations under localGitTimeout, and has since #1917, which
// documented the reason: `git worktree remove -f` recursively unlinks a tree and
// blocks indefinitely on a hung network mount or a D-state process holding a file
// in it. RemoveWorktreeDir performs the identical operations and did not, because
// runGitLocalCommand is a method on *GitWorktree and the reset path holds only two
// paths. The asymmetry was the whole bug: the codebase's own hardening proved the
// stall is real, and the reset path was the one that could not use it.
//
// So `af reset` could wedge with no bounded completion time and no message — and
// Ctrl-C, the only escape, leaves the reset half-applied. An operation that never
// returns is worse than one that fails clearly.
//
// A CONTEXT DEADLINE IS NOT ENOUGH, and this is the part that is easy to get
// wrong — the first cut of this fix did. exec.Cmd.Wait blocks on
// c.Process.Wait() BEFORE it ever consults the context or WaitDelay
// (os/exec/exec.go: `state, err := c.Process.Wait()` is the first statement).
// waitpid does not return until the process actually exits. So against the very
// case this issue names — git wedged in an uninterruptible D-state syscall on a
// dead mount, where SIGKILL is delivered but stays PENDING — the deadline fires,
// Cancel signals, WaitDelay elapses, and Output() still blocks forever.
//
// Measured: with Cancel made a no-op, Output() returned only because Go's own
// WaitDelay fallback kill SUCCEEDED on a killable child. A child that cannot be
// reaped has nothing to make Wait return.
//
// So the wait is SUPERVISED: the command runs on its own goroutine and the caller
// selects against a grace period beyond the deadline. If even that expires, af
// ABANDONS the process and returns. That leaks one goroutine and one unreaped
// git — unavoidable when the kernel will not let go — and it is strictly better
// than an unresponsive CLI on a destructive path, which is the whole issue.
//
// What is guaranteed, precisely: af RETURNS and REPORTS what it could not remove.
// Not that the removal succeeded, and not that the process died.

// ErrWorktreeRemovalTimedOut marks a worktree operation that made no progress
// before its deadline. It is deliberately reported ALONGSIDE
// ErrWorktreeStillRegistered rather than instead of it: a timeout leaves the
// registration UNKNOWN, and unknown must behave like "still registered" so the
// caller retains the session record and a re-run has something to revisit. The
// distinct sentinel exists so the message can say "stalled" rather than blaming a
// lock it never observed.
var ErrWorktreeRemovalTimedOut = errors.New("git worktree operation timed out")

// runBoundedWorktreeGit runs one local git command for the reset path under
// localGitTimeout, killing the whole process group on the deadline.
//
// combined folds stderr into the returned bytes. `worktree remove` needs that —
// mayDeleteWorktreeDir classifies on git's "validation failed:" message, which git
// writes to stderr, and a stdout-only read silently disabled the #726
// corrupted-pointer allowance once already (#2531). The porcelain probe wants
// stdout alone, so a warning on stderr cannot be parsed as a worktree entry.
func runBoundedWorktreeGit(repoRoot string, combined bool, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), localGitTimeout)
	defer cancel()

	// Resolve a relative repoRoot against the daemon's launch cwd, mirroring
	// runGitCommandContextWithEnvironment: the daemon chdirs to the AF home, so a
	// relative `-C repoRoot` would otherwise resolve beneath the AF home instead
	// of the launch cwd. See daemonLaunchCwd in worktree_git.go.
	if !filepath.IsAbs(repoRoot) && daemonLaunchCwd != "" {
		repoRoot = filepath.Join(daemonLaunchCwd, repoRoot)
	}
	cmd := exec.CommandContext(ctx, localGitBinary, append([]string{"-C", repoRoot}, args...)...)
	// Start git already cwd'd at repoRoot instead of inheriting the caller's cwd
	// (the reset path is the daemon, whose cwd can be a managed worktree). See
	// runGitCommandContextWithEnvironment for the inherited-cwd hazard the worktree
	// writer-reaper's cwd match can hit. Gated on repoRoot being an existing
	// directory for the same repo-gone-classification reason; the reset path's
	// own call sites pass a live repo root, so the gate is a no-op there but
	// keeps the two runners consistent if a future caller probes a gone path.
	// repoRoot is now absolute (a relative one was resolved above), for the same
	// relative-path double-resolution reason as the main runner (a relative
	// repoRoot set as cmd.Dir makes git resolve `-C repoRoot` relative to that
	// new cwd).
	if filepath.IsAbs(repoRoot) {
		// BoundedLstat, not os.Stat: this runner exists to bound filesystem
		// access, and a plain Stat on a stalled FUSE/NFS root would wedge the
		// call before the context-controlled git process ever starts (#5136
		// Codex round 10).
		if info, err := BoundedLstat(repoRoot); err == nil && info.IsDir() {
			cmd.Dir = repoRoot
		}
	}
	// Preserve ambient runtime/credential settings, but not repository selection:
	// Git hooks export GIT_DIR, which otherwise overrides the explicit -C path
	// and can turn a registered worktree into a false "ours to delete" answer.
	// Pin LC_ALL=C so git's die() messages are emitted in the C locale, keeping
	// mayDeleteWorktreeDir's "validation failed" substring match locale-independent
	// — the same invariant gitCommandEnvironment and the sibling free-function
	// runners (branch_holds.go, worktree_repo_gone_authorization.go) already
	// carry. Without this pin, a non-English shell locale localizes git's stderr
	// (e.g. German "Validierung fehlgeschlagen ..."), the gate's match silently
	// fails, and the #726 corrupted-.git-pointer deletion allowance is disabled —
	// stranding both the session record and the worktree directory (#2531).
	env, envErr := worktreeGitEnvironment(repoRoot)
	if envErr != nil {
		return nil, envErr
	}
	cmd.Env = env
	// Own process group, so the deadline tears down git AND anything it spawned.
	// exec.CommandContext's default Cancel SIGKILLs only the direct child, which on
	// a stalled unlink leaves the work still running against the dead mount.
	execgroup.Lead(cmd)
	// Bound the post-exit wait too: a child inheriting the capture pipes would
	// otherwise block the read on pipe EOF even after the deadline killed git.
	cmd.WaitDelay = gitWaitDelay

	out, err, reaped := awaitCommandFn(cmd, combined, localGitTimeout+waitAbandonGrace)
	if !reaped {
		return nil, fmt.Errorf("%w: git %s could not be killed after %s — it is most likely wedged in an "+
			"uninterruptible syscall on a stalled filesystem, where SIGKILL stays pending and the process "+
			"cannot be reaped. af gave up waiting and left it running rather than hanging",
			ErrWorktreeRemovalTimedOut, strings.Join(args, " "), localGitTimeout+waitAbandonGrace)
	}
	// Reap a straggler on EVERY path, not just the timeout.
	execgroup.Reap(cmd)
	if errors.Is(err, exec.ErrWaitDelay) {
		// git itself exited cleanly — a non-zero exit surfaces as *exec.ExitError, not
		// this — and only a straggler held the pipe past gitWaitDelay. The output is
		// already complete, so this is not a failure (#676 precedent).
		err = nil
	}
	// The err != nil guard matters: without it, the ErrWaitDelay mapping above would
	// surface as a FALSE timeout on a command that in fact succeeded (#914).
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return out, fmt.Errorf("%w: git %s made no progress in %s — a stalled filesystem or a process "+
			"holding a file in the tree; git was killed rather than waited on: %w",
			ErrWorktreeRemovalTimedOut, strings.Join(args, " "), localGitTimeout, ctx.Err())
	}
	// A non-zero git exit reached callers as a bare *exec.ExitError, whose
	// Error() is only "exit status N" while the reason git gave sat unread in
	// its Stderr (#3392). Not for the `combined` form: CombinedOutput routes
	// stderr into out instead of Stderr, so there is nothing to add and
	// commandFailureDetail correctly returns "".
	if detail := commandFailureDetail(err); detail != "" {
		return out, fmt.Errorf("git %s failed: %s (%w)", strings.Join(args, " "), detail, err)
	}
	return out, err
}

// worktreeGitEnvironment builds the environment for a path-scoped git call:
// the sanitized ambient environment plus the prompt and C-locale pins. When
// <repoRoot>/.git cannot be positively stat'd — a bare origin has no .git
// child, and a de-git'd root is the same shape — GIT_DIR is pinned to the
// absolute repoRoot so `-C`'s discovery cannot walk upward and let the command
// answer for — or worse, delete — an enclosing repository's worktree (#8003;
// the pin DeleteLocalBranch's bare layout needs, #5136). A bare origin then
// answers for itself under the pin; a de-git'd root fails "not a git
// repository" everywhere downstream.
//
// The pin is earned ONLY by a proven-absent `.git` — ENOENT or ENOTDIR, the
// same proven-absence rule localBranchExists already requires. A stat that
// could not answer is not "no .git": a DEADLINE is returned carrying
// ErrWorktreeRemovalTimedOut so it classifies like a stalled command, and
// every other failed stat (EIO, ESTALE, EACCES and kin) is "could not ask" —
// returned as an error, never pinned. Pinning GIT_DIR to a repo the
// filesystem cannot answer for turns the next command's fast "not a git
// repository" exit into what a registration probe reads as an ANSWER —
// authorizing the ownership gate on a checkout the probe never saw (#8183):
// a probe never runs under a substitute GIT_DIR for a `.git` nobody could
// inspect.
func worktreeGitEnvironment(repoRoot string) ([]string, error) {
	env := append(repositoryPathEnvironment(os.Environ()), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	dotGit := filepath.Join(repoRoot, ".git")
	if _, err := BoundedStat(dotGit); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w: could not inspect %s before running git: %w",
				ErrWorktreeRemovalTimedOut, dotGit, err)
		}
		if !pathutil.IsAbsent(err) {
			return nil, fmt.Errorf("could not inspect %s before running git: %w", dotGit, err)
		}
		if abs, absErr := filepath.Abs(repoRoot); absErr == nil {
			env = append(env, "GIT_DIR="+abs)
		}
	}
	return env, nil
}

// waitAbandonGrace is how long past the command's own deadline af waits for the
// process to actually die before abandoning it. It must EXCEED gitWaitDelay so
// the ordinary timeout path — which reaps properly and produces the better
// message — always wins when the process is killable at all. A package var so
// tests can shrink it.
var waitAbandonGrace = 15 * time.Second

// awaitCommandFn is the supervision seam. A killable child ALWAYS takes the
// ordinary deadline path, by design — which means the abandon branch cannot be
// reached with a real process, and a test that only exercised awaitCommand
// directly would pass while nothing called it. Production leaves this alone.
var awaitCommandFn = awaitCommand

// awaitCommand runs cmd and returns its output, or reports that it could not be
// reaped within limit. reaped=false means the caller must not touch cmd's state:
// the goroutine still owns it.
func awaitCommand(cmd *exec.Cmd, combined bool, limit time.Duration) (out []byte, err error, reaped bool) {
	return awaitOutput(func() ([]byte, error) {
		if combined {
			return cmd.CombinedOutput()
		}
		return cmd.Output()
	}, limit)
}

// awaitOutput is the supervised wait itself, for any way of running a command
// to completion: run goes on its own goroutine, and the caller stops waiting at
// limit. awaitCommand runs the reset path's os/exec capture through it; the
// shared git runner runs execgroup.Output through it (superviseGitOutput), which
// must keep execgroup's capture rather than borrow os/exec's (#7121).
//
// The channel is BUFFERED so the abandoned goroutine can finish writing and exit
// if the process ever does die, rather than blocking forever on a receiver that
// has already gone.
func awaitOutput(run func() ([]byte, error), limit time.Duration) (out []byte, err error, reaped bool) {
	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		var r result
		r.out, r.err = run()
		done <- r
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.out, r.err, true
	case <-timer.C:
		return nil, nil, false
	}
}

// worktreeStalledError is the failure a reset reports for a worktree it could not
// finish removing because git stopped making progress.
//
// It wraps ErrWorktreeStillRegistered so the caller RETAINS the session record —
// a timeout leaves the registration unknown, and dropping the record on an answer
// nobody got would orphan a possibly-registered worktree and its branch with
// nothing left to plan a re-run from (#2531). The rest of the reset continues:
// commands/reset.go collects this per worktree rather than aborting, so one
// stalled mount cannot strand every other session's cleanup.
func worktreeStalledError(worktreePath string, cause error) error {
	return fmt.Errorf("%w: %w: %s could not be removed and its registration is unknown, so it was left "+
		"in place and its session record kept; check the filesystem it lives on (a hung network mount, or "+
		"a process stuck in an uninterruptible read) and re-run `af reset`",
		ErrWorktreeStillRegistered, cause, worktreePath)
}

// worktreeProbeStall classifies a failed bounded probe of the worktree path —
// a stat, or the writer reap's root resolve — the decision-probe counterpart
// of branchProbeStall. A probe that hit its deadline (or joined the latch an
// earlier deadline left) is UNKNOWN — the worktree's registration may still be
// live — so it carries ErrWorktreeRemovalTimedOut exactly as a stalled
// `git worktree remove` does, so worktreeStalledError retains the record with
// the same "stalled" message rather than blaming a lock it never observed
// (#3096). Any other error is returned as-is for the caller's own
// classification (#8126 made the unprovable-stat arm an explicit refusal; an
// absent path still falls through to prune-and-verify, its answer's owner).
func worktreeProbeStall(err error) error {
	if errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrWorktreeRemovalTimedOut) {
		return fmt.Errorf("%w: %w", ErrWorktreeRemovalTimedOut, err)
	}
	return err
}

// worktreeUnprovableStatError is the refusal a reset reports when the bounded
// stat of the worktree path ANSWERED, but with something that proves neither
// presence nor absence — EACCES, EIO, ELOOP and their kin. An answer like that
// is not the absence that owns the prune-and-verify, and it is not the
// deadline the stall arm owns; running the repo-wide `git worktree prune` on
// it drops a registration the prune cannot stat either (an unreadable
// worktree parent drops a live one), and the registers-nothing shortcut's
// fall-through was an unbounded os.RemoveAll on a question never answered
// (#8126). It wraps ErrWorktreeStillRegistered so the caller retains the
// session record, and names the actionable recovery.
func worktreeUnprovableStatError(worktreePath string, err error) error {
	return fmt.Errorf("%w: could not determine whether worktree %s exists: %w — so nothing was "+
		"pruned or deleted for it and its session record was kept; fix access to the path or the "+
		"filesystem it lives on and re-run `af reset`",
		ErrWorktreeStillRegistered, worktreePath, err)
}
