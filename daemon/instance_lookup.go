package daemon

import (
	"github.com/sachiniyer/agent-factory/session"
)

// repoIDForInstance returns the repo this instance is tracked under, or false
// when it is not the daemon's tracked instance for any key.
//
// It resolves by POINTER identity rather than by title: a kill/recreate cycle
// replaces the tracked instance under the same title, and a caller holding the
// old object must not be able to write through the new one's record (the #1723
// class). Not-tracked is a real answer here, not a failure — the stream resolver
// can hand back a throwaway instance built from disk mid-restore.
func (m *Manager) repoIDForInstance(instance *session.Instance) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, tracked := range m.instances {
		if tracked == instance {
			repoID, _ := splitDaemonInstanceKey(key)
			return repoID, true
		}
	}
	return "", false
}

// trackedInstances is every row the manager tracks, collected under m.mu and
// returned for reading outside it, so no caller holds the manager lock across an
// instance lock.
func (m *Manager) trackedInstances() []*session.Instance {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*session.Instance, 0, len(m.instances))
	for _, inst := range m.instances {
		if inst != nil {
			out = append(out, inst)
		}
	}
	return out
}

// streamShowsAgentPane reports whether a PTY stream request addresses the
// session's AGENT tab — the pane whose view carries per-session clears like the
// attention marker.
//
// It mirrors bindTab's addressing precedence: a supplied ?tab_id= is the
// authority (matched against the roster's own agent tab, which is Tabs[0] by
// construction), and only a request with no id falls back to the ordinal, where
// the agent tab is slot 0 and an absent ?tab= defaults there.
//
// Both unknown answers resolve to false — an id that matches no tab, or an
// instance with no roster.
func streamShowsAgentPane(instance *session.Instance, tabID string, tab int) bool {
	if instance == nil {
		return false
	}
	if tabID == "" {
		return tab == 0
	}
	tabs := instance.GetTabs()
	return len(tabs) > 0 && tabs[0].ID == tabID
}
