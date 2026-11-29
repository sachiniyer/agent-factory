package session

import (
	"errors"

	"github.com/sachiniyer/agent-factory/session/git"
)

// worktreeSetupError tags a first-time launch failure raised inside
// GitWorktree.Setup() — the step that materializes the session's worktree and
// branch. It wraps the underlying error so the chain still carries git's own
// detail, and gives a caller a typed answer to "this create died inside
// worktree setup" that needs no stderr or message matching (#7969). The local
// backend wraps every "failed to setup git worktree" failure in it.
type worktreeSetupError struct{ err error }

func (e *worktreeSetupError) Error() string { return e.err.Error() }
func (e *worktreeSetupError) Unwrap() error { return e.err }

// WorktreeSetupError wraps err as a failure of the worktree-setup step of a
// first-time launch — the classification the local backend stamps on its
// "failed to setup git worktree" failures. Exported so a test backend can mint
// the same answer.
func WorktreeSetupError(err error) error {
	if err == nil {
		return nil
	}
	return &worktreeSetupError{err: err}
}

// IsWorktreeSetupError reports whether err carries the worktree-setup marker:
// a start that failed inside GitWorktree.Setup rather than in admission,
// project binding, expectation checks, program resolution or the pane
// bring-up that follows it.
func IsWorktreeSetupError(err error) bool {
	var wse *worktreeSetupError
	return errors.As(err, &wse)
}

// worktreeSetup is the first-time launch's call into the worktree setup step,
// hoisted to a var so a test can inject the transient failure the task-fire
// retry classifies (#7969) without standing a real `git worktree add` up to
// fall over.
var worktreeSetup = func(gw *git.GitWorktree) error { return gw.Setup() }

// SetWorktreeSetupFuncForTest replaces the worktree-setup step a first-time
// local launch calls, and returns a restore.
func SetWorktreeSetupFuncForTest(setup func(*git.GitWorktree) error) (restore func()) {
	previous := worktreeSetup
	worktreeSetup = setup
	return func() { worktreeSetup = previous }
}
