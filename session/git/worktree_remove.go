package git

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/pathutil"
	"github.com/sachiniyer/agent-factory/log"
)

// This file owns worktree REMOVAL and the registration identity it depends on:
// the factory reset's removal path (#1736, #2110), the shared ownership rule
// that decides when a directory is AF's to delete, and the path/porcelain
// primitives both this file and Cleanup() compare registrations with.
//
// Split out of worktree_ops.go for the file-length limit (#1145). Same package,
// same behavior — Cleanup() still calls straight into the helpers below.

// ErrWorktreeStillRegistered marks a worktree removal that did NOT complete:
// git still lists the path as a linked worktree of the repo, so its branch
// cannot be deleted. Callers classify on this to preserve the session record
// (see commands/reset.go) instead of erasing it and orphaning the branch.
var ErrWorktreeStillRegistered = errors.New("worktree is still registered with git")

// RemoveWorktreeDir removes a SINGLE worktree directory that AF created for a
// session in the repo at repoRoot, and prunes the registry. It deletes NO
// branch. It reports whether a directory was actually removed.
//
// This is the factory reset's only worktree-removal path (`af reset`, #1736):
// reset must remove ONLY the worktrees AF created — identified by the paths in
// AF's own session records — and NEVER the user's manually-created linked
// worktrees, so there is deliberately no per-repo bulk pass. It also refuses to
// touch the main worktree: a worktreePath that resolves to repoRoot (an
// external `--here` session's tree) is a no-op. Branch deletion is handled
// separately, gated on BranchCreatedByUs, so this never removes a branch either.
//
// A missing directory is not an error (idempotent: a second reset is a clean
// no-op); the registry is still pruned so a stale entry cannot later block a
// `git branch -D`.
//
// It VERIFIES the outcome rather than inferring it from exit codes (#2110).
// `git worktree prune` REFUSES to prune a locked worktree's metadata and still
// exits 0 — "prune ran" is not "the registration is gone" — so this re-probes
// `git worktree list` afterwards and returns ErrWorktreeStillRegistered when the
// registration survived. Reporting that success left the branch permanently
// undeletable behind a "re-run to finish" message that could never finish.
func RemoveWorktreeDir(repoRoot, worktreePath string) (bool, error) {
	if repoRoot == "" || worktreePath == "" {
		return false, nil
	}
	// Never remove the main repo/working tree (e.g. an external --here session
	// whose worktree path IS the user's repo).
	if filepath.Clean(repoRoot) == filepath.Clean(worktreePath) {
		return false, nil
	}

	// A repo that registers nothing has no worktree list to consult and no stale
	// registration that could block a branch delete — there is no repo left to hold
	// the branch either. Remove AF's orphaned directory and report it, rather than
	// failing the verification below on a probe that cannot run. This is the
	// skip-and-proceed rule for deleted repo roots, and `af reset` legitimately
	// iterates over records whose repo the user has since deleted, moved,
	// unmounted, or stripped of its .git.
	if repoRegistersNothing(repoRoot) {
		if _, err := os.Stat(worktreePath); os.IsNotExist(err) {
			return false, nil
		}
		if rmErr := os.RemoveAll(worktreePath); rmErr != nil {
			return false, fmt.Errorf("remove worktree dir %s: %w", worktreePath, rmErr)
		}
		return true, nil
	}

	removed := false
	// A missing directory is not proof the registration is gone — git keeps the
	// admin entry for a locked worktree whose directory was deleted out from under
	// it. Skip the removal, but still run the prune-and-VERIFY below.
	if _, err := os.Stat(worktreePath); err == nil {
		// Reap any process still writing inside the tree before removing it (#2025) —
		// the same race GitWorktree.Cleanup guards: a survivor re-creating files
		// defeats both the git remove and the os.RemoveAll fallback. worktreePath here
		// is always an AF-created session worktree (reset passes AF's own record paths
		// and the main tree is refused above), so the cwd-scoped reap only ever hits
		// this session's processes.
		reapWorktreeWriters(worktreePath)

		// Remove the worktree FIRST (git refuses to delete a branch checked out in a
		// worktree). Fall back to a manual directory removal if git can't (e.g. the
		// worktree was relocated to the archive and is no longer registered).
		//
		// CombinedOutput, not Run: the shared ownership gate below (mayDeleteWorktreeDir)
		// classifies on git's "validation failed:" message, which git writes to STDERR.
		// Run discards stderr — (*exec.ExitError).Error() is only "exit status N" — so
		// the gate NEVER matched here, silently disabling the #726 corrupted-pointer
		// allowance for the factory reset (it matched for Cleanup, which folds stderr via
		// runGitCommandContext) and leaving the os.RemoveAll fallback below unreachable.
		// Fold stderr into the error so both callers see the same evidence (#2531 review).
		// BOUNDED (#3096). This recursive unlink is the one local git command that
		// genuinely stalls forever, which Cleanup has known since #1917 — and this
		// path, the factory reset's only removal path, ran it unbounded. `af reset`
		// could therefore wedge with no completion time and no message.
		if out, runErr := runBoundedWorktreeGit(repoRoot, true, "worktree", "remove", "-f", worktreePath); runErr != nil {
			err := fmt.Errorf("git worktree remove failed: %s (%w)", strings.TrimSpace(string(out)), runErr)
			log.ErrorLog.Printf("failed to remove worktree %s: %v", worktreePath, err)

			// A STALL is not an answer. On a deadline nothing is known about the
			// registration, so stop here rather than let the ownership gate below decide
			// from a probe that is about to stall the same way — and report what could
			// not be removed, which is the whole point of bounding a destructive path.
			if errors.Is(runErr, ErrWorktreeRemovalTimedOut) {
				return false, worktreeStalledError(worktreePath, err)
			}

			// Ownership check, restored from Cleanup (#2110). The reset's fallback
			// used to delete unconditionally, which is how a LOCKED worktree — a
			// path git still owns — lost its directory while keeping the
			// registration. Same rule, one shared function: only a deregistered
			// worktree (or the #726 corrupted-pointer case) is ours to delete.
			registered, probeErr := worktreeRegisteredIn(repoRoot, worktreePath)
			if !mayDeleteWorktreeDir(registered, probeErr == nil, err) {
				if probeErr != nil {
					// Do not name a lock we never confirmed: the probe is what failed.
					return false, fmt.Errorf("%w: could not determine whether git still owns worktree %s, so it was left in place: %w (git worktree remove: %v)",
						ErrWorktreeStillRegistered, worktreePath, probeErr, err)
				}
				return false, worktreeStillRegisteredError(repoRoot, worktreePath, err)
			}
			if rmErr := os.RemoveAll(worktreePath); rmErr != nil {
				// The directory is still on disk, and we reached this fallback via the
				// "validation failed" gate — git's own remove FAILED, so it may still
				// own the worktree (registered, or its registration undetermined). A
				// plain error here classifies as known-state and reset DELETES the
				// session record, orphaning a git-registered worktree and its branch with
				// no record left to plan a re-run from (#2531). Classify it so reset
				// RETAINS the record instead. A confirmed-deregistered path is a plain
				// filesystem orphan, not a lost registration, so it stays a plain error.
				return false, classifyRemoveAllFailure(worktreePath, registered, probeErr, rmErr)
			}
		}
		removed = true
	}

	// Prune stale metadata so a subsequent `git branch -D` for this session's
	// branch isn't blocked by a lingering worktree registration.
	// Bounded like the remove above: prune walks the same admin files a stalled
	// mount can block on. Best-effort either way — the VERIFY below is what decides
	// the outcome, and it does not trust prune's exit code.
	if _, err := runBoundedWorktreeGit(repoRoot, true, "worktree", "prune"); err != nil {
		log.ErrorLog.Printf("failed to prune worktrees for %s: %v", repoRoot, err)
	}

	// VERIFY. prune's exit 0 means "I ran", not "the metadata is gone": it
	// silently declines to prune a locked worktree. Ask git what it actually
	// still tracks — the registration, not the exit code, is what blocks the
	// branch delete the caller is about to attempt.
	//
	// A probe that ERRORS is not evidence of success either; report it rather
	// than let the caller drop the record on an answer we never got.
	registered, probeErr := worktreeRegisteredIn(repoRoot, worktreePath)
	if probeErr != nil {
		return removed, fmt.Errorf("%w: could not verify that worktree %s was deregistered: %w",
			ErrWorktreeStillRegistered, worktreePath, probeErr)
	}
	if registered {
		return removed, worktreeStillRegisteredError(repoRoot, worktreePath, nil)
	}
	return removed, nil
}

