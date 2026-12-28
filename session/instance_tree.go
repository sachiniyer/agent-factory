package session

// The session tree's in-memory accessors (#8899). parent_id is provenance
// stamped at create, but it is no longer write-once: a kill moves its
// children up one layer and `af sessions reparent` moves a subtree, so the
// field is read and written under i.mu like every other mutable row field.

// TreeNode is the row's node for a tree read: title, parent link, archived.
func (i *Instance) TreeNode() TreeNode {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return TreeNode{Title: i.Title, ParentID: i.parentID, Archived: i.liveness == LiveArchived}
}

// SetParentID re-points the row's parent link and returns the previous one,
// so a caller whose persist fails can put it back.
func (i *Instance) SetParentID(id string) (previous string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	previous = i.parentID
	i.parentID = id
	return previous
}
