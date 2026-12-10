package git

import (
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/log"
)

// The Lost-recovery rebuild paths: a session whose worktree directory vanished
// is rebuilt in place when its branch survived (RebuildFromExistingBranch), or
// recreated fresh at the recorded base when both the directory and the branch
// are gone (RebuildFreshFromRecordedBase). Both run the same bounded
// path-clearing, hook retirement and post-worktree provisioning as Setup; only
// the branch provenance differs — which is what the create's
// branchCreatedByUs flag must record exactly, because Cleanup() reads it as
// deletion authority over the ref.

// RebuildFromExistingBranch recreates this session worktree at its persisted
// path using its persisted branch. It is the Lost-recovery path for a vanished
// worktree whose branch survived: unlike Setup, it must never create a fresh
// branch when the recorded branch is gone.
func (g *GitWorktree) RebuildFromExistingBranch() error {
	if g.externalWorktree {
		return fmt.Errorf("cannot rebuild external worktree %s", g.worktreePath)
	}
	if g.seededWorkspace {
		return fmt.Errorf("cannot rebuild seeded worktree %s: the checkout belongs to the provisioner's snapshot and is never recreated by af", g.worktreePath)
	}
	if g.worktreeDir == "" {
		return fmt.Errorf("failed to get worktree directory: empty worktree directory")
	}
	if strings.TrimSpace(g.branchName) == "" {
		return fmt.Errorf("cannot rebuild worktree %s: branch name is empty", g.worktreePath)
	}
	if err := ensureWorktreeParent(g.resolvedWorktreePath()); err != nil {
		return err
	}
	if _, err := g.runGitCommand(g.repoPath, "show-ref", "--verify", fmt.Sprintf("refs/heads/%s", g.branchName)); err != nil {
		return fmt.Errorf("cannot rebuild worktree %s: branch %s is unavailable: %w", g.worktreePath, g.branchName, err)
	}

	// Before the checkout is touched, not after: see stopHooks.
	if err := g.stopHooks(); err != nil {
		return err
	}

	// Ownership must be durable before THIS path's unbounded `worktree add`
	// too: an in-memory true can still sit beside a durable `false` — a prior
	// attempt's arm failed after its `git branch` succeeded and the rollback
	// kept the ref (it had moved, or the delete itself failed) — or a stale
	// whole-row snapshot landed after that arm (#6210's writer class). The
	// same checkpoint the fresh path fires re-asserts the fact before the add
	// re-opens the window. A failed arm fails the rebuild closed with NO
	// rollback — this ref predates the attempt and may carry the agent's own
	// work; af only ever rolls back a ref it created moments earlier at a
	// commit it recorded. A nil callback (the headless agent-server's
	// explicit waiver, the git-package tests) fires nothing, preserving the
	// in-memory-only behaviour.
	if g.branchCreatedByUs {
		if notify := g.branchOwnershipNotifySnapshot(); notify != nil {
			if err := notify(); err != nil {
				return g.annotateGitWriteError(
					fmt.Errorf("could not make branch %s ownership durable before rebuilding worktree %s: %w",
						g.branchName, g.worktreePath, err))
			}
		}
	}

	branchCreatedByUs := g.branchCreatedByUs
	if err := g.setupFromExistingBranch(); err != nil {
		g.branchCreatedByUs = branchCreatedByUs
		return err
	}
	g.branchCreatedByUs = branchCreatedByUs
	g.markWorktreePlaced()
	g.applySetupOverlay()
	g.startHooks()
	return nil
}

