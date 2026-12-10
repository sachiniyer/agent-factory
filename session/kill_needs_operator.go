package session

import (
	"time"
	"unicode/utf8"

	"github.com/sachiniyer/agent-factory/session/git"
)

// The needs-operator mark (#8265). An interrupted kill whose cleanup refuses in
// a way no retry cadence can settle — the occupant at the recorded worktree
// path is not provably this session's, or its cleanup handle cannot be rebuilt
// at all — cannot be completed by the poll's finishUserKill loop, so instead of
// being retried forever the row carries a durable mark the surfaces can list.
// The mark is persisted with the record (it survives daemon restarts), the
// in-memory retry retires, and the row is retried exactly once more on a later
// explicit `af sessions kill` or a daemon restart — which is when an operator
// may have resolved the cause in between. A successful finish deletes the row
// and the mark with it; a subsequent transient failure clears it.

// killNeedsOperatorRefusalMaxRunes bounds the stored refusal text so a path
// that is legal but absurdly long cannot grow the row without bound — the same
// bounding discipline the neighboring durable diagnostics keep.
const killNeedsOperatorRefusalMaxRunes = 1024

// Kind values for KillNeedsOperatorData.Kind.
const (
	// KillNeedsOperatorIdentity marks a worktree-identity refusal: the
	// occupant at the recorded path is not provably this session's (a moved
	// registration, a re-created worktree, an unexpected directory, an
	// archive leaf that does not carry this session's nonce).
	KillNeedsOperatorIdentity = "identity"
	// KillNeedsOperatorHandle marks an unbuildable cleanup handle
	// (ErrCleanupHandleUnusable): no retry can supply what the record lost.
	KillNeedsOperatorHandle = "handle"
)

// KillNeedsOperatorData is the durable mark persisted on a session row whose
// interrupted kill hit a refusal that cannot complete without operator action.
// It rides the record so `af doctor` — and any other snapshot surface — can
// list it after restarts.
type KillNeedsOperatorData struct {
	// Kind is the refusal class: one of the KillNeedsOperator* constants.
	Kind string `json:"kind"`
	// Path is the recorded worktree path the cleanup refused on, when known.
	Path string `json:"path,omitempty"`
	// Occupant names what the refusal observed at the path — the registered
	// branch ref or the occupant kind — when the refusing code proved it.
	Occupant string `json:"occupant,omitempty"`
	// Refusal is the full refusal text, rune-bounded.
	Refusal string `json:"refusal"`
	// At is when the mark was last stamped; re-marks refresh it.
	At time.Time `json:"at"`
}

// KillCleanupNeedsOperator reports whether an interrupted kill's teardown
// failure cannot complete without operator action: an unbuildable cleanup
// handle (ErrCleanupHandleUnusable — the class the retry already retired), or
// a worktree-identity refusal — "not provably this session's worktree", "no
// archive nonce", "registered occupant belongs to a different session" —
// which cannot become provable on any cadence. Transient causes (an
// unreachable host, a deadline cut, an unreadable probe) deliberately do NOT
// match: an outage that ends must still heal on the next attempt.
func KillCleanupNeedsOperator(err error) bool {
	return CleanupHandleUnusable(err) || git.IsWorktreeIdentityMismatch(err)
}

// NewKillNeedsOperatorData builds the durable mark for a classified refusal.
// Callers must only use it on errors KillCleanupNeedsOperator already accepts.
func NewKillNeedsOperatorData(err error, path string, at time.Time) *KillNeedsOperatorData {
	kind := KillNeedsOperatorHandle
	if git.IsWorktreeIdentityMismatch(err) {
		kind = KillNeedsOperatorIdentity
	}
	return &KillNeedsOperatorData{
		Kind:     kind,
		Path:     path,
		Occupant: git.WorktreeIdentityOccupant(err),
		Refusal:  boundRefusalText(err.Error()),
		At:       at,
	}
}

func cloneKillNeedsOperator(d *KillNeedsOperatorData) *KillNeedsOperatorData {
	if d == nil {
		return nil
	}
	clone := *d
	return &clone
}

// boundRefusalText caps a refusal at killNeedsOperatorRefusalMaxRunes runes,
// ending on a rune boundary.
func boundRefusalText(s string) string {
	if utf8.RuneCountInString(s) <= killNeedsOperatorRefusalMaxRunes {
		return s
	}
	out := make([]rune, 0, killNeedsOperatorRefusalMaxRunes)
	for _, r := range s {
		out = append(out, r)
		if len(out) == killNeedsOperatorRefusalMaxRunes {
			break
		}
	}
	return string(out)
}

// SetKillNeedsOperator stamps the durable mark — the refusal that retired this
// kill's automatic retry (#8265). Callers persist the row afterwards so the
// mark survives a daemon restart.
func (i *Instance) SetKillNeedsOperator(d *KillNeedsOperatorData) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.killNeedsOperator = cloneKillNeedsOperator(d)
	i.touchLocked()
}

// ClearKillNeedsOperator drops the mark when a later attempt's failure is no
// longer in the needs-operator class — the operator may have resolved the
// refusal in between, and a transient cause now owns the retry instead. It
// reports whether a mark was there to remove.
func (i *Instance) ClearKillNeedsOperator() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.killNeedsOperator == nil {
		return false
	}
	i.killNeedsOperator = nil
	i.touchLocked()
	return true
}

// KillNeedsOperator returns a copy of the durable mark, or nil.
func (i *Instance) KillNeedsOperator() *KillNeedsOperatorData {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return cloneKillNeedsOperator(i.killNeedsOperator)
}
