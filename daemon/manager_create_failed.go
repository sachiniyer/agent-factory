package daemon

import (
	"github.com/sachiniyer/agent-factory/session"
)

// keepFailedCreate registers and persists an instance whose create FAILED but
// whose cleanup could not complete safely, so its tmux and/or worktree are still
// on disk (#1917).
//
// A create normally discards a failed instance and lets reserveCreate's release()
// hand the title back out — correct, because the cleanup removed everything the
// create built. When the cleanup could NOT complete, that same release puts the
// title back in circulation on top of live leftovers that no record points at, so
// the next create under that name collides with or deletes them.
//
// The record is TOMBSTONED, not merely written. Retention is a claim on two other
// layers, and a row that just sits there satisfies neither (#1917 round 5):
//
//   - SaveInstances drops any non-started, non-Archived instance on the next
//     wholesale checkpoint — which fires whenever ANY other started session in the
//     repo is saved. An untombstoned row here would be silently erased, orphaning
//     the leftovers it exists to hold. The tombstone is what makes that writer keep
//     it.
//   - Nothing else would ever finish the cleanup. refreshInstanceStatus routes a
//     tombstoned record to finishUserKill on every poll, which retries the teardown
//     and drops the record once it completes safely — so the leftovers are reaped
//     when the cause clears, rather than waiting on the user.
//
// The tombstone is honest here: it records "a teardown is committed for this
// record; finish it, never restore it", which is exactly what a failed create's
// cleanup is. Mirrors the register-then-persist ordering of the success path — the
// map entry goes in first so the refresh loop cannot build a duplicate Instance from
// disk, and is rolled back if the write fails. The caller holds the repo start lock,
// so this appends directly rather than going through persistKillTombstone (which
// takes that same non-reentrant lock).
func (m *Manager) keepFailedCreate(repoID, title string, instance *session.Instance) error {
	instance.MarkUserKilled()
	return m.persistFailedCreate(repoID, title, instance)
}

// keepUncertainCreate retains a create whose runtime may exist under an identity
// af could not confirm. It deliberately does NOT mark a kill tombstone: the
// daemon must not retry teardown automatically through the same suspect binding
// and let a false "absent" answer authorize workspace deletion (#2207).
func (m *Manager) keepUncertainCreate(repoID, title string, instance *session.Instance) error {
	instance.MarkStartupStateUnknown()
	return m.persistFailedCreate(repoID, title, instance)
}

func (m *Manager) persistFailedCreate(repoID, title string, instance *session.Instance) error {
	key := daemonInstanceKey(repoID, title)
	m.mu.Lock()
	m.instances[key] = instance
	err := appendInstanceData(repoID, instance.ToInstanceData())
	if err != nil {
		delete(m.instances, key)
		m.mu.Unlock()
		return err
	}
	instance.PinStorageRepoID(repoID)
	m.mu.Unlock()
	return nil
}
