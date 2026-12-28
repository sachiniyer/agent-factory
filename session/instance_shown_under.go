package session

// The client mirror of the session tree's read-time shown_under (#8899): the
// TUI draws its session list as a tree from it.

// ShownUnder is the stable id of the row this session is drawn under in a
// client's session tree, "" at the top layer: the daemon's read-time
// shown_under, mirrored by FromInstanceData and ReconcileShownUnder.
func (i *Instance) ShownUnder() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.shownUnder
}

// ReconcileShownUnder mirrors a snapshot's shown_under onto the row and
// reports whether it changed.
func (i *Instance) ReconcileShownUnder(id string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.shownUnder == id {
		return false
	}
	i.shownUnder = id
	return true
}
