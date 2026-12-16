package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/log"
)

// CleanupState is what Cleanup could ESTABLISH about the worktree it was asked to
// remove, returned SEPARATELY from the error (#1917).
//
// THE ZERO VALUE IS UNKNOWN, deliberately. Every miss in this PR's review history
// was the same shape — a bounded call tripped its deadline and something
// destructive proceeded anyway — because the safe outcome had to be REMEMBERED and
// the destructive one was the default. Inverting that makes forgetting produce the
// safe result: a state nobody set, or a struct field nobody filled, refuses to
// destroy rather than permitting it.
//
// Callers must not construct this themselves; it comes from cleanupRun.state(),
// which reports Settled only if no command in the run tripped its deadline.
type CleanupState int

const (
	// CleanupStateUnknown (the ZERO VALUE): a bounded git command tripped its
	// deadline, so the workspace may be partially removed and still registered —
	// or nobody established the outcome at all. Callers MUST keep the session
	// record so the cleanup can be retried.
	CleanupStateUnknown CleanupState = iota
	// CleanupSettled: every git command in the run ANSWERED. The worktree is gone,
	// or Cleanup's #802/#726 decision tree deliberately left it and said why —
	// either way the outcome is established and the caller's best-effort contract
	// governs.
	CleanupSettled
)

// cleanupRun executes ONE Cleanup and OWNS its state.
//
// This is the structural half of the #1917 hardening. Cleanup runs five bounded git
// commands; the state used to be asserted once (`state := CleanupSettled`) and
// downgraded by hand at ONE of them, so `branch -D`, both `prune`s and the
// `worktree list` probe could all trip their deadlines and still report Settled —
// and a timed-out probe could even open the door to an UNBOUNDED os.RemoveAll,
// reintroducing the very wedge this work removes.
//
// The author no longer writes the state at all. Every command goes through run.git,
// which records a tripped deadline; every destructive act goes through a method that
// refuses while the run is unknown; state() derives the answer. A command added to
// Cleanup participates automatically, because using the run is the only way to reach
// git from here — there is no marking left to forget.
type cleanupRun struct {
	g       *GitWorktree
	errs    []error
	unknown bool
	// probeErr records the registration probe's failure — the command's own
	// error or the verdict it could not settle — so a refusal names what
	// actually failed: the command and the path left in place, not a bare
	// "signal: killed" (#8183 S9). probeUnanswered arms when a remove whose
	// error carried the "validation failed" string got no verdict back: the
	// gate withholds os.RemoveAll on the unanswered question, and every
	// later destructive act — prune, branch -D — is withheld on it too, so
	// the run cannot keep the directory while destroying the registration
	// and ref that point at it (#8183 S7). Arming alone does not latch the
	// run: which outcomes mark it unknown stays master's set (verdict
	// errors and the run.git deadline), plus the registered-only call site,
	// which master's string-authorized refusal already latched.
	probeErr        error
	probeUnanswered bool
}

// git runs one bounded local git command and RECORDS a tripped deadline. This is
// the only place in the cleanup path that decides what a deadline means.
func (r *cleanupRun) git(args ...string) (string, error) {
	out, err := r.g.runGitLocalCommand(r.g.repoPath, args...)
	if errors.Is(err, context.DeadlineExceeded) {
		r.unknown = true
		// Latch it on the WORKSPACE too: a retry gets a fresh run, and without this
		// the knowledge that this filesystem stalls would die with the attempt
		// (#1917 round 6).
		r.g.markCleanupStalled()
	}
	return out, err
}

