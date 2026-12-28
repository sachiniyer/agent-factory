package daemon

// The session tree's daemon half (#8899): the read-time `shown_under`
// projection resolved against the manager's own rows, the kill that moves
// a dead session's children up one layer, and the session.updated fan-out
// for every row whose place in the tree changed.
//
// m.mu is held only to copy row pointers: each row's node is read after it
// is released, under that row's own lock (#8861).

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// treeView is the row set a tree read resolves against, keyed by stable id:
// the materialized rows — archived ones included, which a live-only
// snapshot never shows a client — the pending creates not yet
// materialized, and the rows refresh read but could not materialize (an
// archived parent whose restore fails is still a parent). It holds row
// pointers, not nodes: a lookup reads only the rows a walk visits, each
// under its own lock, so a node is never stale and filling one row costs
// its ancestors — normally one or two — not the fleet.
type treeView struct {
	insts    map[string]*session.Instance
	repos    map[string]string // stable id → repo id of each materialized row
	pending  map[string]session.TreeNode
	unloaded session.TreeIndex // shared with the manager; never written after publication
}

// lookup is the session.TreeLookup over the view.
func (v *treeView) lookup(id string) (session.TreeNode, bool) {
	if v == nil || id == "" {
		return session.TreeNode{}, false
	}
	if inst := v.insts[id]; inst != nil {
		return inst.TreeNode(), true
	}
	if n, ok := v.pending[id]; ok {
		return n, true
	}
	n, ok := v.unloaded[id]
	return n, ok
}

// index reads every node, for the walks that need the whole tree
// (rowsShownThrough). It takes each row's lock, so it never runs under m.mu.
func (v *treeView) index() session.TreeIndex {
	idx := make(session.TreeIndex, len(v.insts)+len(v.pending)+len(v.unloaded))
	for id, n := range v.unloaded {
		idx[id] = n
	}
	for id, n := range v.pending {
		idx[id] = n
	}
	for id, inst := range v.insts {
		idx[id] = inst.TreeNode()
	}
	return idx
}

// noteTreeRowsLocked rebuilds the view publishEvent resolves against and
// returns it. Caller holds m.mu; only pointers and pending values are
// copied, no row lock is taken. Called wherever rows come and go — startup,
// the refresh, the snapshot, a create's commit, a kill — so the view misses
// at most a row that arrived since; the nodes themselves are read live, so
// an archive, restore or re-link is never stale.
func (m *Manager) noteTreeRowsLocked() *treeView {
	v := &treeView{
		insts:    make(map[string]*session.Instance, len(m.instances)),
		repos:    make(map[string]string, len(m.instances)),
		pending:  make(map[string]session.TreeNode),
		unloaded: m.treeUnloaded,
	}
	for key, inst := range m.instances {
		if inst != nil && inst.ID != "" {
			v.insts[inst.ID] = inst
			v.repos[inst.ID], _ = splitDaemonInstanceKey(key)
		}
	}
	for key, p := range m.pendingCreates {
		if _, settled := m.instances[key]; settled || p.ID == "" {
			continue
		}
		v.pending[p.ID] = session.TreeNode{Title: p.Title, ParentID: p.ParentID}
	}
	m.treeCache.Store(v)
	return v
}

// fillTreeProjection stamps parent, shown_under and the effective report_to
// on one outgoing row. It never takes m.mu — publishEvent runs under it on
// several paths — so it resolves against the cached view, reading only the
// ancestors the walk visits.
func (m *Manager) fillTreeProjection(row *session.InstanceData) {
	if v := m.treeCache.Load(); v != nil {
		session.FillTreeRow(row, v.lookup)
	}
}

// fillTreeProjectionFresh is fillTreeProjection against the rows as they
// are now, for a caller that does not hold m.mu: a verb's own response, and
// the archive paths' record and session.archived payload, whose documented
// contract is to match `af sessions get` (#8253, #8263). It refreshes the
// cache on the way.
func (m *Manager) fillTreeProjectionFresh(row *session.InstanceData) {
	m.mu.Lock()
	v := m.noteTreeRowsLocked()
	m.mu.Unlock()
	session.FillTreeRow(row, v.lookup)
}

