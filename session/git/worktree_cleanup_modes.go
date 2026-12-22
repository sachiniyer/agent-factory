package git

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// Cleanup removes the worktree and associated branch. It reports whether it
// ESTABLISHED the outcome (see CleanupState) alongside any error: callers that
// go on to delete the session's record MUST gate on the state, not on the
// error. If the worktree was not created by agent-factory (externalWorktree),
// only prune is done.
func (g *GitWorktree) Cleanup() (CleanupState, error) {
	return g.cleanup(true)
}

// CleanupRegisteredOnly is Cleanup without the unregistered-directory RemoveAll
// fallback (#3278 review). That fallback is the one deletion git's own
// registration cannot vouch for, and the archived record-free kill must never
// use it: a genuine archive is always registered — both archive move variants
// preserve the registration — so an unregistered occupant of the archived path
// is not provably the archive, and deleting it could destroy an unrelated
// directory that replaced it. Refusing marks the run unknown, so the record is
// retained as the handle for a manual resolution.
func (g *GitWorktree) CleanupRegisteredOnly() (CleanupState, error) {
	return g.cleanup(false)
}

// shouldRemoveWorktreeDir decides whether Cleanup may delete the worktree
// directory itself after `git worktree remove -f` returned removeErr. It is the
// #802/#726 decision tree documented at the call site.
//
// It refuses on a probe that produced no verdict rather than falling back to
// the string gate, so a probe that could not be asked is never read as "not
// ours" (#1917 round 4, and the ONE shared property of #8183 in
// worktree_probe_verdict.go): after a "validation failed" removal the gate
// weighs only a `list` that ran to completion with exit 0 and whose parse and
// arbitration settled — a non-zero exit, a signal kill, a spawn failure, an
// unreadable listing or an unarbitrable miss all produced no verdict, which
// is a state change between the two commands, never the corrupted repo #726
// measures.
//
// The refusal is scoped to the GATE: which outcomes latch the run unknown
// stays exactly as on master (verdict errors and the run.git deadline latch,
// nothing else — registered() below). A failed probe that is not
// in master's latch set refuses the delete while the run still reports the
// state master reports — Settled (master's stub-row run even returned a nil
// error: it deleted silently) — so the record drops the way #478's
// best-effort kill contract requires, and only the files are left.
//
// Withholding the directory is not enough on its own: when the remove carried
// the gate's "validation failed" string and the probe produced no verdict,
// probeUnanswered arms so nothing else in the run destroys the workspace's
// state either — no prune of its registration leaf, no `branch -D` of its
// ref (#8183 S7). In registered-only mode the call site then latches the run
// unknown, exactly as master's string-authorized refusal did for the same
// probe.
//
// It no longer needs its own timeout guard: the probe runs through r.git, so a
// timed-out probe also marks the run unknown and r.removeDir refuses regardless
// of what this returns. That is the point of the run — the safety no longer
// depends on this function remembering anything.
func (r *cleanupRun) shouldRemoveWorktreeDir(removeErr error) bool {
	registered, ok := r.registered()
	if !ok {
		// The probe produced no verdict — never let the string gate run on an
		// answer nobody got, and never re-enter the unbounded delete on a
		// filesystem that just stalled. When the remove's error IS the gate's
		// own string, arm the run-wide withhold: prune and branch -D are the
		// same destruction on metadata the unanswered question covers.
		if strings.Contains(removeErr.Error(), "validation failed") {
			r.probeUnanswered = true
		}
		return false
	}
	return mayDeleteWorktreeDir(registered, true, removeErr)
}

