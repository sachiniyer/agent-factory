package git

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// This file holds the NON-DESTRUCTIVE verdict twins of the worktree-identity
// refusals a kill can hit (#8265): `af sessions kill --forget-record` must know
// whether a row's kill refuses on identity before it may drop the record, and
// the answer has to come from the SAME probes the cleanup itself runs — never
// a second, driftable copy of the ownership rules. Each helper runs only the
// bounded reads (BoundedLstat, the pointer-check flights, the bounded git
// runner); nothing here writes, moves, removes or mutates.
//
// Return contract, shared by both verdicts:
//
//   - nil: the cleanup proceeds — the kill settles the row, so the row is
//     killable and --forget-record must refuse it.
//   - an error carrying IsWorktreeIdentityMismatch: the cleanup refuses on
//     identity — the occupant at the recorded path is not provably this
//     session's — which is the needs-operator class --forget-record serves.
//   - any other error: a probe could not answer. The kill keeps the row and
//     retries; af cannot prove either verdict, so --forget-record refuses.

// TombstonedCleanupRefusal asks the question a tombstoned row's ordinary
// cleanup asks at its deletion boundary: the bounded `git worktree list`
// registration probe plus distinguishListingMiss's arbitration of a miss.
// missAuthorizesDelete is true — the mirror of Cleanup()'s own mode — so the
// same-basename disqualification applies exactly as it does to the kill.
func TombstonedCleanupRefusal(repoPath, worktreePath string) error {
	_, err := worktreeRegisteredIn(repoPath, worktreePath, true)
	return err
}

// ArchivedCleanupRefusal asks the question an archived record-free kill asks —
// the recheckOrigin/ghost pre-checks (bounded lstat, the symlink refusal, the
// origin-presence check) followed by requireRegisteredBranchMatch's verdict —
// against the given recorded identity (branch name and archive nonce, as the
// record carries them). It deletes nothing.
func ArchivedCleanupRefusal(repoPath, worktreePath, branchName, archiveNonce string) error {
	// Twin of the deletion-boundary pre-checks (teardown_modes.go's
	// recheckOrigin and manager_persist_ghost.go's archivedRecordFree arm):
	// only a conclusive ENOENT admits the path as already dealt with; a
	// symlink occupant is the identity class (no retry turns a planted link
	// into the archive); a stat or origin answer that cannot be produced is
	// not provable either way.
	info, statErr := BoundedLstat(worktreePath)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf(
			"the archived worktree's state at %s could not be established: %w",
			worktreePath, statErr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return worktreeIdentityMismatchOccupantf("a symlink",
			"the occupant at %s is a symlink, not the archived directory",
			worktreePath)
	}
	if err := CheckRepoPresentForRelocation(repoPath); err != nil {
		return fmt.Errorf(
			"origin repo state for this archived worktree could not be proven present: %w",
			err)
	}
	return archivedRegistrationRefusal(repoPath, worktreePath, branchName, archiveNonce)
}