// classifyRemoveAllFailure reports a failed os.RemoveAll of a worktree directory to
// the caller (the factory reset). When git may still own the path — the worktree is
// registered, or its registration could not be determined — it wraps
// ErrWorktreeStillRegistered so reset RETAINS the session record and a re-run can
// finish the removal, rather than dropping the record and orphaning a git-registered
// worktree and its branch (#2531). A CONFIRMED-deregistered path (registered==false
// with the probe answered) is a plain filesystem orphan with no registration to
// recover, so it stays an ordinary error.
func classifyRemoveAllFailure(worktreePath string, registered bool, probeErr, rmErr error) error {
	if registered || probeErr != nil {
		return fmt.Errorf("%w: worktree %s could not be removed and git may still own it: %w",
			ErrWorktreeStillRegistered, worktreePath, rmErr)
	}
	return fmt.Errorf("remove worktree dir %s: %w", worktreePath, rmErr)
}

// repoRegistersNothing reports whether repoRoot definitively cannot hold a
// worktree registration: the directory is gone, or it is no longer a git repo
// because its .git is gone.
//
// Both are DIRECT filesystem observations, deliberately — not inferences from a
// failed git command. "git errored, so there must be no repo" is the reasoning
// this whole change exists to remove, and it would turn a transient failure
// (permissions, an unmounted parent) into a deletion. An error that is not
// "does not exist" therefore leaves the conservative path below to handle it.
//
// The alternative — letting a de-git'd repo fall through to the probe — reads
// worse than it sounds: the probe fails, the worktree is reported as possibly
// still registered, and reset retains the session record. But no re-run could
// ever clear it, so the user is left with a permanent record and advice to
// unlock a worktree that no longer has a repo to be registered with. That is the
// same unactionable dead end #2110 is about, so this case is settled here.
func repoRegistersNothing(repoRoot string) bool {
	if _, err := os.Stat(repoRoot); os.IsNotExist(err) {
		return true
	}
	// .git is a directory in a main worktree and a file in a linked one; Stat
	// accepts either.
	if _, err := os.Stat(filepath.Join(repoRoot, ".git")); os.IsNotExist(err) {
		return true
	}
	return false
}