// rowsShownThrough lists the materialized rows whose shown_under walk
// reaches id (against the cached row set — it runs from publishEvent): the rows directly under it, and the rows under archived
// descendants of it that the walk passes through. They are exactly the rows
// whose shown_under changes when id is archived, restored, killed, or moved
// — the walk below id does not depend on where id sits.
func (m *Manager) rowsShownThrough(id string) []*session.Instance {
	if id == "" {
		return nil
	}
	view := m.treeCache.Load()
	if view == nil {
		return nil
	}
	// The whole index, read with m.mu released: every caller (the kill's
	// re-point, the reparent, and the archive and restore announcements)
	// publishes outside m.mu.
	idx := view.index()
	var out []*session.Instance
	for _, inst := range view.insts {
		if inst.ID == id {
			continue
		}
		if walkReaches(idx, idx[inst.ID].ParentID, id) {
			out = append(out, inst)
		}
	}
	return out
}

// walkReaches reports whether the shown_under walk from parentID visits
// target: it steps through archived ancestors and stops at the first live
// one, a missing link, a loop, or the walk bound.
func walkReaches(idx session.TreeIndex, parentID, target string) bool {
	seen := map[string]bool{}
	for id := parentID; id != "" && !seen[id] && len(seen) < createParentWalkLimit; {
		if id == target {
			return true
		}
		seen[id] = true
		node, ok := idx[id]
		if !ok || !node.Archived {
			return false
		}
		id = node.ParentID
	}
	return false
}

// publishShownThrough publishes session.updated for each row whose
// shown_under walk reaches id — called after id was archived, restored or
// moved, so every open client regroups the rows below it.
func (m *Manager) publishShownThrough(id string) {
	view := m.treeCache.Load()
	for _, inst := range m.rowsShownThrough(id) {
		m.publishTreeUpdate(view.repos[inst.ID], inst)
	}
}

// publishTreeUpdate publishes session.updated for inst only while it is
// still tracked, checked and published under m.mu: every kill removes its
// row from m.instances under m.mu before it sends session.killed, so a
// regroup either precedes the removal or sees the row gone, and can never
// land after the killed event and bring the row back in an open client —
// the rule publishSessionTransition keeps (#5723). Callers hold no m.mu.
func (m *Manager) publishTreeUpdate(repoID string, inst *session.Instance) {
	data := inst.ToInstanceData()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.tracksInstanceLocked(repoID, inst) || inst.UserKilled() {
		return
	}
	m.publishEvent(agentproto.EventSessionUpdated, data)
}