// destructive runs a git command that DESTROYS something, and refuses once the run
// is unknown (#1917 round 8).
//
// Every destructive act in the run must be gated, not just the file deletion. When
// `git worktree remove -f` times out AFTER deregistering the checkout but BEFORE
// deleting its files, removeDir correctly preserved the directory — and cleanup
// then went on to `git branch -D`, which SUCCEEDED precisely because the checkout
// was now unregistered, deleting the retained workspace's only ref and making its
// unique commits unreachable. Saving the files and destroying the only pointer to
// them is worse than either alone: the workspace survives and nothing can find it.
//
// So the rule is the run's, not each step's: once anything here is unknown, nothing
// else may destroy.
func (r *cleanupRun) destructive(what string, args ...string) (string, error) {
	// A gate withheld on an unanswered probe withholds EVERY destructive act,
	// not just the os.RemoveAll it gated: pruning the leaf or deleting the
	// branch of a directory this run keeps orphans its files and unique
	// commits — the same failure the deadline arm below describes (#8183 S7).
	// The withhold only ADDS refusals; it never suppresses a latch master's
	// run would set — a workspace stall marked mid-run, or a deadline this
	// run already recorded, still marks the outcome unknown (#8183 S10).
	// Without that mark a default-mode run reports master's Settled state:
	// the record drops per the #478 best-effort kill contract while the
	// directory, registration and branch all stay.
	if r.probeUnanswered {
		if r.unknown || r.g.cleanupHasStalled() {
			r.unknown = true
		}
		err := fmt.Errorf("%w: refusing to %s — %w; the directory, the registration and the branch are left in place",
			errRefusedUnansweredProbe, what, r.probeErr)
		r.errs = append(r.errs, err)
		return "", err
	}
	if r.unknown || r.g.cleanupHasStalled() {
		err := fmt.Errorf("%w: refusing to %s: a cleanup command timed out against this workspace, so it is being retained — destroying its metadata would leave the files with nothing pointing at them", errRefusedDestructive, what)
		r.errs = append(r.errs, err)
		r.unknown = true
		return "", err
	}
	return r.git(args...)
}

// errRefusedDestructive marks an act this run DECLINED because the
// workspace's state is unknown — as opposed to one that RAN and failed.
//
// Callers must tell them apart. destructive() has already recorded a refusal, so
// re-reporting it duplicates; but a command that ran and TIMED OUT sets r.unknown
// itself, and suppressing that on an "is the run unknown?" test would swallow the
// very deadline the caller needs to see. That mistake is easy and was made here.
var errRefusedDestructive = errors.New("refused: the workspace's state is unknown")

// errRefusedUnansweredProbe marks an act this run DECLINED because the
// "validation failed" gate was withheld on a registration probe that produced
// no verdict (#8183 S7). It is deliberately NOT errRefusedDestructive: a
// default-mode run still reports master's Settled state, so its refusal must
// not claim "the workspace's state is unknown" (#8183 S12).
var errRefusedUnansweredProbe = errors.New("withheld: the registration probe produced no verdict")

// refusedByRun reports whether err is a refusal this run already recorded —
// the stall refusal or the withheld-gate refusal — so the caller must not
// re-report it. The rule is the same for both sentinels: a command that RAN
// and failed (or timed out, marking the run itself) is the caller's to see.
func refusedByRun(err error) bool {
	return errors.Is(err, errRefusedDestructive) || errors.Is(err, errRefusedUnansweredProbe)
}

// removeDir is the choke point for the one destructive act Cleanup performs
// directly. It REFUSES while the run is unknown: whatever stalled git (a hung
// mount, a D-state process holding the tree) stalls os.RemoveAll on the very same
// paths, and os.RemoveAll takes no context — so it would hang forever and defeat
// the bound. Refusing leaves the directory for a later retry, which is recoverable.
func (r *cleanupRun) removeDir(path string) {
	// Consult the WORKSPACE's latch, not just this run's flag. A retry after a
	// timeout arrives with a clean run, and the git probes it makes can now answer
	// "not registered" — because the timed-out remove had already deregistered the
	// checkout before it stalled. Trusting only r.unknown therefore walks straight
	// back into the unbounded delete on the second attempt (#1917 round 6).
	// Unreachable through shouldRemoveWorktreeDir — it is the arm that
	// withholds this delete — but a future call must not slip the unbounded
	// RemoveAll past the same unanswered question (#8183 S7).
	if r.probeUnanswered {
		// The withhold only adds refusals; it never suppresses a latch
		// master's run would set (#8183 S10).
		if r.unknown || r.g.cleanupHasStalled() {
			r.unknown = true
		}
		r.errs = append(r.errs, fmt.Errorf(
			"%w: refusing to delete worktree directory %s — %w; the directory, the registration and the branch are left in place",
			errRefusedUnansweredProbe, path, r.probeErr))
		return
	}
	if r.unknown || r.g.cleanupHasStalled() {
		// Refusing IS an unknown outcome: the directory is still there, so the run
		// must report it and the caller must keep the record. Marking the run here
		// rather than relying on the caller keeps that from being a fourth thing
		// someone has to remember.
		r.unknown = true
		r.errs = append(r.errs, fmt.Errorf("refusing to delete worktree directory %s: a cleanup command has timed out against this workspace, so an unbounded delete could hang the daemon; leaving it in place — a daemon restart re-probes it", path))
		return
	}
	if err := os.RemoveAll(path); err != nil {
		r.errs = append(r.errs, fmt.Errorf("failed to remove worktree directory %s: %w", path, err))
	}
}

