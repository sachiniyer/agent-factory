package git

import (
	"context"
	"errors"
	"fmt"

	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
)

// Bounding the SETUP path's speculative worktree cleanup (#3424).
//
// THE ASYMMETRY WAS THE BUG. Teardown has run `git worktree remove -f` and
// `git worktree prune` under localGitTimeout since #1917, for a reason that
// document states plainly: that remove recursively unlinks a whole checkout and
// blocks indefinitely on a hung network mount or a D-state process holding a
// file in the tree. Session CREATION ran the identical commands through the
// unbounded runGitCommand — so the repo's own hardening proved the stall is
// real while the create path stayed exposed to it. A user creating a session
// over a stale worktree on a dead mount got a spinner with no deadline, no
// cancellation and no recovery short of killing the daemon; WaitForReady does
// not help, because its clock only starts once LaunchPreparedCreate returns and
// the stall is inside it.
//
// BOUNDING ALONE WOULD NOT HAVE FIXED IT. Every one of these calls discarded its
// error on purpose — a `worktree remove` against a path with no worktree fails,
// and that is the common case (#802 audit). Keeping the discard after adding the
// bound would have moved the hang exactly one line down, into the `worktree add`
// that follows: `add` is deliberately unbounded (it runs the repo's
// post-checkout hooks, i.e. user code with no defensible upper bound), and it
// would have stalled on the very same paths that just stalled the remove. So a
// tripped deadline has to ABORT setup, while every other error keeps its
// historical discard.
//
// Aborting is also what makes the failure clean. Setup stops before `worktree
// add`, so it registers no worktree and creates no branch, and the error
// propagates out of Setup exactly as a failed `worktree add` already does —
// session/backend_local.go's launch turns it into its ordinary create failure,
// whose teardown runs the bounded Cleanup and reports ErrWorkspaceLeftBehind if
// the same stall keeps that cleanup's outcome unknown. So this introduces no new
// outcome shape; it routes a hang into the contract the create path already has.
// What the KILLED command itself finished stays unknown, and the message says so
// rather than guessing — see setupCleanupGit.
//
// A LIMIT WORTH NAMING, inherited from runGitLocalCommand and unchanged here:
// the deadline works by SIGKILLing git's process group, so it only rescues
// stalls where git is actually killable. A process wedged in an uninterruptible
// (D-state) syscall against a dead mount takes SIGKILL as pending and never
// exits, and cmd.Wait blocks in waitpid before it ever consults the deadline —
// see the supervised-wait note in worktree_remove_bounded.go (#3096). Teardown
// has that same residue; this change deliberately matches teardown rather than
// inventing a third exec discipline for the create path.

// ErrWorktreeSetupStalled marks a setup-path worktree cleanup that made no
// progress before its deadline. The sentinel exists so callers can tell a
// workspace whose state af could not establish apart from git ANSWERING "there
// is nothing here to remove" — the latter is the ordinary case and is ignored.
var ErrWorktreeSetupStalled = errors.New("worktree setup cleanup timed out")

// clearStaleWorktreePath runs the speculative cleanup every setup path performs
// before `git worktree add`: drop this session's own worktree if one is still
// registered at our path, then prune stale registrations. Both are bounded by
// localGitTimeout (#3424).
//
// Unlike Cleanup(), a failure here does NOT fall back to deleting the directory:
// at this point the path has not been established as a session-owned worktree,
// and a path that stays blocked surfaces loudly via the `worktree add` that
// follows (#802 audit).
//
// `-f` runs only on a registration requireSetupRemovalOwnership proved is this
// create's, spelled as git registers it (#8082). A listing miss runs no
// removal at all: the gate has then proven the path empty, and the prune is
// the only cleanup left to do.
//
// The prune has to happen BEFORE the add: if the worktree directory was
// deleted externally (rm -rf, disk cleanup), git still tracks it internally
// and `worktree add <same-path>` fails with "missing but already registered
// worktree". Recent git clears that registration on the `worktree remove -f`
// above, but older git errors ("is not a working tree") and leaves it
// behind; pruning recovers either way. A registration that survives both —
// corrupted .git pointer, a worktree checked out on a stale branch — then
// blocks the `worktree add` itself, which is the correct refusal: nothing on
// this path deletes a ref anymore, so a branch git still holds is git's
// problem to report, not af's to remove.
//
// Returns a non-nil error when ownership cannot be established or a command
// trips its deadline; the caller must abort rather than continue into `worktree
// add`.
func (g *GitWorktree) clearStaleWorktreePath() error {
	// `-f` exists so setup can clear this session's own stale registration; it
	// does not prove that whichever worktree currently occupies the path belongs
	// to this session. The gate decides at the destructive boundary which
	// registrations, if any, the removal may touch.
	reclaim, err := g.requireSetupRemovalOwnership()
	if err != nil {
		return err
	}
	afterSetupOwnershipGate(g.resolvedWorktreePath())
	for _, registered := range reclaim {
		if err := g.setupCleanupGit(
			"remove a worktree still registered at that path",
			"worktree", "remove", "-f", registered,
		); err != nil {
			return err
		}
	}
	return g.setupCleanupGit(
		"prune stale worktree registrations",
		"worktree", "prune",
	)
}

