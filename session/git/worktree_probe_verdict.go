package git

// This file owns the ONE classification of a worktree-registration probe's
// outcome shared by both callers of mayDeleteWorktreeDir's "validation
// failed" ownership gate: the factory reset's RemoveWorktreeDir and Cleanup's
// shouldRemoveWorktreeDir (#8183).
//
// THE PROPERTY. The gate weighs ONLY a `git worktree list` that ran to
// completion with exit 0 AND whose parse and listing-miss arbitration
// settled — the (bool, nil) verdicts verdictFromListing returns. EVERY other
// probe outcome is unanswered: a deadline, git's own non-zero exit or a
// signal kill, a command that never started, and a listing that could not be
// read or arbitrated are all the same "could not ask" — the fallback whose
// whole authority is a string match can never run on an answer nobody got.
// On the reset path an unanswered probe refuses the delete with
// ErrWorktreeStillRegistered; on Cleanup it refuses the gate too, but which
// failures latch the run unknown stays exactly as on master — only verdict
// errors and the run.git deadline — so a killed or failed probe leaves the
// directory while the record still drops (the #478 best-effort kill
// contract).
//
// git's own error exit is NOT an answer about THIS worktree's registration:
// after a "validation failed" removal, a `list` that fails to produce a
// verdict means something changed between the two commands, which is unknown
// — never the corrupted-repo case #726 measures (a missing worktree .git
// lists with exit 0 and still deletes through the answered listing, which
// TestRemoveWorktreeDir_CorruptedPointerIsCleanedNotDeadEnded pins).

// verdictFromListing is the registration probe's listing half — the one
// parse-plus-arbitration both probes run of what `git worktree list
// --porcelain -z` output proves about worktreePath:
//
//   - (true, nil):  the worktree is listed — registered.
//   - (false, nil): the parse AND the listing-miss arbitration both passed —
//     a proven deregistration, the #802 orphan the gate may delete.
//   - any error:    the listing produced no verdict — it could not be read,
//     or the miss could not be arbitrated — and every caller refuses it
//     before the "validation failed" string gate the same way it refuses a
//     command that never produced a listing at all (#8183).
func verdictFromListing(porcelain, worktreePath, repoPath string, missAuthorizesDelete bool) (bool, error) {
	listed, parseErr := worktreeListed(porcelain, worktreePath)
	if parseErr != nil {
		return false, parseErr
	}
	if listed {
		return true, nil
	}
	return false, distinguishListingMiss(porcelain, worktreePath, repoPath, missAuthorizesDelete)
}