// worktreeRegisteredIn reports whether git still lists worktreePath as a linked
// worktree of the repo at repoRoot. The free-function counterpart of
// GitWorktree.isWorktreeRegistered, for callers (the factory reset) that hold
// only two paths; both read the answer through worktreeListed.
//
// A listing miss is NOT a settled "not registered": the comparison resolves the
// record's stored spelling through symlinks at cleanup time while git froze the
// registration spelling at `worktree add` time, and a symlinked-ancestor
// retarget can make the two spellings resolve differently even though the
// worktree is still listed (and flagged prunable). The miss is arbitrated by
// distinguishListingMiss before it is returned: a binding or
// binding-to-this-origin mismatch proves the worktree is still git-owned and
// the miss was a comparison artifact (returned as an error so the caller
// retains the record), while an absent admin leaf or .git pointer with no
// same-basename entry left in the listing proves genuine deregistration
// (#802, returned as (false, nil) so the removal fallback may proceed).
func worktreeRegisteredIn(repoRoot, worktreePath string) (bool, error) {
	// Bounded (#3096), and the SUBTLEST of the three. This is the verification read
	// on the error path, so an unbounded stall here hangs a reset that has already
	// decided something went wrong — and a bound that let a stalled probe answer
	// "not registered" would be worse still, converting a hang into silent data
	// loss: mayDeleteWorktreeDir would then treat git's own worktree as ours to
	// delete. A failed read is not an empty result, so the error is RETURNED and
	// every caller checks it before trusting the boolean.
	out, err := runBoundedWorktreeGit(repoRoot, false, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return false, err
	}
	listed, parseErr := worktreeListed(string(out), worktreePath)
	if parseErr != nil {
		return false, parseErr
	}
	if listed {
		return true, nil
	}
	if missErr := distinguishListingMiss(string(out), worktreePath, repoRoot); missErr != nil {
		return false, missErr
	}
	return false, nil
}