// prune runs `git worktree prune` through the run, so its deadline counts.
func (r *cleanupRun) prune() {
	// Destructive metadata: prune drops git's record of worktrees it believes are
	// gone. Gated like every other destructive step.
	if _, err := r.destructive("prune worktree metadata", "worktree", "prune"); err != nil {
		// Same rule as branch -D: a refusal recorded itself, a real failure is the
		// caller's to see.
		if !refusedByRun(err) {
			r.errs = append(r.errs, fmt.Errorf("failed to prune worktrees: %w", err))
		}
	}
}

// state derives the run's outcome. Settled ONLY if nothing tripped a deadline.
func (r *cleanupRun) state() CleanupState {
	if r.unknown {
		return CleanupStateUnknown
	}
	return CleanupSettled
}

// cleanup removes the worktree and associated branch. It reports whether it
// ESTABLISHED the outcome (see CleanupState) alongside any error: callers that go
// on to delete the session's record MUST gate on the state, not on the error.
// If the worktree was not created by agent-factory (externalWorktree), only prune
// is done. The exported entry points live in worktree_cleanup_modes.go.
func (g *GitWorktree) cleanup(allowUnregisteredRemoval bool) (state CleanupState, err error) {
	// Record the run's verdict no matter which return wins it (#7969): the
	// kill boundary flattens a settled-with-error cleanup into a log line, so
	// this is the only place the "every step answered and nothing reported a
	// failure or a deliberate leave" answer survives for the create path that
	// must prove a failed attempt left no worktree, registration or branch.
	defer func() { g.noteCleanupOutcome(state, err) }()
	// The run owns the state from the first line, so even the early returns below
	// derive it instead of asserting one (#1917). Nothing in this function names a
	// CleanupState constant: that is the rule that makes the next command added here
	// safe by default. These early paths run no git at all, so the run is trivially
	// settled — but that is r.state()'s answer to give, not this function's.
	r := &cleanupRun{g: g}
	// A cancellation signal is not process-exit proof. Join the hook runner before
	// even inspecting the checkout, so neither git removal nor TempDir teardown can
	// race a hook that is still creating files under it (#3173).
	if err := g.cancelAndWaitHooks(); err != nil {
		r.unknown = true
		r.errs = append(r.errs, err)
		return r.state(), errors.Join(r.errs...)
	}

	// For external worktrees, don't remove the worktree or delete the branch.
	// A seeded workspace (#5571 W11) gets the same leave: its checkout and
	// branch belong to the provisioner's snapshot, not to af — `git worktree
	// remove` on the repo's own main checkout would fail anyway, and force-
	// deleting the tree is exactly what the snapshot's owner does not want.
	// The hook join above still ran, so a returning cleanup has no hook work
	// left in flight. The seeded leave DOES release the adoption lease the
	// provision claimed, so the snapshot is free for a later session.
	if g.externalWorktree || g.seededWorkspace {
		if g.seededWorkspace {
			g.releaseSeedLease()
		}
		return r.state(), nil
	}
	// Retained archive trees are owned only by archive_report. Consume them before
	// the ordinary worktree and branch; on any refusal or failure, keep the session
	// record so a retry still has the exact path + identity rather than orphaning a
	// full duplicate after an explicit kill.
	//
	// The consumption performs raw, unbounded filesystem syscalls
	// (open/statx/fstatat/unlinkat) against the retained tree's parent, which a
	// cross-device archive can leave on a different, stallable filesystem than the
	// agent-factory home (#3171). On a stalled mount this call used to block
	// forever while the kill held killsInFlight and the per-session op lock —
	// wedging the session permanently undeletable (#7928). Bound it the way the
	// repo-gone twin of the same call already is
	// (worktree_repo_gone_cleanup.go): a worker goroutine waited on under the
	// shared cleanup deadline. A stall returns unknown + DeadlineExceeded, keeps
	// the record as the retry handle, and releases the kill's guards; the
	// abandoned worker may finish in the background, the same reasoning already
	// written down for the repo-gone deadline arm.
	//
	// Decide BEFORE spawning that no abandoned worker is outstanding for a tree
	// this run would touch (review R2): the fence is keyed on the durable
	// retained-tree path, so a GitWorktree rebuilt from storage — the ghost
	// path or a restored session — sees it too. Without it each paced retry or
	// manual re-kill launches another worker that parks an OS thread in the
	// same uninterruptible syscall.
	if outstanding := retainedCleanupOutstanding(g.GetArchiveReport()); outstanding != "" {
		r.unknown = true
		r.errs = append(r.errs, retainedCleanupOutstandingError(outstanding))
		return r.state(), errors.Join(r.errs...)
	}
	// The worker runs unconditionally, as the unbound synchronous call did —
	// an empty report is a no-op inside it, and the seam contract is that the
	// retained-tree call happens. runRetainedCleanupClaimed is the atomic half
	// of the fence: it claims the report's trees inside the worker's own run
	// and releases them only when the worker returns.
	cleanupRetained := repoGoneCleanupRetainedTrees // read at spawn: the deadline may abandon this worker
	deleteDone := make(chan error, 1)
	go func() { deleteDone <- runRetainedCleanupClaimed(g, cleanupRetained) }()
	deadline, stopDeadline := repoGoneCleanupDeadline()
	defer stopDeadline()
	select {
	case err := <-deleteDone:
		if err != nil {
			r.unknown = true
			r.errs = append(r.errs, err)
			return r.state(), errors.Join(r.errs...)
		}
	case <-deadline:
		// Do NOT write a durable cleanup_stalled here. The fence the worker
		// still holds IS the latch, and it belongs to that worker alone
		// (review R1): it releases on the worker's own return — success lets
		// the next retry settle, failure lets it start fresh — and a permanent
		// stall holds it only until a restart. A durable latch would refuse
		// every retry even after the worker deleted the tree, which is exactly
		// what #7937 was closed for.
		r.unknown = true
		// This message too states only what the layer knows; whether the kill is
		// retried is the caller's policy to state — a ghost kill never is.
		r.errs = append(r.errs, fmt.Errorf(
			"retained archive tree cleanup did not finish within %s; its worker keeps running on a stalled or slow filesystem: %w",
			repoGoneCleanupTimeout, context.DeadlineExceeded))
		return r.state(), errors.Join(r.errs...)
	}

	// Guard against empty paths that would cause git commands to fail or
	// operate on unintended directories.
	if g.repoPath == "" {
		return r.state(), fmt.Errorf("cannot clean up worktree: repo path is empty")
	}
	// Same discharge the relocation claim performs: an identity-unknown stall
	// whose path is conclusively gone fences nothing, and refusing on it below
	// would make a live row unkillable for good (#5102).
	g.SettleAbsentIdentityUnknownStall()
	worktreePath, recovery, hasRecovery := g.RelocationSnapshot()
	if worktreePath == "" {
		return r.state(), fmt.Errorf("cannot clean up worktree: worktree path is empty")
	}
	if hasRecovery {
		r.unknown = true
		r.errs = append(r.errs, fmt.Errorf(
			"refusing to inspect or clean up worktree recovery state %s at %s (alternate %s): resolve relocation through archive/restore, or restart the daemon to retry a cleanup stall",
			recovery.State, worktreePath, recovery.AlternatePath,
		))
		return r.state(), errors.Join(r.errs...)
	}

	worktreeExists, probeErr := r.probeCleanupWorktreePath()
	if probeErr != nil {
		return r.state(), probeErr
	}
	if worktreeExists {
		// The registered-only mode proves ownership at BOTH ends of the reap
		// (#3278 review). Before it: the writer reap terminates every process
		// under the path, which is itself destructive against a replacement
		// directory whose only possible end state here is retention — refuse
		// unlisted or mismatched occupants before touching their processes.
		if !allowUnregisteredRemoval {
			if err := r.requireRegisteredBranchMatch(); err != nil {
				return r.state(), errors.Join(r.errs...)
			}
		}
		// Reap any process still writing inside the tree BEFORE removing it
		// (#2025). Both the git remove below and the os.RemoveAll fallback delete
		// recursively and fail "directory not empty" only when a live writer keeps
		// re-creating files under the path faster than they can be unlinked; a
		// session whose agent backgrounded a survivor (installer, dev server) leaks
		// the worktree otherwise. Best-effort and bounded — see reapWorktreeWriters.
		//
		// An UNRESOLVED reap root is unknown, not "no writers": the lexical
		// fallback spelling matches no process's kernel cwd on a
		// symlinked-ancestor path, so the reap's report is the same verdict a
		// deadline on the path produces — latch the run unknown and refuse,
		// rather than let the remove race a live writer (#8126).
		if err := reapWorktreeWriters(g.worktreePath); err != nil {
			r.unknown = true
			r.errs = append(r.errs, fmt.Errorf(
				"refusing to remove worktree %s: %w", g.worktreePath, err))
			return r.state(), errors.Join(r.errs...)
		}

		// ...and again after it, immediately before the destructive remove:
		// the reap can take seconds, and the verification belongs as close to
		// the removal as git allows. git offers no compare-and-swap between a
		// listing and a remove, so the probe-to-remove interval is the
		// irreducible check-then-act residue; a same-UID actor re-plumbing
		// registrations inside af's private namespace within it is the
		// deliberate-reconstruction class the review already accepted.
		if !allowUnregisteredRemoval {
			if err := r.requireRegisteredBranchMatch(); err != nil {
				return r.state(), errors.Join(r.errs...)
			}
		}

		// Remove the worktree using git command. Bounded by localGitTimeout
		// (#1917): this recursive delete is the one local git command that
		// genuinely stalls forever (hung mount, D-state process in the tree), and
		// Cleanup runs inside the daemon's kills-in-flight guard.
		if _, err := r.destructive(
			"remove worktree directory "+g.worktreePath,
			"worktree", "remove", "-f", g.worktreePath,
		); err != nil && !refusedByRun(err) {
			log.ErrorLog.Printf("failed to remove worktree %s: %v", g.worktreePath, err)
			// A failed `git worktree remove -f` may still have released the
			// registration. Decide whether the directory is ours to delete
			// by asking git, not by matching error strings (#802):
			//
			//   - Path no longer in `git worktree list`: git has let go of
			//     the worktree but the directory survived. Observed when the
			//     recursive delete aborts partway ("failed to delete ...:
			//     Directory not empty") because the dying agent process wrote
			//     into the tree mid-removal — git deregisters first, then
			//     fails to finish deleting (#802). RemoveAll the leftovers;
			//     the prune below reconciles any remaining metadata.
			//   - Still registered + "validation failed": the worktree's
			//     `.git` pointer is corrupted (#719/#726). git refuses to
			//     remove it, but it is unambiguously one of our registered
			//     worktrees, so deleting the directory is safe.
			//   - Still registered + any other error (locked worktree,
			//     submodules, permissions): git owns the path and we don't
			//     know why removal failed — surface the error instead of
			//     deleting data (preserves the best-effort Kill behavior of
			//     #478).
			//
			// Every branch here is git ANSWERING. A deadline anywhere in the run —
			// the remove itself, OR the registration probe below — leaves the state
			// unknown, and r.removeDir refuses on that, so no timeout can reach the
			// unbounded os.RemoveAll.
			if r.shouldRemoveWorktreeDir(err) {
				if allowUnregisteredRemoval {
					r.removeDir(g.worktreePath)
				} else {
					// The caller forbade the unregistered fallback: nothing can
					// vouch that this directory is the one the record describes,
					// so refusing IS an unknown outcome — the directory stays
					// and the record must too.
					r.unknown = true
					r.errs = append(r.errs, fmt.Errorf(
						"refusing to delete %s: git no longer vouches for it and this cleanup may not delete an unregistered directory; leaving it and the record in place",
						g.worktreePath,
					))
				}
			} else {
				r.errs = append(r.errs, err)
				// Registered-only mode keeps master's outcome for the gate
				// withheld on an unanswered probe: on master the string gate
				// authorized and the registered-only refusal above latched
				// unknown, so the same run must report Unknown here too —
				// state parity with master for the same probe (#8183 S7).
				// The probe arm in destructive() has already withheld prune
				// and branch -D.
				if r.probeUnanswered && !allowUnregisteredRemoval {
					r.unknown = true
					r.errs = append(r.errs, fmt.Errorf(
						"refusing to delete %s — %w; leaving the directory, its registration and the record in place",
						g.worktreePath, r.probeErr,
					))
				}
			}
		}
	}

	// Prune stale worktree metadata BEFORE deleting the branch. When the
	// `git worktree remove -f` above fails (e.g. the worktree's `.git`
	// pointer file was removed externally), git still tracks the worktree
	// internally and `git branch -D` will fail with "branch is checked
	// out", leaving an orphaned branch behind. Best-effort: a prune failure
	// here should not block the branch-delete attempt.
	r.prune()

	// Only delete the branch if this session actually created it. When we
	// reused a pre-existing branch via setupFromExistingBranch(), the branch
	// may contain unrelated user work and must be preserved.
	if g.branchCreatedByUs {
		// THE branch delete. Gated (#1917 round 8): a timed-out `worktree remove`
		// deregisters before it stalls, which is exactly what makes this succeed —
		// so an ungated branch -D destroys the ref of the workspace the same run just
		// decided to keep, and its unique commits become unreachable.
		if _, err := r.destructive("delete branch "+g.branchName, "branch", "-D", g.branchName); err != nil {
			// A REFUSAL already recorded itself. Anything else RAN — including a
			// deadline, which the caller must still see — and "branch not found" is
			// success (#478). Testing r.unknown here instead would swallow the branch
			// delete's own timeout, since that timeout is what set it.
			if !refusedByRun(err) && !strings.Contains(err.Error(), "not found") {
				r.errs = append(r.errs, fmt.Errorf("failed to remove branch %s: %w", g.branchName, err))
			}
		}
	}

	// Final prune to clean up any remaining references. Usually a no-op
	// after the prune above.
	r.prune()

	if len(r.errs) > 0 {
		return r.state(), errors.Join(r.errs...)
	}
	return r.state(), nil
}

