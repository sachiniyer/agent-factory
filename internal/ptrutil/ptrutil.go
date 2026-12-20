// Package ptrutil owns the nil-preserving pointer clone.
//
// It exists because the same five-line helper was copy-pasted into three
// packages — session/git's cloneBool, session's cloneBoolPointer, and daemon's
// cloneBool — each cloning a *bool for the archive-rollback fence projections.
// A generic Clone covers the bool case and any future pointer clone, so the
// next package does not grow a fourth copy.
package ptrutil

// Clone returns a pointer to a copy of the value p points to, preserving nil:
// a nil input returns nil, and a non-nil input returns a NEW pointer, so
// mutating the clone never touches the original.
func Clone[T any](p *T) *T {
	if p == nil {
		return nil
	}
	clone := *p
	return &clone
}