// distinguishListingMiss returns nil when a worktreeListed miss is a GENUINE
// deregistration the removal fallback may act on, or a non-nil error when the
// miss is unprovable and the caller must treat it as unknown. It is the shared
// arbitration behind the kill path's registered() and the factory reset's
// worktreeRegisteredIn — both answer the same "is this worktree registered?"
// question, so both must close the same fabricated negative.
//
// The kill path's probe used to compare git's frozen (canonicalized at
// `worktree add` time) registration spelling against the record's stored
// spelling resolved at cleanup time, and return a miss as a settled (false,
// nil) "not registered". When a symlinked ancestor is re-pointed between add
// and cleanup (an operator re-point of a symlinked mount/home), the two
// spellings resolve differently even though `git worktree list` still lists
// the worktree (now flagged prunable): the miss is a comparison artifact, not
// proven absence, and mayDeleteWorktreeDir read it as permission to os.RemoveAll
// a still-registered worktree — destroying the live checkout and, after the
// follow-up prune + branch -D, the registration and the branch's unique commits.
// The same miss backed the factory reset's RemoveWorktreeDir.
//
// The occupant's linked-worktree backpointer is frozen alongside the
// registration, so it arbitrates the miss the listing cannot:
//   - VerifyRegisteredWorktreeOccupant returns nil when the occupant at the
//     recorded path carries a .git pointer INTO this origin's metadata AND the
//     registration's gitdir backpointer names the occupant back. The worktree IS
//     still registered; the listing miss was a comparison artifact. Unknown.
//   - It returns errWorktreeIdentityMismatch when the occupant is linked but the
//     backpointer names a different path (the retarget case), or when the
//     pointer resolves into a different origin (a foreign repo's worktree parked
//     at the path). Still git-owned; the miss was a comparison artifact. Unknown.
//   - It returns an os.ErrNotExist-class error (pathutil.IsAbsent) when the
//     admin leaf or .git pointer is GONE. This is genuine deregistration ONLY
//     when the listing also carries no same-basename entry: a symlinked-ancestor
//     retarget to a different existing directory leaves the new occupant without
//     a .git pointer while the listing still names the frozen registration at
//     its old spelling, and authorizing removal there would delete the new
//     occupant's unrelated files. A same-basename entry in the listing is
//     evidence the registration survived under a different spelling, so that
//     case is unknown; an IsAbsent occupant with no same-basename entry is the
//     genuine #802 deregistration that authorizes the removal fallback.
//   - Any other error (EACCES, EIO, a deadline) is an unreadable occupant:
//     unknown, never "not ours".
//
// The registered-only sibling (requireRegisteredBranchMatch /
// worktreeListedBranchBounded) already fail-closed on every miss with the
// bounded, error-aware resolver; this brings the kill path and the factory
// reset to the same fail-close for the cases the miss is unprovable, while
// preserving the #802 deregistration path that the registered-only mode never
// needed because a genuine archive is always registered.
func distinguishListingMiss(porcelain, worktreePath, repoPath string) error {
	occupantErr := VerifyRegisteredWorktreeOccupant(worktreePath, repoPath)
	switch {
	case occupantErr == nil:
		return fmt.Errorf(
			"git's worktree listing did not match the recorded spelling for %s, but the occupant still carries this worktree's linkage — "+
				"likely a symlinked-ancestor retarget; cannot determine whether git deregistered it, so the directory, the registration and the record are left in place",
			worktreePath)
	case errors.Is(occupantErr, errWorktreeIdentityMismatch):
		return fmt.Errorf(
			"git's worktree listing did not match the recorded spelling for %s, but the occupant still vouches for this worktree — "+
				"likely a symlinked-ancestor retarget; cannot determine whether git deregistered it, so the directory, the registration and the record are left in place: %w",
			worktreePath, occupantErr)
	case pathutil.IsAbsent(occupantErr):
		// The occupant's pointer is gone, but that alone does not prove the
		// registration is gone: a symlinked-ancestor retarget to a different
		// existing directory leaves the new occupant without a `.git` pointer
		// while `git worktree list` still names the frozen registration at its
		// old (now prunable) spelling. Authorizing os.RemoveAll here would
		// delete the new occupant's unrelated files. A listing that still names
		// a worktree with the same leaf name is evidence the registration
		// survived under a different spelling, so this is unknown, not
		// permission to remove. Only a listing that carries no same-basename
		// entry is a genuine #802 deregistration the removal fallback may act
		// on.
		if listingHasBasename(porcelain, worktreePath) {
			return fmt.Errorf(
				"git's worktree listing did not match the recorded spelling for %s, the occupant carries no .git pointer, but the listing still names a worktree with the same leaf name — "+
					"likely a symlinked-ancestor retarget to an unregistered occupant; cannot determine whether git deregistered this worktree, so the directory, the registration and the record are left in place",
				worktreePath)
		}
		return nil
	default:
		return fmt.Errorf("cannot determine whether git still owns worktree %s after a listing miss: %w", worktreePath, occupantErr)
	}
}