// Test seams for the repo-gone cleanup's final destructive boundary. The first
// two are shared with the plain kill's retained-tree cleanup (#7928): both
// paths bound the same unbounded filesystem work under the same deadline.
var (
	repoGoneCleanupTimeout = localGitTimeout
	// repoGoneCleanupDeadline starts the cleanup's deadline clock: the channel
	// fires when it expires, and stop releases it. A test substitutes a channel it
	// fires itself, so a deadline can be placed after a given worker phase instead
	// of racing the scheduler for it.
	repoGoneCleanupDeadline = func() (<-chan time.Time, func()) {
		t := time.NewTimer(repoGoneCleanupTimeout)
		return t.C, func() { t.Stop() }
	}
	repoGoneBeforeWriterReap      = func(string) {}
	repoGoneBeforeRecursiveDelete = func(string) {}
	removeTreeAfterEntryClaim     = func(*os.File, string, string, string) error { return nil }
	repoGoneRemoveDirectory       = removeClaimedRepoGoneDirectory
	repoGoneReapMatching          = reapWorktreeWritersMatching
	repoGoneOpenWorkingDir        = proctree.OpenWorkingDir
)

// isWorktreeRegistered reports whether git still lists g.worktreePath as a
// registered worktree of the repo. Used after a failed `git worktree remove`
// to distinguish "git released the worktree but the directory survived"
// (safe to delete manually, #802) from "git still owns the path" (not ours
// to second-guess).
func (g *GitWorktree) isWorktreeRegistered() (bool, error) {
	// Bounded (#1917): this is Cleanup's error-path probe, so it must not be the
	// step that hangs the kill the bounded `worktree remove` above just rescued.
	output, err := g.runGitLocalCommand(g.repoPath, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return false, err
	}
	return worktreeListed(output, g.worktreePath)
}
