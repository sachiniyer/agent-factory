package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/systemdunit"
	"github.com/sachiniyer/agent-factory/log"
)

// Setup creates a new worktree for the session
func (g *GitWorktree) Setup() error {
	// An external worktree (an in-place `--here` session, or a legacy
	// pre-#930-PR-3 record) IS the user's existing working tree: there is
	// nothing to create, and post-worktree hooks are deliberately skipped —
	// they provision fresh checkouts and must not run unasked inside the
	// user's live tree. Mirrors the Cleanup() no-op below.
	if g.externalWorktree {
		return nil
	}

	// Ensure worktrees directory exists early (can be done in parallel with branch check)
	if g.worktreeDir == "" {
		return fmt.Errorf("failed to get worktree directory: empty worktree directory")
	}

	if err := ensureWorktreeParent(g.resolvedWorktreePath()); err != nil {
		return err
	}

	// Route on a DETERMINATE branch-existence answer, and only on a determinate
	// answer. The raw `git show-ref --verify` probe this replaces classified
	// existence solely by `err == nil`, which conflated a genuine missing ref
	// (silent exit 1) with indeterminate operational failures — a loud non-zero
	// exit, an unreadable loose ref, a transient fork/exec or IO failure, an
	// OOM-killed probe: any of them read as "branch does not exist" and routed
	// into setupNewWorktree(), where the `git branch -D` on the stale-branch
	// path silently deleted an existing branch holding unique unmerged commits
	// and flipped branchCreatedByUs so a later Cleanup() treats it as
	// disposable (#8037). The probe is therefore the hardened determinate one
	// the reset/prune/recovery paths already gate on — exists only on a
	// verified exists, create only on a verified absent, anything else fails
	// the create before the branch-deleting path is reachable — run under the
	// same scoped environment as every other setup git command, so an image's
	// own global or system git config can neither change the answer nor fail
	// the probe where the rest of setup succeeds (the #8045 regression). The
	// CLI probe also stays the cheap fork 19d20d1's perf change bought:
	// localBranchExists adds only filesystem stats around the same show-ref.
	exists, probeErr := g.setupBranchExists()
	if probeErr != nil {
		// A refusal BEFORE any mutation, with the selected path unproven —
		// the same class as the occupant-ownership refusal inside
		// clearStaleWorktreePath, and it must carry the same marker. Without
		// it the failed-create caller's deferred CleanupFailedCreate runs
		// ordinary Kill→Cleanup, whose unconditional `worktree remove -f`
		// would delete an occupant Setup never proved ours (#4342/#4352 —
		// the widening the marker exists to prevent; a probe failure routed
		// through setupNewWorktree on master reached the ownership gate
		// before anything destructive, so this early return must preserve
		// its contract).
		return fmt.Errorf("%w: cannot determine whether branch %s exists in %s: %w",
			ErrSetupRemovalOwnershipUnproven, g.branchName, g.repoPath, probeErr)
	}

	var setupErr error
	if exists {
		setupErr = g.setupFromExistingBranch()
	} else {
		setupErr = g.setupNewWorktree()
	}
	if setupErr != nil {
		return setupErr
	}
	g.markWorktreePlaced()
	// The setup hook's staged payload lands before post-worktree hooks so
	// those commands see the files it prepared (#6667).
	g.applySetupOverlay()
	// Fire-and-forget post-worktree hooks (cancellable via hooksCtx)
	g.hooksDone = g.runHooks()
	return nil
}

// RebuildFromExistingBranch and RebuildFreshFromRecordedBase, the Lost-recovery
// rebuild paths, live in worktree_rebuild.go.

// hookStopTimeout bounds how long cleanup or rebuild waits for the previous hook
// run to actually be gone after cancelling it. A timeout fails closed before
// worktree mutation, so it has to exceed everything a NORMALLY PROGRESSING
// teardown can spend, or it refuses rebuilds that were about to succeed.
//
// The scope stop under it can take up to systemdunit.HookScopeStopTimeout (10s)
// when a setsid'd descendant ignores SIGTERM and systemd has to escalate. Keep
// headroom over that bound so scheduling delay cannot turn a progressing stop
// into a false refusal (#3650 review). Hook output uses direct files, so an
// inherited descriptor no longer adds a pipe-drain WaitDelay here (#4010).
var hookStopTimeout = 30 * time.Second

