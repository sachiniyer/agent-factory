package app

import "github.com/sachiniyer/agent-factory/session"

// firstAutoOpenCandidate picks the pane to auto-open on a cold start when no row
// is selected: the first instance in the list. Returns nil for an empty list.
func firstAutoOpenCandidate(instances []*session.Instance) *session.Instance {
	if len(instances) == 0 {
		return nil
	}
	return instances[0]
}