// RebuildFreshFromRecordedBase recreates a vanished session worktree when both
// the directory and branch are gone. It creates a new branch with the persisted
// name from the recorded base commit when possible, falling back to origin's
// default branch and then HEAD. The caller must only use this when it can resume
// the agent's exact recorded conversation; otherwise this would be a fresh
// redispatch into an empty worktree.
func (g *GitWorktree) RebuildFreshFromRecordedBase() error {
	if g.externalWorktree {
		return fmt.Errorf("cannot rebuild external worktree %s", g.worktreePath)
	}
	if g.seededWorkspace {
		return fmt.Errorf("cannot rebuild seeded worktree %s: the checkout belongs to the provisioner's snapshot and is never recreated by af", g.worktreePath)
	}
	if g.worktreeDir == "" {
		return fmt.Errorf("failed to get worktree directory: empty worktree directory")
	}
	if strings.TrimSpace(g.branchName) == "" {
		return fmt.Errorf("cannot rebuild worktree %s: branch name is empty", g.worktreePath)
	}
	if err := ensureWorktreeParent(g.resolvedWorktreePath()); err != nil {
		return err
	}
	if _, err := g.runGitCommand(g.repoPath, "show-ref", "--verify", fmt.Sprintf("refs/heads/%s", g.branchName)); err == nil {
		return fmt.Errorf("cannot fresh rebuild worktree %s: branch %s already exists", g.worktreePath, g.branchName)
	}

	// Before the remove/add, not after: see stopHooks.
	if err := g.stopHooks(); err != nil {
		return err
	}

	// Bounded, and it ABORTS the rebuild on a stall rather than continuing into
	// the unbounded `worktree add` below (#3424). A rebuild reaches this with the
	// directory already gone from git's point of view but possibly still on a
	// filesystem that no longer answers, which is exactly the stall.
	if err := g.clearStaleWorktreePath(); err != nil {
		return err
	}

	baseCommit, err := g.rebuildBaseCommit()
	if err != nil {
		return err
	}
	// The ref-creation/ref-flag ordering is the same as setupNewWorktree's:
	// `git branch` creates the ref with nothing left to fail afterwards, so the
	// flag can flip on its success — `worktree add -b` creating the ref and
	// then failing (a post-checkout hook exit, an occupied destination) would
	// leave an af-created branch marked not-ours and leak it through every
	// later cleanup (#8064 T1).
	if _, err := g.runGitCommand(g.repoPath, "branch", "--", g.branchName, baseCommit); err != nil {
		return g.annotateGitWriteError(
			fmt.Errorf("failed to create branch %s: %w", g.branchName, err))
	}
	// af created the branch with the command above — Cleanup() may delete it,
	// including when the add below fails after the ref exists.
	g.branchCreatedByUs = true
	// Arm the ownership fact durably BEFORE the unbounded `worktree add`
	// opens its crash window — and roll the ref back if the arm cannot land,
	// so no state persists with an af-created ref beside a durable "not ours"
	// (#8075). See armCreatedBranchOwnership.
	if err := g.armCreatedBranchOwnership(baseCommit); err != nil {
		return err
	}
	if _, err := g.runGitCommand(g.repoPath, "worktree", "add", g.resolvedWorktreePath(), g.branchName); err != nil {
		return g.annotateWorktreeAddError(
			fmt.Errorf("failed to create fresh worktree from commit %s: %w", baseCommit, err))
	}

	g.baseCommitSHA = baseCommit
	g.markWorktreePlaced()
	g.applySetupOverlay()
	g.startHooks()
	return nil
}

// armCreatedBranchOwnership makes the just-flipped branchCreatedByUs durable
// BEFORE the unbounded `worktree add` opens the crash window — or removes the
// ref af just created, so no state persists where an af-created ref sits
// beside a durable "not ours" (#8075). Both ref-creating paths — this file's
// fresh rebuild and the create path's setupNewWorktree — run it in the window
// between `git branch` success and `worktree add`.
//
// The callback is the daemon's whole-row persist of this instance, which reads
// the flag the caller just flipped. Firing it BEFORE the add is the
// load-bearing half: branchCreatedByUs is otherwise an in-memory fact whose
// first durable write carrying the flipped value sits only after Recover
// returns (the persist-on-failure and settlement writes) — so a SIGKILL/OOM
// during the add leaves a durable ref beside a persisted `false`. The reloaded
// session then carries that stale `false` through RebuildFromExistingBranch
// (the ref exists, so the fresh path refuses), and Cleanup() never deletes the
// branch af itself made — orphaning it through every later kill and
// same-title retry (#8066 crash window). This mirrors the rebuild's own
// teardown arming, SetRebuildTeardownPending(true), which goes durable before
// the rebuild precisely "so the rebuilt directory and the obligation can never
// be separated by a crash": the ref is durable the instant `git branch`
// returns, so the ownership fact must go durable on that same success.
//
// A failed arm may NOT leave that ref behind either: the row on disk still
// says "not ours", and an af-created ref marked not-ours is the same orphan a
// crash produces — so the ref is rolled back, one atomic compare-and-delete,
// and the rebuild fails closed. The row stays Lost/retryable, and a retry
// rebuilds from the pre-attempt state rather than beside a stranded ref.
// A nil callback fires nothing and preserves the in-memory-only behaviour —
// no create path installs a durable writer (the entry points that do are the
// recover/respawn ones, whose rebuilds share this code), the headless
// agent-server carries an explicit waiver, and the git-package tests supply
// their own.
func (g *GitWorktree) armCreatedBranchOwnership(createdCommit string) error {
	notify := g.branchOwnershipNotifySnapshot()
	if notify == nil {
		return nil
	}
	if err := notify(); err != nil {
		if rbErr := g.rollbackCreatedBranch(createdCommit); rbErr != nil {
			return g.annotateGitWriteError(fmt.Errorf(
				"could not make branch %s ownership durable before adding worktree %s: %w; %w",
				g.branchName, g.worktreePath, err, rbErr))
		}
		return g.annotateGitWriteError(fmt.Errorf(
			"could not make branch %s ownership durable before adding worktree %s: %w "+
				"(the ref af created for it was rolled back; retrying rebuilds it)",
			g.branchName, g.worktreePath, err))
	}
	return nil
}

