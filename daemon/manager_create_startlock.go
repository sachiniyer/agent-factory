package daemon

import (
	"sync"

	"github.com/sachiniyer/agent-factory/session"
)

// createStartLock is the repository start lock (startLockForRepo) as one
// create holds it.
//
// The lock exists to keep same-repo creates from running `git worktree add`
// concurrently (#441), and every persist in the repository orders against it.
// A LOCAL create therefore holds it from before NewInstance to its return,
// exactly as it always has: its worktree is built inside the launch.
//
// An OFF-BOX create — docker, ssh, sandbox, hook — builds no local worktree.
// Its provision, the provision-time clone, the agent start and the prompt send
// all run on the remote runtime and can take minutes. Holding the start lock
// across them serialized every local create and every persist in the repository
// behind a remote clone; and because a local create takes its worktree
// admission before it queues on this lock, a task fire then timed out waiting
// for admission and its run was lost (#8342). So an off-box create takes the
// lock only for its local bookkeeping — the failed-create and uncertain-start
// records, the commit that registers and persists the row — and gives it up
// across a failed create's remote teardown.
//
// The lock order is unchanged. An off-box create holds no worktree admission,
// and every point where it takes the lock is one where it holds nothing to the
// lock's right: hold runs before the account-limit fence is taken, and the
// remote teardown it steps out for runs after that fence is released.
type createStartLock struct {
	mu *sync.Mutex
	// acrossLaunch says the create builds a local worktree and holds the lock
	// for its whole body, as every create did before #8342.
	acrossLaunch bool
	held         bool
}

// createStartLockFor returns the start lock for one create, already held when
// the reservation resolved a local runtime.
func (m *Manager) createStartLockFor(repoID string, namespace runtimeNameNamespace) *createStartLock {
	l := &createStartLock{mu: m.startLockForRepo(repoID)}
	if namespace == runtimeNamespaceLocalTmux {
		l.acrossLaunch = true
		l.hold()
	}
	return l
}

// hold takes the lock unless this create already holds it.
func (l *createStartLock) hold() {
	if !l.held {
		l.mu.Lock()
		l.held = true
	}
}

// release gives the lock up if held. Idempotent: createSession defers it.
func (l *createStartLock) release() {
	if l.held {
		l.held = false
		l.mu.Unlock()
	}
}

// holdIfLocalWorkspace is the fail-safe after NewInstance: an instance whose
// workspace IS a local worktree — whatever the reservation resolved before a
// config change could move the runtime — builds that worktree inside its
// launch, so it holds the lock from here exactly as a local create does.
func (l *createStartLock) holdIfLocalWorkspace(instance *session.Instance) {
	if !l.acrossLaunch && instance.Capabilities().Workspace == session.WorkspaceLocalWorktree {
		l.acrossLaunch = true
		l.hold()
	}
}

// outside runs a failed off-box create's remote teardown without the lock and
// takes it back before the bookkeeping that follows. A create that holds the
// lock across its launch runs fn under it, as before.
func (l *createStartLock) outside(fn func() error) error {
	if l.acrossLaunch {
		return fn()
	}
	l.release()
	defer l.hold()
	return fn()
}