// setupCleanupGit runs one bounded setup-path cleanup command and decides what
// its failure means. This is the only place on the setup path that makes that
// call, so a command added to clearStaleWorktreePath participates by
// construction rather than by remembering to classify it.
//
// A tripped deadline is the only error that stops setup. Everything else is the
// historical, deliberate discard: git failing because there is no worktree (or
// no branch) at the path IS the common case, and treating it as fatal would
// break every ordinary create.
func (g *GitWorktree) setupCleanupGit(what string, args ...string) error {
	_, err := g.runGitLocalCommand(g.repoPath, args...)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return g.setupCleanupStalled(what, err)
}

// setupCleanupStalled turns a tripped deadline on a bounded setup-path cleanup
// command into the abort: it latches the stall on the workspace first, then
// returns the actionable ErrWorktreeSetupStalled error. Factored out of
// setupCleanupGit so every bounded cleanup command shares one latch-and-abort
// path (#8037).
func (g *GitWorktree) setupCleanupStalled(what string, err error) error {
	// LATCH THE STALL ON THE WORKSPACE, and do it before anything can return.
	// Bounding this command without latching leaves the create path strictly
	// WORSE than the hang it replaces, by a route that is fully reachable:
	//
	//   1. `worktree remove -f` deregisters the checkout and THEN stalls unlinking
	//      files, so the deadline kills it mid-delete: the directory survives and
	//      git no longer lists it.
	//   2. Setup returns this error, and backend_local.go's launch runs its
	//      deferred i.Kill() for a first-time create — a FRESH cleanupRun, whose
	//      r.unknown starts false.
	//   3. That run's own `worktree remove -f` now fails FAST ("is not a working
	//      tree") instead of stalling, because step 1 already deregistered the
	//      path. Nothing in the run trips a deadline, so it stays "known".
	//   4. shouldRemoveWorktreeDir asks git, git answers "not registered", and
	//      that is the #802 branch: git let go of the worktree but the directory
	//      survived. Cleanup() is cleanup(true), so removeDir is authorized.
	//   5. os.RemoveAll takes no context. It hangs forever on the very mount that
	//      just stalled git — and unlike git it cannot be bounded or killed.
	//
	// This is #1917 round 6 arriving through a new door, and its lesson verbatim:
	// "the knowledge that this filesystem stalls would die with the attempt".
	// markCleanupStalled makes it durable, so cleanup() refuses at its recovery
	// gate — retaining the directory AND the record for a retry or a daemon
	// restart, which is recoverable, where a wedged os.RemoveAll is not.
	//
	// Latching on ANY of these commands' deadlines, not just the remove's, is the
	// same rule teardown's chokepoint applies (cleanupRun.git): a stalled prune
	// equally means this workspace's filesystem is not answering, and an
	// unbounded recursive delete against it is equally unkillable.
	g.markCleanupStalled()
	// The message states only what is KNOWN. "Setup added no worktree" is always
	// true — `worktree add` comes after every one of these steps and the abort is
	// what stops it. What the killed step itself finished is NOT knowable: a
	// SIGKILLed `worktree remove` deregisters before it stalls. Claiming
	// otherwise would make this a bounded failure that lies about what it
	// committed, which is worse than the hang it replaces (the #3233-#3237
	// outcome-contract rule).
	// The suggested command is quoted with shellsuggest, which is the quoter for
	// commands af PRINTS for a human to paste. Interpolating the path raw made the
	// suggestion silently WRONG for any repository whose path contains a space:
	// `git -C /home/me/my repo worktree prune` targets /home/me/my and reads
	// `repo` as the subcommand. An actionable message that hands the reader a
	// command which quietly does something else is worse than one that says
	// nothing. (Not %q — that is GO quoting, and it diverges from shell quoting on
	// exactly the inputs that matter.)
	return fmt.Errorf("%w: cannot prepare worktree path %s: the setup step that had to %s made no progress "+
		"and was killed at its deadline, so setup stopped before adding a worktree there — what that step "+
		"itself completed before it was killed is unknown; the path is most likely on a stalled filesystem "+
		"(a hung network mount) or held by a process wedged in an uninterruptible read, so free or unmount it "+
		"before retrying (`%s` reconciles the registration once the path answers again): %w",
		ErrWorktreeSetupStalled, g.worktreePath, what,
		shellsuggest.Command("git", "-C", g.repoPath, "worktree", "prune"), err)
}

// setupBranchExists answers whether this session's branch verifiably exists,
// through the determinate probe (localBranchExists) running under the SAME
// scoped environment the rest of the setup path's git commands use —
// gitCommandEnvironment, which pins af's own GIT_CONFIG_GLOBAL and drops an
// image's unclaimed config routes. Setup routes on it — reuse only on a
// verified exists, create only on a verified absent — so an image's own
// global or system git config can neither change the answer nor make the
// probe fail where the rest of setup succeeds (#8037; routing the probe
// through the os.Environ() base instead was the #8045 regression).
//
// The probe's STAT-verdict arms are refused outright (errNoRepository): a
// root with no repository git can see is not an absence git reported — and
// `git -C` on it would resolve UPWARD into an enclosing repository, letting
// the create's own git commands act on a repo af never addressed (#8037
// review, S1). Setup may create only on an absence git itself confirmed for
// this root: silent exit 1 plus the loose-ref check, below.
func (g *GitWorktree) setupBranchExists() (bool, error) {
	exists, _, err := localBranchExists(g.repoPath, g.branchName, g.gitCommandEnvironment())
	if errors.Is(err, errNoRepository) {
		return false, fmt.Errorf("cannot create against %s — there is verifiably no repository "+
			"at that root, and `git -C` there would resolve upward into an enclosing "+
			"repository af never addressed; refusing to operate on a root git cannot see: %w",
			g.repoPath, err)
	}
	return exists, err
}