// cancelAndWaitHooks retires the current post-worktree hook run. A closed
// hooksDone means the runner has returned from cmd.Wait, so the hook process has
// been joined rather than merely signalled. Callers must fail closed on a timeout:
// modifying the checkout while an unjoined hook may still use it recreates the
// exact remove/write race this boundary exists to prevent.
func (g *GitWorktree) cancelAndWaitHooks() error {
	if g.IsExternalWorktree() {
		return nil
	}
	if g.hooksCancel != nil {
		g.hooksCancel()
	}
	if g.hooksDone != nil {
		timer := time.NewTimer(hookStopTimeout)
		defer timer.Stop()
		select {
		case <-g.hooksDone:
		case <-timer.C:
			return fmt.Errorf(
				"post-worktree hooks for %s did not exit within %s of cancellation; refusing to modify the worktree while the hook process may still be using it",
				g.worktreePath, hookStopTimeout)
		}
	}
	if err := g.stopSurvivingHookScopes(); err != nil {
		return err
	}
	return g.retireHookProgress()
}

// hookScopePrefixes names every transient scope this worktree's hooks could
// still be running in.
//
// The persisted handle alone is not enough, and that is not a hypothetical. The
// hook goroutine records the prefix in memory the moment a scope exists, but the
// instance reaches disk on some later checkpoint; a daemon that died in that
// window left a live survivor behind a record that says no scope ever existed.
// So when we ARE the systemd daemon, also derive the names the runner would have
// used — from the session id and from the worktree-path fallback identity — which
// needs no write-ahead and cannot be lost.
//
// The derivation is gated on being the daemon for a reason beyond tidiness: it
// is the only process that creates these scopes, and the only one guaranteed a
// reachable user manager. Deriving unconditionally would make every cleanup on
// a machine without systemd consult a manager that is not there, and the sweep
// below fails closed — which would wedge cleanup for users who never had a scope.
func (g *GitWorktree) hookScopePrefixes() []string {
	if g.IsExternalWorktree() {
		return nil
	}
	var prefixes []string
	add := func(prefix string) {
		if prefix == "" {
			return
		}
		for _, existing := range prefixes {
			if existing == prefix {
				return
			}
		}
		prefixes = append(prefixes, prefix)
	}
	add(g.HookScopeUnitPrefix())
	if systemdunit.RunningDaemonProcess() {
		add(systemdunit.HookScopeUnitPrefix(g.hookScopeID()))
		add(systemdunit.HookScopeUnitPrefix(worktreePathScopeIdentity(g.worktreePath)))
	}
	return prefixes
}

// stopSurvivingHookScopes closes the gap the in-process join above cannot reach:
// hooksCancel, cmd.Wait and the process-group SIGKILL all died with the daemon
// that started the run, so a hook that outlived that daemon — which is exactly
// what the unbound scope now guarantees it can — has no in-process handle left.
// A named scope is that handle, and it survives the restart.
//
// It is deliberately reachable ONLY from cancelAndWaitHooks, which is to say only
// from the paths that are about to rebuild or remove the tree (#2770 ordering).
// A survivor over an INTACT tree is left alone to finish: nothing on the restore
// path calls this, and nothing re-runs the hook over a tree it did not rebuild.
//
// It fails closed on EVERY failure, including an unreachable user manager. An
// earlier draft treated that one as "no survivors" on the theory that a scope
// lives only inside the manager — but unreachable-from-here is not gone: a client
// that lost the bus, or never had XDG_RUNTIME_DIR, gets exactly that error while
// the manager and the hook inside it keep running. Proceeding there would hand
// the rebuild a tree a live hook is still writing to, which is the one outcome
// this ordering exists to prevent.
//
// The manager's "none" is not a clean bill of health either, for the same reason
// in a different shape: a survivor caught between systemd-run's execve and its
// StartTransientUnit reply has no unit yet. StopHookScopes therefore reads the
// process table beside the manager and waits such a launcher out (#3667); an
// unreadable process table is UNKNOWN and refuses here exactly as a lost bus
// does.
// stopHookScopes is a test seam: the sweep's launcher scan is a real liveness
// probe whose answer inside its settle budget a reclamation test must control
// (#7911). Production always uses the real sweep.
var stopHookScopes = systemdunit.StopHookScopes

func (g *GitWorktree) stopSurvivingHookScopes() error {
	prefixes := g.hookScopePrefixes()
	if len(prefixes) == 0 {
		return nil
	}
	if err := stopHookScopes(prefixes...); err != nil {
		return fmt.Errorf(
			"%s; refusing to modify the worktree while a hook may still be using it: %w",
			systemdunit.DescribeHookSweepRefusal(err,
				fmt.Sprintf("post-worktree hook scopes (%s) for %s", strings.Join(prefixes, ", "), g.worktreePath)), err)
	}
	return nil
}