// archivedRegistrationRefusal is the verdict twin of
// cleanupRun.requireRegisteredBranchMatch (worktree_cleanup_modes.go): the
// same gates in the same order — a complete registration listing, the
// occupant binding, the archive-nonce/branch identity proofs, and the
// unreachable-detached-HEAD rescue check. The refusal texts match so the
// verdict and the kill say the same thing.
func archivedRegistrationRefusal(repoPath, worktreePath, branchName, archiveNonce string) error {
	output, err := runBoundedWorktreeGit(repoPath, false, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return fmt.Errorf(
			"cannot verify that the registered worktree at %s belongs to this session: %v",
			worktreePath, err)
	}
	if err := requireCompleteWorktreeListing(string(output)); err != nil {
		return fmt.Errorf(
			"cannot verify the complete worktree listing for %s: %v", worktreePath, err)
	}
	branch, listed, parseErr := worktreeListedBranchBounded(string(output), worktreePath)
	if parseErr != nil {
		return fmt.Errorf(
			"cannot verify the worktree listing for %s: %v", worktreePath, parseErr)
	}
	if !listed {
		return worktreeIdentityMismatchOccupantf("unregistered directory",
			"refusing to act on %s: git does not register it as a worktree, so it is not provably this session's archive; leaving it and the record in place",
			worktreePath)
	}
	if err := VerifyRegisteredWorktreeOccupant(worktreePath, repoPath); err != nil {
		if errors.Is(err, errWorktreeIdentityMismatch) {
			return worktreeIdentityMismatchOccupantf(branch,
				"refusing to act on %s: its occupant does not carry this worktree's linkage (%v) — the registration is stale evidence about a replaced directory; leaving it and the record in place",
				worktreePath, err)
		}
		return fmt.Errorf(
			"refusing to act on %s: its occupant does not carry this worktree's linkage (%w) — the registration is stale evidence about a replaced directory; leaving it and the record in place",
			worktreePath, err)
	}
	var nonceIdentityErr error
	nonceAdmitted := false
	if archiveNonce != "" {
		switch err := VerifyArchiveOccupant(worktreePath, archiveNonce, time.Time{}); {
		case err == nil:
			// The nonce is the stronger proof — admit regardless of the
			// registration's branch spelling. The detached-HEAD rescue guard
			// runs after every admission path below, mirroring the kill.
			nonceAdmitted = true
		case errors.Is(err, errWorktreeIdentityMismatch):
			nonceIdentityErr = err
		default:
			return fmt.Errorf(
				"cannot verify the archived worktree at %s: %w; leaving it and the record in place",
				worktreePath, err)
		}
	}
	if !nonceAdmitted {
		if branchName != "" {
			expected := "refs/heads/" + branchName
			if branch != expected {
				return worktreeIdentityMismatchOccupantf(branch,
					"refusing to remove %s: git registers it with branch %q, not this session's %q — it is not provably this session's worktree; leaving it and the record in place",
					worktreePath, branch, expected)
			}
		}
		if nonceIdentityErr != nil {
			return worktreeIdentityMismatchOccupantf(branch,
				"refusing to remove %s: %v; leaving it and the record in place",
				worktreePath, nonceIdentityErr)
		}
	}
	// The detached-HEAD rescue guard runs for every admitted occupant, mirroring
	// the kill's hoisted guard: a detached HEAD at a commit no ref contains
	// survives only in the registration leaf's reflog, which the removal
	// destroys. The branch-admitted case is a no-op in practice (a detached
	// worktree reports no `branch` line so the branch comparison refuses before
	// reaching here), but the legacy branchless case — admitted on the occupant
	// binding alone — has no ref proving its commits reachable.
	return unreachableDetachedHeadRefusal(repoPath, worktreePath)
}

// unreachableDetachedHeadRefusal is the verdict twin of
// cleanupRun.refuseUnreachableDetachedHead (worktree_cleanup_modes.go): a
// detached HEAD at a commit no ref contains survives only in the registration
// leaf's reflog, which the removal destroys — so the cleanup refuses as
// needs-operator and names the sha. Runs for every admitted occupant, mirroring
// the kill's hoisted guard: the branch-admitted case is a no-op in practice
// (a detached worktree reports no `branch` line so the branch comparison
// refuses before reaching here), but the legacy branchless case — admitted on
// the occupant binding alone — has no ref proving its commits reachable.
func unreachableDetachedHeadRefusal(repoPath, worktreePath string) error {
	headRef, err := runBoundedWorktreeGit(repoPath, false, "-C", worktreePath, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return fmt.Errorf(
			"cannot establish whether the archived worktree at %s is detached at an unrecoverable commit: %w; leaving it and the record in place",
			worktreePath, err)
	}
	if strings.TrimSpace(string(headRef)) != "HEAD" {
		return nil // attached — its commits are reachable through the ref
	}
	sha, err := runBoundedWorktreeGit(repoPath, false, "-C", worktreePath, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf(
			"cannot establish the detached commit of the archived worktree at %s: %w; leaving it and the record in place",
			worktreePath, err)
	}
	commit := strings.TrimSpace(string(sha))
	containing, err := runBoundedWorktreeGit(repoPath, false, "for-each-ref", "--contains", commit)
	if err != nil {
		return fmt.Errorf(
			"cannot establish whether the detached commit %s of the archived worktree at %s is reachable: %w; leaving it and the record in place",
			commit, worktreePath, err)
	}
	if strings.TrimSpace(string(containing)) != "" {
		return nil
	}
	return worktreeIdentityMismatchOccupantf(commit,
		"refusing to remove %s: its HEAD is detached at %s, which no ref contains — the commit survives only in this worktree's registration metadata and the removal would destroy the only path to it; rescue it (git branch or tag it at that commit), then kill again; leaving it and the record in place",
		worktreePath, commit)
}

// OccupantBranchAt reports the branch the occupant at worktreePath checks
// out, when the path answers as a worktree with an attached HEAD — the
// descriptive "who is here" for --forget-record's output. (false, "") covers
// every other answer: no directory, not a worktree, a detached HEAD, or a
// probe that could not run — none of which names a branch. The worktree is
// the probe's anchor: the origin repo is exactly what may already be gone.
func OccupantBranchAt(worktreePath string) (string, bool) {
	if worktreePath == "" {
		return "", false
	}
	out, err := runBoundedWorktreeGit(worktreePath, false, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", false
	}
	branch := strings.TrimSpace(string(out))
	if branch == "" || branch == "HEAD" {
		return "", false
	}
	return branch, true
}