// listingHasBasename reports whether a `git worktree list --porcelain -z`
// listing names any worktree whose leaf basename matches the basename of
// worktreePath. It is the lexical signal distinguishListingMiss uses to refuse
// to treat a missing occupant pointer as deregistration: a frozen registration
// that survived a symlinked-ancestor retarget is still in the listing under a
// different spelling, and its shared leaf name is the available evidence that
// the miss was a comparison artifact rather than proven absence. The comparison
// uses the resolved leaf basename, not the recorded path's lexical leaf, for
// the same reason worktreeListed does: a leaf symlink whose name differs from
// its target must not be filtered out before the frozen registration it still
// lists under the target's basename is counted. A resolution failure (a
// dangling leaf, an unreadable ancestor — #7286/#7295) falls back to the
// recorded lexical leaf, the conservative refuse-leaning direction: a
// same-basename entry under the recorded spelling still counts as evidence
// the registration survived.
func listingHasBasename(porcelain, worktreePath string) bool {
	targetBase := filepath.Base(filepath.Clean(worktreePath))
	if resolved, err := pathutil.ResolveForCompareWith(worktreePath, filepath.EvalSymlinks, os.Lstat); err == nil {
		targetBase = filepath.Base(resolved)
	}
	for _, field := range strings.Split(strings.TrimSuffix(porcelain, "\x00"), "\x00") {
		if !strings.HasPrefix(field, "worktree ") {
			continue
		}
		entry := strings.TrimPrefix(field, "worktree ")
		if filepath.Base(filepath.Clean(entry)) == targetBase {
			return true
		}
	}
	return false
}

// worktreeStillRegisteredError builds the ACTIONABLE failure for a worktree git
// would not let go of. The old message ("re-run `af reset` to finish") was a
// lie in two ways: a re-run repeated the identical failure, and the session
// record had already been deleted so a re-run planned nothing at all. Name the
// command that actually unblocks it, and keep the record so the re-run has
// something to revisit (see commands/reset.go).
//
// AF deliberately does not force past the lock itself (`remove -f -f`): a lock
// is a human saying "in use", and overriding it is the caller's call to make.
func worktreeStillRegisteredError(repoRoot, worktreePath string, cause error) error {
	// The recovery is meant to be PASTED, so quote the paths (#1978): an AF
	// worktree path with a space would otherwise become two arguments.
	msg := fmt.Sprintf("%s is still a registered git worktree, so its branch cannot be deleted"+
		" — a locked worktree is the usual cause (`git worktree prune` refuses to prune one and still exits 0)."+
		" Recover with: git -C %s worktree unlock %s && af reset",
		worktreePath, config.ShellQuotePath(repoRoot), config.ShellQuotePath(worktreePath))
	if cause != nil {
		return fmt.Errorf("%w: %s (git worktree remove: %w)", ErrWorktreeStillRegistered, msg, cause)
	}
	return fmt.Errorf("%w: %s", ErrWorktreeStillRegistered, msg)
}

