package git

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// ErrSetupRemovalOwnershipUnproven means Setup refused before making any
// worktree mutation because the path selected for this create could not be
// proven safe to reclaim. A failed-create caller must not follow this error
// with ordinary Cleanup: that broader operation is for an explicitly selected
// session and could destroy the occupant Setup just refused to touch.
//
// Two refusals carry it: the occupant-ownership gate below, when a registered
// worktree at the selected path is not on the expected branch (or its
// registration cannot be read), and Setup's branch-existence probe, when it
// cannot produce a determinate verdict — a refusal before ANY fact about the
// selected path is proven leaves the same contract the marker states (#8037
// review).
var ErrSetupRemovalOwnershipUnproven = errors.New("setup could not prove ownership of the selected worktree path")

// requireSetupRemovalOwnership proves that a registered occupant of setup's
// selected path is on the branch this GitWorktree means to install. The path
// resolver is only a point-in-time free-path observation: restore can register
// another session there before Setup reaches its destructive cleanup.
//
// A listed path carries an ownership token: only the expected branch authorizes
// the forced removal, and it must be the branch of EVERY registration the path
// resolves onto (#8082), so the verdict does not rest on which of them the
// listing names first. Detached and differently branched occupants refuse.
//
// An unlisted path is the ordinary create case, but a listing miss is evidence
// only about what the scan could compare. The scan matches on the path's
// resolved spelling (listingResolvedLeaf); `git worktree remove -f` resolves the
// path through a final symlink onto whatever registration the link's target
// names. So the selected path itself must not be a symlink (#8082): af never
// places a worktree at one, the free-path selector never picks one, and a
// dangling link cannot be matched against the listing at all. With that ruled
// out, an unlisted path that is absent or a plain occupant is the case the
// remove answers harmlessly, and the following add is still the authority on
// whether the filesystem path is usable. One spelling the scan still cannot see:
// a registration whose OWN frozen leaf was later replaced by a link onto this
// path — worktreeListed shares that limit.
func (g *GitWorktree) requireSetupRemovalOwnership() error {
	output, err := g.runGitLocalCommand(g.repoPath, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return fmt.Errorf(
			"%w: cannot verify the registered branch at %s: %w",
			ErrSetupRemovalOwnershipUnproven, g.worktreePath, err,
		)
	}
	if err := requireCompleteWorktreeListing(output); err != nil {
		return fmt.Errorf(
			"%w: cannot read the complete worktree registration set for %s: %w",
			ErrSetupRemovalOwnershipUnproven, g.worktreePath, err,
		)
	}
	branches, err := worktreeListedBranchesBounded(output, g.worktreePath)
	if err != nil {
		return fmt.Errorf(
			"%w: cannot read the worktree registration for %s: %w",
			ErrSetupRemovalOwnershipUnproven, g.worktreePath, err,
		)
	}
	expected := "refs/heads/" + g.branchName
	for _, branch := range branches {
		if branch != expected {
			return fmt.Errorf(
				"%w: refusing to remove worktree %s: git registers branch %q there, not the create's expected branch %q",
				ErrSetupRemovalOwnershipUnproven, g.worktreePath, branch, expected,
			)
		}
	}
	// Checked last, nearest the removal it guards, so a link planted after the
	// listing was read is still caught.
	return requireSetupPathNotSymlink(g.worktreePath)
}

// requireSetupPathNotSymlink refuses a selected worktree path whose final
// component is a symbolic link, dangling or not (#8082). The check is bounded:
// a stalled mount surfaces as a deadline wrapped in the ownership marker — an
// environmental non-answer — rather than an unbounded lstat wedging the create.
func requireSetupPathNotSymlink(worktreePath string) error {
	info, err := BoundedLstat(worktreePath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf(
			"%w: cannot check what occupies the selected worktree path %s: %w",
			ErrSetupRemovalOwnershipUnproven, worktreePath, err,
		)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf(
			"%w: refusing to prepare worktree path %s: it is a symbolic link, and `git worktree remove -f` "+
				"would resolve through it onto whatever worktree its target names, which af cannot prove is "+
				"this session's. af never places a worktree at a symlink, so the link is left in place; "+
				"remove it if it is stale, then retry",
			ErrSetupRemovalOwnershipUnproven, worktreePath,
		)
	}
	return nil
}
