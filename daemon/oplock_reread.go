package daemon

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/session"
)

// trackedUnderOpLock re-reads, under the session's op lock, the instance a
// caller resolved before it took that lock (#8910). The caller holds
// opLockFor(daemonInstanceKey(repoID, prev.Title)).
//
// A backend move holds the op lock while it swaps the tracked *Instance for
// a new one with the same title and stable id (hookMoveSteps.swap), so a
// pointer read before the lock may be detached by the time the lock is
// granted. Writing that pointer's whole row would save the place the session
// moved away from — its backend, runtime and move state — over the moved
// session, and the storage identity check would accept it, because the id is
// unchanged.
//
// The answer is the instance tracked now when it is the same session (the
// same stable id; the same pointer for a legacy row without one), so the
// caller acts on and persists the current row. A session that is gone, or
// whose title now names another session, is refused: the request was for the
// one that left.
func (m *Manager) trackedUnderOpLock(repoID string, prev *session.Instance) (*session.Instance, error) {
	m.mu.Lock()
	cur := m.instances[daemonInstanceKey(repoID, prev.Title)]
	m.mu.Unlock()
	switch {
	case cur == nil:
		return nil, fmt.Errorf("session %q is no longer tracked: it was killed or moved while this request waited for it", prev.Title)
	case cur == prev:
		return cur, nil
	case prev.ID != "" && cur.ID == prev.ID:
		return cur, nil
	default:
		return nil, fmt.Errorf("session %q was replaced by another session while this request waited for it; retry against the current one", prev.Title)
	}
}