// mayDeleteWorktreeDir is the #802/#726 ownership rule: after a failed
// `git worktree remove -f`, may we delete the directory ourselves?
//
// It is shared by Cleanup (via shouldRemoveWorktreeDir) and by the factory
// reset (RemoveWorktreeDir), which had no ownership check at all before #2110 —
// it deleted unconditionally, which is how a locked worktree lost its directory
// while keeping the registration that blocks its branch delete.
//
//   - Probe answered "not registered": git has let go of the worktree but the
//     directory survived (#802). Ours to remove.
//   - Probe answered "still registered": git owns the path. Only the
//     conservative #726 corrupted-`.git`-pointer gate may delete — a locked
//     worktree, submodules, or a permissions failure all land here and are
//     surfaced instead of deleted.
//   - Probe ANSWERED WITH AN ERROR (a corrupted repo, not a stall): nothing is
//     unknown, so refusing would report a settled cleanup while leaving the
//     directory on disk and the caller would drop the record and orphan it.
//     Fall back to the same conservative string gate (#719/#726).
//
// A probe that could not be asked at all is the CALLER's to handle: never let
// "could not ask" resolve to "not ours" or to "delete it".
func mayDeleteWorktreeDir(registered, probeAnswered bool, removeErr error) bool {
	if probeAnswered && !registered {
		return true
	}
	return strings.Contains(removeErr.Error(), "validation failed")
}

// worktreeListed reports whether `git worktree list --porcelain -z` output names
// worktreePath. The single scanner behind every registration probe in this
// package — the probes differ only in how they BOUND the git call, never in how
// they read its answer.
//
// It requires -z, and returns an ERROR rather than a bool for anything it could
// not read. Both halves are the #3423 fix, and the second is the larger one.
//
// NUL-delimited, because the newline-delimited format CANNOT REPRESENT THE DATA.
// A newline is legal in a POSIX path and `git worktree list --porcelain` prints
// the path verbatim and unquoted (measured, git 2.43), so one entry arrives as
// two fragments and neither equals the target. -z exists for exactly this; git
// documents it as "makes it possible to parse the output when a worktree path
// contains a newline character". Escaping or sanitising here would be treating
// the symptom — the defect is parsing a format that cannot round-trip the input.
// worktreeListedBranchBounded already made this move for the archive path
// (#3278 review); this is the same fix for the probe every deletion consults.
//
// And a failed parse must not answer "no". This scanner sits under
// mayDeleteWorktreeDir, which reads "not registered" as "git has let go of this
// path, so it is ours to os.RemoveAll". A bool has no way to say "I could not
// read that", so every unreadable listing was silently answering "absent" — the
// #3476/#3479 class, failing OPEN on the guard whose entire job is to protect
// git-owned paths. You cannot prove absence from data you failed to read, so the
// two integrity conditions below are errors, and every caller already has a
// "could not ask" path to route them into.
//
// The same principle now applies to the resolution itself. Both the target and
// each listed entry go through the error-aware ResolveForCompareWith so a
// component the walk can only fall back past — an EIO/ESTALE/EACCES on a mount
// component, or a dangling symlink lstat still sees (#7286/#7295) — surfaces as
// an error rather than a guessed lexical spelling. The guessed spelling used to
// fabricate a settled (false, nil) "not registered" from a comparison that
// never resolved both sides, which authorized os.RemoveAll of a still-registered
// worktree — the same shape as the unreadable-listing class above, one layer
// down. A miss this function returns as (false, nil) is therefore NOT a settled
// negative for the deletion decision trees; the caller must run
// distinguishListingMiss before treating it as permission.
// requireCompleteWorktreeListing reports why a `git worktree list --porcelain -z`
// listing cannot be trusted as a COMPLETE set of records, or nil when it can.
//
// Shared by every parser of that listing, because "I could not read this" has to
// mean the same thing at all of them: each one's caller reads a missing entry as
// an absence — not registered, not held — and an absence is a claim about data
// that was actually read.
func requireCompleteWorktreeListing(porcelain string) error {
	// A successful `worktree list` on a real repo ALWAYS names at least one
	// worktree — a bare repo lists ITSELF (measured) — so there is no legitimate
	// empty answer to distinguish this from.
	if porcelain == "" {
		return errors.New("git listed no worktrees at all, so the listing could not be read")
	}
	// Every listing begins with a `worktree <path>` record; that is the porcelain
	// format's entry anchor. Anything else is not a listing this can read.
	if !strings.HasPrefix(porcelain, "worktree ") {
		return errors.New("git's worktree listing does not begin with a worktree record, " +
			"so it cannot be read as a set of registrations")
	}
	// It must end with the ENTRY terminator, not merely a field terminator (#3523
	// review). Entries are separated by an EMPTY record, so a complete listing
	// ends with two NULs — measured on single, multi, detached, locked, bare and
	// prunable listings, all of which emit it.
	//
	// Requiring only ONE trailing NUL was a real hole: output cut immediately
	// after any complete field ("worktree /other\x00HEAD abc\x00") satisfied it, so
	// a listing missing every entry after that point parsed as "complete", the
	// target was not found, and mayDeleteWorktreeDir read that absence as
	// permission to os.RemoveAll a still-registered worktree — and the branch-holds
	// parser would have reported a held branch as free from the same shape.
	//
	// This also catches a listing that never went through -z at all, which fails
	// CLOSED instead of silently reverting to the newline parse these parsers
	// exist to remove.
	//
	// What it cannot catch, honestly: truncation exactly at an entry boundary is
	// byte-identical to a shorter complete listing. Nothing in the bytes separates
	// them, so that case rests on the git command having exited 0 and been read to
	// EOF — which every caller checks before calling this.
	if !strings.HasSuffix(porcelain, "\x00\x00") {
		return errors.New("git's worktree listing is truncated (it does not end with a " +
			"complete, empty-record-terminated entry), so it cannot be read as a complete set of records")
	}
	return nil
}