// registered reports whether git still lists the worktree. The bool is only
// meaningful when ok is true; a timed-out probe reports ok=false AND marks the run
// unknown via run.git, so no caller can mistake "could not ask" for "not there".
//
// A listing miss is NOT a settled "not registered": the comparison resolves the
// record's stored spelling through symlinks at cleanup time while git froze the
// registration spelling at `worktree add` time, and a symlinked-ancestor retarget
// can make the two spellings resolve differently even though `git worktree list`
// still lists the worktree (now prunable). distinguishListingMiss arbitrates the
// miss via the occupant's frozen backpointer: a binding or binding-to-this-origin
// mismatch (the retarget case) latches r.unknown so prune, branch -D and
// removeDir all refuse — preserving the directory, the registration, the branch
// and the session record — while an absent admin leaf with no same-basename
// listing entry (#802) authorizes the removal fallback as before. Without this,
// a fabricated negative authorized unbounded os.RemoveAll of a live worktree git
// still owned.
//
// The listing's own verdict comes from verdictFromListing — the ONE
// classification shared with the reset's worktreeRegisteredIn (#8183): the
// ownership gate weighs only a `list` that ran to completion with exit 0 and
// whose parse and arbitration settled, so a failed probe may never reach the
// "validation failed" string gate — shouldRemoveWorktreeDir refuses it on
// !ok. The latch set in this function stays exactly as on master: only the
// verdict errors below latch r.unknown. The command's own failure — a
// non-zero exit, a signal kill, or a spawn failure — does NOT latch here:
// it keeps the gate from authorizing while the run still reports the Settled
// state master reports for the same failure, so the record drops (the
// #478 best-effort kill contract) and only the files are left. The one
// addition to master's set lives at the cleanup() call site, not here: in
// registered-only mode a gate WITHHELD on an unanswered probe latches the
// run unknown, exactly as master's string-authorized refusal did for the
// same probe (#8183 S7).
func (r *cleanupRun) registered() (yes bool, ok bool) {
	output, err := r.git("worktree", "list", "--porcelain", "-z")
	if err != nil {
		// Record the failure so a withheld-gate refusal can name the command
		// and the path it left in place (#8183 S9) — a bare "signal: killed"
		// or "fork/exec …" says nothing about which act failed. The command's
		// own failure stays OUTSIDE master's latch set on purpose.
		r.probeErr = fmt.Errorf(
			"the registration probe `git worktree list --porcelain -z` for %s could not answer: %w",
			r.g.worktreePath, err)
		return false, false
	}
	listed, verdictErr := verdictFromListing(output, r.g.worktreePath, r.g.repoPath, true)
	if verdictErr != nil {
		// A listing the parse or the miss-arbitration could not settle is an
		// UNKNOWN registration, not an absent one (#3423). Latching r.unknown is
		// what makes shouldRemoveWorktreeDir refuse outright instead of falling
		// through to the "validation failed" string gate — the same move
		// requireRegisteredBranchMatch already makes when its sibling parser
		// cannot read an entry (#3278 review). A resolution error the old
		// ResolveForCompare swallowed (#7286/#7295) surfaces here now too:
		// verdictFromListing returns it instead of a guessed lexical miss.
		r.probeErr = fmt.Errorf(
			"the registration probe `git worktree list --porcelain -z` for %s could not answer: %w",
			r.g.worktreePath, verdictErr)
		r.unknown = true
		r.errs = append(r.errs, verdictErr)
		return false, false
	}
	return listed, true
}

