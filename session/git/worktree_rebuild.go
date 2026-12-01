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
	if g.worktreeDir == "" {
		return fmt.Errorf("failed to get worktree directory: empty worktree directory")
	}
	if strings.TrimSpace(g.branchName) == "" {
		return fmt.Errorf("cannot rebuild worktree %s: branch name is empty", g.worktreePath)
	}
	if err := ensureWorktreeParent(g.worktreePath); err != nil {
		return err
	}
	if _, err := g.runGitCommand(g.repoPath, "show-ref", "--verify", fmt.Sprintf("refs/heads/%s", g.branchName)); err != nil {
		return fmt.Errorf("cannot rebuild worktree %s: branch %s is unavailable: %w", g.worktreePath, g.branchName, err)
	}

	// Before the checkout is touched, not after: see stopHooks.
	if err := g.stopHooks(); err != nil {
		return err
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
	if g.worktreeDir == "" {
		return fmt.Errorf("failed to get worktree directory: empty worktree directory")
	}
	if strings.TrimSpace(g.branchName) == "" {
		return fmt.Errorf("cannot rebuild worktree %s: branch name is empty", g.worktreePath)
	}
	if err := ensureWorktreeParent(g.worktreePath); err != nil {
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
	// Arm the ownership fact durably BEFORE the unbounded `worktree add` opens
	// its crash window. branchCreatedByUs is otherwise in-memory only, and its
	// first durable write carrying the flipped value sits only after Recover
	// returns (the persist-on-failure and settlement writes) — so a SIGKILL/OOM
	// during the add leaves a durable ref beside a persisted `false`. The
	// reloaded session then carries that stale `false` through
	// RebuildFromExistingBranch (the ref exists, so the fresh path refuses), and
	// Cleanup() never deletes the branch af itself made — orphaning it through
	// every later kill and same-title retry (#8066 crash window). This mirrors
	// the rebuild's own teardown arming, SetRebuildTeardownPending(true), which
	// goes durable before the rebuild precisely "so the rebuilt directory and
	// the obligation can never be separated by a crash": the ref is durable the
	// instant `git branch` returns, so the ownership fact must go durable on
	// that same success. A failed persist fails the rebuild closed (the row stays
	// Lost/retryable; the in-memory flag stays true so an in-process Cleanup
	// still deletes the ref); a nil callback (tests, the create path before its
	// first persist) fires nothing and preserves the historical behaviour.
	if notify := g.branchOwnershipNotifySnapshot(); notify != nil {
		if err := notify(); err != nil {
			return g.annotateGitWriteError(
				fmt.Errorf("could not make branch ownership durable before recreating worktree %s: %w", g.worktreePath, err))
		}
	}
	if _, err := g.runGitCommand(g.repoPath, "worktree", "add", g.worktreePath, g.branchName); err != nil {
		return g.annotateWorktreeAddError(
			fmt.Errorf("failed to create fresh worktree from commit %s: %w", baseCommit, err))
	}

	g.baseCommitSHA = baseCommit
	g.markWorktreePlaced()
	g.applySetupOverlay()
	g.startHooks()
	return nil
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