func worktreeListed(porcelain, worktreePath string) (bool, error) {
	if err := requireCompleteWorktreeListing(porcelain); err != nil {
		return false, err
	}
	target, err := pathutil.ResolveForCompareWith(worktreePath, filepath.EvalSymlinks, os.Lstat)
	if err != nil {
		// A target-side resolution failure is not automatically unknown. When
		// the recorded worktree path is itself a symlink, `git worktree remove -f`
		// follows it, deletes the checkout and registration, and leaves the link
		// dangling; the post-remove verification would otherwise hit
		// ErrUnresolvedComponent here and report ErrWorktreeStillRegistered on
		// every retry, permanently retaining a record for a worktree that no
		// longer has a registration. When the leaf is the dangling symlink,
		// compare git's frozen listing against the link target's resolved
		// spelling instead: a listing that no longer names it settles as
		// (false, nil), and a listing that still names a surviving (e.g. locked)
		// registration's frozen path settles as (true, nil). An ancestor-side
		// resolution failure (a dangling symlink ABOVE the leaf) is left as an
		// error so the #7286/#7295 unknown is preserved.
		if !pathutil.IsAbsent(err) {
			if listed, ok := listTargetViaDanglingLeaf(porcelain, worktreePath); ok {
				return listed, nil
			}
		}
		return false, fmt.Errorf("cannot normalize worktree path %s: %w", worktreePath, err)
	}
	// The registered entry's leaf name is git's frozen (resolved-at-add-time)
	// spelling, not the recorded path's lexical leaf: a leaf symlink whose name
	// differs from its target would otherwise be filtered out before
	// resolution, so a frozen registration that survived a leaf-symlink
	// retarget — still listed under the target's basename while the recorded
	// symlink now resolves to a differently-named occupant — would be missed
	// and the miss read as genuine deregistration. target is already resolved
	// through the error-aware resolver above, so its basename is the resolved
	// leaf name. The dangling-leaf case never reaches here: it is settled by
	// listTargetViaDanglingLeaf above, which compares against the link target's
	// resolved spelling instead.
	targetBase := filepath.Base(target)
	// TrimSuffix first so the terminator does not yield a trailing empty record;
	// the empty records that remain are the entry separators, skipped below.
	for _, field := range strings.Split(strings.TrimSuffix(porcelain, "\x00"), "\x00") {
		if !strings.HasPrefix(field, "worktree ") {
			continue
		}
		entry := strings.TrimPrefix(field, "worktree ")
		// An entry whose basename differs from the target's cannot denote the
		// target (symlink resolution of ancestors preserves a real directory's
		// leaf name), so skip it WITHOUT resolving. An unrelated registered
		// worktree whose path cannot currently resolve — a locked, prunable
		// entry under a dangling symlink — would otherwise surface its
		// resolution error here before the target is proven absent, and
		// RemoveWorktreeDir would then remove its target and fail the final
		// verification with ErrWorktreeStillRegistered, retaining that session
		// record indefinitely because `git worktree prune` preserves the
		// unrelated locked entry. worktreeListedBranchBounded already filters
		// this way using the basename; resolution failures of a candidate that
		// CAN denote the target remain errors.
		if filepath.Base(filepath.Clean(entry)) != targetBase {
			continue
		}
		resolved, err := pathutil.ResolveForCompareWith(entry, filepath.EvalSymlinks, os.Lstat)
		if err != nil {
			return false, fmt.Errorf("cannot normalize listed worktree path %s: %w", entry, err)
		}
		if resolved == target {
			return true, nil
		}
	}
	return false, nil
}