// deleteRecordAndRepoint deletes a session's record and moves its children
// up one layer (#8899): every row whose parent_id named it — tracked,
// pending and persisted-only alike — now names its parent, or the top
// layer. The delete, the read of that parent, and the re-point share the
// repo row-write lock, so two kills on one chain (a parent and its child)
// serialize: whichever runs second reads the link the first one left, and
// the grandchildren land under the surviving ancestor rather than a killed
// one. The parent is read from the deleted row's in-memory node, which
// every re-point and move updates under this lock, else from its stored
// row read under it; the kill's evidence is the last resort.
//
// It runs the re-point only when the record is really gone, so a kill that
// aborts leaves every link alone. Memory moves before disk, inside the
// lock, so no whole-row writer can capture a child's old link and land it
// after the patch. A failed disk patch leaves children naming a missing
// parent, which reads as the top layer until their next write carries the
// in-memory link. m.mu is taken only before the row lock (the documented
// order) and after it, never inside it.
func (m *Manager) deleteRecordAndRepoint(storage *session.Storage, repoID, title, stableID, evidenceParentID string) (bool, error) {
	if stableID == "" {
		return storage.DeleteInstanceByStableID(title, stableID)
	}
	m.mu.Lock()
	view := m.noteTreeRowsLocked()
	m.mu.Unlock()
	// The rows whose shown_under changes, judged while the deleted row is
	// still in the view and before any link moves: its children and the
	// rows under archived ones.
	affected := m.rowsShownThrough(stableID)

	// Bounded like the delete's own file lock (#1917): a row-lock holder
	// parked on a wedged instances flock must not park the kill's last step,
	// so a timeout returns the retryable error the kill paths already handle.
	rowLock := m.rowWriteLockForRepo(repoID)
	if ok, _ := lockWithin(rowLock, session.InstanceDeleteLockTimeout); !ok {
		return false, fmt.Errorf("delete the record for session %q: the repo's row-write lock is held by another writer: %w", title, config.ErrLockTimeout)
	}
	newParentID := m.deletedRowParent(view, repoID, stableID, evidenceParentID)
	deleted, err := storage.DeleteInstanceByStableID(title, stableID)
	if err != nil || !deleted {
		rowLock.Unlock()
		return deleted, err
	}
	// Stable ids are unique across projects, so every row naming the
	// deleted id is in its project.
	for _, inst := range view.insts {
		if inst.TreeNode().ParentID == stableID {
			inst.SetParentID(newParentID)
		}
	}
	written, perr := config.RepointRepoInstanceParents(repoID, stableID, newParentID)
	rowLock.Unlock()
	if perr != nil {
		m.warn().Printf("kill: could not move the children of session %s up one layer on disk; they read as top-level until their next write: %v", stableID, perr)
	} else if len(written.Replaced) > 0 {
		refreshRepoFileCache.NoteWrite(repoID, written)
		refreshRowOutcomes.noteWrite(repoID, written)
	}

	// A child whose create committed after the view was built is in neither
	// the view nor, any longer, the pending set: re-point it here, and repeat
	// the idempotent disk patch below for it — its commit appended its row
	// under m.mu, so the row is on disk by the time it is tracked. A pending
	// entry already settled is skipped: its instance is the row now.
	if testHookKillBeforeLateRepoint != nil {
		testHookKillBeforeLateRepoint()
	}
	var late []*session.Instance
	m.mu.Lock()
	for _, inst := range m.instances {
		if inst != nil && inst.TreeNode().ParentID == stableID {
			inst.SetParentID(newParentID)
			late = append(late, inst)
		}
	}
	for key, p := range m.pendingCreates {
		if _, settled := m.instances[key]; settled {
			continue
		}
		if p.ParentID == stableID {
			// The create's commit adopts the pending row's link
			// (manager_create.go), so the committed row lands re-pointed.
			// Published here, under m.mu, while the entry is known to exist:
			// a create that fails afterward announces its removal later.
			p.ParentID = newParentID
			m.pendingCreates[key] = p
			m.publishEvent(agentproto.EventSessionUpdated, p)
		}
	}
	m.mu.Unlock()
	if len(late) > 0 {
		// Unbounded, unlike the first acquire: the record is already gone, so a
		// wedged writer can delay this return but cannot strand a tombstone (#1917).
		rowLock.Lock()
		written, perr = config.RepointRepoInstanceParents(repoID, stableID, newParentID)
		rowLock.Unlock()
		if perr != nil {
			m.warn().Printf("kill: could not move a just-created child of session %s up one layer on disk; it reads as top-level until its next write: %v", stableID, perr)
		} else if len(written.Replaced) > 0 {
			refreshRepoFileCache.NoteWrite(repoID, written)
			refreshRowOutcomes.noteWrite(repoID, written)
		}
	}
	for _, inst := range affected {
		m.publishTreeUpdate(view.repos[inst.ID], inst)
	}
	for _, inst := range late {
		m.publishTreeUpdate(repoID, inst)
	}
	return true, nil
}

// testHookKillBeforeLateRepoint runs between a kill's re-point and its last
// m.mu section, so a test can commit a child create there. Nil in production.
var testHookKillBeforeLateRepoint func()

// deletedRowParent is the parent a deleted row's children move to, read
// under the repo row-write lock: the row's in-memory node when it is still
// tracked, else its stored row, else the caller's evidence.
func (m *Manager) deletedRowParent(view *treeView, repoID, stableID, evidenceParentID string) string {
	if inst := view.insts[stableID]; inst != nil {
		return inst.TreeNode().ParentID
	}
	if rows, err := loadRepoInstanceData(repoID); err == nil {
		for i := range rows {
			if rows[i].ID == stableID {
				return rows[i].ParentID
			}
		}
	}
	return evidenceParentID
}