// rollbackCreatedBranch removes the ref af's `git branch` created moments
// earlier — atomically, and only while it still names the commit af created it
// at. `git update-ref -d` with expectedCommit as the expected old value is the
// one compare-and-delete primitive git exposes for a ref: a branch that moved
// is kept, never forced. It exists for a failed durable arm — the row on disk
// still carries `false`, and an af-created ref left beside "not ours" is the
// orphan #8075 removes — so the caller fails the rebuild either way and this
// only decides what survives.
//
// branchCreatedByUs follows the outcome, not the arm's in-memory true:
//   - deleted, or already gone: false — nothing af owns survives;
//   - kept because it moved off expectedCommit, or its state could not be
//     re-proven: false — it is no longer provably af's, so nothing may
//     `branch -D` it later; the error names it for manual repair;
//   - kept while still naming expectedCommit: stays true — it is still
//     exactly the ref af made, so an in-process Cleanup() keeps deletion
//     authority over it and a retry re-arms the durable record through
//     RebuildFromExistingBranch's own pre-add arm.
func (g *GitWorktree) rollbackCreatedBranch(expectedCommit string) error {
	ref := "refs/heads/" + g.branchName
	_, err := g.runGitLocalCommand(g.repoPath, "update-ref", "-d", ref, expectedCommit)
	if err == nil {
		g.branchCreatedByUs = false
		return nil
	}
	// The compare-and-delete refused or failed: the ref stays. Re-prove what
	// it names before deciding whether anything may still delete it — a moved
	// ref can hold work that is no longer af's to destroy.
	tip, probeErr := g.runGitLocalCommand(g.repoPath, "rev-parse", "--verify", ref)
	if probeErr != nil {
		g.branchCreatedByUs = false
		return fmt.Errorf("branch %s kept: the compare-and-delete failed (%v) and its current state could not be re-proved (%v); inspect it before removing it with `git branch -D %s`",
			g.branchName, err, probeErr, g.branchName)
	}
	if tip = strings.TrimSpace(tip); tip != expectedCommit {
		g.branchCreatedByUs = false
		return fmt.Errorf("branch %s kept: it moved off the commit af created it at (%s -> %s), so it is no longer provably af's; inspect it before removing it with `git branch -D %s`",
			g.branchName, expectedCommit, tip, g.branchName)
	}
	return fmt.Errorf("branch %s kept: it still names the commit af created it at, but the compare-and-delete failed (%v); an in-process cleanup may still remove it, or inspect it and remove it with `git branch -D %s`",
		g.branchName, err, g.branchName)
}

func (g *GitWorktree) rebuildBaseCommit() (string, error) {
	if recorded := strings.TrimSpace(g.baseCommitSHA); recorded != "" {
		if output, err := g.runGitCommand(g.repoPath, "rev-parse", "--verify", recorded+"^{commit}"); err == nil {
			return strings.TrimSpace(output), nil
		}
		log.WarningLog.Printf("recorded base commit %s for worktree %s is unavailable; falling back to origin default/HEAD", recorded, g.worktreePath)
	}
	if baseCommit := g.resolveOriginHead(); baseCommit != "" {
		return baseCommit, nil
	}
	output, err := g.runGitCommand(g.repoPath, "rev-parse", "HEAD")
	if err != nil {
		if strings.Contains(err.Error(), "fatal: ambiguous argument 'HEAD'") ||
			strings.Contains(err.Error(), "fatal: not a valid object name") ||
			strings.Contains(err.Error(), "fatal: HEAD: not a valid object name") {
			return "", fmt.Errorf("this appears to be a brand new repository: please create an initial commit before restoring an instance")
		}
		return "", fmt.Errorf("failed to get HEAD commit hash: %w", err)
	}
	log.InfoLog.Printf("no recorded base/origin remote found, falling back to HEAD for recovered worktree")
	return strings.TrimSpace(output), nil
}