// requireRegisteredBranchMatch proves the registered worktree at the recorded
// path is THIS session's before the registered-only archive mode acts on it
// (#3278 review). `git worktree remove -f` trusts the registration alone, so a
// different worktree of the same still-present origin parked at the archived
// path would be accepted and deleted, dirty changes included.
//
// Three gates run in order: the occupant binding (the occupant's .git pointer
// must resolve into THIS origin's metadata and its leaf's backpointer must
// name it back — the listing alone is stale evidence about a replaced
// directory), then the identity proofs. The af-owned archive nonce in the
// registration leaf (#5189) is the stronger one — a `git worktree add` at the
// path cannot reproduce it, and it survives the agent switching branches
// inside its own worktree (#8265); for rows archived before the nonce existed
// the registration's branch is the session-identifying fact git itself
// maintains. A recorded nonce that fails to verify refuses regardless of the
// branch: a re-created worktree CAN carry the same branch spelling, which is
// what the nonce exists to distinguish.
//
// A different branch, a detached checkout, an UNLISTED occupant, or a probe
// that could not answer all refuse and retain — an unlisted directory is not
// provably the archive either, this mode may never RemoveAll it, and its only
// possible end state is retention, so nothing destructive (the writer reap
// included) should touch it first. The identity refusals carry
// errWorktreeIdentityMismatch so the kill retry can mark the row
// needs-operator; the cannot-verify refusals stay retryable.
func (r *cleanupRun) requireRegisteredBranchMatch() error {
	// -z: NUL-delimited records (#3278 review) — a repository or worktree
	// parent containing a newline would otherwise truncate the listed path
	// and misreport the archive as unlisted, retaining it forever.
	output, err := r.git("worktree", "list", "--porcelain", "-z")
	if err != nil {
		r.unknown = true
		refusal := fmt.Errorf(
			"cannot verify that the registered worktree at %s belongs to this session: %v",
			r.g.worktreePath, err,
		)
		r.errs = append(r.errs, refusal)
		return refusal
	}
	if err := requireCompleteWorktreeListing(output); err != nil {
		r.unknown = true
		refusal := fmt.Errorf(
			"cannot verify the complete worktree listing for %s: %v", r.g.worktreePath, err,
		)
		r.errs = append(r.errs, refusal)
		return refusal
	}
	branch, listed, parseErr := worktreeListedBranchBounded(output, r.g.worktreePath)
	if parseErr != nil {
		// Normalizing listing entries resolves symlinks, and an UNRELATED
		// entry on a stalled mount must not wedge this kill under its
		// operation lock after r.git's own deadline already ended (#3278
		// review). A timed-out parse is an unknown answer.
		r.unknown = true
		refusal := fmt.Errorf(
			"cannot verify the worktree listing for %s: %v", r.g.worktreePath, parseErr,
		)
		r.errs = append(r.errs, refusal)
		return refusal
	}
	if !listed {
		r.unknown = true
		refusal := worktreeIdentityMismatchOccupantf("unregistered directory",
			"refusing to act on %s: git does not register it as a worktree, so it is not provably this session's archive; leaving it and the record in place",
			r.g.worktreePath,
		)
		r.errs = append(r.errs, refusal)
		return refusal
	}
	// The occupant binding comes first: the listing is repo-side metadata and
	// keeps reporting the recorded path and branch after the worktree was
	// moved aside (git merely marks the entry prunable), so it is stale
	// evidence about the OCCUPANT (#3278 review). Require the occupant itself
	// to carry a linked-worktree pointer INTO THIS origin's metadata — a
	// genuine foreign repository's worktree parked at the path satisfies the
	// generic shape — and the leaf's backpointer to name it back, before
	// anything destructive, the writer reap included, touches it.
	if err := VerifyRegisteredWorktreeOccupant(r.g.worktreePath, r.g.repoPath); err != nil {
		r.unknown = true
		var refusal error
		if errors.Is(err, errWorktreeIdentityMismatch) {
			refusal = worktreeIdentityMismatchOccupantf(branch,
				"refusing to act on %s: its occupant does not carry this worktree's linkage (%v) — the registration is stale evidence about a replaced directory; leaving it and the record in place",
				r.g.worktreePath, err,
			)
		} else {
			refusal = fmt.Errorf(
				"refusing to act on %s: its occupant does not carry this worktree's linkage (%w) — the registration is stale evidence about a replaced directory; leaving it and the record in place",
				r.g.worktreePath, err,
			)
		}
		r.errs = append(r.errs, refusal)
		return refusal
	}
	// With the occupant bound, the identity proofs: a recorded nonce is the
	// proof a `git worktree add` at this path cannot reproduce (#5189). It also
	// admits the genuine archive whose agent switched branches inside its own
	// worktree before the archive: the listing reports the moved branch while
	// the leaf's nonce still proves the occupant (#8265). The zero archivedAt
	// is fine — a recorded nonce never consults it.
	var nonceIdentityErr error
	nonceAdmitted := false
	if r.g.archiveNonce != "" {
		switch err := VerifyArchiveOccupant(r.g.worktreePath, r.g.archiveNonce, time.Time{}); {
		case err == nil:
			// The nonce is the stronger proof — admit regardless of the
			// registration's branch spelling. The detached-HEAD rescue guard
			// runs after every admission path below, so a nonce that proves
			// the DIRECTORY still cannot destroy a commit that lives only in
			// the registration leaf's reflog, which the remove deletes with
			// the leaf (#8265 review).
			nonceAdmitted = true
		case errors.Is(err, errWorktreeIdentityMismatch):
			// Keep the verdict: if the branch also mismatches, the branch
			// refusal names the concrete disagreement the operator sees; if
			// the branch matches, the failed nonce is the ONLY thing standing
			// between a re-created worktree and deletion, so it is the refusal.
			nonceIdentityErr = err
		default:
			r.unknown = true
			refusal := fmt.Errorf(
				"cannot verify the archived worktree at %s: %w; leaving it and the record in place",
				r.g.worktreePath, err,
			)
			r.errs = append(r.errs, refusal)
			return refusal
		}
	}
	// A nonce that admitted the occupant skips the branch comparison: the nonce
	// is the stronger proof and a branch mismatch under a valid nonce is the
	// agent-switched-branches case the nonce exists to admit (#8265). A legacy
	// archive persisted before branches were recorded has no branch to compare
	// (#3278 review); ownership for those rests on the exact occupant/backpointer
	// binding above, which needs no branch — refusing on an impossible
	// "refs/heads/" match would make such rows undeletable.
	if !nonceAdmitted {
		if r.g.branchName != "" {
			expected := "refs/heads/" + r.g.branchName
			if branch != expected {
				r.unknown = true
				refusal := worktreeIdentityMismatchOccupantf(branch,
					"refusing to remove %s: git registers it with branch %q, not this session's %q — it is not provably this session's worktree; leaving it and the record in place",
					r.g.worktreePath, branch, expected,
				)
				r.errs = append(r.errs, refusal)
				return refusal
			}
		}
		if nonceIdentityErr != nil {
			// The branch comparison cannot save this occupant: a re-created
			// worktree CAN carry the same branch spelling, and the recorded nonce
			// is the evidence that distinguishes the genuine archive (#5189).
			r.unknown = true
			refusal := worktreeIdentityMismatchOccupantf(branch,
				"refusing to remove %s: %v; leaving it and the record in place",
				r.g.worktreePath, nonceIdentityErr,
			)
			r.errs = append(r.errs, refusal)
			return refusal
		}
	}
	// The detached-HEAD rescue guard runs for every admitted occupant, whether
	// admission was by nonce, branch match, or legacy branchless fallback: a
	// detached HEAD at a commit no ref contains survives only in the
	// registration leaf's reflog, which `git worktree remove` deletes with the
	// leaf. The branch-admitted case is a no-op in practice (an attached HEAD
	// at the matched ref is reachable, and a detached worktree reports no
	// `branch` line so the branch comparison refuses before reaching here), but
	// the legacy branchless case — admitted on the occupant binding alone — has
	// no ref proving its commits reachable, so this guard is the only thing
	// between its detached-HEAD-only commit and the removal (#8265 review).
	if err := r.refuseUnreachableDetachedHead(); err != nil {
		return err
	}
	return nil
}