// CancelAndJoinHooks is cancelAndWaitHooks for a caller outside this package
// that is about to move the tree. Archive is that caller: relocating a checkout
// a hook is still writing into is the same hazard rebuild and cleanup already
// order against (#2770), and only cancelling the RUNNER stops it — stopping its
// current scope alone makes the runner treat the dead command as an ordinary
// failure and start the next configured command in a fresh scope, into a tree
// that is about to move (#3650 review).
func (g *GitWorktree) CancelAndJoinHooks() error {
	return g.cancelAndWaitHooks()
}

// stopHooks retires the previous post-worktree hook run and installs a fresh
// context. It MUST be called before the rebuild touches the checkout, and
// startHooks only after the tree exists again (#2770).
//
// Recovery reuses the live GitWorktree — respawn calls Rebuild* on
// i.gitWorktree with no Cleanup() in between — so a hook still running from
// before the session was Lost is never cancelled by anything else. Starting
// another one then executes the operator's post_worktree_commands TWICE over the
// same path. These are provisioning commands (installs, migrations, seeding, a
// call out to something else), and the duplicate is invisible: hooksDone is
// overwritten by the new run, so the readiness wait stops tracking the old one.
//
// The ORDER is the load-bearing part, not just the cancellation. The survivor's
// relative I/O fails against the deleted directory, but its ABSOLUTE-path work
// keeps landing wherever it points — so cancelling after the remove/add leaves it
// writing into the tree the rebuild has already recreated, for however long
// `worktree add` takes. Cancelling first, and waiting for the run to be gone,
// is what makes the recreated tree provably untouched by the old run.
//
// It also installs a FRESH context rather than leaving the cancelled one in
// place. hooksCancel is permanent, so reusing it would make the new run return
// at its first context check and leave the tree silently unprovisioned — and
// Cleanup() cancels the same context, so a rebuild after one would never
// provision at all.
func (g *GitWorktree) stopHooks() error {
	if err := g.cancelAndWaitHooks(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	g.hooksCtx = ctx
	g.hooksCancel = cancel
	return nil
}

// startHooks launches the post-worktree hook run for a freshly rebuilt tree, on
// the context stopHooks installed. Only ever called after a rebuild succeeded:
// a failed one leaves the previous run's closed channel in place, which readers
// correctly see as "nothing in flight".
func (g *GitWorktree) startHooks() {
	g.hooksDone = g.runHooks()
}

// runHooks is the single place the hook runner is handed this worktree's scope
// identity. A worktree with no session id derives no scope name, so the runner
// takes exactly the path it took before #3650.
//
// The worktreePath handed to the runner is the persisted spelling, so the hook
// journal's name and recorded Worktree field stay on the identity restore and
// teardown read with — reconcileHookProgressBatch and ownedHookProgress spell
// the path through g.worktreePath, so handing them a resolved spelling would
// publish under a different journal name and have a daemon restart treat the
// journal as absent. The runner resolves that spelling against daemonLaunchCwd
// at its filesystem targets (cmd.Dir and the checkout-identity probe) so the
// hook child's cwd is the checkout's daemonLaunchCwd-resolved location — the
// same directory the `worktree add` positional targeted and the ownership gate
// observed — without changing the journal's persisted identity. GetWorktreePath
// stays on the persisted spelling too, as #8127's fix established for the record.
func (g *GitWorktree) runHooks() <-chan struct{} {
	g.hookConfigNote = ""
	return runPostWorktreeHooks(g.hooksCtx, hookRun{
		repoPath:            g.repoPath,
		worktreePath:        g.worktreePath,
		passthrough:         g.HookEnvironment(),
		scopeSessionID:      g.hookScopeID(),
		onScopeLaunched:     g.SetHookScopeUnitPrefix,
		onProgressPublished: g.retainHookProgressForCreate,
		onNotRun:            func(note string) { g.hookConfigNote = note },
	})
}

// setupFromExistingBranch creates a worktree from an existing branch
func (g *GitWorktree) setupFromExistingBranch() error {
	// Directory already created in Setup(), skip duplicate creation

	// We are reusing a pre-existing branch — Cleanup() must not delete it.
	g.branchCreatedByUs = false

	// Clear the path: remove any worktree still registered there, then prune
	// stale registrations before re-adding. Both commands are bounded and an
	// ordinary failure is still ignored (the worktree usually doesn't exist) —
	// see clearStaleWorktreePath for why a STALL must abort instead (#3424) and
	// for the #802 rule that keeps this path from deleting the directory.
	if err := g.clearStaleWorktreePath(); err != nil {
		return err
	}

	// Create a new worktree from the existing branch. The positional path is
	// resolved against daemonLaunchCwd (resolvedWorktreePath) so it lands at the
	// same location the gate just observed — not inside the repo dir git would
	// otherwise resolve a relative positional against via cmd.Dir (a third frame).
	if _, err := g.runGitCommand(g.repoPath, "worktree", "add", g.resolvedWorktreePath(), g.branchName); err != nil {
		return g.annotateWorktreeAddError(
			fmt.Errorf("failed to create worktree from branch %s: %w", g.branchName, err))
	}

	// Resolve the base commit SHA so diffs and other operations have a reference point.
	// Try merge-base between the branch and origin's default branch first, then fall back to HEAD.
	baseRef := g.resolveOriginHead()
	if baseRef == "" {
		baseRef = "HEAD"
	}
	output, err := g.runGitCommand(g.repoPath, "merge-base", baseRef, g.branchName)
	if err == nil {
		g.baseCommitSHA = strings.TrimSpace(output)
	} else {
		// Fallback: use the branch's own HEAD as the base commit
		output, err = g.runGitCommand(g.worktreePath, "rev-parse", "HEAD")
		if err == nil {
			g.baseCommitSHA = strings.TrimSpace(output)
		}
	}

	return nil
}

// resolveOriginHead tries to resolve the latest commit from origin's default branch.
// It fetches from origin first, then tries origin/HEAD, origin/main, and origin/master.
// Returns the commit SHA if successful, or empty string if no remote ref is available.
func (g *GitWorktree) resolveOriginHead() string {
	// Fetch from origin to ensure we have the latest refs (best-effort). This
	// is the one network call on the session-creation path, so it is bounded
	// by networkGitTimeout: a stalled remote must not hang creation forever
	// (#896). The error is intentionally ignored — on timeout or failure we
	// fall through to whatever origin refs are already cached locally.
	_, _ = g.runGitNetworkCommand(g.repoPath, "fetch", "origin")

	// Try origin/HEAD (symbolic ref pointing to the default branch)
	for _, ref := range []string{"origin/HEAD", "origin/main", "origin/master"} {
		output, err := g.runGitCommand(g.repoPath, "rev-parse", ref)
		if err == nil {
			return strings.TrimSpace(string(output))
		}
	}
	return ""
}

// setupNewWorktree creates a new worktree from origin's default branch (or HEAD as fallback)
func (g *GitWorktree) setupNewWorktree() error {
	// Clear the path: remove any worktree still registered there, then prune
	// stale registrations BEFORE the add below. Both commands are bounded and
	// an ordinary failure is still ignored (the worktree usually doesn't
	// exist) — see clearStaleWorktreePath for why a STALL must abort instead
	// (#3424), for the prune-before-add ordering, and for the #802 rule that
	// keeps this path from deleting the directory.
	if err := g.clearStaleWorktreePath(); err != nil {
		return err
	}

	// NO ref deletion runs on this path. Setup reaches it only after a
	// determinate-absent verdict for this branch (#8037), so there is nothing
	// af should delete — a branch that materialized after the probe is NOT
	// af's, and `git -C` treats names like @{-1} differently than the probe
	// did (it resolves them through the HEAD reflog), so a stale-delete step
	// can only destroy or misread a branch that was never verified absent.
	// `git branch` below refuses the materialized case itself with "already
	// exists", which is git's answer for THIS root at THAT moment.
	//
	// branchCreatedByUs flips only when af's own command creates the ref
	// (#8037 review, S2): set on entry it would stay true through any refusal
	// below, and the following Cleanup() reads it as authority to `branch -D`
	// a branch af never created.

	// Try to base the new branch off origin's default branch for a fresh starting point.
	// Fall back to HEAD if no remote is available.
	baseCommit := g.resolveOriginHead()
	if baseCommit == "" {
		output, err := g.runGitCommand(g.repoPath, "rev-parse", "HEAD")
		if err != nil {
			if strings.Contains(err.Error(), "fatal: ambiguous argument 'HEAD'") ||
				strings.Contains(err.Error(), "fatal: not a valid object name") ||
				strings.Contains(err.Error(), "fatal: HEAD: not a valid object name") {
				return fmt.Errorf("this appears to be a brand new repository: please create an initial commit before creating an instance")
			}
			return fmt.Errorf("failed to get HEAD commit hash: %w", err)
		}
		baseCommit = strings.TrimSpace(string(output))
		log.InfoLog.Printf("no origin remote found, falling back to HEAD for new worktree")
	}
	g.baseCommitSHA = baseCommit

	// Create the ref FIRST, as its own command. `git branch` either makes the
	// ref or refuses — it performs no work after the ref exists that could
	// fail — so its success is the exact proof that af created the ref, and
	// the flag can flip on it. `worktree add -b` could not provide that
	// proof: it creates the ref and can still fail afterwards — a
	// post-checkout hook's non-zero exit (git 2.43 exits 3 AFTER creating
	// both the branch and the worktree) or an already-occupied destination —
	// which left a ref af itself made flagged not-ours: Cleanup() removed the
	// worktree but kept the branch, and every same-title retry then reused
	// it as "not ours", so neither kill nor `af reset` ever deleted it
	// (#8064 T1; before #8060 moved the flag off entry, it was deleted).
	//
	// A `git branch` refusal never flips the flag: "already exists" names a
	// branch that materialized after the probe — NOT af's to claim, the same
	// refusal `worktree add -b` produced — and an invalid name means no ref
	// was created at all (#8060 S2/S6).
	if _, err := g.runGitCommand(g.repoPath, "branch", "--", g.branchName, baseCommit); err != nil {
		return g.annotateGitWriteError(
			fmt.Errorf("failed to create branch %s: %w", g.branchName, err))
	}
	// af created the branch with the command above — Cleanup() may delete it,
	// including when the add below fails after the ref exists.
	g.branchCreatedByUs = true
	// Arm the ownership fact durably BEFORE the unbounded `worktree add` opens
	// its crash window — and roll the ref back if the arm cannot land
	// (armCreatedBranchOwnership carries the full #8075 rationale). NO create
	// path installs a durable writer: the daemon entry points that do are the
	// recover/respawn ones, whose rebuilds share this helper — so the callback
	// is nil on this path in production and fires nothing, preserving the
	// in-memory-only behaviour the create has always had.
	if err := g.armCreatedBranchOwnership(baseCommit); err != nil {
		return err
	}

	// Create a new worktree on the branch just made.
	// This starts the worktree with a clean slate without inheriting uncommitted changes.
	// The positional path is resolved against daemonLaunchCwd (resolvedWorktreePath)
	// so it lands at the same location the gate just observed, not inside the repo
	// dir git would otherwise resolve a relative positional against via cmd.Dir.
	if _, err := g.runGitCommand(g.repoPath, "worktree", "add", g.resolvedWorktreePath(), g.branchName); err != nil {
		return g.annotateWorktreeAddError(
			fmt.Errorf("failed to create worktree on branch %s: %w", g.branchName, err))
	}

	return nil
}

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
	// Unlike the deadline arm this does NOT mark the run: in default mode a
	// probe the command itself failed is outside master's latch set, and the
	// run reports the same settled-with-error master reports.
	if r.probeUnanswered {
		err := fmt.Errorf("%w: refusing to %s — %w; the registration and the branch are left in place",
			errRefusedDestructive, what, r.probeErr)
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

// errRefusedDestructive marks an act this run DECLINED — because the
// workspace's state is unknown, or because the "validation failed" gate was
// withheld on an unanswered probe (#8183 S7) — as opposed to one that RAN and
// failed.
//
// Callers must tell them apart. destructive() has already recorded a refusal, so
// re-reporting it duplicates; but a command that ran and TIMED OUT sets r.unknown
// itself, and suppressing that on an "is the run unknown?" test would swallow the
// very deadline the caller needs to see. That mistake is easy and was made here.
var errRefusedDestructive = errors.New("refused: the workspace's state is unknown")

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
	// RemoveAll past the same unanswered question (#8183 S7). No latch: the
	// unanswered probe alone is not an unknown outcome in default mode.
	if r.probeUnanswered {
		r.errs = append(r.errs, fmt.Errorf("refusing to delete worktree directory %s — %w", path, r.probeErr))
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
		if !errors.Is(err, errRefusedDestructive) {
			r.errs = append(r.errs, fmt.Errorf("failed to prune worktrees: %w", err))
		}
	}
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
// it keeps the gate from authorizing while the run still reports what master
// reports for the same failure, settled-with-error, so the record drops (the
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

	// For external worktrees, don't remove the worktree or delete the branch
	if g.externalWorktree {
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
		); err != nil && !errors.Is(err, errRefusedDestructive) {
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
				// never more settled than master (#8183 S7). The probe arm in
				// destructive() has already withheld prune and branch -D.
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
			if !errors.Is(err, errRefusedDestructive) && !strings.Contains(err.Error(), "not found") {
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
