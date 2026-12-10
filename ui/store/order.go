package store

import "github.com/sachiniyer/agent-factory/session"

// LessInstanceOrder is the sidebar/tree instance ordering (#1144): instances
// sort oldest-first by CreatedAt. The Title tiebreak on equal CreatedAt makes
// the order total and deterministic, so two identical snapshots never jitter
// and re-sorting an already-sorted slice is a no-op.
func LessInstanceOrder(a, b *session.Instance) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.Before(b.CreatedAt)
	}
	return a.Title < b.Title
}
