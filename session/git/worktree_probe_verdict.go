package git

import (
	"context"
	"errors"
	"fmt"
)

// This file owns the ONE classification of a worktree-registration probe's
// outcome — "answered verdict" versus "no answer at all" — shared by both
// callers of mayDeleteWorktreeDir's "validation failed" ownership gate: the
// factory reset's RemoveWorktreeDir and Cleanup's shouldRemoveWorktreeDir
// (#8183). A probe that produced no verdict must be refused before that
// string gate can authorize os.RemoveAll on a registration nobody determined;
// the unknown set is the same on both paths, so it is named once, here.

// probeUnanswered marks a registration-probe failure that produced no
// verdict: the listing could not be read, or the listing-miss arbitration
// could not prove deregistration. It adds no text of its own — the wrapped
// error already names the cause and the remedy — it exists so
// registrationProbeUnanswered can distinguish "could not ask" from the list
// command's own error ANSWER, which is git answering about the repository and
// stays on the ownership gate (#719/#726) for both callers.
type probeUnanswered struct{ err error }

func (e probeUnanswered) Error() string { return e.err.Error() }
func (e probeUnanswered) Unwrap() error { return e.err }

// verdictFromListing is the registration probe's listing half — the one
// shared classification, called by Cleanup's registered() and the reset's
// worktreeRegisteredIn, of what `git worktree list --porcelain -z` output
// proves about worktreePath:
//
//   - (true, nil):  the worktree is listed — registered.
//   - (false, nil): the parse AND the listing-miss arbitration both passed —
//     a proven deregistration, the #802 orphan the gate may delete.
//   - any error:    the listing produced no verdict — it could not be read,
//     or the miss could not be arbitrated — tagged probeUnanswered so BOTH
//     callers refuse it before the "validation failed" string gate rather
//     than letting an unread answer read as an absent registration (#8183).
func verdictFromListing(porcelain, worktreePath, repoPath string, missAuthorizesDelete bool) (bool, error) {
	listed, parseErr := worktreeListed(porcelain, worktreePath)
	if parseErr != nil {
		return false, probeUnanswered{fmt.Errorf(
			"cannot read the worktree listing for %s: %w", worktreePath, parseErr)}
	}
	if listed {
		return true, nil
	}
	if missErr := distinguishListingMiss(porcelain, worktreePath, repoPath, missAuthorizesDelete); missErr != nil {
		return false, probeUnanswered{missErr}
	}
	return false, nil
}

// registrationProbeUnanswered reports whether probeErr is a registration probe
// that produced NO verdict the ownership gate may weigh — the unknown set both
// the reset's pre-gate refusal and Cleanup's shouldRemoveWorktreeDir refuse
// before the "validation failed" string fallback:
//
//   - a deadline — the filesystem or git stalled (ErrWorktreeRemovalTimedOut
//     on the reset's bounded runner, context.DeadlineExceeded through
//     Cleanup's run.git); and
//   - the probeUnanswered set verdictFromListing returns — an unreadable
//     listing, or a listing-miss arbitration that could not prove
//     deregistration — the same classes cleanupRun.registered latches
//     r.unknown on.
//
// The list command's own non-zero exit is deliberately NOT in the set: git
// answering with an error is an answer about the repository — the #719/#726
// corrupted-repo case the string gate exists to weigh, for both callers
// alike. Cleanup's behavior on that answer is pinned by
// TestCleanup_CorruptRepoWithUnreadableRegistration_StillDeletesTheDirectory,
// which requires the error answer to reach the gate rather than refuse:
// refusing would leave the directory on disk while reporting a settled run
// and dropping the record.
func registrationProbeUnanswered(probeErr error) bool {
	if errors.Is(probeErr, context.DeadlineExceeded) || errors.Is(probeErr, ErrWorktreeRemovalTimedOut) {
		return true
	}
	var u probeUnanswered
	return errors.As(probeErr, &u)
}
