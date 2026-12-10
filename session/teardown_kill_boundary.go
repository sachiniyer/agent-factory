package session

import (
	"errors"
	"fmt"
	"os"

	"github.com/sachiniyer/agent-factory/session/git"
)

// The probes kill teardown runs at the deletion boundary itself, after every
// pane wait, for rows whose worktree cleanup must not trust the state admission
// saw before the tombstone (#3278 review, #5102).

// beforeKillTeardownOriginRecheck runs between the daemon's pre-tombstone
// admission and the teardown-boundary origin recheck below. Tests use it to
// change the origin's state inside that interval deterministically; production
// never reassigns it.
var beforeKillTeardownOriginRecheck = func() {}

// SetBeforeKillTeardownOriginRecheckForTest installs a hook in the interval
// between kill admission and the archived-origin teardown recheck, returning a
// restore function. Mirrors the git layer's restore-boundary seams.
func SetBeforeKillTeardownOriginRecheckForTest(hook func()) func() {
	previous := beforeKillTeardownOriginRecheck
	if hook == nil {
		hook = func() {}
	}
	beforeKillTeardownOriginRecheck = hook
	return func() { beforeKillTeardownOriginRecheck = previous }
}

// workspaceStateUnknownRefusal is an ErrWorkspaceStateUnknown that is a
// refusal, not a deadline cut (#5102). The sentinel's own text says the worktree
// action was cut off by its deadline and the workspace may be partially
// removed, and wrapping it with %w puts that text in front of every message.
// For a deliberate refusal both claims are false: no deadline fired and af
// removed nothing, yet the user read them twice in the kill warning and the
// daemon log. This type renders only its own message while errors.Is still
// matches the sentinel, so TeardownStateUnknown, record retention and the kill
// retry classify it exactly as before.
// Its cause field keeps the underlying refusal in the chain so classification
// (errors.Is/As) can still reach it — in particular the worktree-identity
// sentinel a not-provably-this-session's refusal carries, which the kill retry
// reads to mark the row needs-operator rather than storm it (#8265).
type workspaceStateUnknownRefusal struct {
	msg   string
	cause error
}

func (r *workspaceStateUnknownRefusal) Error() string { return r.msg }

func (r *workspaceStateUnknownRefusal) Unwrap() error { return r.cause }

func (r *workspaceStateUnknownRefusal) Is(target error) bool {
	return target == ErrWorkspaceStateUnknown
}

// workspaceStateRefusal reports whether err carries a
// workspaceStateUnknownRefusal.
func workspaceStateRefusal(err error) bool {
	var refusal *workspaceStateUnknownRefusal
	return errors.As(err, &refusal)
}

// unusableCleanupRefusal is a workspaceStateUnknownRefusal whose cause can
// never be healed by retrying it: a persisted cleanup handle that cannot be
// rebuilt at all (#6791). It still Is() ErrWorkspaceStateUnknown — the
// workspace state is unproven, so the record is retained — but it also Is()
// ErrCleanupHandleUnusable, so the daemon's paced kill retry RETIRES the record
// instead of looping the same unreadable handle forever (#2737). Like
// workspaceStateUnknownRefusal it renders only its own message: a deliberate
// refusal is not a deadline cut, so the sentinel's "cut off by its deadline;
// the workspace may be partially removed" prose does not prepend.
type unusableCleanupRefusal struct {
	msg   string
	cause error
}

func (r *unusableCleanupRefusal) Error() string { return r.msg }

func (r *unusableCleanupRefusal) Unwrap() error { return r.cause }

func (r *unusableCleanupRefusal) Is(target error) bool {
	return target == ErrWorkspaceStateUnknown || target == ErrCleanupHandleUnusable
}

// worktreeRetentionError is the line teardownTabs adds when the worktree
// action did not settle and the session state is kept for a retry. After a
// refusal it carries no deadline prose, for the reason above; after a genuine
// deadline cut it is the sentinel wrap it always was.
func worktreeRetentionError(worktreeErr error, title string) error {
	if workspaceStateRefusal(worktreeErr) {
		return &workspaceStateUnknownRefusal{
			msg:   fmt.Sprintf("leaving %q's session state intact so the cleanup can be retried", title),
			cause: worktreeErr,
		}
	}
	return fmt.Errorf("%w: leaving %q's session state intact so the cleanup can be retried", ErrWorkspaceStateUnknown, title)
}

// recheckMissingWorktreeAbsent is the deletion-boundary probe for a live row
// flagged worktree-missing (#5102), ordered like recheckOrigin's: one bounded
// lstat that does not follow links, before any cleanup command runs. Only a
// conclusive ENOENT lets the kill proceed; a probe that cannot answer and any
// occupant — directory, symlink or file alike, none of which af has verified —
// refuse as unknown, naming the path. Both are refusals, so they render as
// workspaceStateUnknownRefusal rather than the sentinel's deadline prose.
func recheckMissingWorktreeAbsent(path string) error {
	info, statErr := git.BoundedLstat(path)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		return &workspaceStateUnknownRefusal{
			msg: fmt.Sprintf(
				"the session's worktree was deleted outside af, and the state of its path %s could not be established (%v) — kill the session again once the path answers",
				path, statErr,
			),
			cause: statErr,
		}
	}
	kind := "a directory"
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		kind = "a symlink"
	case !info.IsDir():
		kind = "a file"
	}
	// An occupant that appeared after the deletion proof is not provably this
	// session's and cannot become so on its own — mark it with the identity
	// sentinel so the kill retry surfaces the row as needs-operator (#8265).
	return &workspaceStateUnknownRefusal{
		msg: fmt.Sprintf(
			"the session's worktree was deleted outside af, and %s has since appeared at %s — af has not verified it and will not delete it; inspect it, remove it or move it aside, then kill the session again",
			kind, path,
		),
		cause: git.WorktreeIdentityMismatchOccupantf(kind,
			"the occupant at %s is not provably this session's worktree", path),
	}
}

// worktreeAbsentAtEntry reports whether a live row's recorded path
// conclusively answers ENOENT when kill teardown is prepared (#5102), one of
// the facts that arm recheckMissingWorktreeAbsent. Bounded, since it runs under
// the session operation lock; a timeout or any other error is not an absence.
func worktreeAbsentAtEntry(path string) bool {
	if path == "" {
		return false
	}
	_, err := git.BoundedLstat(path)
	return errors.Is(err, os.ErrNotExist)
}

// ArchivedCleanupSettled decides whether a settled ordinary cleanup may stand
// for an archived record-free kill (#3278 review). Nil means the pathname
// conclusively answers ENOENT — the archive is dealt with. Anything else — the
// path still occupied, or a stat that failed, stalled, or timed out rather
// than answered — returns the reason the settlement cannot be trusted, and the
// caller retains the row. Exported because the daemon's ghost cleanup shares
// the exact decision.
func ArchivedCleanupSettled(path string) error {
	if _, statErr := git.BoundedLstat(path); !errors.Is(statErr, os.ErrNotExist) {
		reason := fmt.Errorf("the archived worktree could not be proven absent at %s", path)
		if statErr != nil {
			reason = errors.Join(reason, statErr)
		}
		return reason
	}
	return nil
}
