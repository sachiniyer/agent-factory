package git

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/execgroup"
)

// Supervising the shared git runner's wait (#8072).
//
// runGitLocalCommand and runGitNetworkCommand bound git with a context deadline
// that SIGKILLs its process group. That rescues every killable stall, and the
// daemon's KillSession depends on it: every teardown, archive-relocation and
// network git call funnels through runGitCommandContextWithEnvironment while
// the kill holds its per-session kills-in-flight guard.
//
// A deadline cannot rescue a git the kernel will not let go of after exec,
// which is the case the sibling runners' "A CONTEXT DEADLINE IS NOT ENOUGH"
// note in worktree_remove_bounded.go measured. Wait blocks in waitpid before
// it reads the context or WaitDelay, so a git wedged in an uninterruptible
// syscall on a dead mount, with SIGKILL pending, never returns from
// execgroup.Output. The kill then wedges under its guard until the daemon
// restarts.
//
// So the wait is supervised exactly as the siblings' is: past the deadline plus
// waitAbandonGrace the runner stops waiting and returns a timeout. That leaks
// one goroutine and one unreaped git, unavoidable while the kernel holds the
// process, and the call returns, which is what the kill path needs. For a stall
// after exec, the caller gets an answer, and that answer is the unknown a
// timeout already is. Nothing promises that git died.
//
// The supervision does NOT rescue a stall before exec, in the fork child's
// chdir(cmd.Dir) on Linux. When the gate's stat answered (from cache, say), the
// runner sets cmd.Dir to the path. Go starts the child with
// CLONE_VFORK|CLONE_VM through a raw syscall, so the parent thread keeps its
// scheduler slot while the child runs. If the child's chdir then blocks on the
// stalled mount, the next stop-the-world never completes. Every goroutine
// stops, this supervisor's timer included, so the deadline never fires. That
// gap comes from master (#5216 set cmd.Dir). hooks.go and the sibling bounded
// runners share it, and it is tracked in #8108.

// neutralGitDir is the working directory a git child starts in when the
// runner cannot prove its target path is a directory: gone, not a directory,
// or a stat that hit its deadline on a stalled mount. It exists on every host,
// it is never at or under a managed worktree, so the writer reaper's cwd match
// cannot select the child, and it is not the AF home, which can sit on the
// very mount that stalled. git's `-C path` then fails or blocks on the path
// itself, which is the observation the repo-gone classifier and the deadline
// both key on.
const neutralGitDir = "/"

// gitOutputFn runs the shared runner's command to completion: execgroup.Output.
// A test replaces it with a call that never returns, the way Wait never
// returns for a git the kernel holds after exec. A killable child always takes the
// ordinary deadline path, so a real process cannot reach the give-up branch,
// and a test that exercised awaitOutput alone would stay green with nothing
// calling it — the gap awaitCommandFn's tests closed for the siblings.
var gitOutputFn = execgroup.Output

// superviseGitOutput runs cmd through gitOutputFn and returns its result, or
// reaped=false once ctx's deadline plus waitAbandonGrace has passed with git
// still not returned. reaped=false means the caller must not touch cmd: the
// goroutine still owns it.
//
// Only a deadline-carrying ctx is supervised, and the two callers left
// unsupervised are deliberate. runGitCommand passes context.Background():
// unbounded on purpose, since `worktree add` runs the post-checkout hook, user
// code with no defensible bound. The repo-gone origin probe passes a
// cancel-only context and is fenced instead: its per-path flight latch refuses
// a new probe while a timed-out one still runs. Giving up there would let the
// flight finish and lift that latch while the unreapable git lived on, so every
// retry would leave another git blocked on the same mount.
func superviseGitOutput(ctx context.Context, cmd *exec.Cmd) (out []byte, err error, reaped bool) {
	output := gitOutputFn // read once: an abandoned goroutine must not race a restore
	deadline, ok := ctx.Deadline()
	if !ok {
		out, err = output(cmd)
		return out, err, true
	}
	// At least the full grace past now: a deadline that has already passed
	// still gets the grace an ordinary kill-and-reap needs, rather than a
	// limit that expires before git could even fail on the dead context.
	limit := max(time.Until(deadline), 0) + waitAbandonGrace
	return awaitOutput(func() ([]byte, error) { return output(cmd) }, limit)
}

// gitNotReapedError is the failure superviseGitOutput's give-up reports. It
// wraps the context's error, so a caller keyed on context.DeadlineExceeded,
// as every teardown and relocation classifier is, reads it as the unknown it
// is. The runner adds errEndedByContext, so runGitLocalCommand and
// runGitNetworkCommand report it as their timeout.
func gitNotReapedError(ctx context.Context, args []string) error {
	cause := ctx.Err()
	if cause == nil {
		// The give-up fires only after the deadline, so the context has ended;
		// this covers the instant before its own timer has marked it.
		cause = context.DeadlineExceeded
	}
	return fmt.Errorf("git %s was still running %s past its deadline — it is most likely wedged in an "+
		"uninterruptible syscall on a stalled filesystem, where SIGKILL stays pending and the process "+
		"cannot be reaped. af stopped waiting and left it running rather than hanging: %w",
		strings.Join(args, " "), waitAbandonGrace, cause)
}