// listTargetViaDanglingLeaf is worktreeListed's fallback for the case the
// recorded worktree path is itself a dangling symlink — `git worktree remove
// -f` followed it, deleted the checkout and registration, and left the link
// pointing at the gone checkout. The target cannot resolve through
// EvalSymlinks, so compare git's frozen listing against the link target's
// resolved spelling instead. It returns (listed, true) when it could compute a
// comparison key from the link target and scan the listing; (false, false)
// when worktreePath is not a symlink or its link target also cannot be
// resolved cleanly (an ancestor is dangling too), leaving the caller's
// original error in place so the #7286/#7295 unknown for an unresolved
// ancestor is preserved.
func listTargetViaDanglingLeaf(porcelain, worktreePath string) (bool, bool) {
	info, lerr := os.Lstat(worktreePath)
	if lerr != nil || info.Mode()&os.ModeSymlink == 0 {
		return false, false
	}
	linkTarget, rerr := os.Readlink(worktreePath)
	if rerr != nil {
		return false, false
	}
	if !filepath.IsAbs(linkTarget) {
		linkTarget = filepath.Join(filepath.Dir(worktreePath), linkTarget)
	}
	target, terr := pathutil.ResolveForCompareWith(linkTarget, filepath.EvalSymlinks, os.Lstat)
	if terr != nil {
		return false, false
	}
	for _, field := range strings.Split(strings.TrimSuffix(porcelain, "\x00"), "\x00") {
		if !strings.HasPrefix(field, "worktree ") {
			continue
		}
		entry := strings.TrimPrefix(field, "worktree ")
		resolved, eerr := pathutil.ResolveForCompareWith(entry, filepath.EvalSymlinks, os.Lstat)
		if eerr != nil {
			continue
		}
		if resolved == target {
			return true, true
		}
	}
	return false, true
}

// normalizeWorktreePath cleans the path and resolves symlinks so `worktree list`
// output compares equal to a stored path even when one side went through a
// symlinked parent (e.g. /var -> /private/var on macOS). git reports the
// CANONICAL path; AF stores whatever spelling the session was created with, so
// both sides must be canonicalized the same way or the comparison is meaningless.
//
// It resolves through the deepest EXISTING ancestor, which is the difference
// that matters (#2110). The old plain EvalSymlinks gave up on a path whose last
// component had just been deleted — precisely the state every post-removal probe
// runs in — so on a symlinked root neither side got canonicalized and a
// still-registered worktree compared as absent. A probe that could not resolve
// the path answered "not registered" with full confidence, which is the same
// fabricated negative this file's verification exists to prevent, one layer down.
//
// This helper swallows resolution errors (it returns the guessed lexical
// spelling) because its callers only want a stable comparison key, not a
// verdict: the test-suite assertions and the writer-reap root derivation below
// compare two spellings the same way, so an error both sides swallow the same
// way still compares honestly for stable symlinks. The deletion-decision probes
// (worktreeListed above, and through it registered() and worktreeRegisteredIn)
// use the error-aware pathutil.ResolveForCompareWith directly so a component the
// walk can only fall back past — EIO/ESTALE/EACCES, a dangling symlink
// (#7286/#7295) — surfaces as a probe error the caller latches unknown on,
// rather than a guessed spelling that fabricates a settled "not registered"
// and authorizes os.RemoveAll of a still-registered worktree.
func normalizeWorktreePath(p string) string {
	return pathutil.ResolveForCompare(p)
}
