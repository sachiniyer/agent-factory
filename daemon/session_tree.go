package daemon

// The session tree's daemon half (#8899): the read-time `shown_under`
// projection resolved against the manager's own rows, the kill that moves
// a dead session's children up one layer, and the session.updated fan-out
// for every row whose place in the tree changed.
//
// m.mu is held only to copy row pointers: each row's node is read after it
// is released, under that row's own lock (#8861).

import (
	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// treeRows is the row set a tree read resolves against: the materialized
// rows — archived ones included, which the live-only snapshot never shows a
// client — and the pending creates not yet materialized.
type treeRows struct {
	insts   []*session.Instance
	pending []session.InstanceData
}

// treeRowsLocked copies the rows of repoID ("" for every repo). Caller holds
// m.mu.
func (m *Manager) treeRowsLocked(repoID string) treeRows {
	var rows treeRows
	for key, inst := range m.instances {
		if inst == nil {
			continue
		}
		if rid, _ := splitDaemonInstanceKey(key); repoID == "" || rid == repoID {
			rows.insts = append(rows.insts, inst)
		}
	}
	for key, p := range m.pendingCreates {
		if _, settled := m.instances[key]; settled {
			continue
		}
		if rid, _ := splitDaemonInstanceKey(key); repoID == "" || rid == repoID {
			rows.pending = append(rows.pending, p)
		}
	}
	return rows
}

// index reads each row's node. Called with m.mu released.
func (rows treeRows) index() session.TreeIndex {
	idx := make(session.TreeIndex, len(rows.insts)+len(rows.pending))
	for _, p := range rows.pending {
		if p.ID != "" {
			idx[p.ID] = session.TreeNode{Title: p.Title, ParentID: p.ParentID}
		}
	}
	for _, inst := range rows.insts {
		if inst.ID != "" {
			idx[inst.ID] = inst.TreeNode()
		}
	}
	return idx
}

// noteTreeRowsLocked refreshes the cached row set publishEvent resolves
// against. Caller holds m.mu. Called wherever rows come and go — the
// refresh, the snapshot, a create's commit, a kill — so the cache misses at
// most a row that arrived since; the nodes themselves are read live, so an
// archive, restore or re-link is never stale.
func (m *Manager) noteTreeRowsLocked() {
	rows := m.treeRowsLocked("")
	m.treeCache.Store(&rows)
}

// fillTreeProjection stamps parent, shown_under and the effective report_to
// on one outgoing row. It never takes m.mu — publishEvent runs under it on
// several paths — so it resolves against the cached row set.
func (m *Manager) fillTreeProjection(row *session.InstanceData) {
	rows := m.treeCache.Load()
	if rows == nil {
		return
	}
	session.FillTreeRow(row, rows.index().Lookup)
}

// fillTreeProjectionFresh is fillTreeProjection against the rows as they
// are now, for a caller that does not hold m.mu (a verb's own response); it
// refreshes the cache on the way.
func (m *Manager) fillTreeProjectionFresh(row *session.InstanceData) {
	m.mu.Lock()
	m.noteTreeRowsLocked()
	m.mu.Unlock()
	m.fillTreeProjection(row)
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
	cached := m.treeCache.Load()
	if cached == nil {
		return nil
	}
	idx := cached.index()
	var out []*session.Instance
	for _, inst := range cached.insts {
		if inst.ID == id || inst.ID == "" {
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
	for _, inst := range m.rowsShownThrough(id) {
		m.publishEvent(agentproto.EventSessionUpdated, inst.ToInstanceData())
	}
}

// repointChildrenAfterDelete moves a deleted session's children up one
// layer (#8899): every row whose parent_id named it — tracked, pending and
// persisted-only alike — now names its parent, or the top layer. It runs
// only after the record is really gone, so a kill that aborts leaves every
// link alone. Memory is re-pointed before disk, so a concurrent row write
// can only persist the new link; a failed or interrupted disk write leaves
// children naming a parent that no longer exists, which reads as the top
// layer until their next write carries the in-memory link.
func (m *Manager) repointChildrenAfterDelete(repoID, deletedID, newParentID string) {
	if deletedID == "" {
		return
	}
	m.mu.Lock()
	m.noteTreeRowsLocked()
	rows := m.treeRowsLocked(repoID)
	var movedPending []session.InstanceData
	for key, p := range m.pendingCreates {
		if p.ParentID == deletedID {
			// The create's commit adopts the pending row's link
			// (manager_create.go), so the committed row lands re-pointed.
			p.ParentID = newParentID
			m.pendingCreates[key] = p
			movedPending = append(movedPending, p)
		}
	}
	m.mu.Unlock()
	// The rows whose shown_under changes, judged while the deleted row is
	// still in the cache and before any link moves: its children and the
	// rows under archived ones.
	affected := m.rowsShownThrough(deletedID)
	for _, inst := range rows.insts {
		if inst.TreeNode().ParentID == deletedID {
			inst.SetParentID(newParentID)
		}
	}
	written, err := config.RepointRepoInstanceParents(repoID, deletedID, newParentID)
	if err != nil {
		m.warn().Printf("kill: could not move the children of session %s up one layer on disk; they read as top-level until their next write: %v", deletedID, err)
	} else if len(written.Replaced) > 0 {
		refreshRepoFileCache.NoteWrite(repoID, written)
		refreshRowOutcomes.noteWrite(repoID, written)
	}
	for _, inst := range affected {
		m.publishEvent(agentproto.EventSessionUpdated, inst.ToInstanceData())
	}
	for _, p := range movedPending {
		m.publishEvent(agentproto.EventSessionUpdated, p)
	}
}