// refuseUnreachableDetachedHead conserves the one casualty any admission path
// can add (#8265 review): an agent that detached HEAD inside its own worktree
// and committed there leaves the commit reachable only through the registration
// leaf's reflog, which `git worktree remove` deletes with the leaf. When HEAD
// is detached at a commit no ref contains, refuse as needs-operator and name
// the sha so the operator knows what to rescue. Runs for every admitted
// occupant — nonce, branch match, or legacy branchless fallback: the
// branch-admitted case is a no-op in practice (an attached HEAD at the matched
// ref is reachable, and a detached worktree reports no `branch` line so the
// branch comparison refuses before admission), but the legacy branchless case
// is admitted on the occupant binding alone, so no ref proves its commits
// reachable and this guard is the only thing between its detached-HEAD-only
// commit and the removal.
func (r *cleanupRun) refuseUnreachableDetachedHead() error {
	headRef, err := r.git("-C", r.g.worktreePath, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		r.unknown = true
		refusal := fmt.Errorf(
			"cannot establish whether the archived worktree at %s is detached at an unrecoverable commit: %w; leaving it and the record in place",
			r.g.worktreePath, err,
		)
		r.errs = append(r.errs, refusal)
		return refusal
	}
	if strings.TrimSpace(headRef) != "HEAD" {
		return nil // attached — its commits are reachable through the ref
	}
	sha, err := r.git("-C", r.g.worktreePath, "rev-parse", "HEAD")
	if err != nil {
		r.unknown = true
		refusal := fmt.Errorf(
			"cannot establish the detached commit of the archived worktree at %s: %w; leaving it and the record in place",
			r.g.worktreePath, err,
		)
		r.errs = append(r.errs, refusal)
		return refusal
	}
	commit := strings.TrimSpace(sha)
	containing, err := r.git("for-each-ref", "--contains", commit)
	if err != nil {
		r.unknown = true
		refusal := fmt.Errorf(
			"cannot establish whether the detached commit %s of the archived worktree at %s is reachable: %w; leaving it and the record in place",
			commit, r.g.worktreePath, err,
		)
		r.errs = append(r.errs, refusal)
		return refusal
	}
	if strings.TrimSpace(containing) != "" {
		return nil
	}
	r.unknown = true
	refusal := worktreeIdentityMismatchOccupantf(commit,
		"refusing to remove %s: its HEAD is detached at %s, which no ref contains — the commit survives only in this worktree's registration metadata and the removal would destroy the only path to it; rescue it (git branch or tag it at that commit), then kill again; leaving it and the record in place",
		r.g.worktreePath, commit,
	)
	r.errs = append(r.errs, refusal)
	return refusal
}

