package daemon

import (
	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// restoreTaskTargetSessionFence is the #7880 rollback fence: it re-derives the
// TaskTargetSession flag for task-bound sessions whose durable flag was erased
// by a daemon rolled back to a release that did not know the additive field.
//
// TaskTargetSession is a plain omitempty bool: a binary from the release before
// the field existed (≤ v1.0.365) decodes it as false and, having no instance-
// level target check in its on_complete lifecycle, reaps the protected target
// once the task is legally edited to drop the target and set on_complete=kill/
// archive. Even a purely benign rollback (task policy still keep) erases the
// flag on the old binary's next durable whole-row write, after which a LATER
// policy edit reaps the target under the current binary — the exact failure the
// field was created to prevent, reintroduced through the rollback door.
//
// This mirrors the load-time re-derivation the other rollback fences perform
// (RestoreRuntimeCleanupRollbackFence, RestoreArchiveRollbackFence): the
// previous release cannot be made to keep a flag it does not know, so the
// protection that survives the rollback is the one this release re-derives from
// task-side evidence before any completion drain runs. For a row with TaskID !=
// "" whose flag is false, any task in the repo whose canonical target_session
// names this row's title re-establishes the sticky fact, which is then
// persisted so the restart that follows — and every later poll — reads it back.
//
// Runs before the instances are published to m.instances and before
// armOwedTaskLifecyclesLocked may drain anything, so no concurrent reader can
// observe the in-progress mutation of the (otherwise immutable-after-construct)
// TaskTargetSession field; the happens-before chain through m.mu makes the
// pre-publish write visible to every post-publish reader.
func (m *Manager) restoreTaskTargetSessionFence(instances map[string]*session.Instance) int {
	// Group candidates by repo so each repo's task store is loaded at most once.
	type candidate struct {
		instance *session.Instance
		key      string
	}
	repoCandidates := make(map[string][]candidate)
	for key, inst := range instances {
		if inst.TaskID == "" || inst.TaskTargetSession {
			continue
		}
		repoID, _ := splitDaemonInstanceKey(key)
		repoCandidates[repoID] = append(repoCandidates[repoID], candidate{instance: inst, key: key})
	}
	if len(repoCandidates) == 0 {
		return 0
	}
	restored := 0
	for repoID, candidates := range repoCandidates {
		tasks, bindingUpdates, err := loadTasksForRepoID(repoID)
		for _, updated := range bindingUpdates {
			m.publishEvent(agentproto.EventTaskUpdated, updated)
		}
		if err != nil {
			// An unreadable task store cannot prove a target exists; leaving
			// the flag false keeps legitimate per-fire spawns reapable, and
			// the flag is restored on a later restart once the store reads.
			// The task-side defenses still bind meanwhile: the write path's
			// clearInapplicableOnComplete keeps the verb keep, and the archive
			// target fence blocks archiving, both while the task holds the
			// target.
			continue
		}
		// Index every canonical target in the repo's task set, regardless of
		// enabled status: a disabled task still names its target, and the
		// sticky fact says the session was created as a reusable target — not
		// that the task is currently scheduled.
		targets := make(map[string]bool)
		for _, t := range tasks {
			if target := task.CanonicalTargetSession(t.TargetSession); target != "" {
				targets[target] = true
			}
		}
		for _, c := range candidates {
			if !targets[c.instance.Title] {
				continue
			}
			c.instance.TaskTargetSession = true
			restored++
			// Persist the re-stamped row so the sticky fact survives the
			// restart that follows, mirroring how a Restore*RollbackFence's
			// restored originals are consumed before decisions. A persist
			// failure leaves the in-memory flag set — the protection holds for
			// this generation — and logs so an operator can repair the storage
			// path before the next restart re-reads the stale row.
			if err := persistInstanceData(repoID, c.instance.ToInstanceData()); err != nil {
				m.warn().Printf("task target session rollback fence: could not persist the restored task_target_session flag for session %q in repo %s (the in-memory flag is set for this generation; a restart re-derives it once storage is writable): %v",
					c.instance.Title, repoID, err)
			}
		}
	}
	return restored
}
