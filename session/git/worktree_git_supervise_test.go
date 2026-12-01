package git

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stallGitOutput replaces gitOutputFn with a call that does not return until
// the test ends, the way Start or Wait never returns for a git the kernel holds:
// a SIGKILL pending in an uninterruptible syscall, or a child stuck in chdir on
// a dead mount before it ever execs. A killable child always takes the ordinary
// deadline path, so a real process cannot stand in for this. It returns the
// cmd.Dir each call was handed, so a test can see where git would have started.
func stallGitOutput(t *testing.T) <-chan string {
	t.Helper()
	original := gitOutputFn
	release := make(chan struct{})
	dirs := make(chan string, 16)
	var inFlight sync.WaitGroup
	gitOutputFn = func(cmd *exec.Cmd) ([]byte, error) {
		inFlight.Add(1)
		defer inFlight.Done()
		select {
		case dirs <- cmd.Dir:
		default:
		}
		<-release
		return nil, errors.New("stalled git released at the end of the test")
	}
	// Registered first so LIFO runs it last, after the drain below (#4160).
	t.Cleanup(func() { gitOutputFn = original })
	t.Cleanup(func() {
		close(release)
		drained := make(chan struct{})
		go func() {
			inFlight.Wait()
			close(drained)
		}()
		select {
		case <-drained:
		case <-time.After(5 * time.Second):
			t.Fatal("a stalled git call did not return after release")
		}
	})
	return dirs
}

// shortenWaitAbandonGrace lowers waitAbandonGrace so a give-up resolves in
// milliseconds instead of the production 15s, restoring it after.
func shortenWaitAbandonGrace(t *testing.T, d time.Duration) {
	t.Helper()
	orig := waitAbandonGrace
	waitAbandonGrace = d
	t.Cleanup(func() { waitAbandonGrace = orig })
}

// The give-up is for a git that cannot be reaped, and only for that. A killable
// stall must still be killed, reaped and reported as the ordinary timeout, at
// the production grace: waitAbandonGrace exceeds gitWaitDelay plus execgroup's
// reap bounds so that the ordinary path always finishes first.
func TestRunGitLocalCommand_KillableStallTakesTheOrdinaryTimeout(t *testing.T) {
	sandboxHome(t)
	target := testguard.CanonicalTempDir(t)
	stallingGitOnPath(t)
	shortenLocalTimeout(t, 300*time.Millisecond)

	_, err := (&GitWorktree{}).runGitLocalCommand(target, "worktree", "prune")

	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "timed out after")
	assert.NotContains(t, err.Error(), "af stopped waiting",
		"a killable git must be killed and reaped, never reported as one af could not reap")
}

// The repo-gone origin probe runs git under a cancel-only context and is fenced
// by its per-path flight: while a timed-out probe's worker still runs, a new
// probe of the same origin is refused rather than started against the same
// stalled mount. superviseGitOutput deliberately leaves that context
// unsupervised. Giving up on it would let the worker finish, unpublish its
// flight and lift the fence while the unreapable git lived on, so every retry
// would leave one more git blocked. The probe still answers within its own
// bound, as the unknown DeadlineExceeded, never as a gone origin.
func TestRepoGoneOriginProbe_UnreapableGitIsUnknownAndStaysFenced(t *testing.T) {
	const grace = 100 * time.Millisecond
	sandboxHome(t)
	shortenWaitAbandonGrace(t, grace)
	useRelocationIdentityTimeoutForTest(t, 25*time.Millisecond)
	target := testguard.CanonicalTempDir(t)
	// Registered before stallGitOutput so LIFO runs it after the release: the
	// worker returns once released, and the flight must be gone before the next
	// test reuses the package state.
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for {
			repoGoneOriginProbeFlights.Lock()
			flight := repoGoneOriginProbeFlights.byPath[target]
			repoGoneOriginProbeFlights.Unlock()
			if flight == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the fenced probe flight did not unpublish after release")
			}
			time.Sleep(time.Millisecond)
		}
	})
	stallGitOutput(t)
	worktree := &GitWorktree{repoPath: target}

	err := boundedRepoGoneOriginProbe(worktree)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded, "a stalled probe is unknown")
	assert.NotErrorIs(t, err, ErrRepoGone, "a stalled probe never authorizes deletion")

	// Well past the grace a supervised wait would have given the cancelled git.
	time.Sleep(5 * grace)

	err = boundedRepoGoneOriginProbe(worktree)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "still running after an earlier deadline",
		"the fence must hold while the unreapable git lives; a lifted fence starts another git on the stalled mount")
	assert.NotErrorIs(t, err, ErrRepoGone)
}