// worktreeListedBranchBounded finds the listing entry for worktreePath and its
// recorded branch without unbounded filesystem work (#3278 review). Symlink
// resolution of ancestors preserves a real directory's leaf name, so entries
// whose basename differs from the target's are skipped with no filesystem
// lookups at all — an unrelated entry on a stalled mount costs nothing. The
// resolutions that do run go through boundedResolveForCompare's per-path
// flight, so a stalled candidate times out once and latches instead of
// stacking one blocked worker per retry.
func worktreeListedBranchBounded(porcelain, worktreePath string) (string, bool, error) {
	targetResolved, err := boundedResolveForCompare(worktreePath)
	if err != nil {
		return "", false, err
	}
	targetBase := filepath.Base(filepath.Clean(worktreePath))
	matched := false
	branch := ""
	// NUL-delimited -z records: attributes are NUL-terminated, so paths may
	// contain newlines without truncating the parse.
	for _, field := range strings.Split(porcelain, "\x00") {
		switch {
		case strings.HasPrefix(field, "worktree "):
			if matched {
				return branch, true, nil
			}
			branch = ""
			entry := strings.TrimPrefix(field, "worktree ")
			if filepath.Base(filepath.Clean(entry)) != targetBase {
				matched = false
				continue
			}
			resolved, resolveErr := boundedResolveForCompare(entry)
			if resolveErr != nil {
				return "", false, fmt.Errorf(
					"cannot normalize listed worktree %s: %w", entry, resolveErr,
				)
			}
			matched = resolved == targetResolved
		case matched && strings.HasPrefix(field, "branch "):
			branch = strings.TrimPrefix(field, "branch ")
		}
	}
	return branch, matched, nil
}
