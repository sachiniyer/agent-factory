package git

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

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

	// A seeded workspace (provision_cmd's "workspace_seed", #5571 W11) is a
	// checkout the provisioning daemon already fetched origin into and
	// switched to this session's branch. There is no worktree to add — the
	// seed IS the workspace — and `git worktree add` would fail on a branch
	// already checked out here. But unlike an external worktree this IS af's
	// session workspace, so the staged setup payload and post_worktree_commands
	// still run in it, exactly as they would in a fresh clone's linked
	// worktree: an incremental `make dev_install` lands on the build outputs
	// the seed exists to preserve.
	if g.seededWorkspace {
		baseRef := g.resolveOriginHead()
		if baseRef == "" {
			baseRef = "HEAD"
		}
		if output, err := g.runGitCommand(g.repoPath, "merge-base", baseRef, g.branchName); err == nil {
			g.baseCommitSHA = strings.TrimSpace(output)
		} else if output, err := g.runGitCommand(g.worktreePath, "rev-parse", "HEAD"); err == nil {
			g.baseCommitSHA = strings.TrimSpace(output)
		}
		g.markWorktreePlaced()
		g.applySetupOverlay()
		g.hooksDone = g.runHooks()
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
	if g.beforeHooks != nil {
		if err := g.beforeHooks(g.worktreePath); err != nil {
			return err
		}
	}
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
	run := g.hookStatus.begin()
	done := runPostWorktreeHooks(g.hooksCtx, hookRun{
		repoPath:            g.repoPath,
		worktreePath:        g.worktreePath,
		passthrough:         g.HookEnvironment(),
		scopeSessionID:      g.hookScopeID(),
		onScopeLaunched:     g.SetHookScopeUnitPrefix,
		onProgressPublished: g.retainHookProgressForCreate,
		onNotRun:            func(note string) { g.hookConfigNote = note },
		onEntryStarted:      g.hookStatus.entryStarted,
		onEntryFailed:       g.hookStatus.entryFailed,
	})
	g.hookStatus.track(run, done)
	return done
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

// originBranchToContinue returns the commit of refs/remotes/origin/<branch>
// when a new session should continue it rather than start the branch afresh
// from origin's default HEAD (#5571 W8.7, LG-10/LG-23). An off-box workspace is
// a fresh clone, so a session branch that already exists on origin is there
// only as a remote-tracking ref; starting a new branch of the same name beside
// it made a later archive push a non-fast-forward.
//
// A merged leftover is not work to continue: it returns "" and the session
// starts from the default branch as before. Merged means the default branch
// contains the tip, or — for a squash merge, whose tip is never an ancestor —
// merging the tip into it would leave its tree unchanged. A merge-tree
// conflict or error (git before 2.38) counts as work, and the create's note
// tells the user. Any other probe that fails keeps today's base, which mutates
// nothing beyond what the create did before this rule existed. The ref is
// fully qualified so git's DWIM cannot resolve the name to something else.
//
// `git fetch` does not prune, so a tracking ref can outlive a branch deleted on
// origin: before continuing, ls-remote must confirm origin still holds the
// branch at the same commit. The user's refs are never pruned.
func (g *GitWorktree) originBranchToContinue(originHead string) string {
	// Without origin's default branch, af cannot tell work from a leftover.
	if originHead == "" {
		return ""
	}
	out, err := g.runGitLocalCommand(g.repoPath, "rev-parse", "--verify", "--quiet",
		"refs/remotes/origin/"+g.branchName+"^{commit}")
	if err != nil {
		return ""
	}
	tip := strings.TrimSpace(out)
	_, err = g.runGitLocalCommand(g.repoPath, "merge-base", "--is-ancestor", tip, originHead)
	var exitErr *exec.ExitError
	if err == nil || errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		return ""
	}
	if g.squashMerged(originHead, tip) {
		return ""
	}
	remote, err := g.runGitNetworkCommand(g.repoPath, "ls-remote", "--exit-code", "origin", "refs/heads/"+g.branchName)
	if err != nil {
		return ""
	}
	if fields := strings.Fields(remote); len(fields) == 0 || fields[0] != tip {
		return ""
	}
	return tip
}

// squashMerged reports whether merging tip into originHead would leave
// originHead's tree unchanged — the branch's changes are already there.
func (g *GitWorktree) squashMerged(originHead, tip string) bool {
	merged, err := g.runGitLocalCommand(g.repoPath, "merge-tree", "--write-tree", originHead, tip)
	if err != nil {
		return false
	}
	head, err := g.runGitLocalCommand(g.repoPath, "rev-parse", originHead+"^{tree}")
	if err != nil {
		return false
	}
	lines := strings.Fields(merged)
	return len(lines) > 0 && lines[0] == strings.TrimSpace(head)
}

// ContinuedOriginBranch reports whether Setup made the session branch from an
// existing origin/<branch> holding unmerged work (#5571 W8.7), so the create
// can say the session continues work already on origin.
func (g *GitWorktree) ContinuedOriginBranch() bool { return g.continuedOriginBranch }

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
	// Fall back to HEAD if no remote is available. A branch of this name that
	// origin already holds with unmerged work is continued instead (#5571
	// W8.7): see originBranchToContinue.
	originHead := g.resolveOriginHead()
	baseCommit, diffBase := originHead, originHead
	continued := false
	if tip := g.originBranchToContinue(originHead); tip != "" {
		baseCommit, diffBase, continued = tip, tip, true
		// The diff base of a continued branch is its merge-base with origin's
		// default branch, as setupFromExistingBranch computes for a local one,
		// so the session's diff shows the history it continues.
		if mb, err := g.runGitCommand(g.repoPath, "merge-base", originHead, tip); err == nil {
			diffBase = strings.TrimSpace(mb)
		}
	}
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
		diffBase = baseCommit
		log.InfoLog.Printf("no origin remote found, falling back to HEAD for new worktree")
	}
	g.baseCommitSHA = diffBase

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
	g.continuedOriginBranch = continued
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
